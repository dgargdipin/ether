package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type detailQueryIndexer struct{ releases []core.Release }

func (detailQueryIndexer) Name() string { return "offline" }
func (f detailQueryIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return f.releases, nil
}
func (detailQueryIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, core.ErrNotAvailable
}

func TestVelaDetailBoundedQueries(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 99, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the release year valid under synctest's clock, which starts in 2000.
	title := core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}, Title: "The Matrix", Year: 1999, Released: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)}
	for n := 1; n <= 27; n++ {
		title.Cast = append(title.Cast, core.Person{TMDB: int64(n), Name: fmt.Sprint("Actor ", n), ThumbPath: fmt.Sprintf("/person%d.jpg", n)})
	}
	title.Crew = []core.Person{{TMDB: 100, Name: "Director", Role: "Director", ThumbPath: "/director.jpg"}}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE catalog_titles SET detail=1,detail_at=? WHERE key=?`, time.Now().Unix(), int64(title.Key)); err != nil {
		t.Fatal(err)
	}
	source := *a.artwork
	source.Metadata = nil
	source.Variants = func(*core.Title, string) (*tmdb.Images, bool) { return &tmdb.Images{}, true }
	source.Images = artworkservice.NewRemoteCache(1024, &http.Client{Transport: disabledArtworkTransport{}})
	for _, count := range []int{1, 442} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			releases := make([]core.Release, count)
			for n := range releases {
				releases[n] = core.Release{ID: fmt.Sprint("release-", n), Name: fmt.Sprintf("The.Matrix.1999.1080p.WEB-DL.H264-G%d", n), Size: 8 << 30}
			}
			// A learned verdict, without HC in the name, must filter the
			// completed snapshot even though the GET never waits for ranking.
			releases = append(releases, core.Release{ID: "blocked", Name: "The.Matrix.1999.1080p.WEB-DL.H264-BLOCKED", Size: 8 << 30})
			exp, err := a.newSurfaceExperience("vela", source)
			if err != nil {
				t.Fatal(err)
			}
			grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
			if err != nil {
				t.Fatal(err)
			}
			device := core.Device{ID: "tv"}
			credential, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
			if err != nil {
				t.Fatal(err)
			}
			images, err := identity.NewArtworkImageGrantService(a.db, "vela", grants, func() frontend.Experience { return exp }, source, time.Minute, nil)
			if err != nil {
				t.Fatal(err)
			}
			inst, err := (vela.Frontend{ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{Experience: exp, Identity: frontendtest.Identity{ResolveDeviceFunc: func(ctx context.Context, token string, _ core.Device) (*core.User, time.Time, error) {
				v, e := grants.Resolve(ctx, "vela", token)
				return v, time.Time{}, e
			}}, ImageGrants: images, Sessions: frontendtest.Sessions{}})
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close(context.Background())
			req := httptest.NewRequest("GET", "/vela/v0/titles/"+ids.RatingKeyGUID(title.Key), nil).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+credential)
			req.Header.Set("X-Vela-Device-Id", "tv")
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, req)
			if w.Code != 200 {
				t.Fatalf("detail: %d %s", w.Code, w.Body.String())
			}
			// The HTTP fixture has no editions port. Exercise background ranking
			// separately without exposing the offline resolver to app startup's
			// asynchronous add-on config reapply. The bubble gets its own
			// database: the running App's workers write a.db from outside the
			// bubble, and a writer outside a synctest bubble must never hand the
			// SQLite write gate to a waiter inside it.
			rankDB := store.OpenTest(t)
			if store.DialectOf(rankDB) == store.Postgres {
				// A driver timer created under virtual time must also close there.
				rankDB.SetMaxIdleConns(0)
			}
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				cfg := a.cfg.Read()
				cfg.Resolver.HardSubtitles = "exclude"
				svc := resolver.New(detailQueryIndexer{releases}, nil, rankDB, cfg, resolver.Options{})
				defer svc.Close()
				if err := svc.RememberSubtitleVerdict(ctx, "blocked", true); err != nil {
					t.Fatal(err)
				}
				done := svc.RefillSearchCache(&title)
				if done == nil {
					t.Fatal("offline cache fill did not start")
				}
				<-done

				local := core.WithLocalResponse(ctx)
				req := core.ResolveRequest{Title: &title, User: viewer, Client: core.ClientCaps{Product: "Vela", ClientID: "tv"}}
				if slots, err := svc.Variants(local, req, 4); err != nil || len(slots) == 0 {
					t.Fatalf("immediate slots: %v %v", slots, err)
				}
				synctest.Wait()
				completed, err := svc.Variants(local, req, 4)
				if err != nil {
					t.Fatal(err)
				}
				checked := false
				for _, version := range completed {
					if version.Release.ID == "blocked" {
						t.Fatal("completed snapshot advertised a policy-blocked source")
					}
					checked = checked || version.Release.ID != version.ID
				}
				if !checked {
					t.Fatalf("completed snapshot has %d slots and no checked source", len(completed))
				}
			})
		})
	}
}
