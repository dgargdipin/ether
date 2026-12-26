package debrid

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAutomaticRemovalAuditRequiresConfirmation(t *testing.T) {
	for _, tc := range []struct {
		kind      string
		label     string
		status    int
		body      string
		confirmed bool
	}{
		{config.DebridRealDebrid, "confirmed", http.StatusNoContent, "", true},
		{config.DebridRealDebrid, "accepted only", http.StatusAccepted, "", false},
		{config.DebridRealDebrid, "already gone", http.StatusNotFound, `{"error":"unknown_ressource","error_code":7}`, false},
		{config.DebridTorrin, "confirmed", http.StatusOK, `{"status":"deleted"}`, true},
		{config.DebridTorrin, "ambiguous", http.StatusOK, `{"status":"pending"}`, false},
		{config.DebridAllDebrid, "confirmed", http.StatusOK, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`, true},
		{config.DebridAllDebrid, "ambiguous", http.StatusOK, `{"status":"success","data":{}}`, false},
	} {
		t.Run(tc.kind+"/"+tc.label, func(t *testing.T) {
			const id = "555"
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.kind == config.DebridAllDebrid && r.Method == http.MethodGet && r.URL.Path == "/v4.1/magnet/status" {
					fmt.Fprintf(w, `{"status":"success","data":{"magnets":{"id":555,"hash":%q,"statusCode":1}}}`, testHash)
					return
				}
				if r.Method != http.MethodDelete && !(tc.kind == config.DebridAllDebrid && r.Method == http.MethodPost && r.URL.Path == "/v4/magnet/delete") {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				calls.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			cfg := config.DebridProvider{ID: "fixture", Kind: tc.kind, Name: "Home " + testKey + " https://example.invalid/link", APIKey: testKey, Enabled: true}
			provider, err := NewProvider(cfg, fastOpts(srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			var entries bytes.Buffer
			scope := claimTestScope(store.OpenTest(t), tc.kind, true)
			scope.svc = &Service{cfg: removalOn, log: slog.New(slog.NewJSONHandler(&entries, nil))}
			scope.entry = newEntry(cfg, 1)
			a := scope.begin()
			ctx := core.WithExplicitPlay(t.Context())
			a.send(ctx)
			proof := proofStrong
			if tc.kind == config.DebridAllDebrid {
				proof = proofADFresh
				a.deferred = true
			}
			a.ack(claimAnswer{itemID: id, itemKind: itemTorrent, origin: originCreated, proof: proof})
			flushClaims(t, scope.w)
			_, err = removeProviderItem(ctx, a, reasonUncachedTrial, id, true, nil, provider.Remove)
			if calls.Load() != 1 || (err == nil) != tc.confirmed {
				t.Fatalf("delete calls %d, returned %v", calls.Load(), err)
			}
			got := entries.String()
			if !tc.confirmed {
				if got != "" {
					t.Fatalf("unconfirmed deletion was audited: %s", got)
				}
				return
			}
			for _, want := range []string{"automatic provider item removed", tc.kind, "Home", testHash, string(reasonUncachedTrial)} {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in audit record %s", want, got)
				}
			}
			if strings.Contains(got, testKey) || strings.Contains(got, "example.invalid") {
				t.Fatalf("audit record leaked an account secret or URL: %s", got)
			}
		})
	}
}

// The removal rule's last check runs where the delete request leaves:
// after the account's pacing, after any retry. A window that passes or a
// Play that takes the item up while the delete waits for its slot, or
// between a failed delete and its retry, keeps the item.
func TestRemovalLastCheckAtTheWire(t *testing.T) {
	kinds := []struct {
		kind, okBody string
		paced        bool // its requests wait for a pacing slot (TorBox's only check a cooldown)
		mk           func(url string) (Provider, *accountPacer)
	}{
		{config.DebridRealDebrid, ``, true, func(u string) (Provider, *accountPacer) { p := newRealDebrid(testKey, fastOpts(u)); return p, p.pace }},
		{config.DebridAllDebrid, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`, true, func(u string) (Provider, *accountPacer) {
			p := newAllDebrid(testKey, fastOpts(u))
			return p, p.pace
		}},
		{config.DebridTorBox, `{"success":true,"error":null,"detail":"ok","data":null}`, false, func(u string) (Provider, *accountPacer) {
			p := newTorBox(testKey, fastOpts(u))
			return p, p.api
		}},
		{config.DebridTorrin, `{"status":"deleted"}`, true, func(u string) (Provider, *accountPacer) { p := newTorrin(testKey, fastOpts(u)); return p, p.api }},
	}
	type env struct {
		scope  *claimScope
		svc    *Service
		offset *atomic.Int64
	}
	take := func(t *testing.T, e env) {
		if !e.svc.reusePlayTrial(core.WithExplicitPlay(context.Background()), Payload{Provider: e.scope.providerID, TorrentID: "555"}, false) {
			t.Error("Play refused the item")
		}
	}
	expire := func(_ *testing.T, e env) { e.offset.Store(int64(claimCleanupWindow + time.Second)) }
	for _, k := range kinds {
		for _, row := range []struct {
			name      string
			wait      bool                  // the account's request budget is spent: the delete waits for a slot
			during    func(*testing.T, env) // while it waits
			onRequest func(*testing.T, env) // inside the first delete, which then fails
			sent      int32                 // delete requests that reach the provider
		}{
			{"budget spent, nothing changes", true, nil, nil, 1},
			{"budget spent, the window passes during the wait", true, expire, nil, 0},
			{"budget spent, a Play takes the item up during the wait", true, take, nil, 0},
			{"a Play takes the item up before a retry", false, nil, take, 1},
		} {
			if row.wait && !k.paced {
				continue
			}
			t.Run(k.kind+"/"+row.name, func(t *testing.T) {
				var e env
				var sent atomic.Int32
				var once sync.Once
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						if k.kind == config.DebridAllDebrid && r.URL.Path == "/v4.1/magnet/status" {
							fmt.Fprintf(w, `{"status":"success","data":{"magnets":{"id":555,"hash":%q,"statusCode":1}}}`, testHash)
							return
						}
						http.NotFound(w, r)
						return
					}
					sent.Add(1)
					failed := false
					if row.onRequest != nil {
						once.Do(func() { row.onRequest(t, e); failed = true })
					}
					if failed {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if k.okBody == "" {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, k.okBody)
				}))
				defer srv.Close()
				prov, pacer := k.mk(srv.URL)
				db := store.OpenTest(t)
				e.offset = new(atomic.Int64)
				e.scope = claimTestScope(db, k.kind, true)
				e.scope.now = func() time.Time { return claimTestNow.Add(time.Duration(e.offset.Load())) }
				e.svc = &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
				e.scope.svc = e.svc
				ctx := core.WithExplicitPlay(t.Context())
				a := e.scope.begin()
				a.send(ctx)
				proof := proofStrong
				if k.kind == config.DebridAllDebrid {
					proof = proofADFresh
					a.deferred = true
				}
				a.ack(claimAnswer{itemID: "555", itemKind: itemTorrent, origin: originCreated, proof: proof})
				a.noteTrial(reasonUncachedTrial)
				flushClaims(t, e.scope.w)
				// The pacer's clock is fake and its wait for a slot is the
				// test's: the delete waits until the test lets it go.
				var waited chan struct{}
				resume := make(chan struct{})
				if row.wait {
					// From the real time now, so a request deadline (real,
					// and only later) stays after the slot; it never moves
					// unless the test resumes the wait.
					var adv atomic.Int64
					base := time.Now()
					waited = make(chan struct{})
					var once sync.Once
					pacer.mu.Lock()
					pacer.now = func() time.Time { return base.Add(time.Duration(adv.Load())) }
					pacer.wait = func(ctx context.Context, d time.Duration) error {
						once.Do(func() { close(waited) })
						select {
						case <-resume:
						case <-ctx.Done():
							return ctx.Err()
						}
						adv.Add(int64(d))
						return nil
					}
					start := base.Add(-time.Minute + 800*time.Millisecond)
					for range 120 {
						pacer.other = append(pacer.other, start)
					}
					pacer.mu.Unlock()
				}
				done := make(chan struct{})
				var snap removalSnapshot
				go func() {
					defer close(done)
					snap, _ = removeProviderItem(ctx, a, reasonUncachedTrial, "555", true, nil, prov.Remove)
				}()
				if row.wait {
					select {
					case <-done:
						t.Fatal("the delete did not wait for a slot")
					case <-waited:
					}
					if row.during != nil {
						row.during(t, e)
					}
					close(resume)
				}
				<-done
				if got := sent.Load(); got != row.sent {
					t.Fatalf("delete requests %d, want %d", got, row.sent)
				}
				if row.sent == 0 && snap.key.Veto != vetoRule {
					t.Fatalf("veto %q, want %q: a delete not sent is kept", snap.key.Veto, vetoRule)
				}
			})
		}
	}
}
