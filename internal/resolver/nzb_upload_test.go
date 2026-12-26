package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

type toggleVerifier struct {
	healthy atomic.Bool
}

func (v *toggleVerifier) VerifyArticles(_ context.Context, _ []string, _ []string) (bool, error) {
	return v.healthy.Load(), nil
}

type mapCatalog struct {
	titles map[core.RatingKey]*core.Title
}

func (m mapCatalog) Get(_ context.Context, key core.RatingKey) (*core.Title, error) {
	t, ok := m.titles[key]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := *t
	return &cp, nil
}

func (m mapCatalog) Children(context.Context, core.RatingKey) ([]core.Title, error) {
	return nil, nil
}

func multipartNZBRequest(t *testing.T, key, filename, name string, payload []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("key", key); err != nil {
		t.Fatal(err)
	}
	if name != "" {
		if err := mw.WriteField("name", name); err != nil {
			t.Fatal(err)
		}
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/nzb", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestConsoleAddNZBMovieEpisodeDuplicateInvalidAndMissing(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	vstore, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	verifier := &toggleVerifier{}
	verifier.healthy.Store(true)

	cfg := testCfg()
	cfg.Usenet.Providers = append(cfg.Usenet.Providers, cfg.Usenet.Providers...)
	svc := New(nil, nil, db, cfg, Options{Vault: vstore, Verifier: verifier})
	defer svc.Close()

	movie := &core.Title{
		Key:   core.MovieKey(550),
		Type:  core.TypeMovie,
		Title: "Glass Orchard",
		Year:  2026,
		IDs:   core.IDs{TMDB: 550},
	}
	show := &core.Title{
		Key:   core.ShowKey(1399),
		Type:  core.TypeShow,
		Title: "Harbor Lights",
		Year:  2024,
		IDs:   core.IDs{TMDB: 1399},
	}
	ep := &core.Title{
		Key:     core.EpisodeKey(1399, 2, 3),
		ShowKey: show.Key,
		Type:    core.TypeEpisode,
		Title:   "Part 3",
		Season:  2,
		Episode: 3,
	}
	var invalidated []core.RatingKey
	handler := svc.ConsoleHandler(ConsoleDeps{
		Catalog: mapCatalog{titles: map[core.RatingKey]*core.Title{
			movie.Key: movie,
			show.Key:  show,
			ep.Key:    ep,
		}},
		Invalidate: func(k core.RatingKey) { invalidated = append(invalidated, k) },
	})

	// 1. Invalid XML rejected with 400.
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, multipartNZBRequest(t, movie.Key.String(), "broken.nzb", "", []byte("not xml")))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid NZB status = %d, want 400: %s", badRec.Code, badRec.Body.String())
	}

	// 2. Non-playable show key rejected with 400.
	showRec := httptest.NewRecorder()
	movieNZB := []byte(`<nzb><file subject="8f4a9b2c1d0e.mkv" poster="p"><groups><group>alt.binaries.test</group></groups><segments><segment bytes="1073741824" number="1">seg-movie-1@example</segment></segments></file></nzb>`)
	handler.ServeHTTP(showRec, multipartNZBRequest(t, show.Key.String(), "8f4a9b2c1d0e.nzb", "", movieNZB))
	if showRec.Code != http.StatusBadRequest {
		t.Fatalf("show key status = %d, want 400", showRec.Code)
	}

	// 3. Obfuscated movie NZB with SABnzbd "{secret}" filename suffix stores in vault,
	// strips the brace secret from display name, and resolves without indexers.
	addRec := httptest.NewRecorder()
	handler.ServeHTTP(addRec, multipartNZBRequest(t, movie.Key.String(), "8f4a9b2c1d0e{mysecret}.nzb", "", movieNZB))
	if addRec.Code != http.StatusOK {
		t.Fatalf("movie upload status = %d: %s", addRec.Code, addRec.Body.String())
	}
	var added AddedNZB
	if err := json.Unmarshal(addRec.Body.Bytes(), &added); err != nil {
		t.Fatal(err)
	}
	if added.Duplicate || !strings.HasPrefix(added.VaultKey, "nzb:") {
		t.Fatalf("unexpected AddedNZB = %+v", added)
	}
	if strings.Contains(added.Release.Name, "mysecret") {
		t.Fatalf("password suffix leaked into release name: %q", added.Release.Name)
	}
	if len(invalidated) != 1 || invalidated[0] != movie.Key {
		t.Fatalf("invalidated = %v, want [%v]", invalidated, movie.Key)
	}

	// 4. Duplicate upload deduplicates in vault and reports duplicate: true.
	dupRec := httptest.NewRecorder()
	handler.ServeHTTP(dupRec, multipartNZBRequest(t, movie.Key.String(), "duplicate.nzb", "", movieNZB))
	if dupRec.Code != http.StatusOK {
		t.Fatalf("duplicate upload status = %d: %s", dupRec.Code, dupRec.Body.String())
	}
	var dup AddedNZB
	if err := json.Unmarshal(dupRec.Body.Bytes(), &dup); err != nil {
		t.Fatal(err)
	}
	if !dup.Duplicate || dup.VaultKey != added.VaultKey || dup.Release.Name != added.Release.Name {
		t.Fatalf("duplicate upload = %+v, want Duplicate=true, VaultKey=%s, Name=%q", dup, added.VaultKey, added.Release.Name)
	}
	stats, err := vstore.Stats(ctx)
	if err != nil || stats.Releases != 1 {
		t.Fatalf("vault stats = %+v, err = %v; want 1 release", stats, err)
	}

	// 5. Movie search and playback Resolve surface the vaulted NZB with zero indexers.
	search, err := svc.SearchReleases(ctx, movie, SearchOptions{})
	if err != nil {
		t.Fatalf("SearchReleases movie: %v", err)
	}
	if len(search.Releases) != 1 || search.Winner != added.Release.ID {
		t.Fatalf("movie SearchReleases = %+v, want winner %s", search, added.Release.ID)
	}
	res, err := svc.Resolve(ctx, core.ResolveRequest{Title: movie, Client: webCaps()})
	if err != nil {
		t.Fatalf("Resolve movie: %v", err)
	}
	if res.Release.ID != added.Release.ID || len(res.NZB) == 0 {
		t.Fatalf("Resolve movie got ID=%s len(NZB)=%d, want %s", res.Release.ID, len(res.NZB), added.Release.ID)
	}

	// 6. Episode NZB upload enriches show metadata from Catalog and resolves for S02E03 only.
	epNZB := []byte(`<nzb><file subject="ep-obfuscated.mkv" poster="p"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="524288000" number="1">seg-ep-203@example</segment></segments></file></nzb>`)
	epRec := httptest.NewRecorder()
	handler.ServeHTTP(epRec, multipartNZBRequest(t, ep.Key.String(), "ep-obfuscated.nzb", "Harbor.Lights.S02E03.1080p.WEB-DL.H264", epNZB))
	if epRec.Code != http.StatusOK {
		t.Fatalf("episode upload status = %d: %s", epRec.Code, epRec.Body.String())
	}
	var epAdded AddedNZB
	if err := json.Unmarshal(epRec.Body.Bytes(), &epAdded); err != nil {
		t.Fatal(err)
	}
	epWithShow := &core.Title{
		Key:       ep.Key,
		ShowKey:   show.Key,
		Type:      core.TypeEpisode,
		Title:     ep.Title,
		ShowTitle: show.Title,
		ShowYear:  show.Year,
		ShowIDs:   show.IDs,
		Season:    2,
		Episode:   3,
	}
	// Keep the healthy playback result queued until after the explicit check.
	releaseBookkeeping := holdBookkeeping(t, svc)
	defer releaseBookkeeping()
	epRes, err := svc.Resolve(ctx, core.ResolveRequest{Title: epWithShow, Client: webCaps()})
	if err != nil || epRes.Release.ID != epAdded.Release.ID {
		t.Fatalf("Resolve episode got %+v, err=%v; want %s", epRes, err, epAdded.Release.ID)
	}

	// 7. Expired / missing articles on NNTP fail health check and mark vault record dead.
	verifier.healthy.Store(false)
	hc, err := svc.CheckRelease(ctx, epAdded.Release.ID, ep.Key)
	if err != nil {
		t.Fatalf("CheckRelease missing articles: %v", err)
	}
	if hc.Healthy || !hc.Blocked {
		t.Fatalf("CheckRelease on missing articles = %+v, want Healthy=false Blocked=true", hc)
	}
	entry, err := vstore.Entry(ctx, vault.Key(epAdded.VaultKey))
	if err != nil || entry.Health != vault.HealthDead {
		t.Fatalf("vault entry after missing articles = %+v, err=%v; want HealthDead", entry, err)
	}
	releaseBookkeeping()
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	entry, err = vstore.Entry(ctx, vault.Key(epAdded.VaultKey))
	if err != nil || entry.Health != vault.HealthDead {
		t.Fatalf("vault entry after queued playback health = %+v, err=%v; want HealthDead", entry, err)
	}
}
