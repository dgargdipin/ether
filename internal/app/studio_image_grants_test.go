package app

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

type studioGrantImage []byte

func (data studioGrantImage) Get(context.Context, string, int) ([]byte, string, error) {
	return data, "image/jpeg", nil
}

type studioGrantImageSource func(context.Context, string, int) ([]byte, string, error)

func (f studioGrantImageSource) Get(ctx context.Context, path string, width int) ([]byte, string, error) {
	return f(ctx, path, width)
}

func TestLocalizedPosterGrantSurvivesEviction(t *testing.T) {
	ctx := t.Context()
	dsn, _ := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	a := setupTestAppOwner(t)
	const plexID = 735
	if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: plexID, Username: "localized viewer", AllLibs: true}}); err != nil {
		t.Fatal(err)
	}
	users, err := a.users.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var viewer core.User
	for _, user := range users {
		if user.PlexID == plexID {
			viewer = user
			break
		}
	}
	if viewer.ID == 0 {
		t.Fatal("localized viewer was not created")
	}
	key := core.MovieKey(1234)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,poster,browsable,released_ts,content_rating)
		VALUES(?,'movie','Grant fixture','/server-poster.jpg',1,978307200,'R')`, key); err != nil {
		t.Fatal(err)
	}
	var input bytes.Buffer
	if err := jpeg.Encode(&input, image.NewRGBA(image.Rect(0, 0, 48, 72)), nil); err != nil {
		t.Fatal(err)
	}
	var paths []string
	studio := overlays.New(a.db, overlays.Options{Images: studioGrantImageSource(func(_ context.Context, path string, _ int) ([]byte, string, error) {
		paths = append(paths, path)
		return input.Bytes(), "image/jpeg", nil
	})})
	t.Cleanup(studio.Close)
	settings := overlays.Settings{Enabled: true, Localize: true}
	if err := a.overlays.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err := studio.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	const localizedPath = "/fr-poster.jpg"
	localize := func(_ context.Context, title *core.Title, _ string) (*core.Title, error) {
		localized := *title
		localized.PosterPath = localizedPath
		return &localized, nil
	}
	features := &discovery.Features{Overlays: studio, Localize: localize}
	source := *a.artwork
	source.Discovery = features.Frontend()
	exp, err := a.newSurfaceExperience("vela", &source)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "localized-grant", Language: "fr"}
	credential, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := identity.NewArtworkImageGrantService(a.db, "vela", grants, func() frontend.Experience { return exp }, &source, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	signer.SetImageKey([]byte("localized-page-test"))
	sign := func() string {
		t.Helper()
		page, err := signer.SignPage(ctx, frontend.ImagePageRequest{Credential: credential, Device: device, Titles: []core.Title{{Key: key}}})
		if err != nil || len(page) != 1 || len(page[0].Images) != 1 || page[0].Images[0].Secret == "" {
			t.Fatalf("expected a poster grant, got %+v, error=%v", page, err)
		}
		return page[0].Images[0].Secret
	}
	fallback := sign()
	work, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		features.Run(work)
	}()
	t.Cleanup(func() { cancel(); <-done })
	secret := fallback
	for deadline := time.Now().Add(3 * time.Second); secret == fallback && time.Now().Before(deadline); {
		secret = sign()
		time.Sleep(time.Millisecond)
	}
	if secret == fallback {
		t.Fatal("the localized poster never received its own grant")
	}
	serve := func() *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		signer.Serve(rec, httptest.NewRequest(http.MethodGet, "/image", nil), secret)
		return rec
	}
	warm := serve()
	if _, err := jpeg.Decode(bytes.NewReader(warm.Body.Bytes())); warm.Code != http.StatusOK || err != nil {
		t.Fatalf("warm localized poster: status=%d, image=%v", warm.Code, err)
	}

	for _, change := range []string{"eviction", "provider replaced the poster", "viewer lost access"} {
		t.Run(change, func(t *testing.T) {
			reads := 0
			cold := &discovery.Features{Overlays: studio, Localize: func(ctx context.Context, title *core.Title, lang string) (*core.Title, error) {
				reads++
				localized, err := localize(ctx, title, lang)
				switch change {
				case "provider replaced the poster":
					localized.PosterPath = "/replacement.jpg"
				case "viewer lost access":
					denied := viewer
					denied.MaxContentRating = "G"
					if err := a.users.UpdateUser(ctx, denied); err != nil {
						t.Fatal(err)
					}
				}
				return localized, err
			}}
			paths = nil
			source.Discovery = cold.Frontend()
			if change == "eviction" {
				refresh := source.RefreshArtworkAccess
				source.RefreshArtworkAccess = nil
				withoutRecovery := serve()
				source.RefreshArtworkAccess = refresh
				if withoutRecovery.Code != http.StatusNotFound || reads != 0 {
					t.Fatalf("cold control: status=%d, localization reads=%d", withoutRecovery.Code, reads)
				}
			}
			got := serve()
			if reads != 1 {
				t.Fatalf("cold grant read localization %d times, want 1", reads)
			}
			if change == "eviction" {
				if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), warm.Body.Bytes()) || len(paths) == 0 || paths[0] != localizedPath {
					t.Fatalf("cold poster differs from warm poster: status=%d, paths=%v", got.Code, paths)
				}
			} else if got.Code != http.StatusNotFound || len(paths) != 0 {
				t.Fatalf("no longer authorized for the same poster: status=%d, image paths=%v", got.Code, paths)
			}
		})
	}
}

type deniedStudioArtwork struct{ frontend.Artwork }

func (deniedStudioArtwork) Read(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
	return nil, "", core.ErrUnauthorized
}

func TestStudioPageGrantAndMetadataSurviveTitleHydration(t *testing.T) {
	ctx := t.Context()
	dsn, _ := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	a := setupTestAppOwner(t)
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var input bytes.Buffer
	if err := jpeg.Encode(&input, image.NewRGBA(image.Rect(0, 0, 48, 72)), nil); err != nil {
		t.Fatal(err)
	}
	// Leave CreditsPage unset on the renderer to exercise the title-keyword
	// fallback as well as the normal projected rows used to sign the grant.
	studio := overlays.New(a.db, overlays.Options{Images: studioGrantImage(input.Bytes())})
	t.Cleanup(studio.Close)
	source := *a.artwork
	source.Discovery = (&discovery.Features{Overlays: studio}).Frontend()
	work, cancel := context.WithCancel(ctx)
	q := artworkservice.NewMetadataQueue(work, a.db, a.users.ActiveUser, source.Read)
	t.Cleanup(func() {
		cancel()
		q.Wait()
	})
	exp, err := a.newSurfaceExperience("vela", &source)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "studio-grant-hydration"}
	credential, err := grants.Issue(ctx, owner.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	newSigner := func(source frontend.Artwork) *identity.ImageGrantService {
		t.Helper()
		signer, err := identity.NewArtworkImageGrantService(a.db, "vela", grants, func() frontend.Experience { return exp }, source, time.Minute, nil)
		if err != nil {
			t.Fatal(err)
		}
		signer.SetImageKey([]byte("studio-test-grant"))
		return signer
	}
	signer, denied := newSigner(&source), newSigner(deniedStudioArtwork{&source})
	for i, tc := range []struct {
		name   string
		canvas *overlays.CanvasDesign
		layers *overlays.DesignLayers
		facts  core.TitleFacts
	}{
		{name: "portrait ignores genre", canvas: &overlays.CanvasDesign{}},
		{name: "credits and landscape details", canvas: &overlays.CanvasDesign{
			LandscapeLook: &landscapelook.Settings{}, Objects: map[string]overlays.ObjectPlacement{"credits": {}},
		}, facts: core.FactGenres | core.FactKeywords},
		{name: "portrait info line renders selected genre", layers: &overlays.DesignLayers{
			Info: &overlays.InfoLine{Kind: "clean", Fields: []string{"genre", "year"}, X: .5, Y: .8, Size: .06, Color: "#ffffff"},
		}, facts: core.FactGenres},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := overlays.Settings{Enabled: true, Details: true, Canvas: tc.canvas, Layers: tc.layers}
			if err := a.overlays.SaveSettings(ctx, settings); err != nil {
				t.Fatal(err)
			}
			if err := studio.SaveSettings(ctx, settings); err != nil {
				t.Fatal(err)
			}
			if facts := studio.ArtworkRowFacts(ctx); facts != tc.facts {
				t.Fatalf("artwork facts = %v, want %v", facts, tc.facts)
			}
			key := core.MovieKey(int64(1000 + i))
			for _, statement := range []string{
				`INSERT INTO catalog_titles(key,type,title,poster,year,browsable,released_ts) VALUES(?,'movie','Grant fixture','/grant.jpg',2001,1,978307200)`,
				`INSERT INTO catalog_genres(key,genre) VALUES(?,'Drama')`,
				`INSERT INTO catalog_keywords(key,keyword) VALUES(?,'AfterCreditsStinger')`,
			} {
				if _, err := a.db.ExecContext(ctx, statement, key); err != nil {
					t.Fatal(err)
				}
			}

			rowCtx := frontend.WithArtworkKinds(frontend.WithArtworkRows(core.WithCatalogViewer(ctx, owner)), map[string]bool{frontend.ImagePoster: true})
			// Simulate an earlier page projection with no rendering facts.
			if _, err := a.catalog.ArtworkRows(rowCtx, []core.RatingKey{key}, 0); err != nil {
				t.Fatal(err)
			}
			projected, err := a.studioArtworkRows(rowCtx, []core.RatingKey{key}, 0)
			if err != nil {
				t.Fatal(err)
			}
			cold := projected[key]
			if cold.Key != key || (tc.facts&core.FactGenres != 0) != (len(cold.Genres) == 1) ||
				(tc.facts&core.FactKeywords != 0) != (len(cold.Keywords) == 1) {
				t.Fatalf("cold artwork facts: genres=%v keywords=%v", cold.Genres, cold.Keywords)
			}
			listed, err := exp.(frontend.ItemArtworkPage).ItemArtworkPage(rowCtx, owner, device, []core.RatingKey{key})
			if err != nil || len(listed[key]) != 1 {
				t.Fatalf("cold artwork page = %+v, error = %v", listed, err)
			}
			page, err := signer.SignPage(ctx, frontend.ImagePageRequest{Credential: credential, Device: device, Titles: []core.Title{{Key: key}}})
			if err != nil || len(page) != 1 || len(page[0].Images) != 1 || page[0].Images[0].Secret == "" {
				t.Fatalf("sign cold page: %+v, %v", page, err)
			}

			stored, err := a.catalog.StoredTitle(ctx, key)
			if err != nil || len(stored.Genres) != 1 || len(stored.Keywords) != 1 {
				t.Fatalf("hydrate title: %+v, %v", stored, err)
			}
			if coldVersion, storedVersion := studio.Version(ctx, owner, &cold, ""), studio.Version(ctx, owner, stored, ""); coldVersion != storedVersion {
				t.Fatalf("poster version changed on hydration: %q → %q", coldVersion, storedVersion)
			}
			req := frontend.ArtworkRequest{Viewer: owner, Item: key, Device: device}
			img := listed[key][0]
			q.Observe(ctx, req, img)
			wait, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			if err := q.WaitIdle(wait); err != nil {
				t.Fatal(err)
			}
			if metadata := q.Get(ctx, req, img); metadata.BlurHash == "" || metadata.ThumbHash == "" {
				t.Fatal("metadata worker could not hash the cold poster descriptor")
			}

			secret := page[0].Images[0].Secret
			get := httptest.NewRequest(http.MethodGet, "/image", nil)
			ok := httptest.NewRecorder()
			signer.Serve(ok, get, secret)
			if _, err := jpeg.Decode(ok.Body); ok.Code != http.StatusOK || err != nil {
				t.Fatalf("serve hydrated poster: status=%d, image=%v", ok.Code, err)
			}
			hidden := httptest.NewRecorder()
			denied.Serve(hidden, get, secret)
			if hidden.Code != http.StatusNotFound {
				t.Fatalf("withdrawn Vela artwork status = %d, want 404", hidden.Code)
			}
		})
	}
}
