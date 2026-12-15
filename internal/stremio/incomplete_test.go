package stremio

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
)

// incompleteAddon answers the one movie stream route with the next queued
// body (the last one repeats) and counts how often it was asked.
type incompleteAddon struct {
	mu     sync.Mutex
	bodies []string
	asked  int
}

func (a *incompleteAddon) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/manifest.json") {
			fmt.Fprint(w, manifestJSON)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/stream/movie/tt0816692.json") {
			fmt.Fprint(w, `{"streams":[]}`)
			return
		}
		a.mu.Lock()
		body := a.bodies[min(a.asked, len(a.bodies)-1)]
		a.asked++
		a.mu.Unlock()
		fmt.Fprint(w, body)
	}
}

func (a *incompleteAddon) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asked
}

func incompleteClient(t *testing.T, bodies ...string) (*newznab.Client, *incompleteAddon) {
	t.Helper()
	a := &incompleteAddon{bodies: bodies}
	srv := httptest.NewServer(a.handler())
	t.Cleanup(srv.Close)
	svc := NewService(srv.Client())
	cfg := config.Indexer{ID: "ad", Name: "Addon", Kind: config.IndexerKindStremio, Protocol: "torrent", URL: srv.URL + "/" + secret + "/manifest.json", Enabled: true}
	return newznab.New(cfg, nil, newznab.Options{Backend: svc.Backend}), a
}

var incompleteMovie = core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0816692"}, Title: "Movie", Year: 2014}

func movieStreams(flag string, hashes ...string) string {
	var rows []string
	for i, h := range hashes {
		rows = append(rows, fmt.Sprintf(`{"name":"Addon","title":"Movie 2014 %dp WEB-DL","infoHash":"%s"}`, 720+360*i, h))
	}
	body := `{"streams":[` + strings.Join(rows, ",") + `]`
	if flag != "" {
		body += `,"incomplete":` + flag
	}
	return body + "}"
}

func searchMovie(t *testing.T, c *newznab.Client) ([]core.Release, bool) {
	t.Helper()
	ctx, cov := core.WithSearchCoverage(t.Context())
	rels, err := c.Search(ctx, incompleteMovie)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	return rels, cov.Incomplete()
}

// A flagged empty answer is not a clean miss: the next search asks again
// and returns what the add-on has by then.
func TestIncompleteEmptyAnswerIsAskedAgain(t *testing.T) {
	c, a := incompleteClient(t, movieStreams("true"), movieStreams("", hashA))
	if rels, inc := searchMovie(t, c); len(rels) != 0 || !inc {
		t.Fatalf("first search: rels=%d incomplete=%v, want 0 and true", len(rels), inc)
	}
	rels, inc := searchMovie(t, c)
	if len(rels) != 1 || rels[0].InfoHash != hashA || inc {
		t.Fatalf("second search: rels=%+v incomplete=%v", rels, inc)
	}
	if n := a.count(); n != 2 {
		t.Fatalf("add-on asked %d times, want 2", n)
	}
}

// A flagged answer with a row is shown but not kept as final.
func TestIncompletePartialAnswerIsShownNotKept(t *testing.T) {
	c, a := incompleteClient(t, movieStreams("true", hashA), movieStreams("", hashA, hashB))
	rels, inc := searchMovie(t, c)
	if len(rels) != 1 || rels[0].InfoHash != hashA || !inc {
		t.Fatalf("first search: rels=%+v incomplete=%v", rels, inc)
	}
	if rels, _ := searchMovie(t, c); len(rels) != 2 {
		t.Fatalf("second search: %d rows, want 2", len(rels))
	}
	if n := a.count(); n != 2 {
		t.Fatalf("add-on asked %d times, want 2", n)
	}
}

// Only the literal true counts. Any other value is ignored: the answer is
// complete and kept, as before the field existed.
func TestIncompleteOtherValuesAreIgnored(t *testing.T) {
	for _, flag := range []string{"false", `"true"`, "1", "null", `{"value":true}`, `[true]`} {
		t.Run(flag, func(t *testing.T) {
			c, a := incompleteClient(t, movieStreams(flag, hashA), movieStreams("", hashA, hashB))
			rels, inc := searchMovie(t, c)
			if len(rels) != 1 || inc {
				t.Fatalf("first search: rels=%d incomplete=%v, want 1 and false", len(rels), inc)
			}
			if rels, _ := searchMovie(t, c); len(rels) != 1 {
				t.Fatalf("second search: %d rows, want the kept 1", len(rels))
			}
			if n := a.count(); n != 1 {
				t.Fatalf("add-on asked %d times, want 1", n)
			}
		})
	}
}

// A flagged answer is not a failure: repeated ones never pause the add-on.
func TestIncompleteAnswerIsNotAFailure(t *testing.T) {
	c, a := incompleteClient(t, movieStreams("true", hashA))
	const searches = 6 // more than the breaker's threshold
	for i := range searches {
		ctx, cov := core.WithSearchCoverage(t.Context())
		rels, err := c.Search(ctx, incompleteMovie)
		if err != nil || len(rels) != 1 || !cov.Incomplete() {
			t.Fatalf("search %d: rels=%d err=%v incomplete=%v", i+1, len(rels), err, cov.Incomplete())
		}
	}
	if n := a.count(); n != searches {
		t.Fatalf("add-on asked %d times, want %d", n, searches)
	}
}
