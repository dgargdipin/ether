package cardigann

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A private site's row counts as a private copy before the definition's
// filters drop it: here its category is not one the search wants.
func TestSearchKeepsFilteredPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	const hash = "0123456789abcdef0123456789abcdef01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<table id="torrents"><tbody><tr><td><a href="browse.php?cat=3">Music</a></td><td><a class="title" href="details.php?id=103">The Signal 1999 Soundtrack</a> <a href="https://www.imdb.com/title/tt0133093/">IMDb</a></td><td><a href="magnet:?xt=urn:btih:`+hash+`">Magnet</a></td><td class="size">2 GB</td><td class="seeders">1</td><td class="leechers">0</td></tr></tbody></table>`)
	}))
	defer srv.Close()
	def := loadDef(t, "public.yml")
	def.Type = "private"
	r := testRunner(t, def, srv.URL, runnerSetup{})
	var b budget
	ctx, gather, _ := core.WithSearchGather(context.Background())
	rels, err := r.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999, IDs: core.IDs{IMDB: "tt0133093"}}, nil, nil, b.reserve)
	if err != nil || len(rels) != 0 {
		t.Fatalf("results %v, %v; want the music row filtered", rels, err)
	}
	if got := gather.PrivateHashes(); !slices.Equal(got, []string{hash}) {
		t.Fatalf("private hashes %v, want the filtered private row's", got)
	}
}

// forgetPrivate starts a test, and leaves it, with no private copy seen.
func forgetPrivate(t *testing.T) {
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
}
