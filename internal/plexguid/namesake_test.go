package plexguid

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A legacy mapping (stored before identity records existed) on a title the
// catalogue says has a namesake must not be served: the guid may name the
// other work. Every read path withholds it; only a use of the title (a client
// sending its guid) asks for its repair, which drops it when its canonical record turns out to be the namesake. A
// legacy mapping on a namesake-free title is also withheld. This is the v0.3.9
// fix for #430 on upgraded servers: the 1962 "Runner" identity is no longer
// handed to Runner (2026) whose catalogue has a "The Runner" (2026) namesake.
func TestLegacyNamesakeRowWithheldAndRepaired(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	defer db.Close()

	// A real catalogue with the indexed Namesakes lookup, so the test proves
	// the wiring, not a stub.
	cat, err := catalog.New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler),
		catalog.WithNow(func() time.Time { return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) }))
	if err != nil {
		t.Fatal(err)
	}
	seedCatalogTitle(t, db, core.MovieKey(770), "movie", "Runner", 2026)
	seedCatalogTitle(t, db, core.MovieKey(771), "movie", "The Runner", 2026) // namesake of 770
	seedCatalogTitle(t, db, core.MovieKey(550), "movie", "Fight Club", 1999) // no namesake

	const (
		runnerBad = "plex://movie/5d7768265af944001f1f6962" // the 1962 "Runner" guid
		fightGood = "plex://movie/5d7768265af944001f1f6976"
	)
	now := time.Now().Unix()
	// Legacy rows: mappings with no plexguid_identity or plexguid_verified.
	if _, err = db.Exec(`INSERT INTO plexguid_mappings(rating_key,guid,checked_at) VALUES(?,?,?), (?,?,?)`,
		int64(core.MovieKey(770)), runnerBad, now, int64(core.MovieKey(550)), fightGood, now); err != nil {
		t.Fatal(err)
	}

	s := New(db, Options{
		Background: false,
		Token:      func() string { return "fixture" },
		Namesakes:  cat.Namesakes,
	})
	defer s.Close()
	// Inspect the queue and run repair manually without background consumers.
	s.jobs = make(chan core.RatingKey, 8)

	// The namesake legacy row is withheld on every read path, and reads that
	// list titles queue nothing.
	if got := s.Cached(ctx, core.MovieKey(770)); got != "" {
		t.Fatalf("namesake legacy row served by Cached: %q", got)
	}
	if got := s.CachedMany(ctx, []core.RatingKey{core.MovieKey(770)})[core.MovieKey(770)]; got != "" {
		t.Fatalf("namesake legacy row served by CachedMany: %q", got)
	}
	// VerifiedRange (the plexwatch import path) must not hand the wrong guid
	// to the wrong title either.
	verified, _, err := s.VerifiedRange(ctx, 0, core.MovieKey(1_000_000), 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range verified {
		if v.Key == core.MovieKey(770) {
			t.Fatalf("namesake legacy row served by VerifiedRange: %q", v.GUID)
		}
	}
	// Every legacy row is withheld until its identity is verified.
	if got := s.Cached(ctx, core.MovieKey(550)); got != "" {
		t.Fatalf("unverified legacy row served: %q", got)
	}
	if n := len(s.jobs); n != 0 {
		t.Fatalf("reads queued %d repairs", n)
	}

	// A client sending the guid is a use of that title: it is withheld and
	// queued for repair.
	if _, err := s.ExactKey(ctx, runnerBad); err == nil {
		t.Fatal("namesake legacy row served by ExactKey")
	}
	if k := <-s.jobs; k != core.MovieKey(770) || !s.force[k] {
		t.Fatalf("ExactKey queued %v (forced %v), want a forced repair of 770", k, s.force[k])
	}
	s.done(core.MovieKey(770))

	// The canonical record for the bad guid is the 1962 namesake, so repair
	// drops the mapping rather than granting it an identity record.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/matches":
			// No search hit proves identity; verification must use the record.
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
		case "/library/metadata/" + runnerBad[len(runnerBad)-24:]:
			fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"guid":%q,"type":"movie","title":"Runner","year":1962,"Guid":[{"id":"tmdb://770"}]}]}}`, runnerBad)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s.o.BaseURL = srv.URL
	if _, err := s.reverify(ctx, core.MovieKey(770)); err != nil {
		t.Fatal(err)
	}
	if got := s.Cached(ctx, core.MovieKey(770)); got != "" {
		t.Fatalf("wrong legacy identity survived repair: %q", got)
	}
}

func seedCatalogTitle(t *testing.T, db *sql.DB, key core.RatingKey, typ, title string, year int) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,year) VALUES(?,?,?,?,?)`,
		int64(key), typ, key.TMDB(), title, year); err != nil {
		t.Fatal(err)
	}
}

func TestVerifiedRangeAdvancesPastUnprovenPage(t *testing.T) {
	s := New(store.OpenTest(t), Options{})
	defer s.Close()
	for n := int64(1); n <= 3; n++ {
		id := identityRecord{GUID: fmt.Sprintf("plex://movie/%024x", n)}
		if n == 3 {
			id.TMDB = n
		}
		if err := s.storeMapping(t.Context(), core.MovieKey(n), id, 1); err != nil {
			t.Fatal(err)
		}
	}
	page, next, err := s.VerifiedRange(t.Context(), core.MovieKey(0), core.ShowKey(0), 2)
	if err != nil || len(page) != 0 || next != core.MovieKey(2) {
		t.Fatalf("unproven page = %v, cursor %v, error %v", page, next, err)
	}
	page, _, err = s.VerifiedRange(t.Context(), next, core.ShowKey(0), 2)
	if err != nil || len(page) != 1 || page[0].Key != core.MovieKey(3) {
		t.Fatalf("next page = %v, error %v", page, err)
	}
}
