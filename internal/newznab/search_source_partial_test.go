package newznab

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type partialAddonBackend struct{}

func (partialAddonBackend) Search(ctx context.Context, _ core.SearchRequest, _ func(context.Context, string) error) ([]core.Release, error) {
	core.NoteSearchIncomplete(ctx)
	core.NoteSourcePartial(ctx)
	return []core.Release{{GUID: "addon-1", Name: "Film.2024.1080p.WEB-DL-ADDON"}}, nil
}

func (partialAddonBackend) FetchNZB(context.Context, core.Release, func(context.Context, string) error) ([]byte, error) {
	return nil, nil
}

func (partialAddonBackend) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

// In a streaming search an add-on's rows arrive after its answered status,
// which carries the source's partial mark, so a caller that stops on the
// first rows already knows. An ordinary Newznab feed still hands over each
// row as it is read, before its feed finishes.
func TestStreamingAddonRowsFollowTheirPartialStatus(t *testing.T) {
	seen := make(chan struct{})
	var seenOnce sync.Once
	srv := httptest.NewServer(newznabSearchHandler(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<rss><channel><item><title>Film.2024.720p.WEB-DL-FEED</title><guid>feed-1</guid><link>http://feed.example/1.nzb</link></item>`)
		w.(http.Flusher).Flush()
		select {
		case <-seen:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `</channel></rss>`)
	}))
	defer srv.Close()
	feed := testConfig(srv.URL)
	addon := config.Indexer{ID: "addon", Name: "Addon", Kind: config.IndexerKindAddon, Enabled: true}
	m := NewManager(nil, []config.Indexer{feed, addon}, Options{Backend: func(config.Indexer) (Backend, error) {
		return partialAddonBackend{}, nil
	}})
	defer m.Close()

	var mu sync.Mutex
	statuses := map[string]core.IndexerSearchStatus{}
	ctx := core.WithIndexerStatusObserver(t.Context(), func(st core.IndexerSearchStatus) {
		mu.Lock()
		statuses[st.IndexerID] = st
		mu.Unlock()
	})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var addonRows int
	_, err := m.SearchWith(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2024}, func(batch []core.Release) {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range batch {
			switch r.GUID {
			case "feed-1":
				if _, done := statuses[feed.ID]; done {
					t.Error("the feed row arrived only after its search finished")
				}
				seenOnce.Do(func() { close(seen) })
			case "addon-1":
				addonRows++
				if st := statuses[addon.ID]; st.Status != core.IndexerStatusAnswered || !st.SourcePartial {
					t.Errorf("add-on row arrived before its partial status: %+v", st)
				}
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if addonRows != 1 {
		t.Fatalf("add-on rows delivered %d times, want once", addonRows)
	}
	select {
	case <-seen:
	default:
		t.Fatal("the feed row never arrived")
	}
}

func TestStreamingAddonWithoutStatusObserverDeliversBeforeFallbackCheck(t *testing.T) {
	addon := config.Indexer{ID: "addon", Name: "Addon", Kind: config.IndexerKindAddon, Enabled: true}
	m := NewManager(nil, []config.Indexer{addon}, Options{Backend: func(config.Indexer) (Backend, error) {
		return partialAddonBackend{}, nil
	}})
	defer m.Close()

	var rows int
	ctx, stop, found := UntilConsoleMatch(t.Context(), func([]core.Release) bool {
		if rows != 1 {
			t.Errorf("fallback check saw %d delivered rows, want 1", rows)
		}
		return true
	})
	defer stop()
	_, err := m.SearchWith(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2024}, func(batch []core.Release) {
		rows += len(batch)
	})
	if err != nil || !found() || rows != 1 {
		t.Fatalf("search error %v, fallback match %v, delivered %d rows", err, found(), rows)
	}
}

// A search that joins another's request for the same indexer answer also
// gets the source's partial mark, as it gets the leader's coverage.
func TestSearchFlightFollowerSharesSourcePartial(t *testing.T) {
	var g searchFlights
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	leaderCtx, leader := core.WithSourcePartial(t.Context())
	go func() {
		defer close(done)
		_, _ = g.run(leaderCtx, "k", nil, func(ctx context.Context) ([]core.Release, error) {
			close(started)
			<-release
			core.NoteSourcePartial(ctx)
			return []core.Release{{ID: "leader"}}, nil
		})
	}()
	<-started
	wc := &waitingCtx{Context: t.Context(), waiting: make(chan struct{})}
	followerCtx, follower := core.WithSourcePartial(wc)
	got := make(chan []core.Release, 1)
	go func() {
		out, _ := g.run(followerCtx, "k", nil, func(context.Context) ([]core.Release, error) {
			return []core.Release{{ID: "own"}}, nil
		})
		got <- out
	}()
	<-wc.waiting
	close(release)
	<-done
	out := <-got
	if len(out) != 1 || out[0].ID != "leader" || !leader.Load() || !follower.Load() {
		t.Fatalf("follower got %d rows; leader partial %v, follower partial %v; want the shared row, both partial", len(out), leader.Load(), follower.Load())
	}
}
