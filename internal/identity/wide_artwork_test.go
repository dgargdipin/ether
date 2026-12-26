package identity_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSignPageWideCardWrapsMovieAndShowBackdrops(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(1,123,0,0)`); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(db, members{db}, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := grants.Issue(ctx, 1, nil, "jellyfin", core.Device{})
	if err != nil {
		t.Fatal(err)
	}

	poster := frontend.Image{Kind: frontend.ImagePoster, Path: "poster-fjord", Tag: "p1"}
	backdrop := frontend.Image{Kind: frontend.ImageBackdrop, Path: "backdrop-fjord", Tag: "b1"}
	logo := frontend.Image{Kind: frontend.ImageLogo, Path: "logo-fjord", Tag: "l1"}

	exp := frontendtest.Experience{ItemFunc: func(_ context.Context, _ frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{
			Images:              []frontend.Image{poster, backdrop, logo},
			ImagesAuthoritative: true,
		}, nil
	}}
	art := &scopedArtworkFixture{}
	fresh := func() *identity.ImageGrantService {
		s, e := identity.NewArtworkImageGrantService(db, "jellyfin", grants, func() frontend.Experience { return exp }, art, time.Hour, nil, identity.ImageGrantOptions{Token: authhdr.MediaBrowserToken})
		if e != nil {
			t.Fatal(e)
		}
		s.SetImageKey([]byte("widecard-test-node-key"))
		return s
	}

	movieKey := core.MovieKey(11)
	showKey := core.ShowKey(12)
	epKey := core.EpisodeKey(12, 1, 1)
	titles := []core.Title{
		{Key: movieKey, Type: core.TypeMovie, Title: "Fjord Harbor"},
		{Key: showKey, Type: core.TypeShow, Title: "Alpine Express"},
		{Key: epKey, Type: core.TypeEpisode, Title: "Northern Ridge"},
	}
	kinds := []string{frontend.ImagePoster, frontend.ImageBackdrop, frontend.ImageLogo}

	findKind := func(t *testing.T, item frontend.ImageBatchItem, kind string) frontend.GrantedImage {
		t.Helper()
		for _, g := range item.Images {
			if g.Image.Kind == kind {
				return g
			}
		}
		t.Fatalf("missing kind %q in item %+v", kind, item)
		return frontend.GrantedImage{}
	}

	// WideCard: true wraps movie and show backdrops, leaves poster/logo and episodes untouched.
	rows, err := fresh().SignPage(ctx, frontend.ImagePageRequest{
		WideCard:   true,
		Credential: credential,
		Titles:     titles,
		Kinds:      kinds,
	})
	if err != nil || len(rows) != 3 {
		t.Fatalf("SignPage(WideCard=true) = %+v, %v", rows, err)
	}

	for idx, key := range []core.RatingKey{movieKey, showKey} {
		row := rows[idx]
		if row.Item != key {
			t.Fatalf("row[%d].Item = %v, want %v", idx, row.Item, key)
		}
		gotBackdrop := findKind(t, row, frontend.ImageBackdrop)
		base, wide, err := frontend.UnwrapWideCardArtwork(gotBackdrop.Image)
		if err != nil || !wide || !frontend.SameImage(base, backdrop) {
			t.Fatalf("key %v backdrop not wrapped: %+v (wide=%v err=%v)", key, gotBackdrop.Image, wide, err)
		}
		gotPoster := findKind(t, row, frontend.ImagePoster)
		if _, wide, err := frontend.UnwrapWideCardArtwork(gotPoster.Image); err != nil || wide || !frontend.SameImage(gotPoster.Image, poster) {
			t.Fatalf("key %v poster unexpectedly wrapped: %+v", key, gotPoster.Image)
		}
		gotLogo := findKind(t, row, frontend.ImageLogo)
		if _, wide, err := frontend.UnwrapWideCardArtwork(gotLogo.Image); err != nil || wide || !frontend.SameImage(gotLogo.Image, logo) {
			t.Fatalf("key %v logo unexpectedly wrapped: %+v", key, gotLogo.Image)
		}
	}

	// Episode backdrops stay untouched even when WideCard is true.
	epBackdrop := findKind(t, rows[2], frontend.ImageBackdrop)
	if _, wide, err := frontend.UnwrapWideCardArtwork(epBackdrop.Image); err != nil || wide || !frontend.SameImage(epBackdrop.Image, backdrop) {
		t.Fatalf("episode backdrop unexpectedly wrapped: %+v", epBackdrop.Image)
	}

	// Serving the signed movie wide-card grant delivers the widecard-v1 descriptor to artwork.Read.
	movieBackdrop := findKind(t, rows[0], frontend.ImageBackdrop)
	req := httptest.NewRequest("GET", "/Items/"+ids.RatingKeyGUID(movieKey)+"/Images/Backdrop?api_key="+credential, nil)
	out := httptest.NewRecorder()
	fresh().Serve(out, req, movieBackdrop.Secret)
	if out.Code != 200 {
		t.Fatalf("serve widecard status=%d: %s", out.Code, out.Body.String())
	}
	if base, wide, err := frontend.UnwrapWideCardArtwork(art.image); err != nil || !wide || !frontend.SameImage(base, backdrop) {
		t.Fatalf("served image = %+v (wide=%v err=%v), want wide-card backdrop", art.image, wide, err)
	}

	// PlainRowArtwork unwraps back to the base backdrop.
	plain := httptest.NewRecorder()
	fresh().Serve(plain, req.WithContext(frontend.WithPlainRowArtwork(req.Context())), movieBackdrop.Secret)
	if plain.Code != 200 || !frontend.SameImage(art.image, backdrop) {
		t.Fatalf("plain row serve status=%d image=%+v", plain.Code, art.image)
	}

	// WideCard: false leaves movie and show backdrops unwrapped.
	plainRows, err := fresh().SignPage(ctx, frontend.ImagePageRequest{
		WideCard:   false,
		Credential: credential,
		Titles:     titles[:2],
		Kinds:      kinds,
	})
	if err != nil || len(plainRows) != 2 {
		t.Fatalf("SignPage(WideCard=false) = %+v, %v", plainRows, err)
	}
	for idx, row := range plainRows {
		gotBackdrop := findKind(t, row, frontend.ImageBackdrop)
		if _, wide, err := frontend.UnwrapWideCardArtwork(gotBackdrop.Image); err != nil || wide || !frontend.SameImage(gotBackdrop.Image, backdrop) {
			t.Fatalf("plainRows[%d] backdrop unexpectedly wrapped: %+v", idx, gotBackdrop.Image)
		}
	}

	// Ranked items skip WideCard wrapping while unranked items in the same call still wrap.
	rankedRows, err := fresh().SignPage(ctx, frontend.ImagePageRequest{
		WideCard:   true,
		Ranked:     map[core.RatingKey]int{movieKey: 1},
		Credential: credential,
		Titles:     titles[:2],
		Kinds:      kinds,
	})
	if err != nil || len(rankedRows) != 2 {
		t.Fatalf("SignPage(WideCard=true, Ranked) = %+v, %v", rankedRows, err)
	}
	rankedMovieBackdrop := findKind(t, rankedRows[0], frontend.ImageBackdrop)
	if _, wide, err := frontend.UnwrapWideCardArtwork(rankedMovieBackdrop.Image); err != nil || wide || !frontend.SameImage(rankedMovieBackdrop.Image, backdrop) {
		t.Fatalf("ranked movie backdrop unexpectedly wrapped: %+v", rankedMovieBackdrop.Image)
	}
	unrankedShowBackdrop := findKind(t, rankedRows[1], frontend.ImageBackdrop)
	if base, wide, err := frontend.UnwrapWideCardArtwork(unrankedShowBackdrop.Image); err != nil || !wide || !frontend.SameImage(base, backdrop) {
		t.Fatalf("unranked show backdrop should still wrap: %+v (wide=%v err=%v)", unrankedShowBackdrop.Image, wide, err)
	}
}
