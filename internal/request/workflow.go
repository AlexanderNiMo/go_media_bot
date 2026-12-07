package request

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/alex/mediad/internal/domain"
	"github.com/alex/mediad/internal/release"
	"github.com/alex/mediad/internal/storage"
	"github.com/alex/mediad/internal/temporalx"
)

// Workflow fetches one piece of media: it checks whether Plex already has it
// and, if not, keeps looking for a release until one is found or the search
// deadline passes.
//
// Cancellation is Temporal's own, observed through the workflow context. That
// is why the waits below race a timer against ctx.Done() rather than calling
// workflow.Sleep: a sleep cannot be interrupted, so a request parked in a
// daily backoff would take a day to notice that the user changed their mind.
func Workflow(ctx workflow.Context, in Input) (Result, error) {
	state := initialState(ctx, in)

	// Registered before anything else, and that is not stylistic. A query
	// handler is not written to history, so after a worker restart the server
	// answers a query by replaying the workflow — and the replay only reaches
	// a handler that sits on its path.
	if err := workflow.SetQueryHandler(ctx, QueryState, func() (State, error) {
		return state, nil
	}); err != nil {
		return Result{}, err
	}

	workflow.GetLogger(ctx).Info("request workflow started",
		"request", in.RequestID, "media", in.Spec.String(), "phase", state.Phase)

	// A workflow that was restarted mid-download resumes the download rather
	// than starting a second one. This is the path that ContinueAsNew takes
	// when it happens while a torrent is in flight.
	if state.QbitHash != "" && state.Phase == storage.StateDownloading {
		result, err := pollDownload(ctx, &in, &state)
		if result != nil || err != nil {
			if err != nil {
				return Result{}, err
			}
			return *result, nil
		}
	}

	// The Plex check comes first, before any searching. Asking the library
	// costs one request; searching costs a fan-out across every tracker.
	plex, err := checkPlex(ctx, in, false)
	if err != nil {
		if cancellationIsDue(ctx, err) {
			result, cancelErr := cancelRequest(ctx, &in, &state)
			if cancelErr != nil {
				return Result{}, cancelErr
			}
			return *result, nil
		}
		return Result{}, err
	}
	if plex.InPlex {
		return finishSkipped(ctx, in, &state, plex)
	}

	// The channel the user wakes the request up through. A pick made in the
	// web UI or in Telegram is written to the database and then announced
	// here, so the request does not sit out the rest of its backoff ladder
	// before it notices.
	pickCh := workflow.GetSignalChannel(ctx, SignalPick)
	manualCh := workflow.GetSignalChannel(ctx, SignalManualRelease)

	for {
		// Restarting the history is checked on every iteration rather than on
		// a counter, because the cost of an iteration is easy to underestimate
		// and the server terminates a workflow that exceeds its limit.
		if done, err := continueAsNewIfNeeded(ctx, in, state); done || err != nil {
			return Result{}, err
		}

		result, err := runSearchCycle(ctx, &in, &state, pickCh, manualCh)
		if err != nil {
			if cancellationIsDue(ctx, err) {
				cancelled, cancelErr := cancelRequest(ctx, &in, &state)
				if cancelErr != nil {
					return Result{}, cancelErr
				}
				return *cancelled, nil
			}
			return Result{}, err
		}
		if result != nil {
			return *result, nil
		}
	}
}

// ---------------------------------------------------------------------------
// Search cycle
// ---------------------------------------------------------------------------

// runSearchCycle performs one pass: wait, search, select, add, download.
//
// It returns a non-nil result when the request has reached a terminal state,
// and nil to ask the caller to loop again.
func runSearchCycle(ctx workflow.Context, in *Input, state *State, pickCh, manualCh workflow.ReceiveChannel) (*Result, error) {
	// Waiting for the next attempt is the common case: most passes of this
	// loop, for most of a two-year request, find nothing and go back to sleep.
	//
	// The wait is interruptible by a pick. A request that found nothing the
	// selector would accept sleeps for an hour, a day, then a day again — and
	// a user who opens the request page and picks a release from the list
	// would otherwise wait out that whole ladder before anything happened.
	// The signal is the wake-up; the pick itself is read from the database,
	// which is the only place it is written.
	for {
		cancelled, interrupted, manual, err := waitUntil(ctx, state.NextRunAt, pickCh, manualCh)
		if err != nil {
			return nil, err
		}
		if cancelled {
			return cancelRequest(ctx, in, state)
		}
		if !interrupted {
			break
		}

		if manual {
			if state.Phase == storage.StateOngoing {
				continue
			}
			taken, err := takeManualLink(ctx, in, state)
			if cancellationIsDue(ctx, err) {
				return cancelRequest(ctx, in, state)
			}
			if err != nil {
				return nil, err
			}
			if taken {
				return downloadCycle(ctx, in, state, "")
			}
			continue
		}

		// Woken by a signal. If it carried a pick, the pick is what the
		// request does next. If it did not — a signal for anything else, or
		// one that arrived after the workflow had already taken the pick —
		// the wait continues where it left off.
		taken, err := takePickedRelease(ctx, in, state)
		if err != nil {
			return nil, err
		}
		if taken {
			return downloadCycle(ctx, in, state, "")
		}

	}

	state.Iteration++

	// The pick is checked before the deadline: a user who chose a release
	// on the last day of the search window meant it, and failing the
	// request out from under them would be the wrong answer.
	taken, err := takePickedRelease(ctx, in, state)
	if err != nil {
		return nil, err
	}
	if taken {
		return downloadCycle(ctx, in, state, "")
	}

	if workflow.Now(ctx).After(state.SearchDeadline) {
		reason := "the search deadline passed without finding an acceptable release"
		if state.Phase == storage.StateOngoing {
			reason = "the search deadline passed while waiting for the rest of the season"
		}
		return failedResult(ctx, in, state, reason)
	}

	// A request that is waiting for the rest of a running season does not
	// look for a release: it looks for an update of the one it is
	// following. Anything else would take the request off the season it
	// asked for.
	if state.Phase == storage.StateOngoing {
		return monitorCycle(ctx, in, state)
	}

	outcome, err := searchOnce(ctx, in, state)
	if err != nil {
		// An activity that was in flight when the cancellation landed is
		// itself cancelled, and its error arrives looking like a failure. It
		// has to be recognised as a cancellation here, or the user who
		// cancelled gets an error instead of a clean outcome.
		if cancellationIsDue(ctx, err) {
			return cancelRequest(ctx, in, state)
		}
		return nil, err
	}

	switch outcome {
	case searchContinue:
		return nil, nil
	case searchSatisfied:
		return skippedResult(ctx, in, state)
	case searchFound:
		return downloadCycle(ctx, in, state, "")
	case searchManual:
		return manualPhase(ctx, in, state, pickCh, manualCh)
	default:
		// Unreachable, but a workflow that silently does nothing is worse than
		// one that says so.
		return nil, fmt.Errorf("unknown search outcome %d", outcome)
	}
}

// searchOutcome is what one search concluded.
type searchOutcome int

const (
	// searchContinue means nothing acceptable was found and the next attempt
	// has been scheduled. It is the ordinary result of most searches.
	searchContinue searchOutcome = iota
	// searchFound means a release was selected and is ready to be added.
	searchFound
	// searchSatisfied means the media turned up in Plex between the search and
	// the selection, so there is nothing to download.
	searchSatisfied
	// searchManual means the auto-selector found nothing acceptable but the
	// indexer did return releases, and the user has been given a list to
	// pick from. The caller is expected to enter StateManual and wait for
	// a pick or the 14-day manual-mode timeout.
	searchManual
)

// takeManualLink consumes the saved link and stages it for download.
func takeManualLink(ctx workflow.Context, in *Input, state *State) (bool, error) {
	actCtx := withOptions(ctx, indexerOptions())
	var link string
	if err := workflow.ExecuteActivity(actCtx, (*Activities).PopManualLink, in.RequestID).
		Get(actCtx, &link); err != nil {
		return false, fmt.Errorf("pop manual link: %w", err)
	}
	if link == "" {
		return false, nil
	}
	state.Selected = manualReleaseFromLink(link, in.Spec.DisplayTitle())
	state.Phase = storage.StateAdding
	return true, saveState(ctx, in, state, "release.manual", "user-submitted link")
}

// searchOnce runs one search and selection, updating the schedule.
func searchOnce(ctx workflow.Context, in *Input, state *State) (searchOutcome, error) {
	actCtx := withOptions(ctx, indexerOptions())

	taken, err := takeManualLink(ctx, in, state)
	if err != nil {
		return searchContinue, err
	}
	if taken {
		return searchFound, nil
	}

	var res SearchResult
	err = workflow.ExecuteActivity(actCtx, (*Activities).SearchReleases, SearchInput{
		RequestID:     in.RequestID,
		Spec:          in.Spec,
		Limit:         100,
		OngoingThread: state.SelectedThreadID,
	}).Get(actCtx, &res)
	if err != nil {
		// An indexer failure is our problem, not the media's, so the attempt
		// counter is not advanced and the backoff is driven by a separate
		// streak. Burning a search on a tracker outage would eventually fail a
		// request that was going to succeed on its own.
		state.ErrorStreak++
		state.Phase = storage.StatePending
		state.NextRunAt = workflow.Now(ctx).Add(indexerBackoff(state.ErrorStreak))

		reason := describeError(err, "indexer error")
		if saveErr := saveState(ctx, in, state, "search.indexer_error", reason); saveErr != nil {
			return searchContinue, saveErr
		}
		workflow.GetLogger(ctx).Warn("indexer search failed",
			"request", in.RequestID, "streak", state.ErrorStreak, "error", reason)
		return searchContinue, nil
	}

	state.ErrorStreak = 0

	if !res.Found() {
		// The search activity has already stored the releases the selector
		// refused, so the user has something to pick from whatever the
		// media is. The list is announced once, when it first appears;
		// after that it is simply there, refreshed on every search.
		if res.CandidatesNew {
			if err := announceCandidates(ctx, in); err != nil {
				// A notification that does not go out must not lose the
				// list: the list is in the database, and the user sees it
				// on the request page whether Telegram delivered or not.
				workflow.GetLogger(ctx).Warn("candidate-list notification failed", "error", err)
			}
		}

		// For media old enough that auto-search is unlikely to find
		// anything (the indexer has dropped the release, the trackers
		// have aged out, russian_audio: missing rules out otherwise-good
		// candidates), the request waits for the user to pick. Newer
		// media goes back to sleep on the normal backoff — the auto-pick
		// is more useful there because there is likely something
		// acceptable coming in the next refresh.
		if outcome, err := maybeEnterManualMode(ctx, in, state, res.Candidates); err != nil {
			return searchContinue, err
		} else if outcome == searchManual {
			return searchManual, nil
		}
		return searchContinue, scheduleNextSearch(ctx, in, state, res)
	}

	// Found something. Before doing anything irreversible, ask Plex once more:
	// the most common way to end up with a duplicate is another tool grabbing
	// the same thing while this request was waiting.
	plex, err := checkPlex(ctx, *in, true)
	if err != nil {
		return searchContinue, err
	}
	if plex.InPlex {
		state.Phase = storage.StateSkipped
		if err := saveState(ctx, in, state, "plex.appeared", plex.Title); err != nil {
			return searchContinue, err
		}
		return searchSatisfied, nil
	}

	state.Selected = res.Chosen
	state.Phase = storage.StateAdding
	if err := saveState(ctx, in, state, "release.selected", res.Summary); err != nil {
		return searchContinue, err
	}

	return searchFound, nil
}

// scheduleNextSearch sets when to look again after a fruitless search.
func scheduleNextSearch(ctx workflow.Context, in *Input, state *State, res SearchResult) error {
	now := workflow.Now(ctx)

	// A film that has not been released yet is not a failed search. The
	// attempt counter is rolled back and the next run is pushed out to around
	// the release date, which is the difference between a request that quietly
	// waits and one that burns seven hundred pointless searches before failing
	// on a film that never came out.
	if next, deferred := notYetReleased(in.Spec, now); deferred {
		state.Phase = storage.StatePending
		state.NextRunAt = next
		return saveState(ctx, in, state, "search.not_yet_released",
			"the film has not been released yet")
	}

	state.Attempt++
	state.Phase = storage.StatePending
	state.NextRunAt = now.Add(backoffFor(in.Policy, state.Attempt))

	return saveState(ctx, in, state, "search.no_acceptable", res.Summary)
}

// isOldMedia reports whether the media is old enough that the indexer is
// unlikely to produce anything the auto-selector would accept.
//
// The cutoff is intentionally generous: anything released more than two
// years ago counts. A request for a film from last year does not wait for
// the user — the indexer is more likely to surface a good release on the
// next refresh.
//
// The season's own date decides this, not the year on the spec. For a
// series the spec carries the year of the show's première, so a show
// that started in 2014 would look ancient while the season the user
// actually asked for came out last week. The release date is the date of
// the thing being requested, and for a season that is the season's air
// date.
//
// Year=0 and no release date (unknown) returns false. The selector's
// russian_audio rule already filters out most "old enough to need a
// manual pick" releases on its own, so the unknown case is mostly a
// self-search where no manual list is wanted either.
func isOldMedia(spec domain.MediaSpec, now time.Time) bool {
	if spec.ReleasedAt != nil {
		return !spec.ReleasedAt.After(now.AddDate(-2, 0, 0))
	}
	if spec.Year <= 0 {
		return false
	}
	return spec.Year <= now.Year()-2
}

// maybeEnterManualMode is the searchOnce fallback for media old enough
// that the indexer usually returns nothing. The candidate list is already
// stored — the search activity does that — so this only decides whether
// the request stops searching and waits for the user to pick.
//
// Three outcomes:
//   - searchManual: there is a list and the request should now run
//     manualPhase, waiting for a pick.
//   - searchContinue: there is nothing to pick from, or the media is not
//     old enough to qualify. The caller falls through to the normal
//     backoff.
//   - error: a state write failed; the caller continues on the normal
//     backoff rather than losing a search cycle to a transient failure.
func maybeEnterManualMode(ctx workflow.Context, in *Input, state *State, candidates int) (searchOutcome, error) {
	now := workflow.Now(ctx)
	if !isOldMedia(in.Spec, now) {
		return searchContinue, nil
	}

	// Already in manual mode? Don't re-enter it on every search tick — the
	// user is given the list once and asked to pick or wait 14 days. The
	// main loop is responsible for the timeout.
	if state.Phase == storage.StateManual {
		return searchManual, nil
	}

	if candidates == 0 {
		// The indexer really did return nothing this time; the manual
		// list would be empty and offering it is noise. Backoff.
		return searchContinue, nil
	}

	state.Phase = storage.StateManual
	state.ManualSince = now
	// First poll: one minute from now. Subsequent polls use the same
	// cadence (manualPhase bumps it back to 1 minute before sleeping).
	state.NextRunAt = now.Add(time.Minute)
	if err := saveState(ctx, in, state, "search.manual_candidates",
		fmt.Sprintf("offered %d candidates for manual pick", candidates)); err != nil {
		return searchContinue, err
	}

	workflow.GetLogger(ctx).Info("entered manual-pick mode",
		"request", in.RequestID, "candidates", candidates)
	return searchManual, nil
}

// announceCandidates tells the watchers that there is a list to pick from.
//
// It is called once, when the list first appears: the search refreshes the
// list on every fruitless attempt, and a notification per attempt would be
// a notification per hour for two years.
func announceCandidates(ctx workflow.Context, in *Input) error {
	actCtx := withOptions(ctx, dbOptions())

	var candidates []storage.Candidate
	if err := workflow.ExecuteActivity(actCtx, (*Activities).ListCandidates, in.RequestID).
		Get(actCtx, &candidates); err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}

	return notify(ctx, in, storage.NotificationManual,
		fmt.Sprintf("Pick a release: %s", in.Spec.DisplayTitle()),
		buildCandidateList(candidates))
}

// buildCandidateList renders the candidate list for a manual-mode
// notification body. Plain text — the bot splits on newlines.
//
// Plain strings.Builder + strconv rather than fmt.Fprintf: the
// workflow vet flags fmt.Fprintf as non-deterministic, because
// fmt's %v verb goes through internal/fmtsort.Sort which is not
// stable. The format string here only uses %d and %s, which are
// deterministic for fixed arguments, but the check is
// conservative and the safe replacement is short.
func buildCandidateList(candidates []storage.Candidate) string {
	var b strings.Builder
	for _, c := range candidates {
		b.WriteString(strconv.Itoa(c.Rank))
		b.WriteString(". [")
		b.WriteString(c.Indexer)
		b.WriteString("] ")
		b.WriteString(c.Title)
		b.WriteString("\n   seeders: ")
		b.WriteString(strconv.Itoa(c.Seeders))
		b.WriteString("  size: ")
		b.WriteString(humanSize(c.SizeBytes))
		b.WriteString("  rejected: ")
		b.WriteString(c.RejectionReason)
		b.WriteString("\n")
	}
	return b.String()
}

// humanSize formats a byte count for the notification body.
func humanSize(n int64) string {
	const k = 1024
	if n < k {
		return fmt.Sprintf("%d B", n)
	}
	if n < k*k {
		return fmt.Sprintf("%.1f KB", float64(n)/k)
	}
	if n < k*k*k {
		return fmt.Sprintf("%.1f MB", float64(n)/(k*k))
	}
	return fmt.Sprintf("%.2f GB", float64(n)/(k*k*k))
}

// manualPhase runs while the request is in StateManual: polls
// GetPickedCandidate on every tick, exits with the picked release
// as a result (downloadCycle takes over from there) or with nil
// when the 14-day manual-mode timeout fires.
//
// It returns a non-nil *Result only when the user has picked; the
// download cycle then takes over via the caller's switch. On timeout
// it returns nil so the caller loops and re-enters the search cycle
// (state has been reset to StatePending before this returns).
func manualPhase(ctx workflow.Context, in *Input, state *State, pickCh, manualCh workflow.ReceiveChannel) (*Result, error) {
	const manualTimeout = 14 * 24 * time.Hour
	actCtx := withOptions(ctx, dbOptions())

	for {
		now := workflow.Now(ctx)
		// Timeout: the user had 14 days. Clear the list, go back to
		// the normal search cycle. Reset Attempt so a fresh search
		// has a clean backoff ladder, and put NextRunAt in the
		// immediate future so the next pass is not a sleep.
		if !state.ManualSince.IsZero() && now.Sub(state.ManualSince) > manualTimeout {
			if err := workflow.ExecuteActivity(actCtx, (*Activities).ClearCandidates, in.RequestID).
				Get(actCtx, nil); err != nil {
				return nil, err
			}
			state.Phase = storage.StatePending
			state.Attempt = 0
			state.NextRunAt = now
			state.ManualSince = time.Time{}
			if err := saveState(ctx, in, state, "search.manual_timeout",
				"the user did not pick a release within 14 days"); err != nil {
				return nil, err
			}
			if err := notify(ctx, in, storage.NotificationFailed,
				"Manual pick timed out: "+in.Spec.DisplayTitle(),
				"No release was picked from the candidate list within 14 days. "+
					"The request is back to the normal search cycle."); err != nil {
				workflow.GetLogger(ctx).Warn("manual-timeout notification failed", "error", err)
			}
			return nil, nil
		}

		// Cancellation: a user who cancels the request while it is
		// sitting in manual mode wants the wait over, not a
		// notification about a download that is not going to
		// happen. Fall through to the same path the search cycle
		// uses; cancelRequest will see the state and clean up.
		if ctx.Err() != nil {
			return cancelRequest(ctx, in, state)
		}

		// The user pasted a link of their own. It is the same kind of
		// intervention as a pick, and it has to be honoured here: the
		// request is waiting for the user, and a link the user pasted
		// twenty minutes ago must not sit unread until the 14-day
		// timeout.
		var link string
		if err := workflow.ExecuteActivity(actCtx, (*Activities).PopManualLink, in.RequestID).
			Get(actCtx, &link); err != nil {
			return nil, err
		}
		if link != "" {
			state.Selected = manualReleaseFromLink(link, in.Spec.DisplayTitle())
			state.Phase = storage.StateAdding
			state.ManualSince = time.Time{}
			if err := saveState(ctx, in, state, "release.manual", "user-submitted link"); err != nil {
				return nil, err
			}
			if err := workflow.ExecuteActivity(actCtx, (*Activities).ClearCandidates, in.RequestID).
				Get(actCtx, nil); err != nil {
				workflow.GetLogger(ctx).Warn("clear candidates after a manual link failed", "error", err)
			}
			return downloadCycle(ctx, in, state, "")
		}

		// The user picked. Build a release from the candidate data
		// and hand it to downloadCycle.
		taken, err := takePickedRelease(ctx, in, state)
		if err != nil {
			return nil, err
		}
		if taken {
			return downloadCycle(ctx, in, state, "")
		}

		// Wait until the next poll. Same shape as runSearchCycle's
		// waitUntil: cancellable, with a short cadence (one
		// minute) because the user is sitting at a screen waiting
		// to see their pick take effect. The pick signal cuts the
		// wait short when it arrives.
		cancelled, interrupted, _, err := waitUntil(ctx, state.NextRunAt, pickCh, manualCh)
		if err != nil {
			return nil, err
		}
		if cancelled {
			return cancelRequest(ctx, in, state)
		}
		// The next deadline is set before the interrupt is acted on, so a
		// signal that carried no pick leaves the loop waiting a full
		// minute rather than waking on a deadline that has already passed.
		state.NextRunAt = workflow.Now(ctx).Add(time.Minute)
		if interrupted {
			// Woken by a pick. The next turn of the loop takes it.
			continue
		}
	}
}

// takePickedRelease consumes the candidate the user picked, if there is
// one, and turns it into the release the request is going to download.
//
// It reports whether a pick was taken. "No pick" is not an error: the
// activity's typed NoSuchCandidate signal is the ordinary answer for a
// request nobody has picked from yet, and it arrives as an application
// error rather than as an empty result.
//
// The pick is read from the database rather than from the signal that
// woke the workflow up. The signal says "something happened"; the row
// says what, and the row is the same thing the user saw in the list
// when they clicked.
func takePickedRelease(ctx workflow.Context, in *Input, state *State) (bool, error) {
	actCtx := withOptions(ctx, dbOptions())

	var picked storage.Candidate
	err := workflow.ExecuteActivity(actCtx, (*Activities).GetPickedCandidate, in.RequestID).
		Get(actCtx, &picked)
	if err != nil {
		// NoSuchCandidate is the activity's typed "not yet picked"
		// signal. It travels as a Temporal ApplicationError with
		// type "NoSuchCandidate"; the storage sentinel itself does
		// not survive the activity boundary. Anything else is a
		// real error and we should not silently swallow it.
		var appErr *temporal.ApplicationError
		if errors.As(err, &appErr) && appErr.Type() == "NoSuchCandidate" {
			return false, nil
		}
		return false, err
	}

	// Got a pick. Clear the list, build the release, go to the download
	// cycle. If ClearCandidates fails, log and continue — the download is
	// the user's intent and a stale candidate row is harmless.
	if clearErr := workflow.ExecuteActivity(actCtx, (*Activities).ClearCandidates, in.RequestID).
		Get(actCtx, nil); clearErr != nil {
		workflow.GetLogger(ctx).Warn("clear candidates after pick failed", "error", clearErr)
	}

	state.Selected = releaseFromCandidate(picked, in.Spec)
	state.Phase = storage.StateAdding
	state.ManualSince = time.Time{}
	if err := saveState(ctx, in, state, "release.manual_picked",
		fmt.Sprintf("user picked rank %d (%s)", picked.Rank, picked.Title)); err != nil {
		return false, err
	}

	workflow.GetLogger(ctx).Info("user picked a release",
		"request", in.RequestID, "rank", picked.Rank, "title", picked.Title)
	return true, nil
}

// releaseFromCandidate builds a domain.Release the rest of the
// pipeline (downloadCycle, AddTorrent) can consume. The candidate
// carries a magnet URI, so the existing manual-link path that the
// workflow already has for PopManualLink works the same way: the
// download cycle hands the link to qBittorrent.
func releaseFromCandidate(c storage.Candidate, spec domain.MediaSpec) *domain.Release {
	return &domain.Release{
		Title:    c.Title,
		InfoHash: c.InfoHash,
		Indexer:  c.Indexer,
		// The thread the release came from. It is what the season watcher
		// matches on, so a pack the user picked by hand can be followed
		// the same way an automatic pick is.
		ThreadID:    c.ThreadID,
		MagnetURI:   c.MagnetLink,
		DownloadURL: c.SourceURL,
		// SizeBytes/Seeders/Leechers carry the candidate's data
		// so the audit trail in the projection row reflects the
		// release the user actually picked, not the indexer
		// result the selector would have picked if anything
		// had passed.
		SizeBytes: c.SizeBytes,
		Seeders:   c.Seeders,
		Leechers:  c.Leechers,
	}
}

// downloadCycle adds the selected release and waits for it to finish.
// downloadCycle adds the selected release and waits for it to finish.
//
// note is an extra line for the notification that says what is being
// downloaded — it is what tells the user that the pack is the rest of a
// season rather than a new download.
func downloadCycle(ctx workflow.Context, in *Input, state *State, note string) (*Result, error) {
	if state.Selected == nil {
		return nil, errors.New("download cycle entered with no selected release")
	}

	// Adding is the irreversible step, and it is why the release is persisted
	// before the call rather than after: a workflow cancelled or restarted
	// between the two still knows what it asked the client to do.
	actCtx := withOptions(ctx, qbitOptions())

	var added AddTorrentResult
	err := workflow.ExecuteActivity(actCtx, (*Activities).AddTorrent, AddTorrentInput{
		RequestID: in.RequestID,
		Spec:      in.Spec,
		Release:   *state.Selected,
	}).Get(actCtx, &added)
	if err != nil {
		if cancellationIsDue(ctx, err) {
			return cancelRequest(ctx, in, state)
		}
		// A disk-full error is terminal, not transient. Retrying would
		// either fail the same way or, worse, succeed and add a torrent
		// that nothing can read. Surface it as a request failure with
		// the operator's alert already in their inbox; do not blacklist
		// the release (the release is fine) and do not back off (the
		// backoff just hides the problem).
		if isNoDiskSpaceError(err) {
			result, ferr := failedResult(ctx, in, state,
				"qBittorrent is out of disk space; the operator has been notified")
			return result, ferr
		}
		if saveErr := handleAddFailure(ctx, in, state, err); saveErr != nil {
			return nil, saveErr
		}
		return nil, nil
	}

	state.QbitHash = added.Hash
	state.SelectedThreadID = state.Selected.ThreadID
	state.Phase = storage.StateDownloading
	state.DownloadDeadline = workflow.Now(ctx).Add(in.Policy.DownloadDeadline)

	if err := saveState(ctx, in, state, "torrent.added", added.Hash); err != nil {
		return nil, err
	}

	// Season check. For a series, the pack that was just added is compared
	// with the season it belongs to: a pack of a season that is still being
	// released is not the season, and the request goes on watching for the
	// update that completes it.
	//
	// The phase stays "downloading" either way. The request is waiting for
	// the rest of the season only once the pack it has is on disk, and until
	// then the download watcher has to keep polling it.
	monitoring := false
	if in.Spec.Ref.Type == domain.MediaTypeTV {
		var saveErr error
		monitoring, saveErr = runOngoingCheck(ctx, in, state, added.Hash)
		if saveErr != nil {
			return nil, saveErr
		}
	}

	body := describeRelease(*state.Selected)
	if monitoring {
		body = fmt.Sprintf("%s\n\nThe season is not out yet: %s",
			body, describeSeasonShortfall(state))
	}
	if note != "" {
		body = fmt.Sprintf("%s\n\n%s", body, note)
	}

	if err := notify(ctx, in, storage.NotificationStarted,
		fmt.Sprintf("Downloading %s", in.Spec.DisplayTitle()),
		body); err != nil {
		return nil, err
	}

	return pollDownload(ctx, in, state)
}

// runOngoingCheck decides what the just-added torrent is: the whole season,
// or a part of a season the tracker might still complete.
//
// The result is either:
//
//   - no monitoring, when the pack has every episode the season is expected
//     to have, or when the season is long over and short — there is nothing
//     to wait for, and the request finishes with what it has;
//
//   - monitoring, when the pack is short and the tracker might still publish
//     the rest of the season: the request goes on watching for the update
//     that carries it.
//
// A failure in the season facts is a soft skip: the request goes on with the
// download it has, the user can re-evaluate through the manual path if the
// half-season slips past.
func runOngoingCheck(ctx workflow.Context, in *Input, state *State, hash string) (monitoring bool, err error) {
	// The flag starts false and is set by the branch that decides to wait.
	// A request that carried it from an earlier pack must not keep it when
	// this pack turns out to be the whole season.
	state.Monitoring = false

	if state.Selected == nil {
		return false, nil
	}
	season := in.Spec.Ref.SeasonNumber()
	if season <= 0 {
		// Either the spec is a film, or it is a series-wide search
		// without a season number. The season branch only makes
		// sense for one season at a time.
		return false, nil
	}

	dbCtx := withOptions(ctx, dbOptions())

	var facts SeasonFactsResult
	if err := workflow.ExecuteActivity(dbCtx, (*Activities).SeasonFacts, SeasonFactsInput{
		TMDBID: in.Spec.Ref.TMDBID,
		Season: season,
	}).Get(dbCtx, &facts); err != nil {
		// TMDB is down, or rate-limited. The download is fine and the
		// request is not lost over it: it goes on with the pack it has.
		workflow.GetLogger(ctx).Warn("could not fetch the season facts",
			"request", in.RequestID, "error", err)
		return false, nil
	}

	var videos VideoFileCountResult
	if err := workflow.ExecuteActivity(dbCtx, (*Activities).VideoFileCount, VideoFileCountInput{
		Hash: hash,
	}).Get(dbCtx, &videos); err != nil {
		return false, err
	}

	state.SelectedVideoCount = videos.Count

	seasonState := release.SeasonState{
		AiredCount:    facts.AiredCount,
		PlannedCount:  facts.PlannedCount,
		NewestAirDate: facts.NewestAirDate,
		AirDate:       facts.AirDate,
	}

	// The number of episodes the pack's own name says the season has
	// ("1-8 из 10"). It is the tracker's own view of the season, and it is
	// the one number that can say the pack is the whole of it.
	claimed := release.Parse(state.Selected.Title).Episodes.Total

	// The season's size, as best it is known: what TMDB expects, and the
	// tracker's own number when it is the larger of the two. The display
	// says "8 of 10" rather than "8 of 8" when the season is still running.
	expected := seasonState.Expected()
	if claimed > expected {
		expected = claimed
	}
	state.SelectedEpisodeCount = expected

	now := workflow.Now(ctx)
	windows := in.Policy.SeasonWindows()

	short := seasonState.NeedsMore(videos.Count, claimed, now, windows)
	// Whether the tracker might still publish the rest of the season. It is
	// the same measure the wait itself is bounded by: a season that ended
	// three weeks ago very well might still be completed, and one that ended
	// two months ago will not be.
	mightComplete := seasonState.MightStillComplete(now, windows)

	switch {
	case !short:
		// The pack has every episode the season is expected to have.
		if err := saveState(ctx, in, state, "torrent.added.full", fmt.Sprintf(
			"%d/%d episodes", videos.Count, state.SelectedEpisodeCount)); err != nil {
			return false, err
		}
		return false, nil

	case mightComplete:
		// The pack is short of a season the tracker may still complete. The
		// rest of it is on its way, and the request goes on watching for the
		// update that carries it.
		state.Monitoring = true
		if state.MonitorSince.IsZero() {
			state.MonitorSince = now
		}
		if err := saveState(ctx, in, state, "torrent.added.partial", fmt.Sprintf(
			"%d/%d episodes, the season is not out yet",
			videos.Count, state.SelectedEpisodeCount)); err != nil {
			return false, err
		}
		return true, nil

	default:
		// The season is over and the pack is short of it. Nothing is coming,
		// so there is nothing to wait for: the request finishes with the
		// episodes it has.
		if err := saveState(ctx, in, state, "torrent.added.partial", fmt.Sprintf(
			"%d/%d episodes, the season is over",
			videos.Count, state.SelectedEpisodeCount)); err != nil {
			return false, err
		}
		return false, nil
	}
}

// trackedPack describes the pack the request is following.
//
// It is what the season watcher looks for: the forum thread the pack came
// from, and how many episodes it carries.
//
// The count is the one the pack's *name* claims, because that is what an
// update is compared against — an update's count is read from its name too.
// The torrent client's file count is the truth about the content, but
// comparing a name against a file count lets a pack be recognised as an
// update of itself: a pack named "1-10 из 10" whose torrent carries eight
// video files would look like it has more episodes than it does, and the
// watcher would delete it and add it again, forever.
func trackedPack(state *State) release.Tracked {
	tracked := release.Tracked{
		ThreadID: state.SelectedThreadID,
		Episodes: state.SelectedVideoCount,
	}
	if state.Selected != nil {
		tracked.Title = state.Selected.Title
		if n := release.Parse(state.Selected.Title).Episodes.Count(); n > 0 {
			tracked.Episodes = n
		}
	}
	return tracked
}

// describeSeasonShortfall renders how much of the season is missing.
func describeSeasonShortfall(state *State) string {
	if state.SelectedEpisodeCount > 0 {
		return fmt.Sprintf("%d of %d episodes", state.SelectedVideoCount, state.SelectedEpisodeCount)
	}
	return fmt.Sprintf("%d episodes", state.SelectedVideoCount)
}

// pollDownload waits for the current torrent, one poll interval at a time.
//
// It returns nil to send the caller back to the search loop when the release
// was abandoned, which is not a terminal outcome: the request carries on
// looking for a different release.
func pollDownload(ctx workflow.Context, in *Input, state *State) (*Result, error) {
	for {
		// The download wait is not interruptible by a pick: the release
		// is already on its way, and there is nothing left to choose.
		cancelled, _, _, err := waitUntil(ctx, workflow.Now(ctx).Add(in.Policy.PollInterval), nil, nil)
		if err != nil {
			return nil, err
		}
		if cancelled {
			return cancelRequest(ctx, in, state)
		}

		// Version the new activity contract so existing histories still replay.
		input := CheckDownloadInput{
			RequestID:    in.RequestID,
			StallAfter:   in.Policy.ZeroStallAfter,
			MissingGrace: in.Policy.MissingGrace,
		}
		opts := dbOptions()
		if workflow.GetVersion(ctx, "download-long-poll", workflow.DefaultVersion, 1) != workflow.DefaultVersion {
			input.PollInterval = in.Policy.PollInterval
			if input.PollInterval <= 0 {
				input.PollInterval = 5 * time.Second
			}
			input.Deadline = state.DownloadDeadline
			opts.TaskQueue = temporalx.TaskQueueDownloadWait
			opts.StartToCloseTimeout = in.Policy.DownloadDeadline + time.Hour
			if remaining := state.DownloadDeadline.Sub(workflow.Now(ctx)) + time.Hour; remaining > opts.StartToCloseTimeout {
				opts.StartToCloseTimeout = remaining
			}
			opts.HeartbeatTimeout = input.PollInterval * 3
			opts.WaitForCancellation = true
		}
		actCtx := withOptions(ctx, opts)
		var status CheckDownloadResult
		if err := workflow.ExecuteActivity(actCtx, (*Activities).CheckDownload, input).Get(actCtx, &status); err != nil {
			if cancellationIsDue(ctx, err) {
				return cancelRequest(ctx, in, state)
			}
			return nil, err
		}

		if status.Hash != "" && status.Hash != state.QbitHash {
			// The client's own hash is authoritative: for hybrid v1/v2
			// torrents it can differ from the one the indexer advertised.
			state.QbitHash = status.Hash
			if err := saveState(ctx, in, state, "torrent.hash_learned", status.Hash); err != nil {
				return nil, err
			}
		}

		// The attempt deadline is checked before the status, so that a torrent
		// which is still reporting progress but has been running for two days
		// is abandoned rather than waited on forever. A torrent that is alive
		// but never finishes is indistinguishable, from the poll loop's point
		// of view, from one that will finish any minute — and the request can
		// still find a different release.
		if !state.DownloadDeadline.IsZero() && workflow.Now(ctx).After(state.DownloadDeadline) {
			status = CheckDownloadResult{
				State: DownloadStalled,
				Hash:  state.QbitHash,
				Detail: fmt.Sprintf("the download did not finish within %s",
					in.Policy.DownloadDeadline),
				// Two days on one torrent without finishing means the release
				// is not going to arrive at a usable rate, whatever the client
				// says about its progress. That is the release's problem, so it
				// is remembered as bad.
				Blacklist: true,
			}
		}

		switch status.State {
		case DownloadDone:
			return completeDownload(ctx, in, state, status.ContentPath)

		case DownloadRunning:
			// Keep waiting. Progress is written by the download watcher.

		default:
			// Stalled, missing or failed. All three mean the same thing here:
			// abandon the release and look for another.
			result, err := abandonRelease(ctx, in, state, status)
			if err != nil {
				return nil, err
			}
			if result != nil {
				return result, nil
			}
			// Back to the search loop for a different release.
			return nil, nil
		}
	}
}

// abandonRelease blacklists a dead release and decides what happens next.
//
// It returns a non-nil result when the request is over, and nil to send the
// caller back to the search loop.
func abandonRelease(
	ctx workflow.Context,
	in *Input,
	state *State,
	status CheckDownloadResult,
) (*Result, error) {
	infohash := ""
	if state.Selected != nil {
		infohash = state.Selected.Identity()
	}

	workflow.GetLogger(ctx).Warn("abandoning release",
		"request", in.RequestID, "state", status.State, "detail", status.Detail,
		"release", infohash)

	// Remove the torrent and its files. A release the client never finished has
	// not been filed into the library, so this cannot destroy anything the user
	// is watching.
	//
	// A request that is following a season is the exception: the pack it is
	// on repeats the episodes it already downloaded — they are in Plex — and
	// deleting the files would take them off the disk.
	//
	// Whether to blacklist comes from the activity rather than being decided
	// here, because the evidence is there: a torrent that errored is the
	// release's fault, a stalled one usually is, and one that vanished without
	// ever starting is the infrastructure's — and blacklisting that last case
	// would make a client restart permanently poison releases that are
	// perfectly good.
	blacklistFor := ""
	if status.Blacklist {
		blacklistFor = infohash
	}

	delCtx := withOptions(ctx, deleteOptions())
	_ = workflow.ExecuteActivity(delCtx, (*Activities).DeleteTorrent, DeleteTorrentInput{
		RequestID:    in.RequestID,
		Hash:         state.QbitHash,
		DeleteFiles:  !state.Monitoring,
		BlacklistFor: blacklistFor,
		Reason:       string(status.State) + ": " + status.Detail,
	}).Get(delCtx, nil)

	state.StallCount++
	state.Selected = nil
	state.QbitHash = ""
	state.DownloadDeadline = time.Time{}
	// The request is not following a season any more: whatever it picks
	// next is decided from scratch.
	state.Monitoring = false

	if state.StallCount >= in.Policy.MaxStalls {
		return failedResult(ctx, in, state, fmt.Sprintf(
			"%d releases in a row failed to download; the content does not appear to be available",
			state.StallCount))
	}

	state.Phase = storage.StatePending
	state.NextRunAt = workflow.Now(ctx).Add(backoffLadderTop(in.Policy))

	if err := saveState(ctx, in, state, "download.abandoned", status.Detail); err != nil {
		return nil, err
	}
	return nil, nil
}

// completeDownload handles a finished torrent.
func completeDownload(ctx workflow.Context, in *Input, state *State, contentPath string) (*Result, error) {
	// A pack of a running season is not the season. The request does not
	// finish here: it goes on watching for the rest of it.
	if state.Monitoring {
		return waitForSeason(ctx, in, state, contentPath)
	}

	if err := saveState(ctx, in, state, "download.completed", ""); err != nil {
		return nil, err
	}

	// Ask Plex to rescan, so the media appears without the user triggering a
	// scan by hand.
	//
	// A failure here is not worth failing the request over: the download did
	// finish, and the server's own periodic scan will pick the file up
	// eventually. Losing the fact that it finished would be much worse.
	refreshPlex(ctx, in, contentPath)

	result := Result{
		RequestID: in.RequestID,
		Outcome:   storage.StateCompleted,
		Title:     in.Spec.DisplayTitle(),
		Year:      in.Spec.Year,
		// Surface what landed, not just that something did. The body goes
		// to the notification row, where "downloaded" alone is the kind
		// of message a user files and forgets.
		Reason:   describeRelease(*state.Selected),
		Attempts: state.Attempt,
		Selected: state.Selected,
	}

	return finishWith(ctx, in, state, result, storage.NotificationCompleted)
}

// waitForSeason is what happens when the pack of a running season has
// finished downloading.
//
// The episodes that are here go into the library now. The rest of the season
// is on its way, and the request goes on watching for the update that carries
// it: the tracker replaces the torrent in the same forum thread, so the
// update is the release in that thread with more episodes in it.
//
// It returns a nil result, because the request is not over — the caller loops
// again and the next pass takes the monitoring branch.
func waitForSeason(ctx workflow.Context, in *Input, state *State, contentPath string) (*Result, error) {
	// The episodes that are here go into the library now; the rest arrive
	// later, in a pack of their own.
	refreshPlex(ctx, in, contentPath)

	state.Phase = storage.StateOngoing
	state.NextRunAt = workflow.Now(ctx).Add(in.Policy.SeasonMonitorInterval)

	if err := saveNote(ctx, in, state, "season.awaiting_update", fmt.Sprintf(
		"%s; watching for the rest of the season", describeSeasonShortfall(state))); err != nil {
		return nil, err
	}

	if err := notify(ctx, in, storage.NotificationSeason,
		fmt.Sprintf("%s: the season is not out yet", in.Spec.DisplayTitle()),
		fmt.Sprintf("Downloaded %s. Waiting for the rest of the season.",
			describeSeasonShortfall(state))); err != nil {
		return nil, err
	}

	return nil, nil
}

// refreshPlex asks the server to rescan the directory the download landed in.
//
// The path comes from the torrent client, and passing it narrows the rescan to
// one directory. Without it Plex rescans the whole library, which on a large
// one takes minutes of disk thrashing after every completed download.
func refreshPlex(ctx workflow.Context, in *Input, contentPath string) {
	if contentPath == "" {
		workflow.GetLogger(ctx).Warn(
			"the torrent client reported no download path; skipping the plex refresh",
			"request", in.RequestID)
		return
	}

	actCtx := withOptions(ctx, plexOptions())

	var ignored struct{}
	if err := workflow.ExecuteActivity(actCtx, (*Activities).RefreshPlex, RefreshPlexInput{
		Spec: in.Spec,
		Path: contentPath,
	}).Get(actCtx, &ignored); err != nil {
		workflow.GetLogger(ctx).Warn("plex refresh failed",
			"request", in.RequestID, "path", contentPath, "error", err)
	}
}

// ---------------------------------------------------------------------------
// The season watcher
// ---------------------------------------------------------------------------

// monitorCycle looks for an update of the pack the request is following.
//
// It is the branch a request takes while it waits for the rest of a season
// that is still being released. The pack came from a forum thread, and the
// tracker replaces the torrent in that thread when the rest of the season is
// out — so the update is the release in the same thread with more episodes in
// it.
//
// It returns a non-nil result when the request is over, and nil to ask the
// caller to loop again.
func monitorCycle(ctx workflow.Context, in *Input, state *State) (*Result, error) {
	// The season facts come from TMDB, which is not the tracker: they get
	// their own queue so that asking TMDB does not spend the indexer's
	// rate limit.
	dbCtx := withOptions(ctx, dbOptions())

	// The wait has a deadline. A tracker publishes the rest of a season days
	// after the last episode, not months, and a request that waits for years
	// is a request nobody looks at.
	//
	// The deadline is measured from the season's newest episode rather than
	// from the moment the request started waiting, so a season that is still
	// running keeps the wait open: every episode that airs moves the
	// deadline with it. The season's premiere is the fallback for a season
	// whose episodes carry no dates of their own, and the moment the request
	// started waiting is the fallback for a season TMDB has no dates for at
	// all — without one of them the wait would have no end.
	var facts SeasonFactsResult
	if err := workflow.ExecuteActivity(dbCtx, (*Activities).SeasonFacts, SeasonFactsInput{
		TMDBID: in.Spec.Ref.TMDBID,
		Season: in.Spec.Ref.SeasonNumber(),
	}).Get(dbCtx, &facts); err != nil {
		// A TMDB failure must not end the wait: the request simply checks
		// again tomorrow.
		workflow.GetLogger(ctx).Warn("could not fetch the season facts",
			"request", in.RequestID, "error", err)
	} else {
		basis := facts.NewestAirDate
		if basis == nil {
			basis = facts.AirDate
		}
		if basis == nil {
			basis = &state.MonitorSince
		}
		if !basis.IsZero() && workflow.Now(ctx).After(basis.Add(in.Policy.SeasonMonitorWindow)) {
			return finishSeasonShort(ctx, in, state)
		}
	}

	// Look for the update.
	actCtx := withOptions(ctx, indexerOptions())
	var res SearchResult
	if err := workflow.ExecuteActivity(actCtx, (*Activities).SearchSeasonUpdates, UpdateSearchInput{
		RequestID: in.RequestID,
		Spec:      in.Spec,
		Tracked:   trackedPack(state),
	}).Get(actCtx, &res); err != nil {
		// An indexer failure is the indexer's problem, not the media's, so
		// the attempt counter is not advanced and the wait continues on the
		// error backoff.
		state.ErrorStreak++
		state.NextRunAt = workflow.Now(ctx).Add(indexerBackoff(state.ErrorStreak))

		if saveErr := saveState(ctx, in, state, "season.indexer_error",
			describeError(err, "indexer error")); saveErr != nil {
			return nil, saveErr
		}
		return nil, nil
	}
	state.ErrorStreak = 0

	if !res.Found() {
		// Nothing yet. Check again tomorrow.
		state.NextRunAt = workflow.Now(ctx).Add(in.Policy.SeasonMonitorInterval)
		if err := saveNote(ctx, in, state, "season.no_update",
			"the tracker has not published an update of the tracked pack yet"); err != nil {
			return nil, err
		}
		return nil, nil
	}

	// The update is a new torrent: the tracker replaces the file, so the
	// infohash changes. The old one goes first, and without its files — the
	// episodes already downloaded stay on disk, and the new torrent reuses
	// them.
	//
	// The order is not a choice. qBittorrent's add is idempotent by tag, so
	// while the old torrent is in the client the new one is not added at all:
	// the old hash comes back and nothing happens.
	delCtx := withOptions(ctx, deleteOptions())
	if err := workflow.ExecuteActivity(delCtx, (*Activities).DeleteTorrent, DeleteTorrentInput{
		RequestID: in.RequestID,
		Hash:      state.QbitHash,
		// The files stay: they are the episodes of the season that have
		// already been downloaded, and the new torrent reuses them.
		DeleteFiles: false,
	}).Get(delCtx, nil); err != nil {
		// The old torrent is still in the client, and the add would adopt
		// it instead of adding the update. The wait continues, and the next
		// tick tries again.
		workflow.GetLogger(ctx).Warn("could not remove the old torrent; the update waits",
			"request", in.RequestID, "hash", state.QbitHash, "error", err)
		state.NextRunAt = workflow.Now(ctx).Add(in.Policy.SeasonMonitorInterval)
		if saveErr := saveState(ctx, in, state, "season.update_deferred",
			"the old torrent could not be removed from the client"); saveErr != nil {
			return nil, saveErr
		}
		return nil, nil
	}

	state.QbitHash = ""
	state.Selected = res.Chosen
	state.Phase = storage.StateAdding

	if err := saveNote(ctx, in, state, "season.update_found", res.Chosen.Title); err != nil {
		return nil, err
	}

	workflow.GetLogger(ctx).Info("found an update of the tracked pack",
		"request", in.RequestID, "release", res.Chosen.Title)

	return downloadCycle(ctx, in, state, "This is the rest of the season.")
}

// finishSeasonShort ends a request that waited for the rest of a season and
// did not get it.
//
// The episodes that did arrive are in the library, so this is not a failure —
// but the season is not complete either, and the user is told rather than
// left with a request that says "done".
func finishSeasonShort(ctx workflow.Context, in *Input, state *State) (*Result, error) {
	result := Result{
		RequestID: in.RequestID,
		Outcome:   storage.StateCompleted,
		Title:     in.Spec.DisplayTitle(),
		Year:      in.Spec.Year,
		Reason: fmt.Sprintf("the season was not completed: %s",
			describeSeasonShortfall(state)),
		Attempts: state.Attempt,
		Selected: state.Selected,
	}

	if err := notify(ctx, in, storage.NotificationSeason,
		fmt.Sprintf("%s: the season is incomplete", in.Spec.DisplayTitle()),
		result.Reason); err != nil {
		workflow.GetLogger(ctx).Error("could not notify watchers",
			"request", in.RequestID, "error", err)
	}

	state.Phase = storage.StateCompleted
	if err := saveState(ctx, in, state, "season.incomplete", result.Reason); err != nil {
		return nil, err
	}

	return &result, nil
}

// ---------------------------------------------------------------------------
// Terminal transitions
// ---------------------------------------------------------------------------

// failedResult ends the request unsuccessfully.
func failedResult(ctx workflow.Context, in *Input, state *State, reason string) (*Result, error) {
	result := Result{
		RequestID: in.RequestID,
		Outcome:   storage.StateFailed,
		Title:     in.Spec.DisplayTitle(),
		Year:      in.Spec.Year,
		Reason:    reason,
		Attempts:  state.Attempt,
		Selected:  state.Selected,
	}
	return finishWith(ctx, in, state, result, storage.NotificationFailed)
}

// skippedResult ends the request because the library already has the media.
func skippedResult(ctx workflow.Context, in *Input, state *State) (*Result, error) {
	plex, err := latestPlexMatch(ctx, in)
	if err != nil {
		return nil, err
	}

	result := Result{
		RequestID: in.RequestID,
		Outcome:   storage.StateSkipped,
		Title:     in.Spec.DisplayTitle(),
		Year:      in.Spec.Year,
		Attempts:  state.Attempt,
		PlexTitle: plex.Title,
		PlexYear:  plex.Year,
		Reason:    "already in the Plex library",
	}
	return finishWith(ctx, in, state, result, storage.NotificationSkipped)
}

// finishSkipped records that the library already had the media.
func finishSkipped(
	ctx workflow.Context,
	in Input,
	state *State,
	plex CheckPlexResult,
) (Result, error) {
	result := Result{
		RequestID: in.RequestID,
		Outcome:   storage.StateSkipped,
		Title:     in.Spec.DisplayTitle(),
		Year:      in.Spec.Year,
		Attempts:  state.Attempt,
		PlexTitle: plex.Title,
		PlexYear:  plex.Year,
		Reason:    "already in the Plex library",
	}

	res, err := finishWith(ctx, &in, state, result, storage.NotificationSkipped)
	if err != nil {
		return Result{}, err
	}
	return *res, nil
}

// finishWith writes the terminal state, notifies the watchers and returns the
// result.
//
// Notification comes after the state write, and both happen before the
// workflow returns. A workflow that returned first and notified afterwards
// would lose the notification whenever the process died in between — and "the
// download finished but nobody was told" is the failure this project exists to
// prevent.
func finishWith(
	ctx workflow.Context,
	in *Input,
	state *State,
	result Result,
	kind storage.NotificationKind,
) (*Result, error) {
	state.Phase = result.Outcome

	if err := saveState(ctx, in, state, "request."+string(result.Outcome), result.Reason); err != nil {
		return nil, err
	}

	body := result.Reason
	if result.Outcome == storage.StateSkipped && result.PlexTitle != "" {
		// Naming what matched is what makes a wrong match visible instead of
		// silently swallowing the request.
		body = fmt.Sprintf("Already in Plex as %q (%d)", result.PlexTitle, result.PlexYear)
	}

	if err := notify(ctx, in, kind, titleFor(result), body); err != nil {
		// A notification failure must not lose the outcome. The state is
		// written and the result is returned either way.
		workflow.GetLogger(ctx).Error("could not notify watchers",
			"request", in.RequestID, "error", err)
	}

	return &result, nil
}

// cancelRequest compensates for a user cancellation and returns the outcome.
//
// A cancelled request returns a normal result rather than an error. The caller
// gets something it can show, and every terminal outcome here — completed,
// skipped, failed, cancelled — is a successful evaluation that reached a
// conclusion.
func cancelRequest(ctx workflow.Context, in *Input, state *State) (*Result, error) {
	logger := workflow.GetLogger(ctx)
	logger.Info("request cancelled", "request", in.RequestID)

	reason := "cancelled by the user"

	// Compensation runs in a disconnected context. Without that, the
	// cancellation that triggered it would also cancel the cleanup, and the
	// torrent would be left in the client — which is exactly what a user
	// cancelling a download is trying to avoid.
	if state.QbitHash != "" {
		dctx, _ := workflow.NewDisconnectedContext(ctx)
		dctx = withOptions(dctx, deleteOptions())

		var ignored struct{}
		if err := workflow.ExecuteActivity(dctx, (*Activities).DeleteTorrent, DeleteTorrentInput{
			RequestID: in.RequestID,
			Hash:      state.QbitHash,
			// The files go too: a cancelled download has not been filed into
			// the library, so there is nothing here the user is watching.
			//
			// A request waiting for the rest of a season is the exception:
			// its pack is finished and already in Plex, and deleting the
			// files would take the episodes the user is watching off the
			// disk.
			DeleteFiles: !state.Monitoring,
		}).Get(dctx, &ignored); err != nil {
			// The request is still cancelled. Failing to clean up the client
			// must not resurrect it.
			logger.Error("could not remove the torrent while cancelling",
				"request", in.RequestID, "hash", state.QbitHash, "error", err)
			reason = "cancelled by the user; the torrent could not be removed from the client"
		}
	}

	result := Result{
		RequestID: in.RequestID,
		Outcome:   storage.StateCanceled,
		Title:     in.Spec.DisplayTitle(),
		Year:      in.Spec.Year,
		Reason:    reason,
		Attempts:  state.Attempt,
		Selected:  state.Selected,
	}

	// The state write and the notification also need the disconnected context:
	// the workflow's own context is already done, and every call made with it
	// would fail immediately.
	dctx, _ := workflow.NewDisconnectedContext(ctx)
	return finishWith(dctx, in, state, result, storage.NotificationCanceled)
}

// handleAddFailure decides what an add failure means.
//
// The release is not blacklisted: a client that refuses a torrent is an
// infrastructure problem, not evidence that the release is bad.
func handleAddFailure(ctx workflow.Context, in *Input, state *State, err error) error {
	state.ErrorStreak++
	state.Selected = nil
	state.QbitHash = ""
	state.Phase = storage.StatePending
	// The request is not following a season any more: the pack it was
	// following never landed.
	state.Monitoring = false
	state.NextRunAt = workflow.Now(ctx).Add(indexerBackoff(state.ErrorStreak))

	return saveState(ctx, in, state, "torrent.add_failed",
		describeError(err, "could not add the torrent"))
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func initialState(ctx workflow.Context, in Input) State {
	phase := in.StartPhase
	if phase == "" {
		phase = storage.StatePending
	}

	now := workflow.Now(ctx)

	nextRunAt := in.StartNextRunAt
	if nextRunAt.IsZero() {
		nextRunAt = now
	}

	deadline := in.StartDownloadDeadline
	if deadline.IsZero() && in.StartQbitHash != "" {
		// A download that was in flight when the history was reset keeps its
		// original two days rather than being handed a fresh budget.
		deadline = now.Add(in.Policy.DownloadDeadline)
	}

	// The search window, for the same reason and with a worse failure if it is
	// dropped. Recomputing it here would mean every ContinueAsNew bought the
	// request another two years, so the deadline would never arrive and the
	// only thing left bounding the execution would be
	// WorkflowExecutionTimeout — which terminates rather than returns.
	searchDeadline := in.StartSearchDeadline
	if searchDeadline.IsZero() {
		searchDeadline = now.Add(in.Policy.SearchDeadline)
	}

	return State{
		Phase:                phase,
		Attempt:              in.StartAttempt,
		ErrorStreak:          in.StartErrorStreak,
		StallCount:           in.StartStallCount,
		Iteration:            in.StartIteration,
		NextRunAt:            nextRunAt,
		Selected:             in.StartSelected,
		QbitHash:             in.StartQbitHash,
		SelectedThreadID:     in.StartSelectedThreadID,
		SelectedVideoCount:   in.StartSelectedVideoCount,
		SelectedEpisodeCount: in.StartSelectedEpisodeCount,
		DownloadDeadline:     deadline,
		SearchDeadline:       searchDeadline,
		// Carried for the same reason as the deadlines above. The first
		// start of the workflow has ManualSince zero; the workflow enters
		// StateManual by writing the field, and a ContinueAsNew carries
		// it across.
		ManualSince: in.StartManualSince,
		// Carried for the same reason as the deadlines above: a request that
		// forgets it is following a season takes the pack it just
		// downloaded as the whole season.
		Monitoring: in.StartMonitoring,
		// The fallback deadline for a season TMDB has no dates for.
		MonitorSince: in.StartMonitorSince,
	}
}

// cancellationIsDue reports whether an activity error is really the user
// cancelling rather than a failure.
//
// It matters more than it looks. Activities in flight when a cancellation
// lands are themselves cancelled, and their error arrives shaped like any
// other failure. Treating it as one sends the workflow down the retry path,
// where the next thing it does is write state — with a context that is already
// done, so that write fails too, and the failure propagates out of the
// workflow. The user who cancelled then gets an error result instead of a
// clean cancellation.
func cancellationIsDue(ctx workflow.Context, err error) bool {
	return ctx.Err() != nil ||
		errors.Is(err, workflow.ErrCanceled) ||
		temporal.IsCanceledError(err)
}

// waitUntil sleeps until an instant, and reports whether it was cancelled
// or interrupted instead.
//
// workflow.Sleep would be shorter but cannot be interrupted, so a request
// sitting in a daily backoff would take a day to notice a cancellation.
//
// A non-nil signal channel adds a third ending: the wait is cut short
// when the signal arrives, and the caller is expected to look at what the
// signal was about. A nil channel means the wait cannot be interrupted by
// anything but a cancellation.
func waitUntil(ctx workflow.Context, t time.Time, signal, manualSignal workflow.ReceiveChannel) (cancelled, interrupted, manual bool, err error) {
	if ctx.Err() != nil {
		return true, false, false, nil
	}

	delay := t.Sub(workflow.Now(ctx))
	if delay <= 0 {
		return false, false, false, nil
	}

	timerCtx, cancelTimer := workflow.WithCancel(ctx)
	defer cancelTimer()

	timer := workflow.NewTimer(timerCtx, delay)

	var cancelledByChannel bool
	selector := workflow.NewSelector(ctx).
		AddFuture(timer, func(f workflow.Future) {
			// An error here means the timer was cancelled, which is the other
			// side of the race and carries no further information.
			_ = f.Get(ctx, nil)
		}).
		AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {
			cancelledByChannel = true
		})
	if signal != nil {
		selector.AddReceive(signal, func(workflow.ReceiveChannel, bool) {
			interrupted = true
		})
	}
	if manualSignal != nil {
		selector.AddReceive(manualSignal, func(ch workflow.ReceiveChannel, _ bool) {
			ch.ReceiveAsync(nil)
			interrupted, manual = true, true
		})
	}
	selector.Select(ctx)

	// ctx.Err() is checked as well as the flag, because when a cancellation
	// lands the timer future and the done channel can both be ready and
	// Select picks among ready cases arbitrarily.
	if cancelledByChannel || ctx.Err() != nil {
		return true, false, false, nil
	}
	return false, interrupted, manual, nil
}

// continueAsNewIfNeeded restarts the history when it has grown too large.
//
// The server warns at 10 240 events and terminates at 51 200, and termination
// loses the request rather than reporting an error. An hourly loop costs
// roughly a dozen events, so without this a two-year request would blow
// through the limit several times over.
func continueAsNewIfNeeded(ctx workflow.Context, in Input, state State) (bool, error) {
	info := workflow.GetInfo(ctx)

	tooLong := info.GetContinueAsNewSuggested() ||
		info.GetCurrentHistoryLength() > in.Policy.ContinueAsNewAt
	if !tooLong {
		return false, nil
	}

	workflow.GetLogger(ctx).Info("restarting the workflow to bound its history",
		"request", in.RequestID,
		"iteration", state.Iteration,
		"history_events", info.GetCurrentHistoryLength())

	// Anything in flight would be dropped by the restart, and a cancellation
	// arriving at this exact moment is one the user would reasonably expect to
	// work.
	if err := workflow.Await(ctx, func() bool {
		return workflow.AllHandlersFinished(ctx)
	}); err != nil {
		return false, err
	}

	// Recorded before the restart, because after it this history is gone. The
	// event is what makes a restart visible in the audit trail — and, in the
	// tests, what makes it observable at all.
	if err := saveState(ctx, &in, &state, "workflow.continued_as_new",
		fmt.Sprintf("history reached %d events after %d iterations",
			info.GetCurrentHistoryLength(), state.Iteration)); err != nil {
		return false, err
	}

	next := in
	next.StartPhase = state.Phase
	next.StartAttempt = state.Attempt
	next.StartErrorStreak = state.ErrorStreak
	next.StartStallCount = state.StallCount
	next.StartNextRunAt = state.NextRunAt
	next.StartSelected = state.Selected
	next.StartQbitHash = state.QbitHash
	next.StartSelectedThreadID = state.SelectedThreadID
	next.StartSelectedVideoCount = state.SelectedVideoCount
	next.StartSelectedEpisodeCount = state.SelectedEpisodeCount
	next.StartDownloadDeadline = state.DownloadDeadline
	// Carried, not recomputed. Without this the restarted workflow would give
	// itself a fresh two-year window and the request would never reach its
	// deadline at all.
	next.StartSearchDeadline = state.SearchDeadline
	// Same reasoning for the manual-mode timeout: a ContinueAsNew during
	// StateManual would otherwise reset the 14-day wait on every restart.
	next.StartManualSince = state.ManualSince
	// Carried for the same reason: a restart must not turn a request that is
	// waiting for the rest of a season into one that takes the pack it has
	// as the whole season.
	next.StartMonitoring = state.Monitoring
	next.StartMonitorSince = state.MonitorSince
	// The iteration count has to survive too, or the log line above would
	// report a number that resets at every restart.
	next.StartIteration = state.Iteration

	return true, workflow.NewContinueAsNewError(ctx, Workflow, next)
}

// backoffFor returns how long to wait before the next search.
//
// The ladder is indexed by the number of fruitless searches, so it grows to a
// daily cadence and stays there. There is no attempt ceiling: over two years
// any fixed count would be reached and would become the real deadline.
func backoffFor(p Policy, attempt int) time.Duration {
	if len(p.BackoffLadder) == 0 {
		return time.Hour
	}
	idx := attempt - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(p.BackoffLadder) {
		idx = len(p.BackoffLadder) - 1
	}
	return p.BackoffLadder[idx]
}

// backoffLadderTop is the longest wait in the ladder.
func backoffLadderTop(p Policy) time.Duration {
	if len(p.BackoffLadder) == 0 {
		return time.Hour
	}
	return p.BackoffLadder[len(p.BackoffLadder)-1]
}

// indexerBackoff backs off a repeated infrastructure failure.
//
// It is exponential from five minutes to six hours, and deliberately separate
// from the search ladder: an indexer being down for ten minutes is far more
// likely than a film appearing and disappearing, and treating the two the same
// way either hammers a broken tracker or gives up on a healthy one.
func indexerBackoff(streak int) time.Duration {
	const (
		base = 5 * time.Minute
		max  = 6 * time.Hour
	)
	if streak <= 0 {
		return base
	}

	d := base
	for i := 1; i < streak && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// notYetReleased reports whether a film is still in the future, and when to
// look again.
//
// This is the dominant case in practice: someone asks for a film that is still
// in cinemas. Without it the loop burns a search an hour for months and
// eventually fails a request that was always going to succeed on its own.
func notYetReleased(spec domain.MediaSpec, now time.Time) (time.Time, bool) {
	if spec.ReleasedAt == nil {
		return time.Time{}, false
	}

	released := *spec.ReleasedAt
	if !released.After(now) {
		return time.Time{}, false
	}

	// Two days after release is when a decent copy starts to circulate. The
	// seven-day cap keeps a wrong release date from pushing the request out by
	// years.
	next := released.Add(48 * time.Hour)
	if cap := now.Add(7 * 24 * time.Hour); next.After(cap) {
		next = cap
	}
	return next, true
}

// checkPlex asks whether the library has the media.
func checkPlex(ctx workflow.Context, in Input, force bool) (CheckPlexResult, error) {
	actCtx := withOptions(ctx, plexOptions())

	var res CheckPlexResult
	err := workflow.ExecuteActivity(actCtx, (*Activities).CheckPlex, CheckPlexInput{
		RequestID: in.RequestID,
		Spec:      in.Spec,
		Force:     force,
		MaxAge:    6 * time.Hour,
	}).Get(actCtx, &res)
	if err != nil {
		return CheckPlexResult{}, err
	}
	return res, nil
}

// latestPlexMatch reads back what the last Plex check found, so a skip can
// name it.
func latestPlexMatch(ctx workflow.Context, in *Input) (CheckPlexResult, error) {
	actCtx := withOptions(ctx, plexOptions())

	var res CheckPlexResult
	err := workflow.ExecuteActivity(actCtx, (*Activities).CheckPlex, CheckPlexInput{
		RequestID: in.RequestID,
		Spec:      in.Spec,
		// Not forced: the answer was written moments ago by the check that
		// decided to skip.
		MaxAge: time.Hour,
	}).Get(actCtx, &res)
	return res, err
}

// saveState writes the projection and records an event.
func saveState(ctx workflow.Context, in *Input, state *State, event, detail string) error {
	return saveEvent(ctx, in, state, event, detail, true)
}

// saveNote records an event without touching the request's error field.
//
// The detail of an informational event — "the tracker has not published an
// update yet" — is not an error, and the request page shows the error field
// as one.
func saveNote(ctx workflow.Context, in *Input, state *State, event, detail string) error {
	return saveEvent(ctx, in, state, event, detail, false)
}

// saveEvent writes the projection and records an event.
//
// isError says whether the detail is an error. It decides whether the
// request's error field is written, which the interface shows as "Ошибка".
func saveEvent(ctx workflow.Context, in *Input, state *State, event, detail string, isError bool) error {
	actCtx := withOptions(ctx, dbOptions())

	selected := storage.RequestState{
		ID:          in.RequestID,
		State:       state.Phase,
		Attempt:     state.Attempt,
		ErrorStreak: state.ErrorStreak,
		StallCount:  state.StallCount,
		QbitHash:    state.QbitHash,
		// The three season fields. They are written on every state change,
		// not only while a season is being followed, because the write is
		// unconditional: a request that stops following a season must not
		// leave the numbers of the last one behind.
		SelectedThreadID:     state.SelectedThreadID,
		SelectedVideoCount:   state.SelectedVideoCount,
		SelectedEpisodeCount: state.SelectedEpisodeCount,
	}
	if !state.NextRunAt.IsZero() {
		next := state.NextRunAt
		selected.NextRunAt = &next
	}
	if !state.DownloadDeadline.IsZero() {
		deadline := state.DownloadDeadline
		selected.DownloadDeadline = &deadline
	}
	if state.Selected != nil {
		selected.SelectedTitle = state.Selected.Title
		selected.SelectedIndexer = state.Selected.Indexer
		selected.SelectedGUID = state.Selected.GUID
		selected.SelectedInfoHash = state.Selected.InfoHash
		selected.SelectedSize = state.Selected.SizeBytes
		selected.SelectedSeeders = state.Selected.Seeders
	}

	payload := map[string]string{}
	if detail != "" {
		payload["detail"] = detail
		if isError {
			selected.LastError = detail
		}
	}

	return workflow.ExecuteActivity(actCtx, (*Activities).SaveState, SaveStateInput{
		RequestID: in.RequestID,
		State:     selected,
		Event:     event,
		Actor:     "workflow",
		Detail:    payload,
	}).Get(actCtx, nil)
}

// notify tells the watchers what happened.
func notify(
	ctx workflow.Context,
	in *Input,
	kind storage.NotificationKind,
	title, body string,
) error {
	actCtx := withOptions(ctx, notifyOptions())

	return workflow.ExecuteActivity(actCtx, (*Activities).NotifyWatchers, NotifyInput{
		RequestID: in.RequestID,
		Kind:      kind,
		Title:     title,
		Body:      body,
	}).Get(actCtx, nil)
}

func titleFor(result Result) string {
	switch result.Outcome {
	case storage.StateCompleted:
		return "Ready: " + result.Title
	case storage.StateSkipped:
		return "Already in your library: " + result.Title
	case storage.StateFailed:
		return "Gave up on " + result.Title
	case storage.StateCanceled:
		return "Cancelled: " + result.Title
	default:
		return result.Title
	}
}

func describeRelease(r domain.Release) string {
	size := float64(r.SizeBytes) / (1 << 30)
	return fmt.Sprintf("%s — %.2f GB, %d seeders, from %s", r.Title, size, r.Seeders, r.Indexer)
}

// describeError pulls a readable message out of an activity failure.
//
// Temporal wraps activity errors in an ApplicationError whose message is the
// original error text; the raw error's own Error() is a longer, less useful
// string that names the activity type and the attempt count.
func describeError(err error, fallback string) string {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		return appErr.Message()
	}
	if err != nil {
		return err.Error()
	}
	return fallback
}

// ---------------------------------------------------------------------------
// Task queue selection
//
// Each of these returns activity options pinned to a queue. The pinning is not
// optional: an activity scheduled without an explicit queue runs on the
// workflow's own queue, which would silently bypass the rate limit that the
// queue exists to enforce.
// ---------------------------------------------------------------------------

func withOptions(ctx workflow.Context, opts workflow.ActivityOptions) workflow.Context {
	return workflow.WithActivityOptions(ctx, opts)
}

func indexerOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		TaskQueue:           temporalx.TaskQueueIndexer,
		StartToCloseTimeout: 4 * time.Minute,
		HeartbeatTimeout:    60 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    2 * time.Minute,
			// The queue's own rate limit is the real throttle, so a handful of
			// attempts is plenty; beyond that the circuit breaker inside the
			// activity has already decided the tracker is down.
			MaximumAttempts: 3,
		},
	}
}

func qbitOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		TaskQueue:           temporalx.TaskQueueQBittorrent,
		StartToCloseTimeout: 3 * time.Minute,
		HeartbeatTimeout:    30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    3 * time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    5,
		},
	}
}

func deleteOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		TaskQueue:           temporalx.TaskQueueQBittorrent,
		StartToCloseTimeout: time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    15 * time.Second,
			MaximumAttempts:    4,
		},
	}
}

func plexOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		TaskQueue:           temporalx.TaskQueuePlex,
		StartToCloseTimeout: time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    3,
		},
	}
}

func dbOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		TaskQueue:           temporalx.TaskQueueDB,
		StartToCloseTimeout: 15 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    10,
		},
	}
}

func notifyOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		TaskQueue:           temporalx.TaskQueueNotify,
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    5 * time.Minute,
			// Notification is the one thing that must not be lost: the whole
			// point of the project is being told when the thing you asked for
			// is ready. Unlimited attempts is safe because a duplicate
			// notification is a far smaller problem than a missing one.
			MaximumAttempts: 0,
		},
	}
}

// isNoDiskSpaceError reports whether the error from AddTorrent was the
// "out of disk space" sentinel raised by the qBittorrent client.
//
// The check is on the application-error type rather than the wrapped
// error: the activity wraps qbit.ErrNoSpace into a temporal.ApplicationError
// with type "NoDiskSpace", and a workflow that branches on the cause has
// to look at that type rather than at the message — strings change, type
// names do not.
func isNoDiskSpaceError(err error) bool {
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) {
		return false
	}
	return appErr.Type() == "NoDiskSpace"
}

// manualReleaseFromLink builds a synthetic Release around a user-submitted
// link so the existing AddTorrent path can take over without the scoring
// step. A magnet goes into MagnetURI, anything else into DownloadURL;
// AddTorrent calls Release.Link() to pick the right field.
func manualReleaseFromLink(link, title string) *domain.Release {
	if strings.HasPrefix(link, "magnet:") {
		return &domain.Release{
			Title:     title,
			Indexer:   "manual",
			MagnetURI: link,
		}
	}
	return &domain.Release{
		Title:       title,
		Indexer:     "manual",
		DownloadURL: link,
	}
}
