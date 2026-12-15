package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestBackgroundWarmRunsAtLowPriorityAndForegroundFindRecovers(t *testing.T) {
	t.Run("paced warm yields to foreground slot", func(t *testing.T) {
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":42,"hash":"%s","statusCode":4}]}}`, testHash)
		}))
		defer srv.Close()

		p := newAllDebrid(testKey, fastOpts(srv.URL))
		_, release, err := p.pace.reserve(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		// Viewer detail context is foreground, but background warming must still
		// run at low pacer priority so it yields while foreground work holds a slot.
		detailCtx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeDetail)
		if id := p.findBackground(detailCtx, ""); id != "" {
			t.Fatalf("cold warm returned %q", id)
		}
		// Wait for the spawned warm flight to finish (if still registered).
		p.list.mu.Lock()
		f := p.list.flight
		p.list.mu.Unlock()
		if f != nil {
			<-f.done
		}
		if calls.Load() != 0 {
			t.Fatalf("background warm sent %d requests while foreground held pacer slot", calls.Load())
		}
	})

	t.Run("foreground find recovers when joined background warm fails", func(t *testing.T) {
		var lc listCache
		now := time.Unix(1700000000, 0)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int64
		load := func(ctx context.Context) (map[string]string, error) {
			n := calls.Add(1)
			if n == 1 {
				if !lowPriority(ctx) {
					t.Errorf("background warm ran without lowPriority(ctx)")
				}
				close(started)
				<-release
				return nil, core.ErrBudgetExhausted
			}
			if lowPriority(ctx) {
				t.Errorf("foreground retry unexpectedly ran with lowPriority(ctx)")
			}
			return map[string]string{strings.ToLower(testHash): "99"}, nil
		}

		lc.background(t.Context(), now, "", load)
		<-started

		got := make(chan string, 1)
		errs := make(chan error, 1)
		go func() {
			id, err := lc.find(t.Context(), now, testHash, load)
			got <- id
			errs <- err
		}()
		close(release)

		if err := <-errs; err != nil {
			t.Fatalf("foreground find failed after background yield: %v", err)
		}
		if id := <-got; id != "99" {
			t.Fatalf("foreground find id = %q, want 99", id)
		}
		if calls.Load() != 2 {
			t.Fatalf("load calls = %d, want 2", calls.Load())
		}
	})

	t.Run("auth and rate-limit failures back off background warming", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
			want time.Duration
		}{
			{"rate limited", ErrRateLimited, listTTL},
			{"auth failed", ErrAuth, authBackoff},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var lc listCache
				now := time.Unix(1700000000, 0)
				var calls atomic.Int64
				load := func(context.Context) (map[string]string, error) {
					calls.Add(1)
					return nil, tc.err
				}
				if _, err := lc.find(t.Context(), now, testHash, load); !errors.Is(err, tc.err) {
					t.Fatalf("find err = %v, want %v", err, tc.err)
				}
				lc.background(t.Context(), now.Add(tc.want-time.Second), "", load)
				lc.mu.Lock()
				f := lc.flight
				lc.mu.Unlock()
				if f != nil {
					<-f.done
				}
				if calls.Load() != 1 {
					t.Fatalf("background warmed before %v backoff elapsed (calls=%d)", tc.want, calls.Load())
				}
			})
		}
	})
}

func TestAllDebridEvictsStaleMagnetFromListCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		want   error
	}{
		{"gone", `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"gone"}}`, ErrGone},
		{"failed", `{"status":"success","data":{"magnets":{"id":42,"statusCode":7}}}`, core.ErrNotCached},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == "" {
					fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":42,"hash":"%s","statusCode":4}]}}`, testHash)
					return
				}
				if r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == "42" {
					fmt.Fprint(w, tc.status)
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			p := newAllDebrid(testKey, fastOpts(srv.URL))
			id, err := p.Find(t.Context(), testHash)
			if err != nil || id != "42" {
				t.Fatalf("Find = %q, %v; want 42", id, err)
			}
			req := acquireReq(true)
			req.TorrentID = "42"
			_, err = p.Acquire(t.Context(), req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Acquire err = %v, want %v", err, tc.want)
			}
			if cached := p.list.known(p.opts.Now(), testHash); cached != "" {
				t.Fatalf("stale magnet %q remained in listCache after %s", cached, tc.name)
			}
		})
	}
}

func TestFetchMetadataFailsOverOn429AcrossProviders(t *testing.T) {
	h := newHarness(t, 1<<20, "torbox", "realdebrid")
	h.cacheEverywhere(testHash)
	e := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: -1, BlockSize: testBlock})
	defer e.Close()

	var limitedCalls atomic.Int64
	cdn429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		limitedCalls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer cdn429.Close()

	ctx := t.Context()
	b, err := h.svc.Acquire(ctx, torrentRelease("probe-429"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(b)
	if err != nil || p.Provider != "torbox-0" {
		t.Fatalf("initial provider = %q, err = %v", p.Provider, err)
	}
	p.URL = cdn429.URL + "/watch"
	src, err := e.Open(ctx, "probe-429", p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	mr, ok := src.(core.MetadataReaderAt)
	if !ok {
		t.Fatal("debrid source does not implement core.MetadataReaderAt")
	}
	buf := make([]byte, 256)
	n, err := mr.ReadMetadataAtContext(core.WithReadOrigin(ctx, "playback.probe", "container headers"), buf, 0)
	if err != nil || n != len(buf) || !bytes.Equal(buf, h.media.data[:len(buf)]) {
		t.Fatalf("metadata probe failed instead of failing over on 429: n=%d err=%v", n, err)
	}
	if limitedCalls.Load() != 1 {
		t.Fatalf("429 CDN calls = %d, want 1", limitedCalls.Load())
	}
}
