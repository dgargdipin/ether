package plex

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type versionedOwnerArtwork struct {
	frontend.Artwork
	version string
}

func (a *versionedOwnerArtwork) OwnerArtworkVersion(*frontend.Title, string) string { return a.version }

func TestOwnerArtworkVersionsMetadataURLs(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	artwork := &versionedOwnerArtwork{version: "first"}
	f.srv.mutateHost(func(h *frontend.Host) { h.Artwork = artwork })
	title := fightClub
	firstThumb := f.srv.thumbURL(&title)
	firstArt := f.srv.artURL(&title)
	artwork.version = "replacement"
	if firstThumb == f.srv.thumbURL(&title) || firstArt == f.srv.artURL(&title) {
		t.Fatal("replacement did not change image URLs")
	}
	title.PosterPath = ""
	title.StillPath = ""
	title.BackdropPath = ""
	if f.srv.thumbURL(&title) == "" || f.srv.artURL(&title) == "" {
		t.Fatal("owner artwork missing when upstream paths are empty")
	}
}

type leakyOwnerArtwork struct {
	frontend.Artwork
}

func (leakyOwnerArtwork) OwnerArtwork(context.Context, frontend.ArtworkRequest, string) ([]byte, string, error) {
	return []byte("owner poster"), "image/jpeg", nil
}

// Owner artwork is judged like a Movies title, so a plugin item must pass the
// plugin library's own checks first: an item from a library that is not
// published to Plex, or not allowed for this viewer, has no image here.
func TestOwnerArtworkOfAHiddenPluginItemIsNotServed(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.mutateHost(func(h *frontend.Host) { h.Artwork = leakyOwnerArtwork{} })
	key := core.PluginKey(4242).String()
	for _, path := range []string{
		"/library/metadata/" + key + "/thumb",
		"/library/metadata/" + key + "/art",
		"/photo/:/transcode?url=" + urlEsc("/library/metadata/"+key+"/thumb") + "&width=200&height=300",
	} {
		rec := f.get(t, path)
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "owner poster") {
			t.Fatalf("%s served a hidden plugin item's owner artwork: %d %q", path, rec.Code, rec.Body.String())
		}
	}
}
