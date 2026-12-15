package remote

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/plugins"
)

type captureRuntime struct {
	onCall   func(context.Context, Request) (Response, error)
	onStream func(context.Context, Request) (*StreamResponse, error)
}

func (c *captureRuntime) Call(ctx context.Context, req Request) (Response, error) {
	if c.onCall != nil {
		return c.onCall(ctx, req)
	}
	return Response{Status: http.StatusOK}, nil
}

func (c *captureRuntime) CallStream(ctx context.Context, req Request) (*StreamResponse, error) {
	if c.onStream != nil {
		return c.onStream(ctx, req)
	}
	return &StreamResponse{Status: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func (c *captureRuntime) Close() error { return nil }

func countResolveCallbacks(f *Factory) int {
	n := 0
	f.resolveCallbacks.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

func TestContractRuntimeStripsCallerResolveToken(t *testing.T) {
	factory := &Factory{}
	var seen Request
	inner := &captureRuntime{
		onCall: func(_ context.Context, req Request) (Response, error) {
			seen = req
			return Response{Status: http.StatusOK}, nil
		},
		onStream: func(_ context.Context, req Request) (*StreamResponse, error) {
			seen = req
			return &StreamResponse{Status: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		},
	}
	rt := &contractRuntime{inner: inner, plugin: "org.example.alpha", factory: factory}

	// Non-resolve Call must drop any caller-supplied resolve token regardless of casing.
	_, err := rt.Call(t.Context(), plugins.Request{
		Method:  http.MethodPost,
		Path:    "/ether/v1/kinds/movies/match",
		Headers: map[string]string{"x-ether-resolve-token": "forged", "Accept": "application/json"},
	})
	if err != nil {
		t.Fatalf("non-resolve Call: %v", err)
	}
	for k := range seen.Headers {
		if strings.EqualFold(k, headerResolveToken) {
			t.Fatalf("non-resolve Call forwarded resolve token header %q", k)
		}
	}

	// CallStream must also drop any caller-supplied resolve token.
	_, body, err := rt.CallStream(t.Context(), plugins.Request{
		Method:  http.MethodGet,
		Path:    "/ether/file/video.mkv",
		Headers: map[string]string{"X-Ether-Resolve-Token": "forged"},
	})
	if err != nil {
		t.Fatalf("CallStream: %v", err)
	}
	_ = body.Close()
	for k := range seen.Headers {
		if strings.EqualFold(k, headerResolveToken) {
			t.Fatalf("CallStream forwarded resolve token header %q", k)
		}
	}

	// Kind-resolve Call with a stale lowercase header must mint and send only the fresh token.
	type stateKey struct{}
	ctx := plugins.WithResolveCallback(t.Context(), func(cbCtx context.Context) context.Context {
		return context.WithValue(cbCtx, stateKey{}, "attached")
	})
	_, err = rt.Call(ctx, plugins.Request{
		Method:  http.MethodPost,
		Path:    "/ether/v1/kinds/movies/resolve",
		Headers: map[string]string{"x-ether-resolve-token": "forged"},
	})
	if err != nil {
		t.Fatalf("resolve Call: %v", err)
	}
	hdrs := etherHeaders(seen, "req-1", "en", "", time.Time{})
	got := hdrs[headerResolveToken]
	if len(got) != 1 || got[0] == "" || got[0] == "forged" {
		t.Fatalf("etherHeaders[%q] = %v, want single freshly minted token", headerResolveToken, got)
	}
	if n := countResolveCallbacks(factory); n != 0 {
		t.Fatalf("resolveCallbacks leaked %d entries after Call", n)
	}
}

func TestResolveCallbackIsolationLifetimeAndPanicCleanup(t *testing.T) {
	type stateKey struct{}
	factory := &Factory{}
	attach := func(cbCtx context.Context) context.Context {
		return context.WithValue(cbCtx, stateKey{}, "ok")
	}

	// Empty pluginID cannot register or resolve a callback.
	emptyRT := &contractRuntime{
		inner: &captureRuntime{
			onCall: func(_ context.Context, req Request) (Response, error) {
				if len(req.Headers[headerResolveToken]) > 0 {
					t.Errorf("empty pluginID minted resolve token %v", req.Headers[headerResolveToken])
				}
				return Response{Status: http.StatusOK}, nil
			},
		},
		factory: factory,
	}
	if _, err := emptyRT.Call(plugins.WithResolveCallback(t.Context(), attach), plugins.Request{
		Method: http.MethodPost, Path: "/ether/v1/kinds/movies/resolve",
	}); err != nil {
		t.Fatalf("empty pluginID Call: %v", err)
	}

	// Active token is scoped to the plugin, rejects other plugins and empty IDs,
	// accepts surrounding whitespace, rejects cancelled resolve ctx, and is removed on return.
	resolveCtx, cancelResolve := context.WithCancel(t.Context())
	defer cancelResolve()
	var minted string
	rt := &contractRuntime{
		inner: &captureRuntime{
			onCall: func(_ context.Context, req Request) (Response, error) {
				vals := req.Headers[headerResolveToken]
				if len(vals) != 1 || vals[0] == "" {
					t.Fatalf("missing minted token: %v", vals)
				}
				minted = vals[0]
				if v := factory.ResolveCallbackContext(t.Context(), "org.example.alpha", " "+minted+" ").Value(stateKey{}); v != "ok" {
					t.Errorf("own plugin callback got %v, want ok", v)
				}
				if v := factory.ResolveCallbackContext(t.Context(), "org.example.beta", minted).Value(stateKey{}); v != nil {
					t.Errorf("other plugin callback got %v, want nil", v)
				}
				if v := factory.ResolveCallbackContext(t.Context(), "", minted).Value(stateKey{}); v != nil {
					t.Errorf("empty plugin callback got %v, want nil", v)
				}
				cancelResolve()
				if v := factory.ResolveCallbackContext(t.Context(), "org.example.alpha", minted).Value(stateKey{}); v != nil {
					t.Errorf("cancelled resolve callback got %v, want nil", v)
				}
				return Response{Status: http.StatusOK}, nil
			},
		},
		plugin:  "org.example.alpha",
		factory: factory,
	}
	if _, err := rt.Call(plugins.WithResolveCallback(resolveCtx, attach), plugins.Request{
		Method: http.MethodPost, Path: "/ether/v1/kinds/movies/resolve",
	}); err != nil {
		t.Fatalf("resolve Call: %v", err)
	}
	if v := factory.ResolveCallbackContext(t.Context(), "org.example.alpha", minted).Value(stateKey{}); v != nil {
		t.Fatalf("post-resolve callback got %v, want nil", v)
	}
	if n := countResolveCallbacks(factory); n != 0 {
		t.Fatalf("resolveCallbacks has %d entries after Call, want 0", n)
	}

	// Panic inside inner.Call must still clean up sync.Map entry.
	panicRT := &contractRuntime{
		inner: &captureRuntime{
			onCall: func(context.Context, Request) (Response, error) {
				panic("boom")
			},
		},
		plugin:  "org.example.alpha",
		factory: factory,
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from inner.Call")
			}
		}()
		_, _ = panicRT.Call(plugins.WithResolveCallback(t.Context(), attach), plugins.Request{
			Method: http.MethodPost, Path: "/ether/v1/kinds/movies/resolve",
		})
	}()
	if n := countResolveCallbacks(factory); n != 0 {
		t.Fatalf("resolveCallbacks leaked %d entries after panic", n)
	}
}
