package request

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alex/mediad/internal/qbit"
	"go.temporal.io/sdk/temporal"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alex/mediad/internal/config"
	"github.com/alex/mediad/internal/domain"
	"github.com/alex/mediad/internal/indexer"
	"github.com/alex/mediad/internal/plex"
	"github.com/alex/mediad/internal/release"
	"github.com/alex/mediad/internal/tmdb"
)

func TestActivityLoggerContext(t *testing.T) {
	var output bytes.Buffer
	base := slog.New(slog.NewJSONHandler(&output, nil)).With("component", "activities")
	acts := &Activities{log: base}
	writeLog := func(ctx context.Context) (string, error) {
		acts.logger(ctx).Info("activity running")
		return activity.GetInfo(ctx).WorkflowExecution.ID, nil
	}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	const activityName = "WriteActivityLog"
	env.RegisterActivityWithOptions(writeLog, activity.RegisterOptions{Name: activityName})
	result, err := env.ExecuteActivity(writeLog)
	if err != nil {
		t.Fatal(err)
	}
	var wantID string
	if err := result.Get(&wantID); err != nil || wantID == "" {
		t.Fatalf("expected workflow ID from Temporal, got %q (%v)", wantID, err)
	}

	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record["workflow_id"] != wantID || record["activity_name"] != activityName || record["component"] != "activities" {
		t.Fatalf("unexpected activity log: %v", record)
	}

	if acts.logger(context.Background()) != base {
		t.Fatal("expected base logger outside an activity")
	}
}

type movieFallbackIndexer struct {
	indexer.Indexer
	search func(indexer.SearchRequest) ([]domain.Release, error)
}

func (i movieFallbackIndexer) Search(_ context.Context, req indexer.SearchRequest) ([]domain.Release, error) {
	return i.search(req)
}

func TestMovieSearchFallback(t *testing.T) {
	spec := movieSpec()
	spec.TitleRU = "Увидеть всё"
	spec.OriginalTitle = "You Can See Everything"
	spec.Title = spec.TitleRU
	spec.Year = 2026
	spec.IMDBID = "tt45368240"
	match := domain.Release{Title: "Увидеть всё / You Can See Everything [2026, документальный, WEB-DL 1080p]"}
	calls := 0
	acts := Activities{indexer: movieFallbackIndexer{search: func(req indexer.SearchRequest) ([]domain.Release, error) {
		calls++
		switch calls {
		case 1:
			if req.IMDBID != spec.IMDBID || len(req.Categories) != 1 || req.Categories[0] != 2000 {
				t.Fatalf("unexpected primary search: %+v", req)
			}
			return nil, nil
		case 2:
			if req.Query != spec.TitleRU || req.IMDBID != "" || len(req.Categories) != 0 {
				t.Fatalf("unexpected Russian fallback: %+v", req)
			}
			return nil, nil
		case 3:
			if req.Query != spec.OriginalTitle || req.IMDBID != "" || len(req.Categories) != 0 {
				t.Fatalf("unexpected original-title fallback: %+v", req)
			}
			return []domain.Release{
				{Title: "You Can See Everything [2007, MP3]"},
				{Title: "You Can See Everything Else [2026, WEB-DL]"},
				match,
			}, nil
		default:
			t.Fatal("unexpected extra search")
			return nil, nil
		}
	}}}
	results, err := acts.searchMovieFallback(context.Background(), spec, indexer.ForMedia(spec, []int{2000}, 100))
	if err != nil || len(results) != 1 || results[0].Title != match.Title {
		t.Fatalf("expected only the matching release, got %v (%v)", results, err)
	}
}

func TestFindInPlexRequiresCompleteSeason(t *testing.T) {
	for _, tc := range []struct {
		name           string
		count, planned int
		want           bool
	}{
		{"partial", 1, 2, false},
		{"complete", 2, 2, true},
		{"future episodes", 2, 3, false},
		{"unknown size", 2, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/library/sections":
					fmt.Fprint(w, `{"MediaContainer":{"Directory":[{"key":"2","type":"show"}]}}`)
				case "/library/sections/2/all":
					fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"30","title":"Show","year":2020}]}}`)
				case "/library/metadata/30/children":
					fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"index":1,"leafCount":%d}]}}`, tc.count)
				case "/3/tv/1/season/1":
					fmt.Fprint(w, `{"season_number":1,"episodes":[]}`)
				case "/3/tv/1":
					fmt.Fprintf(w, `{"id":1,"seasons":[{"season_number":1,"episode_count":%d}]}`, tc.planned)
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cfg := &config.Config{}
			cfg.Plex.URL, cfg.Plex.Token = srv.URL, "test"
			tmdbClient, err := tmdb.NewForTest(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			acts := &Activities{plex: plex.New(cfg, slog.New(slog.DiscardHandler)), tmdb: tmdbClient}
			match, err := acts.findInPlex(context.Background(), domain.MediaSpec{Ref: domain.SeasonRef(1, 1), TitleRU: "Show", Year: 2020})
			if err != nil {
				t.Fatal(err)
			}
			if (match != nil) != tc.want {
				t.Fatalf("match = %v, want present %v", match, tc.want)
			}
		})
	}
}

// The search activity and the candidate list.
//
// A search that finds nothing acceptable is the ordinary outcome of most
// searches, and the releases it refused are what the user picks from when
// the auto-selector cannot help. These tests pin that the list is written,
// that it says how many there are, and that it says so only once.

func TestSearchReleasesHeartbeatsDuringSearch(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	var heartbeats atomic.Int32
	env.SetOnActivityHeartbeatListener(func(_ *activity.Info, _ converter.EncodedValues) {
		heartbeats.Add(1)
	})
	acts := &Activities{indexer: &slowSearchIndexer{}, log: slog.New(slog.DiscardHandler)}
	env.RegisterActivity(acts.SearchReleases)
	if _, err := env.ExecuteActivity(acts.SearchReleases, SearchInput{Spec: movieSpec()}); err != nil {
		t.Fatal(err)
	}
	if heartbeats.Load() == 0 {
		t.Fatal("no heartbeat sent while the indexer was searching")
	}
}

type slowSearchIndexer struct{ fakeIndexer }

func (*slowSearchIndexer) Search(ctx context.Context, _ indexer.SearchRequest) ([]domain.Release, error) {
	select {
	case <-time.After(11 * time.Second):
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestSearchReleasesStoresTheRejectedCandidates(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	rid := insertRequest(t, pool, "movie-603-candidates")

	acts := &Activities{
		store:   store,
		indexer: &fakeIndexer{releases: rejectedReleases()},
		profile: release.DefaultProfile(),
		log:     slog.New(slog.DiscardHandler),
	}

	res, err := acts.SearchReleases(ctx, SearchInput{
		RequestID: rid,
		Spec:      movieSpec(),
		Limit:     100,
	})
	if err != nil {
		t.Fatalf("SearchReleases: %v", err)
	}

	if res.Found() {
		t.Fatalf("the search found a release, but every release in the fixture is unacceptable")
	}
	if res.Candidates != 3 {
		t.Errorf("Candidates = %d, want 3", res.Candidates)
	}
	if !res.CandidatesNew {
		t.Error("CandidatesNew is false, but this is the first list for this request")
	}

	stored, err := store.ListCandidates(ctx, rid)
	if err != nil {
		t.Fatalf("ListCandidates: %v", err)
	}
	if len(stored) != 3 {
		t.Fatalf("the list has %d rows, want 3", len(stored))
	}
	// The list is what the user picks from, so it has to carry the magnet
	// and the reason the release was refused. A row without them is a row
	// the user cannot act on.
	for _, c := range stored {
		if c.MagnetLink == "" {
			t.Errorf("candidate %d has no magnet link", c.Rank)
		}
		if c.RejectionReason == "" {
			t.Errorf("candidate %d has no rejection reason", c.Rank)
		}
	}
	if stored[0].Rank != 1 || stored[2].Rank != 3 {
		t.Errorf("the list is not in rank order: %v", stored)
	}
}

func TestSearchReleasesRefreshesTheListWithoutRenotifying(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	rid := insertRequest(t, pool, "movie-603-refresh")

	acts := &Activities{
		store:   store,
		indexer: &fakeIndexer{releases: rejectedReleases()},
		profile: release.DefaultProfile(),
		log:     slog.New(slog.DiscardHandler),
	}

	first, err := acts.SearchReleases(ctx, SearchInput{RequestID: rid, Spec: movieSpec(), Limit: 100})
	if err != nil {
		t.Fatalf("SearchReleases: %v", err)
	}
	if !first.CandidatesNew {
		t.Error("the first search did not report a fresh list")
	}

	second, err := acts.SearchReleases(ctx, SearchInput{RequestID: rid, Spec: movieSpec(), Limit: 100})
	if err != nil {
		t.Fatalf("SearchReleases (second): %v", err)
	}
	if second.CandidatesNew {
		t.Error("the second search reported a fresh list, so the user would be told twice")
	}
	if second.Candidates != 3 {
		t.Errorf("Candidates = %d, want 3", second.Candidates)
	}
}

func TestSearchReleasesClearsTheListWhenItFindsARelease(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	rid := insertRequest(t, pool, "movie-603-found")

	acts := &Activities{
		store:   store,
		indexer: &fakeIndexer{releases: rejectedReleases()},
		profile: release.DefaultProfile(),
		log:     slog.New(slog.DiscardHandler),
	}
	if _, err := acts.SearchReleases(ctx, SearchInput{RequestID: rid, Spec: movieSpec(), Limit: 100}); err != nil {
		t.Fatalf("SearchReleases: %v", err)
	}

	// The same indexer, but this time with a release the selector accepts.
	acts.indexer = &fakeIndexer{releases: append(rejectedReleases(), acceptableRelease())}
	res, err := acts.SearchReleases(ctx, SearchInput{RequestID: rid, Spec: movieSpec(), Limit: 100})
	if err != nil {
		t.Fatalf("SearchReleases (second): %v", err)
	}
	if !res.Found() {
		t.Fatal("the acceptable release was not selected")
	}

	// A list of what was refused is noise once something was accepted:
	// the request is downloading.
	stored, err := store.ListCandidates(ctx, rid)
	if err != nil {
		t.Fatalf("ListCandidates: %v", err)
	}
	if len(stored) != 0 {
		t.Errorf("the list has %d rows after a release was accepted, want 0", len(stored))
	}
}

// fakeIndexer returns a fixed list of releases.
type fakeIndexer struct {
	releases []domain.Release
}

// TestSearchSeasonUpdatesPicksTheUpdateOfTheTrackedPack — the search a
// request makes while it waits for the rest of a season.
//
// Only the release from the tracked pack's own thread, with more episodes in
// it, is an update. A better release of the same season from somewhere else
// is not what the request is waiting for.
func TestSearchSeasonUpdatesPicksTheUpdateOfTheTrackedPack(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	rid := insertRequest(t, pool, "tv-1399-s2-update")

	acts := &Activities{
		store:   store,
		indexer: &fakeIndexer{releases: seasonReleases()},
		profile: release.DefaultProfile(),
		log:     slog.New(slog.DiscardHandler),
	}

	res, err := acts.SearchSeasonUpdates(ctx, UpdateSearchInput{
		RequestID: rid,
		Spec:      seasonSpec(),
		Tracked: release.Tracked{
			ThreadID: "rutracker:12345",
			Episodes: 8,
			Title:    "Игра престолов S02 1080p (1-8 из 10)",
		},
	})
	if err != nil {
		t.Fatalf("SearchSeasonUpdates: %v", err)
	}

	if !res.Found() {
		t.Fatalf("no update was found: %s", res.Summary)
	}
	if res.Chosen.Title != "Игра престолов S02 1080p (1-10 из 12)" {
		t.Errorf("chose %q", res.Chosen.Title)
	}

	// The releases that are not updates are not options for this request,
	// so they are not offered to the user either.
	stored, err := store.ListCandidates(ctx, rid)
	if err != nil {
		t.Fatalf("ListCandidates: %v", err)
	}
	if len(stored) != 0 {
		t.Errorf("the list has %d rows, want 0: a request waiting for the rest of a "+
			"season is not looking for a different release", len(stored))
	}
}

// seasonReleases are the releases an indexer returns for a season that is
// still being released: the update, the pack the request is already
// following, and a pack of the same season from another upload.
func seasonReleases() []domain.Release {
	return []domain.Release{
		{
			Title:       "Игра престолов S02 1080p (1-10 из 12)",
			Indexer:     "rutracker",
			ThreadID:    "rutracker:12345",
			InfoHash:    "e5",
			MagnetURI:   "magnet:?xt=urn:btih:e5",
			SizeBytes:   25 << 30,
			Seeders:     50,
			DownloadURL: "https://tracker/dl/e5",
		},
		{
			Title:       "Игра престолов S02 1080p (1-8 из 10)",
			Indexer:     "rutracker",
			ThreadID:    "rutracker:12345",
			InfoHash:    "f6",
			MagnetURI:   "magnet:?xt=urn:btih:f6",
			SizeBytes:   20 << 30,
			Seeders:     40,
			DownloadURL: "https://tracker/dl/f6",
		},
		{
			Title:       "Игра престолов S02 720p (1-12 из 12)",
			Indexer:     "rutor",
			ThreadID:    "rutor:99999",
			InfoHash:    "a7",
			MagnetURI:   "magnet:?xt=urn:btih:a7",
			SizeBytes:   12 << 30,
			Seeders:     60,
			DownloadURL: "https://tracker/dl/a7",
		},
	}
}

func (f *fakeIndexer) Search(context.Context, indexer.SearchRequest) ([]domain.Release, error) {
	return f.releases, nil
}

func (f *fakeIndexer) Caps(context.Context) (indexer.Caps, error) { return indexer.Caps{}, nil }

func (f *fakeIndexer) Name() string { return "fake" }

// rejectedReleases are three releases the default profile refuses: a dub
// that is right, a resolution that is right, but not enough seeders.
func rejectedReleases() []domain.Release {
	return []domain.Release{
		{
			Title:       "Матрица (1999) 1080p BDRemux | Дубляж",
			Indexer:     "rutor",
			InfoHash:    "a1",
			MagnetURI:   "magnet:?xt=urn:btih:a1",
			SizeBytes:   20 << 30,
			Seeders:     0,
			DownloadURL: "https://tracker/dl/a1",
		},
		{
			Title:       "Матрица (1999) 1080p WEB-DL | Дубляж",
			Indexer:     "rutor",
			InfoHash:    "b2",
			MagnetURI:   "magnet:?xt=urn:btih:b2",
			SizeBytes:   8 << 30,
			Seeders:     1,
			DownloadURL: "https://tracker/dl/b2",
		},
		{
			Title:       "Матрица (1999) 1080p BDRip | Дубляж",
			Indexer:     "rutor",
			InfoHash:    "c3",
			MagnetURI:   "magnet:?xt=urn:btih:c3",
			SizeBytes:   10 << 30,
			Seeders:     2,
			DownloadURL: "https://tracker/dl/c3",
		},
	}
}

// acceptableRelease passes every hard filter of the default profile.
func acceptableRelease() domain.Release {
	return domain.Release{
		Title:       "Матрица (1999) 1080p BDRemux | Дубляж",
		Indexer:     "rutor",
		InfoHash:    "d4",
		MagnetURI:   "magnet:?xt=urn:btih:d4",
		SizeBytes:   20 << 30,
		Seeders:     50,
		DownloadURL: "https://tracker/dl/d4",
	}
}

// insertRequest adds a request row for the candidate list to hang off.
func insertRequest(t *testing.T, pool *pgxpool.Pool, workflowID string) int64 {
	t.Helper()

	mediaID := insertMedia(t, pool, "movie", 603, nil, "The Matrix")
	var id int64
	err := pool.QueryRow(context.Background(), `
		INSERT INTO requests (media_id, workflow_id, state, search_deadline)
		VALUES ($1, $2, 'pending', now() + interval '2 years')
		RETURNING id
	`, mediaID, workflowID).Scan(&id)
	if err != nil {
		t.Fatalf("insert request: %v", err)
	}
	return id
}

// Compile-time check that the fake satisfies the interface the activity
// holds. The activity takes the interface, not the concrete type, so a
// mismatch here would only show up as a runtime failure.
var _ indexer.Indexer = (*fakeIndexer)(nil)

func TestAddTorrentRateLimitSetsTemporalRetryDelay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			fmt.Fprint(w, `[]`)
		case "/download":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	cfg := &config.Config{}
	cfg.QBittorrent.URL = srv.URL
	log := slog.New(slog.DiscardHandler)
	acts := &Activities{cfg: cfg, qbit: qbit.New(cfg, log), log: log}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(acts.AddTorrent)
	_, err := env.ExecuteActivity(acts.AddTorrent, AddTorrentInput{RequestID: 38, Release: domain.Release{DownloadURL: srv.URL + "/download"}})
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) {
		t.Fatalf("expected application error: %v", err)
	}
	if appErr.Type() != "TorrentDownloadRateLimited" || appErr.NextRetryDelay() != 2*time.Minute || appErr.NonRetryable() {
		t.Fatalf("unexpected retry: type=%s delay=%s nonRetryable=%t", appErr.Type(), appErr.NextRetryDelay(), appErr.NonRetryable())
	}
}
