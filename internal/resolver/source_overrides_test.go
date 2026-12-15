package resolver

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const sourceOverrideMagnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Boundary.Bay.Complete&tr=https%3A%2F%2Ftracker.invalid%2Fsecret"

func TestSourceOverrideUpgradeFromForkResolver12(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := store.Migrate(store.WithMigrationCeiling(ctx, map[string]int{"resolver": 11, sourceOverrideMigrations: 0}), db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE resolver_source_overrides (rating_key BIGINT PRIMARY KEY, override_json TEXT NOT NULL);
INSERT INTO schema_migrations(component, version) VALUES ('resolver', 12);`); err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(74)
	payload, err := json.Marshal(sourceOverride{Key: key, Mode: onlySource, Release: core.Release{ID: "test-override"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO resolver_source_overrides(rating_key, override_json) VALUES (?,?)`, key, string(payload)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.Migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	var stored string
	if err := db.QueryRowContext(ctx, `SELECT override_json FROM resolver_source_overrides WHERE rating_key=?`, key).Scan(&stored); err != nil || stored != string(payload) {
		t.Fatalf("saved override = %q, err = %v", stored, err)
	}
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	if overrides := svc.listSourceOverrides(); len(overrides) != 1 || overrides[0].Key != key {
		t.Fatalf("expected the saved override, got %+v", overrides)
	}
	release := core.Release{ID: "test-pin"}
	if _, err := svc.PinWithFallback(ctx, key, "Example", release, "", true); err != nil {
		t.Fatal(err)
	}
	svc.loadPins(ctx)
	if pin, ok := svc.PinFor(key); !ok || !pin.Fallback || pin.Release.ID != release.ID {
		t.Fatalf("preferred pin did not round-trip: %+v", pin)
	}
}

func TestSourceOverridePackAPIAndPersistence(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	show := core.Title{Key: core.ShowKey(74), Type: core.TypeShow, Title: "Boundary Bay"}
	season1 := core.Title{Key: core.SeasonKey(74, 1), Type: core.TypeSeason, Season: 1}
	season2 := core.Title{Key: core.SeasonKey(74, 2), Type: core.TypeSeason, Season: 2}
	ep := func(season, episode int) core.Title {
		return core.Title{Key: core.EpisodeKey(74, season, episode), ShowKey: show.Key, Type: core.TypeEpisode, Title: "Boundary Bay", ShowTitle: "Boundary Bay", Season: season, Episode: episode}
	}
	one, two, missing, ambiguous := ep(1, 1), ep(2, 1), ep(2, 2), ep(2, 3)
	cat := seasonCatalog{
		titles:   map[core.RatingKey]*core.Title{show.Key: &show, season1.Key: &season1, season2.Key: &season2, one.Key: &one},
		children: map[core.RatingKey][]core.Title{show.Key: {season1, season2}, season1.Key: {one}, season2.Key: {two, missing, ambiguous}},
	}
	files := []core.ReleaseFile{
		{Path: "S01/Boundary.Bay.S01E01.1080p.WEB-DL-FIRST.mkv", Size: 5 << 30},
		{Path: "S02/Boundary.Bay.S02E01.1080p.WEB-DL-SECOND.mkv", Size: 5 << 30},
		{Path: "S02/Boundary.Bay.S02E03.1080p.WEB-DL-A.mkv", Size: 6 << 30},
		{Path: "S02/Boundary.Bay.S02E03.1080p.WEB-DL-B.mkv", Size: 5 << 30},
	}
	idx := &fakeIndexer{}
	s := New(idx, fakeHealth{}, db, testCfg(), Options{})
	defer s.Close()
	var invalidated []core.RatingKey
	h := s.ConsoleHandler(ConsoleDeps{Catalog: cat, TorrentFiles: func(context.Context, core.Release) ([]core.ReleaseFile, error) {
		return files, nil
	}, Invalidate: func(key core.RatingKey) { invalidated = append(invalidated, key) }})
	call := func(method, path string, input *overrideInput, status int, out any) {
		t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(body)))
		if w.Code != status || strings.Contains(w.Body.String(), "tracker.invalid") {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	input := &overrideInput{Key: show.Key.String(), Magnet: sourceOverrideMagnet, Mode: onlySource}
	var preview overridePreview
	call(http.MethodPost, "/source-overrides/preview", input, http.StatusOK, &preview)
	if !preview.CanSave || len(preview.Mappings) != 4 {
		t.Fatalf("preview: %+v", preview)
	}
	for _, row := range preview.Mappings {
		want := map[string]string{one.Key.String(): "mapped", two.Key.String(): "mapped", missing.Key.String(): "missing", ambiguous.Key.String(): "ambiguous"}[row.Key]
		if row.Status != want {
			t.Fatalf("%s: %s, want %s", row.Key, row.Status, want)
		}
	}
	input.Mappings = map[string]string{ambiguous.Key.String(): files[3].Path}
	call(http.MethodPost, "/source-overrides", input, http.StatusOK, nil)
	if len(invalidated) != 1 || invalidated[0] != show.Key {
		t.Fatalf("invalidated: %v", invalidated)
	}
	reloaded := New(idx, fakeHealth{}, db, testCfg(), Options{})
	defer reloaded.Close()
	for i, title := range []core.Title{one, two, ambiguous} {
		req := core.ResolveRequest{Title: &title, Client: webCaps()}
		res, err := reloaded.Resolve(ctx, req)
		want := files[[]int{0, 1, 3}[i]].Path
		if err != nil || res == nil || res.Release.Target == nil || res.Release.Target.ExactFile != want || !res.Release.Target.OwnerOverride || res.Release.ID != reloaded.PinnedReleaseID(req) {
			t.Fatalf("play %s: %+v %v, want %s", title.Key, res, err, want)
		}
	}
	if res, err := reloaded.Resolve(ctx, core.ResolveRequest{Title: &missing, Client: webCaps()}); res != nil || err == nil || !strings.Contains(err.Error(), "no verified file") {
		t.Fatalf("missing strict episode: %+v %v", res, err)
	}
	seasonRelease := reloaded.listSourceOverrides()[0].Release
	const seasonHash = "2222222222222222222222222222222222222222"
	seasonRelease.MagnetURL = strings.Replace(seasonRelease.MagnetURL, seasonRelease.InfoHash, seasonHash, 1)
	seasonRelease.InfoHash = seasonHash
	seasonOverride := sourceOverride{
		Key: season2.Key, Mode: onlySource, Release: seasonRelease,
		Files: map[string]core.ReleaseFile{two.Key.String(): files[1]},
	}
	if err := reloaded.saveSourceOverride(ctx, seasonOverride); err != nil {
		t.Fatal(err)
	}
	res, err := reloaded.Resolve(ctx, core.ResolveRequest{Title: &two, Client: webCaps()})
	if err != nil || res == nil || res.Release.InfoHash != seasonHash || res.Release.Target == nil || res.Release.Target.ExactFile != files[1].Path {
		t.Fatalf("season override did not take precedence in playback: %+v %v", res, err)
	}
	if n := idx.searches.Load(); n != 0 {
		t.Fatalf("strict override searched indexers %d times", n)
	}
	call(http.MethodDelete, "/source-overrides/"+show.Key.String(), nil, http.StatusNoContent, nil)
	if len(s.listSourceOverrides()) != 0 {
		t.Fatal("delete did not clear override")
	}
}

func TestSourceOverridePreferredFallbackAndExplicitVersion(t *testing.T) {
	s := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	title := matrixTitle()
	rel, _, err := importOverrideSource(overrideInput{Magnet: sourceOverrideMagnet})
	if err != nil {
		t.Fatal(err)
	}
	override := sourceOverride{Key: title.Key, Mode: preferSource, Release: rel}
	if err := s.saveSourceOverride(t.Context(), override); err != nil {
		t.Fatal(err)
	}
	input := core.ResolveRequest{Title: title, Client: webCaps()}
	manual, _ := override.releaseFor(title, searchRequestFor(title))
	if res, err := s.Resolve(t.Context(), input); err != nil || res.Release.ID != manual.ID {
		t.Fatalf("prefer: %+v %v", res, err)
	}
	if s.PinnedReleaseID(input) != "" {
		t.Fatal("preferred override blocks failover")
	}
	input.Exclude = []string{manual.ID}
	if res, err := s.Resolve(t.Context(), input); err != nil || res.Release.ID == manual.ID {
		t.Fatalf("fallback: %+v %v", res, err)
	}
	input.Exclude = nil
	input.Prefer, input.PreferredOnly = "hd", true
	if res, err := s.Resolve(t.Context(), input); err != nil || res.Release.ID != "hd" {
		t.Fatalf("explicit: %+v %v", res, err)
	}
}

func TestSourceOverrideTorrentUpload(t *testing.T) {
	data := []byte("d4:infod6:lengthi8e4:name9:Movie.mkvee")
	rel, files, err := importOverrideSource(overrideInput{Torrent: data})
	if err != nil || len(rel.InfoHash) != 40 || len(files) != 1 || files[0].Path != "Movie.mkv" {
		t.Fatalf("upload: %+v %+v %v", rel, files, err)
	}
}

func TestSourceOverrideScopePrecedence(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	ctx := t.Context()
	ep := &core.Title{Key: core.EpisodeKey(74, 2, 1), Type: core.TypeEpisode, Season: 2, Episode: 1}
	input := core.ResolveRequest{Title: ep}
	for _, key := range []core.RatingKey{core.ShowKey(74), core.SeasonKey(74, 2), ep.Key} {
		if err := s.saveSourceOverride(ctx, sourceOverride{Key: key, Mode: onlySource, Release: core.Release{InfoHash: key.String()}}); err != nil {
			t.Fatal(err)
		}
		if active, ok := s.sourceOverrideFor(input); !ok || active.Key != key {
			t.Fatalf("override precedence: %+v, want %s", active, key)
		}
	}
	input.Prefer = "explicit"
	if _, ok := s.sourceOverrideFor(input); ok {
		t.Fatal("an explicit choice did not bypass the override")
	}
	input.Prefer = ""
	input.Client.Download = true
	if _, ok := s.sourceOverrideFor(input); ok {
		t.Fatal("the override affected offline downloads")
	}
}

func TestSourceOverrideUsesDisplayedSeason(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	show := core.ShowKey(74)
	canonical := core.SeasonKey(74, 2)
	season, _ := core.AllocatedKey(core.KindSeason, 1)
	allocatedEpisode, _ := core.AllocatedKey(core.KindEpisode, 1)
	for _, key := range []core.RatingKey{show, canonical, season} {
		if err := s.saveSourceOverride(t.Context(), sourceOverride{Key: key, Mode: onlySource}); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []core.RatingKey{core.EpisodeKey(74, 2, 1), allocatedEpisode} {
		ep := &core.Title{Key: key, ShowKey: show, ParentKey: season, Type: core.TypeEpisode, Season: 3, Episode: 2}
		if active, ok := s.sourceOverrideFor(core.ResolveRequest{Title: ep}); !ok || active.Key != season {
			t.Fatalf("episode %s inherited %+v, want displayed season %s", key, active, season)
		}
	}
}

func TestSourceOverrideBypassesProfileHardVeto(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.CustomFormats = append(cfg.Resolver.CustomFormats, core.CustomFormat{
		ID: "cf-blocked", Name: "Blocked",
		Specifications: []core.FormatSpecification{{
			Name: "title", Implementation: "ReleaseTitleSpecification",
			Fields: map[string]json.RawMessage{"value": json.RawMessage(`"Boundary"`)},
		}},
	})
	for i := range cfg.Quality.Profiles {
		if cfg.Quality.Profiles[i].CustomFormatScores == nil {
			cfg.Quality.Profiles[i].CustomFormatScores = map[string]int{}
		}
		cfg.Quality.Profiles[i].CustomFormatScores["cf-blocked"] = -10000
	}
	s := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, nil, cfg, Options{})
	defer s.Close()
	title := matrixTitle()
	rel, _, err := importOverrideSource(overrideInput{Magnet: sourceOverrideMagnet})
	if err != nil {
		t.Fatal(err)
	}
	override := sourceOverride{Key: title.Key, Mode: preferSource, Release: rel}
	if err := s.saveSourceOverride(t.Context(), override); err != nil {
		t.Fatal(err)
	}
	input := core.ResolveRequest{Title: title, Client: webCaps()}
	search := searchRequestFor(title)
	manual, _ := override.releaseFor(title, search)
	vetoTitle := *title
	vetoTitle.Title, vetoTitle.Year = "Boundary Bay Complete", 0
	vetoReq := core.ResolveRequest{Title: &vetoTitle, Client: webCaps()}
	vetoSearch := searchRequestFor(&vetoTitle)
	var trace Trace
	if ranked, _, err := s.rankCandidatesLocal(t.Context(), vetoReq, vetoSearch, cfg.Quality.Profiles[0], []core.Release{manual}, &trace, "", false); err != nil || len(ranked) != 0 || candidateReason(&trace, manual.ID) != "blocked custom format: Blocked" {
		t.Fatalf("fixture did not hit the profile veto: %+v %v", trace.Candidates, err)
	}
	if res, err := s.Resolve(t.Context(), input); err != nil || res == nil || res.Release.ID != manual.ID {
		t.Fatalf("override blocked by a profile hard veto: %+v %v", res, err)
	}
}
