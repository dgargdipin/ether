package resolver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepTitleFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		s := New(&fakeIndexer{}, nil, nil, testCfg(), Options{ReleaseTitleIDs: func(ctx context.Context, _ core.MediaType, _ string) (core.IDs, error) {
			if core.KeepWork(ctx) {
				<-gate
				return core.IDs{}, core.ErrBudgetExhausted
			}
			return core.IDs{TMDB: 603}, nil
		}})
		defer s.Close()
		key := releaseTitleKey{kind: core.TypeMovie, title: "the signal"}
		lookup := func(ctx context.Context) core.IDs {
			ids, _ := s.fetchReleaseTitle(ctx, key, "The Signal", core.IDs{TMDB: 603})
			return ids
		}
		keep := core.WithKeepAdd(t.Context())
		go lookup(keep)
		synctest.Wait()
		var result core.IDs
		go func() { result = lookup(core.WithExplicitPlay(keep)) }()
		synctest.Wait()
		if result.TMDB != 603 {
			t.Error("Play joined the blocked Keep lookup")
		}
		close(gate)
		synctest.Wait()
	})
}

// Observe the first ambiguous result before allowing the next member of
// the same torrent group to see the newly committed account item.
type takeoverIndexer struct {
	core.Indexer
	visible  *atomic.Bool
	firstErr error
}

func (x *takeoverIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	data, err := x.Indexer.FetchNZB(ctx, r)
	if r.ID == "leader" && x.visible != nil {
		x.firstErr = err
		x.visible.Store(true)
	}
	return data, err
}

func TestKeepSentHash(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		delayed, cluster, crash bool
	}{
		{"local", false, false, false}, {"delayed", true, false, false}, {"cluster", false, true, false}, {"crash", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts debrid.Options
			if tc.cluster {
				opts.DB = store.OpenTest(t)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			committed, ended := make(chan struct{}), make(chan struct{})
			remoteReply := make(chan struct{})
			var posts atomic.Int32
			var visible, selected atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/torrents/addMagnet":
					if err := r.ParseForm(); err != nil || !strings.Contains(r.PostForm.Get("magnet"), hashTop) {
						t.Error("invalid add", err)
					}
					if posts.Add(1) != 1 {
						http.Error(w, "duplicate", 500)
						return
					}
					visible.Store(!tc.delayed)
					close(committed)
					select {
					case <-remoteReply:
						w.WriteHeader(http.StatusCreated)
						fmt.Fprint(w, `{"id":"kept"}`)
					case <-r.Context().Done():
						close(ended)
					case <-ctx.Done():
					}
				case "/torrents":
					if tc.cluster && !tc.crash && visible.Load() {
						// The second node's initial listing misses. Only its
						// reconciliation after claim takeover sees the item.
						var holder string
						if err := opts.DB.QueryRowContext(r.Context(), `SELECT claimed_by FROM debrid_torrents WHERE provider_id='rd' AND info_hash=?`, hashTop).Scan(&holder); err != nil {
							t.Error(err)
						}
						if strings.HasPrefix(holder, "sent/keep/") {
							fmt.Fprint(w, "[]")
							return
						}
					}
					if !visible.Load() {
						fmt.Fprint(w, "[]")
						return
					}
					fmt.Fprintf(w, `[{"id":"kept","hash":"%s","status":"waiting_files_selection"}]`, hashTop)
				case "/torrents/info/kept":
					status, sel, links := "waiting_files_selection", 0, "[]"
					if selected.Load() {
						status, sel, links = "downloaded", 1, `["https://rd.example/d/video"]`
					}
					fmt.Fprintf(w, `{"id":"kept","hash":"%s","status":"%s","files":[{"id":1,"path":"/notes.txt","bytes":123},{"id":2,"path":"/The.Signal.1999.1080p.mkv","bytes":4000000000,"selected":%d}],"links":%s}`, hashTop, status, sel, links)
				case "/torrents/selectFiles/kept":
					if r.FormValue("files") != "2" {
						t.Errorf("Play selected %q", r.FormValue("files"))
					}
					selected.Store(true)
					w.WriteHeader(204)
				case "/unrestrict/link":
					fmt.Fprint(w, `{"download":"https://cdn.example/video","filesize":4000000000}`)
				default:
					t.Error("unexpected endpoint", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			cfg := testCfg()
			cfg.Debrid = config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "fixture", Enabled: true}}}
			opts.ProviderOptions = debrid.ProviderOptions{BaseURL: srv.URL, RealDebridAddSpacing: time.Millisecond, PollInterval: time.Millisecond}
			hub := clusterbus.NewHub()
			makeService := func(name string) *debrid.Service {
				svc := debrid.NewService(cfg.Debrid, opts)
				if tc.cluster {
					svc.SetCluster(hub.Node(name))
				}
				t.Cleanup(func() { svc.SetCluster(nil); svc.Close() })
				return svc
			}
			svc := makeService("first")
			top := rel("leader", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TOP", 4000)
			top.InfoHash, top.Protocol, top.NZBURL = hashTop, core.ProtocolTorrent, ""
			leader, stop := context.WithCancel(ctx)
			defer stop()
			if err := svc.SetKeepAdds(true, config.DebridRealDebrid); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := svc.AcquireForKeep(leader, "rd", debrid.KeepAdd{Purpose: debrid.KeepPurposeNew, Release: top,
					Authorize: func(context.Context, debrid.KeepDispatch) error { return nil }, AuthorizeSelect: func(context.Context, debrid.KeepSelection) error { return nil }})
				done <- err
			}()
			select {
			case <-committed:
			case err := <-done:
				t.Fatal("no dispatch", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			playSvc := svc
			if tc.crash {
				// The lease is stale, but the dispatch still needs reconciliation.
				if _, err := opts.DB.ExecContext(ctx, `UPDATE debrid_torrents SET claimed_by='sent/keep/dead/old', claimed_at=? WHERE provider_id='rd' AND info_hash=?`, time.Now().Add(-150*time.Second).Unix(), hashTop); err != nil {
					t.Fatal(err)
				}
				stop()
				<-done
			}
			if tc.cluster {
				playSvc = makeService("second")
			}
			play := core.WithExplicitPlay(ctx)
			idx := &takeoverIndexer{Indexer: debrid.NewIndexer(&fakeIndexer{releases: []core.Release{top}}, playSvc)}
			s := New(idx, fakeHealth{}, nil, cfg, Options{})
			defer s.Close()
			var data []byte
			if tc.delayed {
				idx.visible = &visible
				fallback := top
				fallback.ID, fallback.GUID = "fallback", "fallback"
				group := groupRepostCandidates([]candidate{{rel: top}, {rel: fallback}})
				if len(group) != 1 || len(group[0].fallbacks) != 1 {
					t.Fatal("fixture did not form a repost group")
				}
				v := s.runValidation(play, group[0], 0, true)
				if errors.Is(idx.firstErr, core.ErrPreparing) || !errors.Is(idx.firstErr, core.ErrSourceUnavailable) || v.err != nil || v.promoted == nil || v.promoted.rel.ID != "fallback" {
					t.Fatalf("first=%v fallback=%v promoted=%v", idx.firstErr, v.err, v.promoted != nil)
				}
				data = v.nzb
			} else {
				got, err := s.Resolve(play, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
				if err != nil {
					t.Fatal("resolve", err)
				}
				data = got.NZB
			}
			if tc.cluster && !tc.crash {
				// A remote takeover fences the sender but cannot cancel
				// its transport. Return its answer after Play has completed.
				select {
				case <-ended:
					t.Fatal("remote sender ended before its reply")
				default:
				}
				close(remoteReply)
			}
			if !tc.crash {
				select {
				case err := <-done:
					if !errors.Is(err, core.ErrBudgetExhausted) {
						t.Error("Keep did not yield", err)
					}
				case <-ctx.Done():
					t.Fatal("Keep remained blocked")
				}
			}
			if !tc.cluster || tc.crash {
				select {
				case <-ended:
				case <-ctx.Done():
					t.Fatal("transport did not see cancellation")
				}
			}
			check := func(data []byte) {
				p, err := debrid.DecodePayload(data)
				if err != nil || p.TorrentID != "kept" || p.FileID != "2" || !selected.Load() {
					t.Fatal("missing adopted file", p.TorrentID, p.FileID, err)
				}
			}
			check(data)
			top.ID = "retry"
			data, err := playSvc.Acquire(play, top)
			if err != nil {
				t.Fatal(err)
			}
			check(data)
			if posts.Load() != 1 {
				t.Fatalf("sent %d adds", posts.Load())
			}
		})
	}
}

// Detached title warming runs without the originating lane. A Keep
// lookup must not enqueue work there for a later Play to join.
func TestKeepTitleWarm(t *testing.T) {
	for _, mark := range []func(context.Context) context.Context{core.WithKeepAdd, core.WithKeptBackground} {
		keep := mark(t.Context())
		if releaseTitleWarmAllowed(keep, core.ResolveRequest{}) {
			t.Error("Keep can start a shared title warmup")
		}
		if !releaseTitleWarmAllowed(core.WithExplicitPlay(keep), core.ResolveRequest{}) {
			t.Error("explicit Play lost title warming")
		}
	}
}
