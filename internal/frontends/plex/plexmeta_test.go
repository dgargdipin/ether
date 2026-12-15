package plex

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plexguid"
	plexmeta "github.com/braedonsaunders/ether/internal/plexmeta"
	"github.com/braedonsaunders/ether/internal/store"
)

func storePlexOverlay(t *testing.T, db *sql.DB, k core.RatingKey, guid string, o plexmeta.Overlay) {
	t.Helper()
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO plexmeta_titles(rating_key,guid,payload,fetched_at,rating_level) VALUES(?,?,?,?,?)`,
		int64(k), guid, string(raw), time.Now().Unix(), int(contentrating.LevelOf(o.ContentRating)))
	if err != nil {
		t.Fatal(err)
	}
}

const plexMetaGUID = "plex://movie/5d7768265af944001f1f6976"

func plexMetaFixture(t *testing.T, use bool, rt http.RoundTripper) (*fixture, *plexmeta.Service) {
	t.Helper()
	db := store.OpenTest(t)
	if err := storeVerifiedGUID(db, fightClub.Key, plexMetaGUID, 550, "Fjord Harbor", 1999); err != nil {
		t.Fatal(err)
	}
	pg := plexguid.New(db, plexguid.Options{})
	t.Cleanup(pg.Close)
	client := &http.Client{Transport: http.DefaultTransport}
	if rt != nil {
		client.Transport = rt
	}
	meta := plexmeta.New(db, plexmeta.Options{
		HTTP:             client,
		BaseURL:          "https://metadata.provider.plex.tv",
		Token:            func() string { return "fixture" },
		ClientIdentifier: func() string { return "install-id" },
		GUID:             func(ctx context.Context, k core.RatingKey) string { return pg.Cached(ctx, k) },
		Enabled:          func() bool { return use },
		Background:       true,
	})
	t.Cleanup(meta.Close)
	f := newFixture(func(d *testServerDeps) {
		d.DB = db
		setDepsConfig(d, func() config.Config {
			c := config.Config{}
			c.Server.Port = 32400
			c.Server.FriendlyName = "Ether Test"
			c.Server.MachineIdentifier = "0123456789abcdef0123456789abcdef01234567"
			c.Plex.Claimed = true
			c.Plex.UsePlexMetadata = &use
			c.Plex.OwnerUsername = "owner"
			return c
		})
	})
	f.srv.setPlexGUID(pg)
	f.srv.setPlexMeta(meta)
	t.Cleanup(func() { _ = f.srv.Close() })
	return f, meta
}

type plexMetaRoundTrip struct {
	calls atomic.Int32
	block chan struct{}
	body  string
}

func (p *plexMetaRoundTrip) RoundTrip(*http.Request) (*http.Response, error) {
	p.calls.Add(1)
	if p.block != nil {
		<-p.block
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(p.body)),
	}, nil
}

func TestPlexMetaOffIsByteIdentical(t *testing.T) {
	rt := &plexMetaRoundTrip{body: `{"MediaContainer":{"Metadata":[]}}`}
	f, _ := plexMetaFixture(t, false, rt)
	want := f.getWarm(t, "/library/metadata/"+fightClub.Key.String(), jsonAccept...)
	storePlexOverlay(t, f.srv.runtimeDB(), fightClub.Key, plexMetaGUID, plexmeta.Overlay{Summary: "Plex summary", Studio: "Plex Studio"})
	got := f.get(t, "/library/metadata/"+fightClub.Key.String(), jsonAccept...)
	if want.Body.String() != got.Body.String() {
		t.Fatalf("toggle off applied cached Plex fields\nwant %s\ngot %s", want.Body.String(), got.Body.String())
	}
	if rt.calls.Load() != 0 {
		t.Fatal("toggle off fetched Plex")
	}
}

func TestPlexMetaOnServesPlexFieldsOnlyOnPlex(t *testing.T) {
	f, _ := plexMetaFixture(t, true, &plexMetaRoundTrip{body: `{}`})
	storePlexOverlay(t, f.srv.runtimeDB(), fightClub.Key, plexMetaGUID, plexmeta.Overlay{
		Summary: "Plex summary", Tagline: "Plex tagline", Studio: "Plex Studio",
		ContentRating: "NC-17", Year: 2001, AvailableAt: time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC),
		AudienceRating: 9.2, AudienceRatingImage: "imdb://image.rating",
	})
	rec := f.get(t, "/library/metadata/"+fightClub.Key.String(), jsonAccept...)
	body := rec.Body.String()
	if !strings.Contains(body, `"summary":"Plex summary"`) || !strings.Contains(body, `"studio":"Plex Studio"`) {
		t.Fatalf("Plex fields missing: %s", body)
	}
	if !strings.Contains(body, `"originallyAvailableAt":"2001-02-03"`) {
		t.Fatalf("Plex date missing: %s", body)
	}
	if !strings.Contains(body, `"addedAt":`+strconv.FormatInt(fightClub.Released.Unix(), 10)) {
		t.Fatalf("addedAt is not the catalogue release date: %s", body)
	}
	if strings.Contains(body, `"addedAt":`+strconv.FormatInt(time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC).Unix(), 10)) {
		t.Fatal("Plex date changed addedAt")
	}
	if !strings.Contains(body, `"audienceRatingImage":"imdb://image.rating"`) {
		t.Fatalf("Plex rating image missing: %s", body)
	}
	if strings.Contains(body, `"audienceRatingImage":"themoviedb://image.rating"`) {
		t.Fatal("Plex audience rating used TMDB badge")
	}
	if !strings.Contains(body, `"id":287`) || !strings.Contains(body, `"filter":"actor=287"`) {
		t.Fatalf("TMDB person id dropped: %s", body)
	}
	if strings.Contains(body, `"tagKey":"tmdb-person-`) {
		t.Fatalf("fabricated tmdb-person tagKey emitted: %s", body)
	}
	catalog := f.catalog.titles[fightClub.Key]
	if catalog.Summary != fightClub.Summary {
		t.Fatalf("catalogue mutated: %q", catalog.Summary)
	}
}

func TestPlexMetaRequestPathDoesNotWait(t *testing.T) {
	block := make(chan struct{})
	rt := &plexMetaRoundTrip{block: block, body: `{"MediaContainer":{"Metadata":[]}}`}
	f, _ := plexMetaFixture(t, true, rt)
	done := make(chan struct{})
	go func() {
		f.get(t, "/library/metadata/"+fightClub.Key.String(), jsonAccept...)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("request waited on Plex")
	}
	close(block)
}

func TestPlexMetaSaferRatingHidesTitle(t *testing.T) {
	f, _ := plexMetaFixture(t, true, &plexMetaRoundTrip{body: `{}`})
	storePlexOverlay(t, f.srv.runtimeDB(), fightClub.Key, plexMetaGUID, plexmeta.Overlay{ContentRating: "R"})
	f.srv.testAuth().users["kid"] = core.User{ID: 30, Username: "kid", MaxContentRating: "PG"}
	pg := f.catalog.titles[fightClub.Key]
	pg.ContentRating = "PG"
	f.catalog.titles[fightClub.Key] = pg
	rec := f.get(t, "/library/metadata/"+fightClub.Key.String(), "X-Plex-Token", "kid", "Accept", "application/json")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("kid saw Plex-R title: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPlexMetaSummaryKeepsTMDBRatingBadge(t *testing.T) {
	f, _ := plexMetaFixture(t, true, &plexMetaRoundTrip{body: `{}`})
	storePlexOverlay(t, f.srv.runtimeDB(), fightClub.Key, plexMetaGUID, plexmeta.Overlay{Summary: "Plex summary only"})
	rec := f.get(t, "/library/metadata/"+fightClub.Key.String(), jsonAccept...)
	body := rec.Body.String()
	if !strings.Contains(body, `"summary":"Plex summary only"`) {
		t.Fatalf("summary missing: %s", body)
	}
	if !strings.Contains(body, `"audienceRatingImage":"themoviedb://image.rating"`) {
		t.Fatalf("lost TMDB badge: %s", body)
	}
}

func TestPlexMetaGUIDMismatchIgnored(t *testing.T) {
	f, _ := plexMetaFixture(t, true, &plexMetaRoundTrip{body: `{}`})
	storePlexOverlay(t, f.srv.runtimeDB(), fightClub.Key, "plex://movie/000000000000000000000000", plexmeta.Overlay{Summary: "stale remap"})
	rec := f.get(t, "/library/metadata/"+fightClub.Key.String(), jsonAccept...)
	if strings.Contains(rec.Body.String(), "stale remap") {
		t.Fatalf("served remapped overlay: %s", rec.Body.String())
	}
}

func TestPlexMetaNoGUIDDoesNotSchedule(t *testing.T) {
	rt := &plexMetaRoundTrip{body: `{"MediaContainer":{"Metadata":[]}}`}
	f, meta := plexMetaFixture(t, true, rt)
	for _, table := range []string{"plexguid_mappings", "plexguid_verified", "plexguid_identity"} {
		if _, err := f.srv.runtimeDB().Exec(`DELETE FROM ` + table); err != nil {
			t.Fatal(err)
		}
	}
	f.get(t, "/library/metadata/"+fightClub.Key.String(), jsonAccept...)
	meta.Wait()
	if rt.calls.Load() != 0 {
		t.Fatal("scheduled a title with no plex guid")
	}
}

// The Plex overlay image is the fallback when the catalogue art path
// refused a title; it must not hand a hidden title's art to the viewer.
func TestPlexMetaOverlayImageChecksViewerVisibility(t *testing.T) {
	f, _ := plexMetaFixture(t, true, &plexMetaRoundTrip{body: `{}`})
	storePlexOverlay(t, f.srv.runtimeDB(), fightClub.Key, plexMetaGUID, plexmeta.Overlay{ContentRating: "R", ThumbURL: "https://metadata-static.plex.tv/fight-club.jpg"})
	pg := f.catalog.titles[fightClub.Key]
	pg.ContentRating = "PG"
	f.catalog.titles[fightClub.Key] = pg
	serve := func(u *core.User) bool {
		req := httptest.NewRequest(http.MethodGet, "/library/metadata/"+fightClub.Key.String()+"/thumb", nil)
		req = req.WithContext(withRequest(req.Context(), &Request{User: u}))
		return f.srv.servePlexOverlayImage(httptest.NewRecorder(), req, fightClub.Key, "thumb", f.srv.catalog().Get)
	}
	if serve(&core.User{ID: 30, Username: "kid", MaxContentRating: "PG"}) {
		t.Fatal("served Plex art for a title the viewer may not see")
	}
	if !serve(&ownerUser) {
		t.Fatal("owner should get the Plex overlay art")
	}
}

type countingLibraryMetadata struct {
	frontend.LibraryMetadata
	single, many atomic.Int32
}

func (c *countingLibraryMetadata) Cached(ctx context.Context, k core.RatingKey) (frontend.CachedMetadataOverlay, bool) {
	c.single.Add(1)
	return c.LibraryMetadata.Cached(ctx, k)
}

func (c *countingLibraryMetadata) CachedMany(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]frontend.CachedMetadataOverlay {
	c.many.Add(1)
	return c.LibraryMetadata.CachedMany(ctx, keys)
}

type countingLibraryGUIDs struct {
	frontend.LibraryGUIDs
	single, many atomic.Int32
}

func (c *countingLibraryGUIDs) Cached(ctx context.Context, k core.RatingKey) string {
	c.single.Add(1)
	return c.LibraryGUIDs.Cached(ctx, k)
}

func (c *countingLibraryGUIDs) CachedMany(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]string {
	c.many.Add(1)
	return c.LibraryGUIDs.CachedMany(ctx, keys)
}

// A section listing for a capped viewer drops a title whose Plex rating is
// over the cap; row admission reads the overlays and GUIDs once, in a batch.
func TestPlexMetaSaferRatingSectionListing(t *testing.T) {
	f, _ := plexMetaFixture(t, true, &plexMetaRoundTrip{body: `{}`})
	db := f.srv.runtimeDB()
	const alienGUID = "plex://movie/5d776825880197001ec967c8"
	if err := storeVerifiedGUID(db, alien.Key, alienGUID, 348, "Alien", 1979); err != nil {
		t.Fatal(err)
	}
	storePlexOverlay(t, db, fightClub.Key, plexMetaGUID, plexmeta.Overlay{ContentRating: "R"})
	storePlexOverlay(t, db, alien.Key, alienGUID, plexmeta.Overlay{ContentRating: "PG"})
	for _, k := range []core.RatingKey{fightClub.Key, alien.Key} {
		pg := f.catalog.titles[k]
		pg.ContentRating = "PG"
		f.catalog.titles[k] = pg
	}
	meta := &countingLibraryMetadata{LibraryMetadata: f.srv.libraryMetadata()}
	guids := &countingLibraryGUIDs{LibraryGUIDs: f.srv.libraryGUIDs()}
	f.srv.setPlexMeta(meta)
	f.srv.setPlexGUID(guids)

	list := func(token string) []string {
		t.Helper()
		mc := decodeJSON(t, f.get(t, "/library/sections/1/all", "X-Plex-Token", token, "Accept", "application/json"))
		rows, _ := mc["Metadata"].([]any)
		var keys []string
		for _, row := range rows {
			keys = append(keys, row.(map[string]any)["ratingKey"].(string))
		}
		return keys
	}
	if got := list(ownerToken); len(got) != 2 {
		t.Fatalf("owner rows = %v, want both films", got)
	}
	kid := core.User{ID: 30, Username: "kid", MaxContentRating: "PG"}
	f.srv.testAuth().users["kid"] = kid
	if got := list("kid"); len(got) != 1 || got[0] != alien.Key.String() {
		t.Fatalf("kid rows = %v, want only %s", got, alien.Key)
	}
	// The row admission itself, pinned and not: the batch in
	// visibleTitlesWithCtx decides, with no per-title reads after it.
	titles := []core.Title{f.catalog.titles[fightClub.Key], f.catalog.titles[alien.Key]}
	ctx := f.srv.withRatingBatch(t.Context(), &kid, titles)
	batch, ok := ctx.Value(plexMetaCtxKey{}).(plexMetaBatch)
	if !ok {
		t.Fatal("missing rating batch")
	}
	// The preloaded snapshot is authoritative for admission even if the
	// backing store has a different rating.
	row := batch.rows[fightClub.Key]
	row.ContentRating = "PG"
	batch.rows[fightClub.Key] = row
	if !f.srv.plexMetaRatingAllowed(ctx, &kid, &titles[0]) {
		t.Fatal("rating check ignored the preloaded overlay")
	}
	if got := f.srv.visibleTitles(ctx, &kid, titles); len(got) != 2 {
		t.Fatalf("preloaded row admission = %v", got)
	}
	for _, pinned := range []bool{false, true} {
		meta.single.Store(0)
		meta.many.Store(0)
		guids.single.Store(0)
		guids.many.Store(0)
		got := f.srv.openableTitles(t.Context(), &kid, titles, pinned)
		if len(got) != 1 || got[0].Key != alien.Key {
			t.Fatalf("pinned=%v: openable = %v, want only %s", pinned, got, alien.Key)
		}
		if n, g := meta.many.Load(), guids.many.Load(); n != 1 || g != 1 {
			t.Fatalf("pinned=%v: batch reads: overlays %d, guids %d, want 1 each", pinned, n, g)
		}
		if n, g := meta.single.Load(), guids.single.Load(); n != 0 || g != 0 {
			t.Fatalf("pinned=%v: single-title reads after the batch: overlays %d, guids %d", pinned, n, g)
		}
	}
}
