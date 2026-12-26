package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type stubGeneratedPoster struct {
	data []byte
}

func (s stubGeneratedPoster) Title(_ context.Context, _ artwork.TitlePoster) ([]byte, string, error) {
	return s.data, "image/png", nil
}

func TestPluginArtworkCoverArtArchiveFallbackOnDemand(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.SetRGBA(0, 0, color.RGBA{R: 20, G: 180, B: 90, A: 255})
	var caaPNG bytes.Buffer
	if err := png.Encode(&caaPNG, img); err != nil {
		t.Fatal(err)
	}
	genImg := image.NewRGBA(image.Rect(0, 0, 8, 8))
	genImg.SetRGBA(0, 0, color.RGBA{R: 90, G: 90, B: 90, A: 255})
	var genPNG bytes.Buffer
	if err := png.Encode(&genPNG, genImg); err != nil {
		t.Fatal(err)
	}

	const rgMBID = "11111111-2222-3333-4444-555555555555"
	const caaURL = "https://coverartarchive.org/release-group/" + rgMBID + "/front-500"
	const ownBroken = "https://covers.example.test/missing.jpg"

	viewer := &core.User{ID: 1, IsOwner: true}
	albumKey := core.PluginKey(401)
	flatKey := core.PluginKey(402)
	var fetched []string

	src := Source{
		Catalog:   storedArtwork{},
		Generated: stubGeneratedPoster{data: genPNG.Bytes()},
		PluginItem: func(_ context.Context, _ *core.User, _ core.Device, k core.RatingKey) (*core.Title, []frontend.Image, error) {
			switch k {
			case albumKey:
				title := core.Title{
					Key:              albumKey,
					LibraryID:        7,
					Type:             core.TypeSeason,
					Title:            "Album With Broken Own Cover",
					MediaClass:       core.MediaClassMusic,
					MediaRole:        core.MediaRoleAlbum,
					PosterPath:       ownBroken,
					ReleaseGroupMBID: rgMBID,
				}
				return &title, []frontend.Image{{Kind: frontend.ImagePoster, Path: ownBroken}}, nil
			case flatKey:
				title := core.Title{
					Key:              flatKey,
					LibraryID:        7,
					Type:             core.TypeMovie,
					Title:            "Flat Album Without Own Cover",
					MediaClass:       core.MediaClassMusic,
					MediaRole:        core.MediaRoleAlbum,
					ReleaseGroupMBID: rgMBID,
				}
				return &title, nil, nil
			default:
				return nil, nil, core.ErrNotFound
			}
		},
		PluginArtworkURL: func(_ context.Context, lib core.LibraryID, rawURL string) ([]byte, string, error) {
			if lib != 7 {
				return nil, "", core.ErrNotFound
			}
			fetched = append(fetched, rawURL)
			if rawURL == caaURL {
				return caaPNG.Bytes(), "image/png", nil
			}
			return nil, "", core.ErrNotFound
		},
	}

	ctx := context.Background()

	// Without PluginNetwork (e.g. background metadata sweep / browse listing),
	// Cover Art Archive fallbacks are never emitted or fetched.
	browseImgs, _, err := src.List(ctx, frontend.ArtworkRequest{Viewer: viewer, Item: albumKey})
	if err != nil {
		t.Fatalf("browse List: %v", err)
	}
	posterCount := 0
	for _, im := range browseImgs {
		if im.Kind == frontend.ImagePoster {
			posterCount++
		}
	}
	if posterCount != 1 {
		t.Fatalf("browse List emitted %d poster entries, want 1 (own cover only)", posterCount)
	}
	if len(fetched) != 0 {
		t.Fatalf("List must not fetch artwork eagerly, fetched %v", fetched)
	}

	// With PluginNetwork (on-demand artwork request), own cover comes first
	// and Cover Art Archive fallback comes second.
	req := frontend.ArtworkRequest{Viewer: viewer, Item: albumKey, PluginNetwork: true}
	onDemandImgs, _, err := src.List(ctx, req)
	if err != nil {
		t.Fatalf("on-demand List: %v", err)
	}
	var posters []frontend.Image
	for _, im := range onDemandImgs {
		if im.Kind == frontend.ImagePoster {
			posters = append(posters, im)
		}
	}
	if len(posters) != 2 {
		t.Fatalf("on-demand poster candidates = %d, want 2 (own + CAA)", len(posters))
	}
	if _, _, err := src.Read(ctx, req, posters[0], frontend.ArtworkTransform{}); err == nil {
		t.Fatalf("expected broken own cover to fail first")
	}
	data, ct, err := src.Read(ctx, req, posters[1], frontend.ArtworkTransform{})
	if err != nil || ct != "image/png" || !bytes.Equal(data, caaPNG.Bytes()) {
		t.Fatalf("CAA fallback Read = (len=%d, ct=%q, err=%v), want CAA PNG", len(data), ct, err)
	}
	if len(fetched) != 2 || fetched[0] != ownBroken || fetched[1] != caaURL {
		t.Fatalf("fetch order = %v, want [%s, %s]", fetched, ownBroken, caaURL)
	}

	// For a flat album (TypeMovie) with no own cover, CAA must precede any
	// generated placeholder poster so real cover art wins.
	flatReq := frontend.ArtworkRequest{Viewer: viewer, Item: flatKey, PluginNetwork: true}
	flatImgs, _, err := src.List(ctx, flatReq)
	if err != nil {
		t.Fatalf("flat List: %v", err)
	}
	var flatPosters []frontend.Image
	for _, im := range flatImgs {
		if im.Kind == frontend.ImagePoster {
			flatPosters = append(flatPosters, im)
		}
	}
	if len(flatPosters) < 2 {
		t.Fatalf("flat album poster candidates = %d, want >= 2 (CAA before generated)", len(flatPosters))
	}
	gotFlat, ct, err := src.Read(ctx, flatReq, flatPosters[0], frontend.ArtworkTransform{})
	if err != nil || ct != "image/png" || !bytes.Equal(gotFlat, caaPNG.Bytes()) {
		t.Fatalf("flat album first poster = (len=%d, ct=%q, err=%v), want CAA PNG before generated poster", len(gotFlat), ct, err)
	}

	// Direct URL reads through readPluginItemArt allow the item's CAA URL
	// under PluginNetwork and reject unrelated URLs.
	directData, ct, err := src.Read(ctx, flatReq, frontend.Image{Kind: frontend.ImagePoster, Path: caaURL}, frontend.ArtworkTransform{})
	if err != nil || ct != "image/png" || !bytes.Equal(directData, caaPNG.Bytes()) {
		t.Fatalf("direct CAA Read = (len=%d, ct=%q, err=%v), want CAA PNG", len(directData), ct, err)
	}
	if _, _, err := src.Read(ctx, flatReq, frontend.Image{Kind: frontend.ImagePoster, Path: "https://unrelated.example/cover.png"}, frontend.ArtworkTransform{}); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("unrelated direct URL err = %v, want ErrUnauthorized", err)
	}
}
