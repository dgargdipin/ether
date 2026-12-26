package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestCachedPlaybackProviderFailuresLeaveOtherAccountsUsable(t *testing.T) {
	for _, kind := range []string{config.DebridEasyDebrid, config.DebridDebrider} {
		for _, fault := range []string{"wrong key", "expired", "outage", "throttled", "partial", "response drift", "missing movie", "timeout", "busy"} {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				var reads, downloads atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/cache/check":
						fmt.Fprintf(w, `{"status":"success","response":[%t]}`, r.URL.Query().Get("items[]") != strings.Repeat("ef", 20))
						return
					case "/transfer/directdl":
						fmt.Fprint(w, `{"status":"success","content":[{"path":"Movie.mkv","size":4096,"link":"https://pm.example/Movie.mkv"}]}`)
						return
					case "/transfer/create":
						downloads.Add(1)
						fmt.Fprint(w, `{"status":"success","id":"pm-queued"}`)
						return
					case easyDebridUser, debriderAccount:
						if fault == "wrong key" {
							w.WriteHeader(http.StatusUnauthorized)
						} else if kind == config.DebridEasyDebrid {
							fmt.Fprint(w, `{"id":"2468","paid_until":"2025-12-01"}`)
						} else {
							fmt.Fprint(w, `{"id":"2468","subscription":{"status":"canceled"}}`)
						}
						return
					case easyDebridLookup, easyDebridLookupDetails, debriderLookup:
						reads.Add(1)
					default:
						t.Errorf("forbidden or unknown provider operation: %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
						return
					}

					switch fault {
					case "wrong key":
						w.WriteHeader(http.StatusUnauthorized)
					case "expired":
						w.WriteHeader(http.StatusForbidden)
					case "outage":
						w.WriteHeader(http.StatusServiceUnavailable)
					case "throttled":
						w.Header().Set("Retry-After", "90")
						w.WriteHeader(http.StatusTooManyRequests)
					case "partial":
						w.WriteHeader(http.StatusPartialContent)
						fmt.Fprint(w, `{"cached":[false],"result":[{"cached":false}]}`)
					case "response drift":
						fmt.Fprint(w, `{"result":[{"cached":"yes","files":"unknown"}]}`)
					case "missing movie":
						if r.URL.Path == debriderLookup {
							_ = json.NewEncoder(w).Encode(map[string]any{"result": []any{debriderFixtureResult(testHash, "readme.txt")}})
						} else if r.URL.Path == easyDebridLookupDetails {
							fmt.Fprint(w, `{"result":[{"cached":true,"files":[{"name":"readme.txt","size":4096}]}]}`)
						} else {
							fmt.Fprint(w, `{"cached":[true]}`)
						}
					default:
						t.Errorf("unexpected wire request during %s", fault)
					}
				}))
				defer srv.Close()
				pc := config.DebridProvider{ID: "cached", Kind: kind, APIKey: testKey, Enabled: true}
				pm := config.DebridProvider{ID: "healthy", Kind: config.DebridPremiumize, APIKey: testKey, Enabled: true, Priority: 1}
				opts := fastOpts(srv.URL)
				opts.Now = func() time.Time { return time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC) }
				if fault == "timeout" {
					opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						switch r.URL.Path {
						case easyDebridLookup, easyDebridLookupDetails, easyDebridGenerate, debriderLookup:
							reads.Add(1)
							<-r.Context().Done()
							return nil, r.Context().Err()
						default:
							return http.DefaultTransport.RoundTrip(r)
						}
					})}
				}
				svc := NewService(config.Debrid{Providers: []config.DebridProvider{pc, pm}}, Options{ProviderOptions: opts, Now: opts.Now})
				t.Cleanup(svc.Close)
				if fault == "wrong key" || fault == "expired" {
					err := svc.Test(t.Context(), pc)
					want := "no active premium subscription"
					if fault == "wrong key" {
						want = "rejected the API key"
					}
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("account test = %v, want %q", err, want)
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				if fault == "busy" {
					sem := svc.active()[0].sem
					for range sem.size() {
						if !sem.tryAcquire(0) {
							t.Fatal("could not occupy account slot")
						}
						defer sem.release()
					}
					ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
				}
				rel := core.Release{ID: "fallback", Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Movie.mkv"}
				raw, err := svc.Acquire(core.WithExplicitPlay(ctx), rel)
				if err != nil {
					t.Fatalf("healthy account did not play: %v", err)
				}
				p, err := DecodePayload(raw)
				if err != nil || p.Provider != pm.ID || p.Path != "Movie.mkv" || downloads.Load() != 0 {
					t.Fatalf("expected the healthy provider's cached file: %+v %v", p, err)
				}
				if fault != "busy" && reads.Load() == 0 {
					t.Fatal("Play skipped the failing account before exercising its response")
				}
				cacheCtx, cancelCache := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancelCache()
				if fault == "busy" {
					cacheCtx = core.WithBackgroundBudget(cacheCtx, func(context.Context, string, string, int64) error { return nil })
				}
				// Probe a different hash so the healthy provider has to answer again.
				other := strings.Repeat("cd", 20)
				hits, _ := svc.CheckCachedBy(cacheCtx, []string{other})
				if !hasTestProvider(hits[other], pm.ID) {
					t.Fatalf("failed account masked healthy cache evidence: %v", hits)
				}
				if fault == "throttled" {
					// The cache-only account's cooldown never reaches a download
					// attempt on another account, even when they share key text.
					rel.ID = "queue-fallback"
					rel.InfoHash = strings.Repeat("ef", 20)
					if _, err := svc.QueueDownload(t.Context(), rel); !errors.Is(err, core.ErrDownloadQueued) || downloads.Load() != 1 {
						t.Fatalf("healthy account could not queue: %v, %d adds", err, downloads.Load())
					}
				}
				if fault == "timeout" {
					// An active or persisted link from the failed provider
					// can also move to the healthy account.
					p.Provider, p.Kind = pc.ID, pc.Kind
					renewCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
					defer stop()
					if got, err := svc.Refresh(renewCtx, p, true); err != nil || got.Provider != pm.ID {
						t.Fatalf("healthy account could not renew: %v", err)
					}
				}
			})
		}
	}
}

func hasTestProvider(refs []core.DebridServiceRef, id string) bool {
	for _, ref := range refs {
		if ref.ID == id {
			return true
		}
	}
	return false
}
