package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/testutil/perfbudget"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Keep the replay scope fixture small while using real credential checks.
type bootstrapBudgetIdentity struct {
	frontendtest.Identity
	grants *identity.Grants
	token  string
}

func (f bootstrapBudgetIdentity) GrantScope(ctx context.Context, token string, device core.Device) (string, error) {
	_, err := f.grants.Resolve(ctx, "vela", token)
	return "budget-" + device.ID, err
}
func (f bootstrapBudgetIdentity) GrantScopeCurrent(ctx context.Context, scope string, device core.Device) (*core.User, error) {
	return f.grants.Resolve(ctx, "vela", f.token)
}

// TestVelaBootstrapBoundedQueries measures one Vela bootstrap per catalogue
// size, request headers and Live TV state. The statement count must not grow
// from a catalogue to one ten times its size, and the bootstrap must answer
// 200 at once: work it starts in the background (a Live TV guide warming for
// On Now) must not make it rebuild Home or give up with 409.
func TestVelaBootstrapBoundedQueries(t *testing.T) {
	for _, live := range []string{"off", "guide-warming"} {
		t.Run("live="+live, func(t *testing.T) {
			testVelaBootstrapBoundedQueries(t, live == "guide-warming")
		})
	}
}

func testVelaBootstrapBoundedQueries(t *testing.T, guideWarming bool) {
	// Constructing the surface loads the library list. Keep that snapshot at
	// the same age in every measurement so a longer assembly or a slower
	// runner cannot add the periodic library refresh to just one catalogue.
	libraryTime := time.Now()
	opts := Options{fixtureLibraryNow: func() time.Time { return libraryTime }}
	warming := make(chan struct{})
	if guideWarming {
		// The guide snapshot never arrives while the test runs, so On Now
		// stays in its warming state for every request.
		opts.liveTVGuide = func(ctx context.Context, _ string) (livetv.PlacedGuideSnapshot, error) {
			select {
			case <-warming:
			case <-ctx.Done():
			}
			return livetv.PlacedGuideSnapshot{}, core.ErrNotAvailable
		}
	}
	a := setupTestAppWith(t, true, opts)
	// Release the held guide before the app closes and waits for it.
	t.Cleanup(func() { close(warming) })
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 99, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if guideWarming {
		if a.livetv == nil {
			t.Fatal("Live TV is not running")
		}
		if _, err := a.livetv.SaveChannel(ctx, livetv.Channel{ID: "budget-virtual", Number: "1", Name: "Budget", Kind: "virtual", Enabled: true, Items: []livetv.Item{{Key: core.MovieKey(1), Title: "Film 001", DurationMS: int64(90 * time.Minute / time.Millisecond)}}}); err != nil {
			t.Fatal(err)
		}
	}
	source := *a.artwork
	source.Metadata = nil
	source.Variants = func(*core.Title, string) (*tmdb.Images, bool) { return &tmdb.Images{}, true }
	source.Images = artworkservice.NewRemoteCache(1024, &http.Client{Transport: disabledArtworkTransport{}})
	a.catalog.FreezeCacheMinute()

	headerSets := []struct {
		name string
		set  map[string]string
	}{
		// Probes and older clients send only the credential and device.
		{"headers=minimal", nil},
		{"headers=full", map[string]string{"X-Vela-Device-Name": "Living Room", "X-Vela-Language": "en-US", "X-Vela-Platform": "web", "X-Vela-Version": "1.0.0"}},
	}
	// Each shape is measured on a catalogue and on one ten times its size.
	// Ranking runs the real Home selection; the fixed snapshot holds ranking
	// still for a 20x20 admission gate at 160 and 80x20 at 1,600.
	//
	// Ranking starts at 160 titles, more than the 120 the Home's Recently
	// Added row reads. Below that the row reads the whole catalogue, every
	// card is already loaded when the bootstrap hydrates its rows, and the
	// smaller catalogue skips one batched title read the larger one pays.
	sizes := []struct {
		count    int
		snapshot bool
		base     int
	}{{160, false, 0}, {1600, false, 160}, {160, true, 0}, {1600, true, 160}}
	measured := map[string]int64{}
	measuredStatements := map[string]map[string]int64{}
	seeded := 0
	for _, size := range sizes {
		count := size.count
		// Each size adds only its new titles: the bootstrap reads the same
		// catalogue as when every size rewrote them all.
		for n := seeded + 1; n <= count; n++ {
			// Each title is a day newer than the last: Recently Added reads
			// the newest titles, while the equally rated recommendation rows
			// keep the oldest. At every size the Home shows cards the
			// Recently Added read did not load, instead of depending on
			// which titles the hour's ranking sample picks.
			released := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, n)
			title := core.Title{Key: core.MovieKey(int64(n)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(n)}, Title: fmt.Sprintf("Film %03d", n), Year: released.Year(), Released: released, Runtime: 90 * time.Minute, Genres: []string{"Drama", "Comedy"}, Rating: 8, VoteCount: 1000, Popularity: 50, PosterPath: fmt.Sprintf("/poster%d.jpg", n), BackdropPath: fmt.Sprintf("/backdrop%d.jpg", n)}
			if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
				t.Fatal(err)
			}
		}
		seeded = max(seeded, count)
		shape := "ranking"
		if size.snapshot {
			shape = "snapshot"
		}
		// Ranking reads the published recommendation models. Publish them
		// for this catalogue first: otherwise whether a background build
		// has landed decides which reads a bootstrap makes, not the size.
		if !size.snapshot {
			if err := a.personalize.Rebuild(ctx, &core.User{ID: -1}); err != nil {
				t.Fatal(err)
			}
			if err := a.personalize.Rebuild(ctx, viewer); err != nil {
				t.Fatal(err)
			}
		}
		for _, headers := range headerSets {
			name := fmt.Sprintf("%s/titles=%d/%s", shape, count, headers.name)
			t.Run(name, func(t *testing.T) {
				raw, err := a.newSurfaceExperience("vela", source)
				if err != nil {
					t.Fatal(err)
				}
				exp := raw.(*surfaceExperience)
				// Hold ranking fixed for the admission gate: persistence, current
				// policy, catalogue hydration, receipts, artwork and HTTP remain real.
				if size.snapshot {
					libs := a.configuredLibraries()
					vis := experienceVisibility(a.safety, a.catalog.CachedGet, nil, nil, libs)
					exp.rowViews, err = experience.NewRuntimeRowViews(experience.RuntimeRowViews{DB: a.db, Protocol: "vela", Receipts: exp.receipts, Active: a.users.PolicyUser, CachedGet: a.catalog.CachedGet, CachedGetMany: a.catalog.CachedGetMany, Visibility: vis, Libraries: libs, Situation: situationFor, Snapshot: func(ctx context.Context, req frontend.RowRequest, _ core.HomeSituation) ([]frontend.Row, error) {
						keys := make([]core.RatingKey, count)
						for n := range keys {
							keys[n] = core.MovieKey(int64(n + 1))
						}
						titles, e := a.catalog.CachedGetMany(ctx, keys)
						if e != nil {
							return nil, e
						}
						rows := make([]frontend.Row, count/20)
						for n := range rows {
							row := frontend.Row{ID: fmt.Sprintf("fixture-%d", n), Kind: "trending", Title: "Trending", Purpose: frontend.RowRecommendation, Rank: n}
							for j := 0; j < 20; j++ {
								title := titles[keys[n*20+j]]
								row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
							}
							rows[n] = row
						}
						return rows, nil
					}})
					if err != nil {
						t.Fatal(err)
					}
				}
				grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
				if err != nil {
					t.Fatal(err)
				}
				device := core.Device{ID: name}
				credential, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
				if err != nil {
					t.Fatal(err)
				}
				images, err := identity.NewArtworkImageGrantService(a.db, "vela", grants, func() frontend.Experience { return exp }, source, time.Minute, nil)
				if err != nil {
					t.Fatal(err)
				}
				inst, err := (vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{Experience: exp, Identity: bootstrapBudgetIdentity{grants: grants, token: credential, Identity: frontendtest.Identity{ResolveDeviceFunc: func(ctx context.Context, token string, _ core.Device) (*core.User, time.Time, error) {
					v, e := grants.Resolve(ctx, "vela", token)
					return v, time.Time{}, e
				}}}, ImageGrants: images, Sessions: frontendtest.Sessions{}})
				if err != nil {
					t.Fatal(err)
				}
				defer inst.Close(context.Background())
				// Keep each fixed-snapshot measurement at the same cold activity state.
				if size.snapshot {
					if _, err := a.db.ExecContext(ctx, `DELETE FROM identity_viewer_times WHERE viewer_id=?`, viewer.ID); err != nil {
						t.Fatal(err)
					}
				}
				// Each size's first request reads a cold title cache and its
				// second a warm one, whatever earlier sizes left cached.
				settleBootstrapFixture(t, a, headers.set == nil)
				// A slow setup can cross the 30-second viewer availability
				// refresh on just one catalogue. Charge the cold snapshot
				// at both sizes for that work, leaving the second read warm.
				if guideWarming && size.snapshot && headers.set == nil {
					waitForBootstrapAvailability(t, a)
					a.livetv.ExpireAppAvailability()
				}
				measuredCtx, stats := store.WithQueryStats(ctx)
				req := httptest.NewRequest("GET", "/vela/v0/bootstrap?limit=100", nil).WithContext(measuredCtx)
				req.Header.Set("Authorization", "Bearer "+credential)
				req.Header.Set("X-Vela-Device-Id", device.ID)
				for key, value := range headers.set {
					req.Header.Set(key, value)
				}
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, req)
				if w.Code != 200 {
					t.Fatalf("bootstrap: %d %s", w.Code, w.Body.String())
				}
				var body struct {
					Rows   []struct{ Items []json.RawMessage }
					Heroes []json.RawMessage
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				cards := 0
				for _, row := range body.Rows {
					cards += len(row.Items)
				}
				if cards < 6 {
					t.Fatalf("fixture returned only %d cards: %s", cards, w.Body.String())
				}
				if size.snapshot && (len(body.Rows) != count/20 || cards != count) {
					t.Fatalf("bootstrap shape: rows=%d cards=%d", len(body.Rows), cards)
				}
				if guideWarming && size.snapshot {
					// Include the check launched by this request in its totals.
					waitForBootstrapAvailability(t, a)
				}
				queries := stats.Queries()
				t.Logf("bootstrap at %d titles: queries=%d rows=%d", count, queries, stats.Rows())
				// Measured 50 statements through ranking and 28 through the fixed
				// snapshot; the ceiling does not move with the catalogue.
				if queries > 64 {
					perfbudget.Exceeded(t, "bootstrap at %d titles: queries=%d, limit=64", count, queries)
				}
				key := shape + "/" + headers.name
				statements := map[string]int64{}
				for _, st := range stats.Statements() {
					statements[st.SQL] += st.Count
				}
				if size.base == 0 {
					measured[key] = queries
					measuredStatements[key] = statements
				} else if base, ok := measured[key]; ok && queries > base {
					// Name the statements whose count moved, so a failure
					// that does not reproduce locally still says which read
					// it was.
					var moved []string
					for query, n := range statements {
						if was := measuredStatements[key][query]; was != n {
							moved = append(moved, fmt.Sprintf("%d -> %d: %.300s", was, n, query))
						}
					}
					for query, was := range measuredStatements[key] {
						if _, ok := statements[query]; !ok {
							moved = append(moved, fmt.Sprintf("%d -> 0: %.300s", was, query))
						}
					}
					slices.Sort(moved)
					perfbudget.Exceeded(t, "bootstrap statements grow with the catalogue: %d at %d titles, %d at %d; moved:\n%s", base, size.base, queries, count, strings.Join(moved, "\n"))
				}
			})
		}
	}
}

// settleBootstrapFixture starts every measurement from the same state: no
// recommendation build still running from the previous bootstrap, no page
// model kept from an earlier page this minute, the process-wide overlay and
// ratings settings loaded (they expire after a few seconds on PostgreSQL),
// and the title cache cold when coldTitles is set. Otherwise which earlier
// request warmed a cache decides the count, not the catalogue size.
//
// Pages share one model selection per viewer for the wall-clock minute. A
// size measured in the same minute as the previous size kept the smaller
// catalogue's model and showed only cards its reads had loaded; one measured
// in the next minute served the models published for its own catalogue.
func settleBootstrapFixture(t *testing.T, a *App, coldTitles bool) {
	t.Helper()
	a.personalize.FlushDebounced()
	if idle := a.personalize.BackgroundIdle(); idle != nil {
		select {
		case <-idle:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
	a.personalize.ClearPageModels()
	if _, err := a.overlays.Settings(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ratings.Settings(t.Context()); err != nil {
		t.Fatal(err)
	}
	if coldTitles {
		a.catalog.ClearTitleSnapshots()
	}
}

func waitForBootstrapAvailability(t *testing.T, a *App) {
	t.Helper()
	if idle := a.livetv.AppAvailabilityIdle(); idle != nil {
		select {
		case <-idle:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
}
