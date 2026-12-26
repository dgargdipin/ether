package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The two protocols must compose: viewer retries remain bounded while the
// host's single remote read outlives any individual guest invocation.
func TestPendingHashContracts(t *testing.T) {
	t.Run("pending retry and job wake", func(t *testing.T) {
		env := newTestEnv(t)
		rec := env.installHello(t, "1.0.0")
		var calls atomic.Int32
		path := "/ether/v1/kinds/recording/resolve"
		env.fake.routes[path] = func(req Request) (Response, error) {
			if calls.Add(1) == 1 {
				return Response{Status: 200, Body: json.RawMessage(`{"pending":true,"retryInMs":0}`)}, nil
			}
			return Response{Status: 200, Body: json.RawMessage(`{"sources":[{"pattern":"http"}]}`)}, nil
		}
		resp, err := env.m.Call(context.Background(), rec.ID, Request{Path: path, Method: "POST", Body: json.RawMessage(`{"item":{"id":"one"}}`)})
		if err != nil || calls.Load() != 2 || resp.Status != 200 {
			t.Fatalf("retry: %s %v calls=%d", resp.Body, err, calls.Load())
		}
		var complete atomic.Bool
		env.fake.routes[path] = func(req Request) (Response, error) {
			if !complete.Load() {
				return Response{Status: 200, Body: json.RawMessage(`{"pending":true,"retryInMs":5000,"job":"/ether/job/resolve"}`)}, nil
			}
			return Response{Status: 200, Body: json.RawMessage(`{"sources":[{}]}`)}, nil
		}
		env.fake.routes["/ether/job/resolve"] = func(req Request) (Response, error) {
			var body struct {
				Item struct {
					ExternalID string `json:"id"`
				} `json:"item"`
			}
			if json.Unmarshal(req.Body, &body) != nil || body.Item.ExternalID != "one" {
				return Response{}, fmt.Errorf("lost item request: %s", req.Body)
			}
			complete.Store(true)
			return Response{Status: 200, Body: json.RawMessage(`{"done":true}`)}, nil
		}
		defer env.m.cancelActionJobs(rec.ID)
		resp, err = env.m.Call(context.Background(), rec.ID, Request{Path: path, Method: "POST", Body: json.RawMessage(`{"item":{"id":"one"}}`)})
		if err != nil || resp.Status != 200 {
			t.Fatalf("job did not wake resolver: %s %v", resp.Body, err)
		}
	})
	t.Run("total viewer budget", func(t *testing.T) {
		if os.Getenv("ETHER_TEST_POSTGRES") != "" {
			t.Skip("synctest bubbles cannot own PostgreSQL connections; the budget is store-independent")
		}
		env := newTestEnv(t)
		rec := env.installHello(t, "1.0.0")
		path := "/ether/v1/kinds/recording/match"
		var calls atomic.Int32
		env.fake.routes[path] = func(req Request) (Response, error) {
			calls.Add(1)
			d, err := time.Parse(time.RFC3339, req.Headers["X-Ether-Deadline"])
			if err != nil || time.Until(d) > 5*time.Second {
				return Response{}, fmt.Errorf("individual call exceeds five seconds")
			}
			return Response{Status: 200, Body: json.RawMessage(`{"pending":true,"retryInMs":999999}`)}, nil
		}
		// The 25 s budget runs on the bubble's clock: same retries and
		// deadlines, no real wait.
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			resp, err := env.m.Call(context.Background(), rec.ID, Request{Path: path, Method: "POST", Body: json.RawMessage(`{"item":{"id":"one"}}`)})
			if err != nil || resp.Status != 202 || calls.Load() > 6 {
				t.Fatalf("budget: status=%d err=%v calls=%d", resp.Status, err, calls.Load())
			}
			if took := time.Since(start); took != ResolverTotal {
				t.Fatalf("budget ended after %v, want %v", took, ResolverTotal)
			}
		})
		health, err := env.m.store.health(context.Background(), rec.ID)
		if err != nil || health.Status == "error" {
			t.Fatalf("pending health: %+v %v", health, err)
		}
	})
	t.Run("hash dedup cache and validators", func(t *testing.T) {
		env := newTestEnv(t)
		rec := env.installHello(t, "1.0.0")
		var reads atomic.Int32
		release := make(chan struct{})
		started := make(chan struct{}, 1)
		const payload = "remote bytes"
		env.m.client = &http.Client{Transport: dataRoundTripper(func(r *http.Request) (*http.Response, error) {
			reads.Add(1)
			resp := &http.Response{
				StatusCode: http.StatusNotModified,
				Header:     http.Header{"Etag": []string{`"v1"`}},
				Body:       http.NoBody,
				Request:    r,
			}
			if r.Header.Get("If-None-Match") == `"v1"` {
				return resp, nil
			}
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			resp.StatusCode = http.StatusOK
			resp.ContentLength = int64(len(payload))
			resp.Body = io.NopCloser(strings.NewReader(payload))
			return resp, nil
		})}
		rec.Manifest.Ether.Permissions.Network = []string{"example.org"}
		rec.ManifestRaw, _ = json.Marshal(rec.Manifest)
		if err := env.m.store.upsert(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
		h := env.m.HostFor(rec.ID).(*host)
		defer func() {
			env.m.cancelRemoteHashes(rec.ID)
			if w := hashWorkForTest(h); w != nil {
				<-w.done
			}
		}()
		req := HashRequest{URL: "https://example.org/file", Algo: "sha256"}
		out, err := h.HTTPHash(context.Background(), req)
		if err != nil || !out.Pending || out.RetryInMS < 250 {
			t.Fatalf("first answer: %+v %v", out, err)
		}
		w := hashWorkForTest(h)
		if w == nil {
			t.Fatal("pending hash did not register a worker")
		}
		select {
		case <-started:
		case <-w.done:
			t.Fatalf("hash exited before the response was released: %v", w.err)
		}
		for range 10 {
			out, err = h.HTTPHash(context.Background(), req)
			if err != nil || !out.Pending {
				t.Fatalf("duplicate: %+v %v", out, err)
			}
		}
		close(release)
		waitForHashWork(t, h)
		req.Algo = "md5"
		out, err = h.HTTPHash(context.Background(), req)
		if err != nil || out.Pending || out.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(payload))) || out.MD5 == "" || reads.Load() != 1 {
			t.Fatalf("cache: %+v %v reads=%d", out, err, reads.Load())
		}
		if _, err = env.m.store.db.Exec(`UPDATE plugins_remote_hashes SET checked=0`); err != nil {
			t.Fatal(err)
		}
		out, err = h.HTTPHash(context.Background(), req)
		if err != nil || !out.Pending {
			t.Fatalf("revalidation: %+v %v", out, err)
		}
		waitForHashWork(t, h)
		out, err = h.HTTPHash(context.Background(), req)
		if err != nil || out.Pending || reads.Load() != 2 {
			t.Fatalf("validator cache: %+v %v reads=%d", out, err, reads.Load())
		}
	})
}

func hashWorkForTest(h *host) *remoteHashWork {
	h.m.remoteHashMu.Lock()
	defer h.m.remoteHashMu.Unlock()
	return h.m.remoteHashes[h.plugin]
}

func waitForHashWork(t *testing.T, h *host) {
	t.Helper()
	w := hashWorkForTest(h)
	if w == nil {
		t.Fatal("pending hash did not register a worker")
	}
	<-w.done
	if w.err != nil {
		t.Fatalf("hash worker failed: %v", w.err)
	}
}
