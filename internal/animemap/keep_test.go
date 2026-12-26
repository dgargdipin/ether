package animemap

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type mapTransport func(*http.Request) (*http.Response, error)

func (f mapTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKeepAnimeLane(t *testing.T) {
	for _, mode := range []string{"blocked", "failure", "partial", "published", "interval"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var hits atomic.Int32
				gate := make(chan struct{})
				now := time.Unix(1800000000, 0)
				opts := Options{URL: "https://map.invalid/primary", CacheDir: dir, Now: func() time.Time { return now }, TTL: 24 * time.Hour}
				if mode == "partial" {
					opts.AnimeListsURL = "https://map.invalid/other"
				}
				opts.Client = &http.Client{Transport: mapTransport(func(r *http.Request) (*http.Response, error) {
					status := 200
					if r.URL.Path == "/other" {
						status = 503
					} else if hits.Add(1) == 1 {
						switch mode {
						case "blocked":
							<-gate
							status = 503
						case "failure", "interval":
							status = 503
						}
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(fixture))}, nil
				})}
				s := New(opts)
				keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
				req := ep(1000, 3, 14, 14)
				lookup := func(ctx context.Context) bool {
					m, ok, err := s.LookupCour(ctx, req)
					return ok && err == nil && m.Episode == 2
				}
				if mode == "blocked" {
					go lookup(keep)
					synctest.Wait()
					if hits.Load() == 0 {
						t.Fatal("refresh never started")
					}
					done := false
					go func() { done = lookup(play) }()
					synctest.Wait()
					if !done {
						t.Error("play waited for Keep")
					}
					close(gate)
					synctest.Wait()
					if !lookup(play) {
						t.Error("lost Play map")
					}
					return
				}
				ok := lookup(keep)
				if mode == "published" {
					before := hits.Load()
					if !ok || !lookup(play) || hits.Load() != before {
						t.Error("complete answer not shared")
					}
					saved := New(opts)
					saved.WarmTitleCache()
					if saved.idx.Load() == nil {
						t.Fatal("no durable map")
					}
					return
				}
				if _, err := os.Stat(s.cacheFilePath()); ok || s.idx.Load() != nil || !os.IsNotExist(err) {
					t.Fatal("partial publication")
				}
				if mode == "interval" {
					before := hits.Load()
					now = now.Add(failureBackoff - time.Nanosecond)
					if lookup(keep) || hits.Load() != before {
						t.Error("early Keep retry")
					}
					now = now.Add(time.Nanosecond)
					if !lookup(keep) {
						t.Error("no Keep retry")
					}
				} else if !lookup(play) {
					t.Error("Play inherited failure")
				}
			})
		})
	}
}

func TestKeepMapLifetime(t *testing.T) {
	for _, mode := range []string{"caller deadline", "caller cancelled", "fetch timeout", "disk"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var hits atomic.Int32
				release := make(chan struct{})
				opts := Options{URL: "https://map.invalid/primary", CacheDir: dir, Timeout: 90 * time.Second}
				opts.Client = &http.Client{Transport: mapTransport(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fixture))}, nil
				})}
				req := ep(1000, 3, 14, 14)
				keep := core.WithKeptBackground(t.Context())
				if mode == "disk" {
					close(release)
					if _, ok, err := New(opts).LookupCour(t.Context(), req); !ok || err != nil {
						t.Fatal(err)
					}
					before := hits.Load()
					s := New(opts)
					if _, ok, err := s.LookupCour(keep, req); !ok || err != nil || hits.Load() != before {
						t.Fatal("ignored disk snapshot", err)
					}
					published := s.idx.Load()
					if id, n, ok, err := s.Lookup(keep, ep(2000, 21, 180, 1071), Kitsu); err != nil || !ok || id != 12 || n != 1071 || published == nil || published != s.idx.Load() || hits.Load() != before {
						t.Fatal("second title did not reuse map", id, n, ok, err)
					}
					return
				}
				s := New(opts)
				ctx, cancel := context.WithTimeout(keep, 30*time.Second)
				defer cancel()
				result := make(chan error, 1)
				go func() {
					m, ok, err := s.LookupCour(ctx, req)
					if ok || m != (core.CourMapping{}) {
						t.Error("cancelled caller received mapping", m)
					}
					result <- err
				}()
				synctest.Wait()
				if hits.Load() == 0 {
					t.Fatal("refresh never started")
				}
				if mode == "caller cancelled" {
					cancel()
				} else {
					time.Sleep(40 * time.Second)
				}
				synctest.Wait()
				if err := <-result; err != ctx.Err() || err == nil {
					t.Fatal("caller error", err, ctx.Err())
				}
				if mode == "fetch timeout" {
					time.Sleep(opts.Timeout)
					synctest.Wait()
					before := hits.Load()
					close(release)
					if _, ok, err := s.LookupCour(keep, req); ok || !errors.Is(err, ErrUnavailable) || hits.Load() != before {
						t.Fatal("own timeout must consume the interval")
					}
					return
				}
				close(release)
				synctest.Wait()
				if _, ok, err := s.LookupCour(keep, req); !ok || err != nil {
					t.Fatal("caller stopped refresh and charged interval", err)
				}
			})
		})
	}
}

func TestKeepMapRecovery(t *testing.T) {
	for _, mode := range []string{"partial memory", "partial disk", "discarded", "expired disk"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			var failed atomic.Bool
			var hits atomic.Int32
			opts := Options{URL: "https://map.invalid/main", CacheDir: t.TempDir(), Now: func() time.Time { return now }}
			if strings.HasPrefix(mode, "partial") {
				opts.AnimeListsURL = "https://map.invalid/xml"
			}
			opts.Client = &http.Client{Transport: mapTransport(func(r *http.Request) (*http.Response, error) {
				hits.Add(1)
				body, status := fixture, 200
				if r.URL.Path == "/xml" {
					body = `<anime-list><anime anidbid="901" tvdbid="19000" defaulttvdbseason="1" tmdbtv="9000" tmdbseason="1"><name>New Show</name></anime></anime-list>`
					if failed.Load() {
						status = 503
					}
				} else if mode == "expired disk" && failed.Load() {
					status = 503
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
			s := New(opts)
			req := ep(1000, 1, 1, 1)
			lookup := func(ctx context.Context) {
				t.Helper()
				id, n, ok, err := s.Lookup(ctx, req, AniList)
				if err != nil || !ok || id != 301 || n != 1 {
					t.Fatalf("primary mapping = %d %d %t %v", id, n, ok, err)
				}
			}
			switch mode {
			case "discarded":
				s.loading = make(chan struct{})
				lookup(keep)
				if s.idx.Load() != nil {
					t.Fatal("published ahead of Play")
				}
				close(s.loading)
				s.loading = nil
			case "expired disk":
				lookup(play)
				now = now.Add(defaultTTL)
				s = New(opts)
				failed.Store(true)
				lookup(keep)
				if _, _, ok, err := s.Lookup(keep, ep(9999, 1, 1, 1), AniList); ok || !errors.Is(err, ErrUnavailable) {
					t.Fatal("stale miss", ok, err)
				}
				failed.Store(false)
				now = now.Add(defaultTTL)
				if _, _, ok, err := s.Lookup(keep, ep(9999, 1, 1, 1), AniList); ok || err != nil {
					t.Fatal("current miss", ok, err)
				}
			default:
				failed.Store(true)
				lookup(play)
				if mode == "partial disk" {
					s = New(opts)
				}
				missing := ep(9000, 1, 1, 1)
				if _, _, ok, err := s.Lookup(keep, missing, AniDB); ok || !errors.Is(err, ErrUnavailable) {
					t.Fatal("partial map proved absence", ok, err)
				}
				failed.Store(false)
				now = now.Add(defaultTTL)
				id, n, ok, err := s.Lookup(keep, missing, AniDB)
				if err != nil || !ok || id != 901 || n != 1 {
					t.Fatalf("recovered mapping = %d %d %t %v", id, n, ok, err)
				}
			}
			lookup(keep)
			before := hits.Load()
			lookup(keep)
			lookup(play)
			if hits.Load() != before {
				t.Error("repeated a successful refresh")
			}
		})
	}
}
