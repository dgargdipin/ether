package experience

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/homepublish"
	_ "github.com/braedonsaunders/ether/internal/notinterested"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	_ "github.com/braedonsaunders/ether/internal/watchlist"
)

func TestVelaHomeRevisionSharesOnlyTheCurrentReadPhase(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	// Experience is tested without the personalization engine. The app
	// normally supplies this table through that engine's migrations.
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS personalize_pages (page TEXT PRIMARY KEY, document TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO personalize_pages(page,document) VALUES ('home','{}')"); err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 1, AllowedLibraries: []core.LibraryID{core.LibraryMovies}}
	d := RuntimeRowViews{DB: db, Protocol: "vela"}
	read := func() (HomeRevision, string) {
		t.Helper()
		phase, stats := store.WithQueryStats(reqmemo.With(ctx))
		home, err := ReadVelaHomeRevision(phase, db, viewer.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := d.rowViewRevision(phase, viewer)
		if err != nil {
			t.Fatal(err)
		}
		if stats.Queries() != 1 {
			t.Fatalf("Home and row validation used %d statements in one phase", stats.Queries())
		}
		return home, rows
	}
	before, rowsBefore := read()
	if _, err := db.ExecContext(ctx, "UPDATE personalize_pages SET revision=2 WHERE page='home'"); err != nil {
		t.Fatal(err)
	}
	revision, err := homepublish.Publish(ctx, db, "test-ranking", "", time.Unix(20, 0), []string{"updated"})
	if err != nil {
		t.Fatal(err)
	}
	after, rowsAfter := read()
	if before.Recommendations == after.Recommendations || after.Recommendations != revision || rowsBefore == rowsAfter {
		t.Fatalf("fresh phase missed a publication or layout edit: home=%d→%d layout_changed=%t",
			before.Recommendations, after.Recommendations, rowsBefore != rowsAfter)
	}
}

// A catalogue preference change is a hard Home input for exactly one viewer,
// even when that viewer has no safety restrictions, and also fences row views.
func TestHomeRevisionViewerCatalogueIsolation(t *testing.T) {
	db := store.OpenTest(t)
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b := &core.User{ID: 1}, &core.User{ID: 2}
	read := func(u *core.User) HomeRevision {
		t.Helper()
		r, err := ReadHomeRevision(t.Context(), db, u)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	beforeA, beforeB := read(a), read(b)
	if err := c.PutViewerRules(t.Context(), a.ID, catalog.ViewerRules{Mode: "custom"}); err != nil {
		t.Fatal(err)
	}
	afterA, afterB := read(a), read(b)
	if afterA.Viewer == beforeA.Viewer || afterB != beforeB || afterA.Policy != beforeA.Policy {
		t.Fatalf("revision isolation: a %v→%v b %v→%v", beforeA, afterA, beforeB, afterB)
	}
}

func TestHomeRevisionBumpsOnHideContinue(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	st := state.New(db, state.Options{Now: func() time.Time { return now }})
	a, b := &core.User{ID: 1}, &core.User{ID: 2}
	movie := core.MovieKey(55)
	if err := st.Progress(t.Context(), a.ID, movie, 10*time.Minute, time.Hour, "paused"); err != nil {
		t.Fatal(err)
	}
	beforeA, err := ReadHomeRevision(t.Context(), db, a)
	if err != nil {
		t.Fatal(err)
	}
	beforeB, err := ReadHomeRevision(t.Context(), db, b)
	if err != nil {
		t.Fatal(err)
	}
	// Even without advancing the clock, hiding from Continue Watching bumps viewer A's revision only.
	if err := st.HideContinue(t.Context(), a.ID, movie); err != nil {
		t.Fatal(err)
	}
	afterA, err := ReadHomeRevision(t.Context(), db, a)
	if err != nil {
		t.Fatal(err)
	}
	afterB, err := ReadHomeRevision(t.Context(), db, b)
	if err != nil {
		t.Fatal(err)
	}
	if afterA.Viewer == beforeA.Viewer || afterB != beforeB {
		t.Fatalf("hide continue revision: a %v→%v b %v→%v", beforeA, afterA, beforeB, afterB)
	}
}

// Playback on another device persists progress about once a second. Those
// playhead-only writes move Viewer (Plex Home caches resume positions) but not
// Listing, which every list change still moves.
func TestHomeRevisionListingIgnoresPlayheadOnly(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	st := state.New(db, state.Options{Now: func() time.Time { return now }})
	viewer, other := &core.User{ID: 1}, &core.User{ID: 2}
	ctx := t.Context()
	read := func(u *core.User) HomeRevision {
		t.Helper()
		r, err := ReadHomeRevision(ctx, db, u)
		if err != nil {
			t.Fatal(err)
		}
		if r.Listing == "" {
			t.Fatal("empty listing revision")
		}
		return r
	}
	tick := func() { now = now.Add(time.Second) }
	older, playing := core.MovieKey(1), core.MovieKey(2)
	position := 10 * time.Minute
	play := func(key core.RatingKey, state string) {
		t.Helper()
		tick()
		position += time.Second
		notify, err := st.AcceptProgress(ctx, viewer.ID, key, position, time.Hour, state)
		if err != nil {
			t.Fatal(err)
		}
		notify()
	}
	step := func(name string, wantListing bool, change func()) {
		t.Helper()
		before, otherBefore := read(viewer), read(other)
		change()
		after := read(viewer)
		if after.Viewer == before.Viewer {
			t.Fatalf("%s: viewer revision did not move: %v", name, after)
		}
		if moved := after.Listing != before.Listing; moved != wantListing {
			t.Fatalf("%s: listing moved=%t, want %t (%v -> %v)", name, moved, wantListing, before, after)
		}
		if read(other) != otherBefore {
			t.Fatalf("%s: another viewer's revision moved", name)
		}
	}
	step("older title starts", true, func() { play(older, "playing") })
	step("title starts", true, func() { play(playing, "playing") })
	for n := range 3 {
		step(fmt.Sprintf("playhead %d", n), false, func() { play(playing, "playing") })
	}
	step("pause", false, func() { play(playing, "paused") })
	// Resuming the older title reorders Continue Watching.
	step("older title resumes", true, func() { play(older, "playing") })
	step("older playhead", false, func() { play(older, "playing") })
	step("rating", true, func() {
		tick()
		if err := st.Rate(ctx, viewer.ID, older, 8); err != nil {
			t.Fatal(err)
		}
	})
	step("playhead after rating", false, func() { play(older, "playing") })
	step("finished", true, func() {
		tick()
		if err := st.Scrobble(ctx, viewer.ID, older); err != nil {
			t.Fatal(err)
		}
	})
	step("playing title becomes newest", true, func() { play(playing, "playing") })
	step("playhead after finish", false, func() { play(playing, "playing") })
	step("hidden", true, func() {
		tick()
		if err := st.HideContinue(ctx, viewer.ID, playing); err != nil {
			t.Fatal(err)
		}
	})
	play(playing, "playing")
	// A writer outside the watch-state path (imports, re-keys) always counts.
	step("direct write", true, func() {
		tick()
		if _, err := db.ExecContext(ctx, `UPDATE state_watch SET updated_at=? WHERE user_id=? AND rating_key=?`, now.UnixNano(), viewer.ID, int64(older)); err != nil {
			t.Fatal(err)
		}
	})
}
