package remote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/remotetest"
)

// A remote search-time cache-hint ask is told its deadline to the
// millisecond, in the URL plugin's header and in the tunnel's header and
// request frame (the sidecar's context deadline); every other call keeps
// whole seconds. The advertised deadline is never later than the real one.
func TestCacheHintSearchRemoteDeadlineMilliseconds(t *testing.T) {
	var mu sync.Mutex
	var gotHeader string
	var gotFrame time.Time
	record := func(header string, frame time.Time) {
		mu.Lock()
		gotHeader, gotFrame = header, frame
		mu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r.Header.Get(HeaderDeadline), time.Time{})
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	urlClient, err := NewURLClient(URLOptions{Base: "http://addon.example.test", Guard: publicGuard(t, srv)})
	if err != nil {
		t.Fatal(err)
	}
	defer urlClient.Close()

	tunnel := NewTunnelServer(TunnelOptions{Auth: remotetest.Credentials{"cred-alpha": "org.example.alpha"}})
	defer tunnel.Close()
	mux := http.NewServeMux()
	mux.Handle("GET "+TunnelPath, tunnel.Handler())
	tsrv := httptest.NewServer(mux)
	defer tsrv.Close()
	sidecar, err := NewTunnelClient(TunnelClientOptions{URL: tsrv.URL + TunnelPath, Credential: "cred-alpha", Plugin: "org.example.alpha",
		Handler: func(ctx context.Context, req Request) (Response, error) {
			dl, _ := ctx.Deadline()
			record(firstHeader(req.Headers, HeaderDeadline), dl)
			return Response{Status: http.StatusOK, Body: []byte(`{}`)}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	sctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- sidecar.ServeOnce(sctx) }()
	defer func() { stop(); <-served }()
	waitConnected(t, tunnel, "org.example.alpha")

	runtimes := []struct {
		name   string
		rt     Runtime
		tunnel bool
	}{{"url", urlClient, false}, {"tunnel", tunnel.RuntimeFor("org.example.alpha"), true}}
	for _, r := range runtimes {
		for _, tc := range []struct {
			req    plugins.Request
			millis bool
		}{
			{plugins.Request{Method: "POST", Path: "/ether/debrid/hints", Body: []byte(`{}`), CacheHintSearch: true}, true},
			{plugins.Request{Method: "POST", Path: "/ether/debrid/hints", Body: []byte(`{}`), CacheHintPlay: true}, false},
			{plugins.Request{Method: "GET", Path: "/ether/test"}, false},
		} {
			// A deadline at .345 s past a whole second.
			deadline := time.Now().Truncate(time.Second).Add(3*time.Second + 345*time.Millisecond)
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			_, err := (&contractRuntime{inner: r.rt, plugin: "org.example.alpha"}).Call(ctx, tc.req)
			cancel()
			if err != nil {
				t.Fatalf("%s %s: %v", r.name, tc.req.Path, err)
			}
			mu.Lock()
			header, frame := gotHeader, gotFrame
			mu.Unlock()
			at, err := time.Parse(time.RFC3339, header)
			if err != nil {
				t.Fatalf("%s %s: X-Ether-Deadline %q: %v", r.name, tc.req.Path, header, err)
			}
			if at.After(deadline) {
				t.Fatalf("%s %s: X-Ether-Deadline %q is later than the real deadline %s", r.name, tc.req.Path, header, deadline.Format(time.RFC3339Nano))
			}
			if !tc.millis {
				if strings.Contains(header, ".") || !at.Equal(deadline.Truncate(time.Second)) {
					t.Fatalf("%s %s (search %v): X-Ether-Deadline = %q, want whole seconds", r.name, tc.req.Path, tc.req.CacheHintSearch, header)
				}
				continue
			}
			if deadline.Sub(at) > 5*time.Millisecond || !strings.HasSuffix(header, ".345Z") {
				t.Fatalf("%s search ask: X-Ether-Deadline = %q (%v early), want within 5 ms of %s", r.name, header, deadline.Sub(at), deadline.UTC().Format(time.RFC3339Nano))
			}
			if r.tunnel && (frame.After(deadline) || deadline.Sub(frame) > 5*time.Millisecond) {
				t.Fatalf("tunnel search ask: frame deadline %s (%v early), want within 5 ms of %s", frame.Format(time.RFC3339Nano), deadline.Sub(frame), deadline.Format(time.RFC3339Nano))
			}
		}
	}
}
