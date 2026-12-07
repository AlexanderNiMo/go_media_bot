package request

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"github.com/alex/mediad/internal/config"
	"github.com/alex/mediad/internal/domain"
	"github.com/alex/mediad/internal/indexer"
	"github.com/alex/mediad/internal/plex"
	"github.com/alex/mediad/internal/qbit"
	"github.com/alex/mediad/internal/release"
	"github.com/alex/mediad/internal/storage"
	"github.com/alex/mediad/internal/tmdb"
)

// Activities holds the dependencies every activity needs.
//
// It is a struct rather than a set of free functions because the worker
// registers the whole thing in one call, and because the dependencies are the
// same for all of them.
type Activities struct {
	store   *storage.Store
	plex    *plex.Client
	indexer indexer.Indexer
	qbit    *qbit.Client
	tmdb    *tmdb.Client
	profile release.Profile
	cfg     *config.Config
	log     *slog.Logger
}

// NewActivities builds the activity set.
func NewActivities(
	store *storage.Store,
	plexClient *plex.Client,
	idx indexer.Indexer,
	torrents *qbit.Client,
	tmdbClient *tmdb.Client,
	profile release.Profile,
	cfg *config.Config,
	log *slog.Logger,
) *Activities {
	return &Activities{
		store:   store,
		plex:    plexClient,
		indexer: idx,
		qbit:    torrents,
		tmdb:    tmdbClient,
		profile: profile,
		cfg:     cfg,
		log:     log.With("component", "activities"),
	}
}

// logger attaches the Temporal activity name and workflow ID, when available.
func (a *Activities) logger(ctx context.Context) *slog.Logger {
	if a.log == nil {
		return slog.New(slog.DiscardHandler)
	}
	if activity.IsActivity(ctx) {
		info := activity.GetInfo(ctx)
		if id := info.WorkflowExecution.ID; id != "" {
			return a.log.With("activity_name", info.ActivityType.Name, "workflow_id", id)
		}
		return a.log.With("activity_name", info.ActivityType.Name)
	}
	return a.log
}

// ---------------------------------------------------------------------------
// Plex
// ---------------------------------------------------------------------------

// CheckPlex reports whether the library already has the media.
//
// The answer is cached on the media row with a timestamp, and a cached answer
// is reused until it goes stale. That matters more than it looks: the search
// loop would otherwise ask Plex on every pass, and "has it appeared by other
// means" is not a question whose answer changes hourly.
//
// A negative answer is cached too, and the distinction between "asked and
// absent" and "never asked" is stored — the loop re-checks on the timestamp,
// not on a guess.
func (a *Activities) CheckPlex(ctx context.Context, in CheckPlexInput) (CheckPlexResult, error) {
	mediaID, err := a.store.MediaIDForRequest(ctx, in.RequestID)
	if err != nil {
		return CheckPlexResult{}, err
	}

	media, err := a.store.GetMedia(ctx, mediaID)
	if err != nil {
		return CheckPlexResult{}, err
	}

	// Old season cache entries only prove presence, not completeness.
	if !in.Spec.Ref.IsSeason() && !in.Force && media.PlexCheckedAt != nil && in.MaxAge > 0 {
		if age := time.Since(*media.PlexCheckedAt); age < in.MaxAge {
			return CheckPlexResult{
				InPlex:  media.InPlex,
				Title:   media.PlexTitle,
				Year:    media.PlexYear,
				Checked: false,
			}, nil
		}
	}

	if !a.plex.Configured() {
		// Not an error. A project without Plex configured cannot skip
		// anything, which is a degraded but workable mode — and failing here
		// would make the workflow unable to run at all.
		a.logger(ctx).Warn("plex is not configured; treating every title as absent")
		return CheckPlexResult{}, nil
	}

	match, err := a.findInPlex(ctx, in.Spec)
	if err != nil {
		return CheckPlexResult{}, err
	}

	var stored *storage.PlexMatch
	if match != nil {
		stored = &storage.PlexMatch{
			RatingKey:  match.RatingKey,
			SectionKey: match.SectionKey,
			Title:      match.Title,
			Year:       match.Year,
			AddedAt:    match.AddedAt,
		}
	}

	if err := a.store.PlexStatus(ctx, media.ID, stored); err != nil {
		// Recording the answer is a cache write; the answer itself is still
		// good. Losing the cache costs a repeated query, not a wrong decision.
		a.logger(ctx).Warn("could not record the plex answer", "media", media.ID, "error", err)
	}

	if match == nil {
		return CheckPlexResult{Checked: true}, nil
	}
	return CheckPlexResult{
		InPlex:  true,
		Title:   match.Title,
		Year:    match.Year,
		Checked: true,
	}, nil
}

// findInPlex looks the media up in the library.
//
// A film is matched directly; a season is matched by finding its show first,
// because Plex records the season number on the show's children but no
// external guid on the children themselves.
//
// Matching is by title and year, never by the tmdb:// guid. A real Plex
// library has a long tail of items the user never tagged, and the
// application has to recognise those too — a film the user already has but
// the system insists on downloading again is a worse failure than the
// occasional title-collision that the year anchor does not catch.
func (a *Activities) findInPlex(ctx context.Context, spec domain.MediaSpec) (*plex.Match, error) {
	candidates := plexLookupTitles(spec)

	if spec.Ref.IsSeason() {
		season := spec.Ref.SeasonNumber()
		match, err := a.plex.FindSeasonByTitle(ctx, candidates, spec.Year, season)
		if err != nil || match == nil {
			return match, err
		}
		facts, err := a.SeasonFacts(ctx, SeasonFactsInput{TMDBID: spec.Ref.TMDBID, Season: season})
		if err != nil {
			return nil, err
		}
		expected := max(facts.AiredCount, facts.PlannedCount)
		if expected == 0 || match.LeafCount < expected {
			return nil, nil
		}
		return match, nil
	}
	return a.plex.FindMovieByTitle(ctx, candidates, spec.Year)
}

// plexLookupTitles is the candidate list the Plex lookup compares against.
//
// The order matters: the first entry is the one sent to Plex as a ?title=
// prefilter, and the smaller that prefilter's result, the less work the
// in-Go comparison has. TitleRU is the most likely Plex entry for a
// Russian-speaking user, and is also the one the spec holds first.
func plexLookupTitles(spec domain.MediaSpec) []string {
	out := make([]string, 0, 3)
	if spec.TitleRU != "" {
		out = append(out, spec.TitleRU)
	}
	if spec.Title != "" && spec.Title != spec.TitleRU {
		out = append(out, spec.Title)
	}
	if spec.OriginalTitle != "" && spec.OriginalTitle != spec.TitleRU && spec.OriginalTitle != spec.Title {
		out = append(out, spec.OriginalTitle)
	}
	return out
}

// RefreshPlex asks the server to rescan one directory.
//
// The path is what makes this affordable: without it Plex rescans the whole
// library, which on a large one takes minutes of disk thrashing after every
// completed download.
func (a *Activities) RefreshPlex(ctx context.Context, in RefreshPlexInput) error {
	if !a.plex.Configured() {
		return nil
	}

	section, err := a.plex.FindSectionFor(ctx, in.Spec.Ref.Type)
	if err != nil {
		return err
	}
	if section == nil {
		return fmt.Errorf("no plex section for %s", in.Spec.Ref.Type)
	}

	a.logger(ctx).Info("asking plex to rescan",
		"section", section.Key, "path", in.Path, "media", in.Spec.String())

	return a.plex.RefreshSection(ctx, section.Key, in.Path)
}

// ---------------------------------------------------------------------------
// Indexer
// ---------------------------------------------------------------------------

// searchMovieFallback broadens an empty movie search to include releases
// classified outside Movies, such as documentaries.
func (a *Activities) searchMovieFallback(ctx context.Context, spec domain.MediaSpec, req indexer.SearchRequest) ([]domain.Release, error) {
	releases, err := a.indexer.Search(ctx, req)
	if err != nil || len(releases) != 0 || spec.Ref.Type != domain.MediaTypeMovie || spec.Year <= 0 {
		return releases, err
	}

	terms := spec.SearchTerms()
	req.Categories = nil
	req.IMDBID = ""
	year := strconv.Itoa(spec.Year)
	for _, term := range terms {
		wantTitle := release.Normalise(term)
		req.Query = term
		results, err := a.indexer.Search(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, candidate := range results {
			name := release.Normalise(strings.ReplaceAll(candidate.Title, ",", " "))
			title, _, found := strings.Cut(name+" ", " "+year+" ")
			if !found || release.Parse(candidate.Title).Year != spec.Year {
				continue
			}
			for _, alternate := range strings.Split(title, "/") {
				if strings.TrimSpace(alternate) == wantTitle {
					releases = append(releases, candidate)
					break
				}
			}
		}
		if len(releases) > 0 {
			return releases, nil
		}
	}
	return nil, nil
}

// SearchReleases queries the indexer and picks a release.
//
// The selection itself is a pure function in the release package, called from
// here rather than from the workflow. That is what makes it safe to change:
// editing the scoring, the marker tables or the parser inside a workflow would
// break the replay of every request already running, and those last two years.
func (a *Activities) SearchReleases(ctx context.Context, in SearchInput) (SearchResult, error) {
	log := a.logger(ctx).With("request", in.RequestID, "media", in.Spec.Ref.String())
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatDone := make(chan struct{})
	defer func() {
		stopHeartbeat()
		<-heartbeatDone
	}()
	go func() {
		defer close(heartbeatDone)
		heartbeatUntilCancelled(heartbeatCtx, func() { activity.RecordHeartbeat(ctx) })
	}()

	req := indexer.ForMedia(in.Spec, categoriesFor(in.Spec), in.Limit)

	// Ask for the release before its release date and there will be nothing;
	// the workflow already avoids this, and this is a second guard for the
	// case where the date was filled in after the request started.
	now := time.Now()
	if in.Spec.ReleasedAt != nil && in.Spec.ReleasedAt.After(now) {
		return SearchResult{
			Summary: fmt.Sprintf("not released until %s", in.Spec.ReleasedAt.Format(time.DateOnly)),
		}, nil
	}

	releases, err := a.searchMovieFallback(ctx, in.Spec, req)
	if err != nil {
		// An indexer that refused the request must not be retried in a tight
		// loop: that is how an IP gets banned rather than merely throttled.
		if isRateLimited(err) {
			return SearchResult{}, temporal.NewNonRetryableApplicationError(
				"the indexer refused the request; backing off", "IndexerRateLimited", err)
		}
		return SearchResult{}, fmt.Errorf("search indexer: %w", err)
	}

	if len(releases) == 0 {
		return SearchResult{Summary: "the indexer returned nothing"}, nil
	}

	identities := make([]string, 0, len(releases))
	for _, r := range releases {
		identities = append(identities, r.Identity())
	}

	blacklist, err := a.store.IsBlacklisted(ctx, identities)
	if err != nil {
		// A blacklist that cannot be read must not fail the search: the worst
		// case is picking a release that was already found wanting, which the
		// download loop will catch again.
		log.Warn("could not read the release blacklist", "error", err)
		blacklist = map[string]bool{}
	}

	verdict := release.NewSelector(a.profile).Select(in.Spec, releases, blacklist, in.OngoingThread)

	result := SearchResult{
		Considered: verdict.Considered,
		Summary:    verdict.Summary(),
	}
	for _, rej := range verdict.Rejected {
		result.Rejections = append(result.Rejections, Rejection{
			Title:  rej.Release.Title,
			Reason: string(rej.Reason),
			Detail: rej.Detail,
		})
	}

	if !verdict.Acceptable {
		log.Info("nothing acceptable in the results", "considered", verdict.Considered,
			"summary", verdict.Summary())
		before := a.countCandidates(ctx, in.RequestID)
		if err := a.storeCandidates(ctx, in.RequestID, verdict); err != nil {
			// The list is a convenience, not the point of the search. A
			// storage failure here must not turn a fruitless search into
			// a failed request — the request simply goes back to sleep
			// and tries again.
			log.Warn("could not store the candidate list", "error", err)
		} else {
			after := a.countCandidates(ctx, in.RequestID)
			result.Candidates = after
			// The list is announced once, when it first appears. The
			// search that refreshes it afterwards is not news.
			result.CandidatesNew = before == 0 && after > 0
		}
		return result, nil
	}

	log.Info("release selected", "title", verdict.Chosen.Title,
		"score", verdict.Score, "audio", verdict.Audio.Describe())

	// A release the selector accepted makes the candidate list stale: it
	// is a list of what was refused, and the refusal that mattered has
	// been resolved. Leaving it on the request page would show the user
	// options for a download that is already under way.
	//
	// A pick the user made in the meantime is not stale, though, and it
	// outranks the release that was found: the user chose that one on
	// purpose. The list stays until the workflow has taken the pick.
	if !a.hasPicked(ctx, in.RequestID) {
		if err := a.store.ClearCandidates(ctx, in.RequestID); err != nil {
			log.Warn("could not clear the candidate list", "error", err)
		}
	}

	chosen := verdict.Chosen
	result.Chosen = &chosen
	return result, nil
}

// hasPicked reports whether the user has already marked one of the
// candidates.
func (a *Activities) hasPicked(ctx context.Context, requestID int64) bool {
	_, err := a.store.GetPickedCandidate(ctx, requestID)
	return err == nil
}

// SearchSeasonUpdates looks for an updated version of the pack a request is
// following.
//
// It is the search a request makes while it waits for the rest of a season
// that is still being released. The pack came from a forum thread, and the
// tracker replaces the torrent in that thread when the rest of the season is
// out — so the update is the release in the same thread with more episodes in
// it.
//
// Nothing else is accepted. A request waiting for the rest of a season is not
// looking for a better release of it; it is looking for the rest of it.
//
// The candidate list is not refreshed: the releases that are not updates of
// the tracked pack are not options for this request, and offering them would
// invite the user to pick something the request is not waiting for.
func (a *Activities) SearchSeasonUpdates(ctx context.Context, in UpdateSearchInput) (SearchResult, error) {
	log := a.logger(ctx).With("request", in.RequestID, "media", in.Spec.Ref.String())

	req := indexer.ForMedia(in.Spec, categoriesFor(in.Spec), 100)

	releases, err := a.indexer.Search(ctx, req)
	if err != nil {
		if isRateLimited(err) {
			return SearchResult{}, temporal.NewNonRetryableApplicationError(
				"the indexer refused the request; backing off", "IndexerRateLimited", err)
		}
		return SearchResult{}, fmt.Errorf("search indexer: %w", err)
	}

	if len(releases) == 0 {
		return SearchResult{Summary: "the indexer returned nothing"}, nil
	}

	identities := make([]string, 0, len(releases))
	for _, r := range releases {
		identities = append(identities, r.Identity())
	}

	blacklist, err := a.store.IsBlacklisted(ctx, identities)
	if err != nil {
		log.Warn("could not read the release blacklist", "error", err)
		blacklist = map[string]bool{}
	}

	verdict := release.NewSelector(a.profile).SelectUpdate(in.Spec, releases, blacklist, in.Tracked)

	result := SearchResult{
		Considered: verdict.Considered,
		Summary:    verdict.Summary(),
	}
	for _, rej := range verdict.Rejected {
		result.Rejections = append(result.Rejections, Rejection{
			Title:  rej.Release.Title,
			Reason: string(rej.Reason),
			Detail: rej.Detail,
		})
	}

	if !verdict.Acceptable {
		log.Info("no update of the tracked pack",
			"considered", verdict.Considered, "summary", verdict.Summary())
		return result, nil
	}

	log.Info("season update selected", "title", verdict.Chosen.Title, "score", verdict.Score)

	chosen := verdict.Chosen
	result.Chosen = &chosen
	return result, nil
}

// storeCandidates persists the releases the selector refused, so the user
// has something to pick from.
//
// It runs inside the search activity on purpose. The rejected list is big —
// a hundred releases with a magnet URI each — and carrying it out through
// the activity boundary would put all of it into the workflow's event
// history, for every request, on every fruitless search. Storing it here
// keeps it out of the history entirely: the workflow learns only how many
// candidates there are.
//
// The store replaces whatever list was there. A pick the user has already
// made is preserved by the store itself; see storage.StoreCandidates.
func (a *Activities) storeCandidates(ctx context.Context, requestID int64, verdict release.Verdict) error {
	candidates := candidatesFromVerdict(verdict)
	if len(candidates) == 0 {
		return nil
	}
	return a.store.StoreCandidates(ctx, requestID, candidates)
}

// candidateCount reports how many candidates the request has on offer.
//
// A failure to count is not worth failing the search over: the count only
// decides how the list is announced, and a list that is there without a
// count is still a list the user can pick from.
func (a *Activities) countCandidates(ctx context.Context, requestID int64) int {
	n, err := a.store.CountCandidates(ctx, requestID)
	if err != nil {
		a.logger(ctx).Warn("could not count the candidates", "request", requestID, "error", err)
		return 0
	}
	return n
}

// candidatesFromVerdict turns the selector's refusals into the rows the
// user picks from.
//
// The reason code is spelled out with its detail ("russian_audio:
// missing") so the user picks with context rather than blind, and the
// magnet is carried along because the pick is handed straight to the
// torrent client.
func candidatesFromVerdict(verdict release.Verdict) []storage.Candidate {
	out := make([]storage.Candidate, 0, len(verdict.Rejected))
	for i, r := range verdict.Rejected {
		reason := string(r.Reason)
		if r.Detail != "" {
			reason = reason + ": " + r.Detail
		}
		out = append(out, storage.Candidate{
			Rank:            i + 1,
			Title:           r.Release.Title,
			Indexer:         r.Release.Indexer,
			ThreadID:        r.Release.ThreadID,
			InfoHash:        r.Release.InfoHash,
			MagnetLink:      r.Release.MagnetURI,
			SourceURL:       r.Release.DownloadURL,
			SizeBytes:       r.Release.SizeBytes,
			Seeders:         r.Release.Seeders,
			Leechers:        r.Release.Leechers,
			RejectionReason: reason,
		})
	}
	return out
}

// ListCandidates returns the candidates a request is offering.
//
// The workflow reads the list only to put it in a notification body, and
// only when the list has just appeared. Everything else it needs to know
// about the list — is there one, how big is it — travels back as a count.
func (a *Activities) ListCandidates(ctx context.Context, requestID int64) ([]storage.Candidate, error) {
	return a.store.ListCandidates(ctx, requestID)
}

// categoriesFor returns the indexer categories worth searching.
//
// These are the standard Torznab category numbers: 2000 is Films, 5000 is TV.
// Asking for the narrow category keeps a search for a film from returning the
// soundtrack and the audiobook.
func categoriesFor(spec domain.MediaSpec) []int {
	if spec.Ref.Type == domain.MediaTypeTV {
		return []int{5000}
	}
	return []int{2000}
}

// ---------------------------------------------------------------------------
// Torrent client
// ---------------------------------------------------------------------------

// AddTorrent hands a release to the client and starts tracking it.
//
// It is idempotent through the tag, which is what makes it safe to retry:
// Temporal re-runs an activity whose result was lost, and a second copy of a
// twenty-gigabyte download is not an acceptable outcome.
func (a *Activities) AddTorrent(ctx context.Context, in AddTorrentInput) (AddTorrentResult, error) {
	tag := qbit.TagFor(in.RequestID)
	link := in.Release.Link()
	if link == "" {
		return AddTorrentResult{}, temporal.NewNonRetryableApplicationError(
			"the selected release has neither a magnet nor a download url",
			"ReleaseNotDownloadable", nil)
	}

	log := a.logger(ctx)
	savePath := ""
	switch in.Spec.Ref.Type {
	case domain.MediaTypeMovie:
		savePath = a.cfg.QBittorrent.SavePathMovies
	case domain.MediaTypeTV:
		savePath = a.cfg.QBittorrent.SavePathSeries
	}
	if savePath != "" {
		log.Info("using a per-type save path",
			"request", in.RequestID, "type", in.Spec.Ref.Type, "save_path", savePath)
	}

	// Prowlarr may take longer than the heartbeat timeout to serve the torrent.
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatDone := make(chan struct{})
	defer func() {
		stopHeartbeat()
		<-heartbeatDone
	}()
	go func() {
		defer close(heartbeatDone)
		heartbeatUntilCancelled(heartbeatCtx, func() { activity.RecordHeartbeat(ctx) })
	}()

	hash, already, err := a.qbit.Add(ctx, qbit.AddSpec{
		Link:     link,
		Category: "mediad",
		Tags:     []string{tag},
		// Started immediately rather than paused: there is nothing to review
		// between the decision to download and the download.
		Paused:   false,
		SavePath: savePath,
		// qBittorrent's "Download in sequential order" — pieces arrive in
		// order from the start, so the file becomes playable while still
		// being fetched. Wired from config so a deployment that does not
		// want it (older clients, performance-sensitive scenarios) can opt
		// out without a code change.
		SequentialDownload: a.cfg.QBittorrent.SequentialDownload,
		// qBittorrent's "Download first and last pieces first" — header and
		// footer land first so a media player can verify file integrity
		// before the bulk arrives. Same config-driven opt-out.
		FirstLastPiecePrio: a.cfg.QBittorrent.FirstLastPiecePrio,
	})
	if err != nil {
		// A no-space failure is the one case where deleting the torrent
		// would make the problem worse, not better: the request has
		// nothing else to download, and the operator has to free disk
		// space before anything can move. Surface the alert and let the
		// workflow mark the request failed without blacklisting the
		// release.
		if errors.Is(err, qbit.ErrNoSpace) {
			log.Error("qBittorrent rejected the torrent: out of disk space",
				"request", in.RequestID, "release", in.Release.Title, "error", err)
			title := "qBittorrent: out of disk space"
			body := fmt.Sprintf("request %d (%s) could not be added because qBittorrent reports no disk space",
				in.RequestID, in.Release.Title)
			if alertErr := a.store.CreateAdminAlert(ctx,
				storage.NotificationFailed, title, body); alertErr != nil {
				// Logged and moved on. The user-facing failure is the
				// "request failed" outcome below; double-logging the alert
				// failure would just add noise to the operator's signal.
				log.Warn("could not raise an admin alert for no-space",
					"request", in.RequestID, "error", alertErr)
			}
			// Non-retryable so the workflow goes straight to failed,
			// not back into the search loop.
			return AddTorrentResult{}, temporal.NewNonRetryableApplicationError(
				"qBittorrent is out of disk space", "NoDiskSpace", err)
		}
		var rateLimit *qbit.RateLimitError
		if errors.As(err, &rateLimit) {
			return AddTorrentResult{}, temporal.NewApplicationErrorWithOptions(
				"torrent download rate limited", "TorrentDownloadRateLimited",
				temporal.ApplicationErrorOptions{Cause: err, NextRetryDelay: rateLimit.RetryAfter})
		}
		return AddTorrentResult{}, fmt.Errorf("add torrent to the client: %w", err)
	}

	if already {
		log.Info("torrent was already in the client",
			"request", in.RequestID, "hash", hash, "release", in.Release.Title)
	} else {
		log.Info("torrent added",
			"request", in.RequestID, "hash", hash, "release", in.Release.Title)
	}

	return AddTorrentResult{Hash: hash, AlreadyPresent: already}, nil
}

// DeleteTorrent removes a torrent and optionally blacklists its release.
//
// Both happen in one activity on purpose. A torrent removed without being
// blacklisted would be selected again on the very next search, and the request
// would loop forever between the same dead release.
func (a *Activities) DeleteTorrent(ctx context.Context, in DeleteTorrentInput) error {
	if in.BlacklistFor != "" {
		if err := a.store.BlacklistRelease(ctx, in.BlacklistFor, in.Reason); err != nil {
			// Worth failing on: the alternative is re-selecting the same dead
			// release, and the retry policy gives this a few attempts.
			return fmt.Errorf("blacklist release %s: %w", in.BlacklistFor, err)
		}
		a.logger(ctx).Info("release blacklisted", "infohash", in.BlacklistFor, "reason", in.Reason)
	}

	if in.Hash == "" {
		return nil
	}

	if err := a.qbit.Delete(ctx, in.Hash, in.DeleteFiles); err != nil {
		return fmt.Errorf("delete torrent %s: %w", in.Hash, err)
	}

	a.logger(ctx).Info("torrent deleted", "request", in.RequestID, "hash", in.Hash,
		"files", in.DeleteFiles)
	return nil
}

// VideoFileCount returns the number of video files in the just-added
// torrent. Subtitle/sample/other non-video files are excluded; see
// qbit.isVideoFile for the exact list of recognised extensions.
//
// The activity is the bridge between a successful AddTorrent and
// the workflow's ongoing-season decision: the count is what gets
// compared to the season's TMDB episode count, and the comparison
// is what tips a request into StateOngoing instead of going
// straight to StateCompleted.
//
// A failure is a soft skip, not a workflow error: an empty file
// list is unusual (the torrent was just added) but not fatal,
// and the workflow falls back to "complete" rather than
// "ongoing". The half-season case still works on the next
// search tick when qBittorrent has caught up.
func (a *Activities) VideoFileCount(ctx context.Context, in VideoFileCountInput) (VideoFileCountResult, error) {
	if in.Hash == "" {
		return VideoFileCountResult{}, nil
	}
	n, err := a.qbit.VideoFileCount(ctx, in.Hash)
	if err != nil {
		a.logger(ctx).Warn("could not count video files",
			"hash", in.Hash, "error", err)
		return VideoFileCountResult{}, nil
	}
	return VideoFileCountResult{Count: n}, nil
}

// SeasonFacts reports what TMDB knows about a season: how many episodes have
// aired, how many the season is expected to have, and when it last had one.
//
// It is what tells a request whether a short pack is a season that is over —
// nothing to wait for — or one that is still being released, in which case the
// rest of it is on its way.
//
// The planned count is only set when it says more than has aired. A number
// equal to the aired count says nothing about how long the season is going to
// be, and treating it as the season's size would end the wait on a season
// that is only half way through.
func (a *Activities) SeasonFacts(ctx context.Context, in SeasonFactsInput) (SeasonFactsResult, error) {
	if in.TMDBID == 0 || in.Season < 0 {
		return SeasonFactsResult{}, nil
	}

	details, err := a.tmdb.Season(ctx, in.TMDBID, in.Season)
	if err != nil {
		return SeasonFactsResult{}, fmt.Errorf("fetch season %d of %d: %w", in.Season, in.TMDBID, err)
	}
	if details == nil {
		return SeasonFactsResult{}, nil
	}

	now := time.Now()
	result := SeasonFactsResult{
		AiredCount:    details.AiredCount(now),
		NewestAirDate: details.NewestAirDate(),
		AirDate:       details.AirDate,
	}

	// The season endpoint lists the episodes that have aired and, when TMDB
	// knows them, the ones whose air date is still ahead. That is the
	// planned size for free.
	planned := details.EpisodeCount

	if planned <= result.AiredCount {
		// The season endpoint knows nothing more than what has aired, so the
		// series is asked: it lists each season with the number of episodes
		// the season is expected to have.
		count, err := a.tmdb.PlannedEpisodeCount(ctx, in.TMDBID, in.Season)
		if err != nil {
			// The planned count is a refinement, not a necessity: without it
			// the request falls back to the aired count and the air dates.
			a.logger(ctx).Warn("could not fetch the planned episode count",
				"tmdb", in.TMDBID, "season", in.Season, "error", err)
		} else {
			planned = count
		}
	}

	if planned > result.AiredCount {
		result.PlannedCount = planned
	}

	return result, nil
}

// ---------------------------------------------------------------------------
// Download state
// ---------------------------------------------------------------------------

// CheckDownload waits on the projection maintained by WatchDownloads.
// Polling and heartbeats stay inside the activity, outside workflow history.
func (a *Activities) CheckDownload(ctx context.Context, in CheckDownloadInput) (CheckDownloadResult, error) {
	return waitDownload(ctx, in, func(ctx context.Context) (storage.DownloadProgress, error) {
		return a.store.ReadDownloadProgress(ctx, in.RequestID)
	}, func(progress float64) { activity.RecordHeartbeat(ctx, progress) })
}

func waitDownload(ctx context.Context, in CheckDownloadInput, read func(context.Context) (storage.DownloadProgress, error), heartbeat func(float64)) (CheckDownloadResult, error) {
	for {
		if err := ctx.Err(); err != nil {
			return CheckDownloadResult{}, err
		}
		p, err := read(ctx)
		if err != nil {
			return CheckDownloadResult{}, err
		}
		heartbeat(p.Progress)
		result := interpretDownload(p, time.Now(), in.StallAfter, in.MissingGrace)
		if !in.Deadline.IsZero() && time.Now().After(in.Deadline) {
			return CheckDownloadResult{State: DownloadStalled, Hash: p.QbitHash, Detail: "the download did not finish before its deadline", Blacklist: true}, nil
		}
		if result.State != DownloadRunning || in.PollInterval <= 0 {
			return result, nil
		}
		delay := in.PollInterval
		if !in.Deadline.IsZero() && time.Until(in.Deadline) < delay {
			delay = time.Until(in.Deadline)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return CheckDownloadResult{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// interpretDownload turns what the watcher recorded into what the request
// workflow should do.
//
// It is a pure function so that the mapping can be read and tested in one
// place. The split matters: the watcher writes facts and decides nothing,
// while every decision about what a fact means lives here. Reading the
// activity is then not necessary to know how a stalled download, a failed one
// and a vanished one are treated — and those three differ in a way that is
// easy to get wrong. A torrent that errored is the release's fault, a stalled
// one usually is, and one that vanished without ever starting is the
// infrastructure's, which is why only the first two are remembered as bad.
func interpretDownload(
	p storage.DownloadProgress,
	now time.Time,
	stallAfter time.Duration,
	missingGrace time.Duration,
) CheckDownloadResult {
	result := CheckDownloadResult{
		Hash:        p.QbitHash,
		ContentPath: p.ContentPath,
	}

	switch {
	case p.State == storage.StateCompleted:
		result.State = DownloadDone

	case p.State == storage.StateFailed:
		// The request already ended. Reporting a failure lets the loop exit
		// rather than poll a finished request.
		result.State = DownloadFailed
		result.Detail = p.LastError

	case p.Progress >= 1.0:
		result.State = DownloadDone

	case isClientFailure(p.QbitState):
		// The client has given up, so there is nothing to wait for. The
		// release failed for a reason that will repeat.
		result.State = DownloadFailed
		result.Detail = "the torrent client reported " + p.QbitState
		result.Blacklist = true

	case p.MissingSince != nil && now.Sub(*p.MissingSince) > missingGrace:
		// Gone from the client. Whether the release is to blame depends on how
		// far it got: a torrent that never started was an infrastructure
		// problem and may be retried, while one that got partway and vanished
		// means the release itself is dead.
		result.State = DownloadMissing
		result.Detail = fmt.Sprintf("absent from the torrent client for %s",
			now.Sub(*p.MissingSince).Round(time.Minute))
		result.Blacklist = p.Progress > 0

	case p.ZeroSince != nil && now.Sub(*p.ZeroSince) > stallAfter:
		// Time-based rather than poll-count-based: a count would depend on the
		// poll cadence and would survive a restart differently.
		//
		// This also covers a torrent the client reports as stopped. This
		// project only ever adds torrents running, so a stopped one is a state
		// nobody asked for, and waiting out the two-day deadline for something
		// that is not moving ends in the same deletion, only later.
		result.State = DownloadStalled
		result.Detail = fmt.Sprintf("no progress for %s",
			now.Sub(*p.ZeroSince).Round(time.Minute))
		result.Blacklist = true

	default:
		result.State = DownloadRunning
	}

	return result
}

// isClientFailure reports whether a torrent client state means the torrent is
// not going to complete.
//
// The state strings are qBittorrent's. They are matched here rather than in the
// domain package because this is where the decision is made — the domain type
// exposes Done, Failed and Stalled for the cases that need classifying
// everywhere, and this covers the rest.
func isClientFailure(state string) bool {
	switch state {
	case "error", "missingfiles":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Projection
// ---------------------------------------------------------------------------

// SaveState writes the workflow's view of a request and records an event.
//
// Both writes happen in one transaction, so the audit trail cannot end up
// describing a state the row is not in.
func (a *Activities) SaveState(ctx context.Context, in SaveStateInput) error {
	return a.store.SaveRequestState(ctx, in.State, storage.Event{
		RequestID: in.RequestID,
		Event:     in.Event,
		ToState:   in.State.State,
		Actor:     in.Actor,
		Detail:    in.Detail,
	})
}

// NotifyWatchers tells everyone watching a request what happened.
//
// The watcher list is read here rather than passed in, and that is the
// decision that removes a class of races: "user B asks for what user A is
// already downloading" is one INSERT into request_watchers with no signal to
// the running workflow at all. The workflow only ever learns the list by
// asking, so it never has a stale copy of it.
func (a *Activities) NotifyWatchers(ctx context.Context, in NotifyInput) error {
	created, err := a.store.CreateNotifications(ctx, in.RequestID, in.Kind, in.Title, in.Body, in.Payload)
	if err != nil {
		return err
	}

	// Telegram delivery is a separate concern, added with the bot. What
	// matters here is that the rows exist before this activity returns: the
	// in-app inbox is the durable record, and a message that fails to send can
	// be retried from it.
	a.logger(ctx).Info("notified watchers",
		"request", in.RequestID, "kind", in.Kind, "watchers", len(created))

	return nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// isRateLimited reports whether an indexer error means "back off".
func isRateLimited(err error) bool {
	var idxErr *indexer.Error
	if errors.As(err, &idxErr) {
		return idxErr.RateLimited() || idxErr.Unauthorized()
	}
	return false
}

// PopManualLink returns a user-submitted link, if any, and clears the
// field atomically. Called at the start of each search cycle so the
// workflow picks up a magnet the operator pasted in the web UI without
// having to retry the whole request.
func (a *Activities) PopManualLink(ctx context.Context, requestID int64) (string, error) {
	link, err := a.store.PopSelectedLink(ctx, requestID)
	if err != nil {
		return "", fmt.Errorf("pop manual link: %w", err)
	}
	if link == "" {
		a.logger(ctx).Debug("no manual link on this tick", "request", requestID)
	} else {
		a.logger(ctx).Info("picked up a manual link", "request", requestID)
	}
	return link, nil
}

// ClearCandidates removes the candidate list for a request.
//
// Called when the request leaves StateManual — the user picked, the
// 14-day timeout fired, or the request was cancelled — and when a
// release the selector accepted makes the list stale. The list would
// mislead the user after any of those.
func (a *Activities) ClearCandidates(ctx context.Context, requestID int64) error {
	return a.store.ClearCandidates(ctx, requestID)
}

// GetPickedCandidate returns the candidate the user picked, or
// ErrNoSuchCandidate if no row has picked_at set.
//
// Polled by the workflow on every tick of the manual-mode loop. The
// partial index on `picked_at IS NOT NULL` keeps the poll at
// index-scan cost even when the candidate list has grown.
//
// The "not picked" signal travels back to the workflow as a
// non-retryable typed ApplicationError rather than as the
// storage's sentinel error. Three things motivate the wrapper:
//  1. A plain `errors.New(...)` does not survive the activity
//     boundary as a typed value — the SDK converts it to a
//     generic ApplicationError, and the workflow's `errors.As`
//     check misses.
//  2. The "not picked" signal is a permanent state, not a
//     transient failure. A retry policy of 10 attempts on a
//     row that does not exist yet costs 10 polls' worth of
//     activity time for no information, and the workflow's
//     poll cadence is the right place to wait.
//  3. Same shape as the qBittorrent NoDiskSpace path: a
//     non-retryable typed ApplicationError that the workflow
//     branches on with `errors.As` + `Type()`.
func (a *Activities) GetPickedCandidate(ctx context.Context, requestID int64) (storage.Candidate, error) {
	c, err := a.store.GetPickedCandidate(ctx, requestID)
	if errors.Is(err, storage.ErrNoSuchCandidate) {
		return storage.Candidate{}, temporal.NewNonRetryableApplicationError(
			storage.ErrNoSuchCandidate.Error(), "NoSuchCandidate", err)
	}
	return c, err
}

func heartbeatUntilCancelled(ctx context.Context, beat func()) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			beat()
		}
	}
}
