package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// The upstream answer a Stremio stream source forwards: seven HTTP streams.
const stremioSevenStreams = `{"streams":[` +
	`{"name":"A","url":"https://cdn.example.test/1.mp4"},{"name":"B","url":"https://cdn.example.test/2.mp4"},` +
	`{"name":"C","url":"https://cdn.example.test/3.mp4"},{"name":"D","url":"https://cdn.example.test/4.mp4"},` +
	`{"name":"E","url":"https://cdn.example.test/5.mp4"},{"name":"F","url":"https://cdn.example.test/6.mp4"},` +
	`{"name":"G","url":"https://cdn.example.test/7.mp4"}]}`

// stremioForwarderJS is a minimal ether.stremio source: /stream/* asks the
// add-on with a 55 s upstream timeout and returns its answer. Any route asked
// with ?limits=1 reports the effective call limits and advertised deadline.
const stremioForwarderJS = `
globalThis.handle = function(req) {
  const asked = req.query && req.query.limits;
  if (!asked && req.path.indexOf("/stream/") === 0) {
    const r = ether.http.fetch({ url: "https://addon.example.test" + req.path, timeoutMs: 55000 });
    return { status: r.status, headers: { "Content-Type": "application/json" }, body: r.body };
  }
  const lim = ether.runtime.limits();
  return {
    status: 200,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      deadline: lim.deadline,
      unitBudget: lim.unitBudget,
      headerDeadline: (req.headers && req.headers["X-Ether-Deadline"]) || "",
    }),
  };
};
`

type stremioDeadlineEnv struct {
	env *testEnv
	cfg *config.Plugins
}

// newStremioDeadlineEnv runs hosted plugins on the real QuickJS engine with
// every plugin fetch answered by upstream (no real network).
func newStremioDeadlineEnv(t *testing.T, upstream func(*http.Request) (*http.Response, error)) *stremioDeadlineEnv {
	t.Helper()
	eng := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = eng.Close() })
	cfg := &config.Plugins{}
	env := newTestEnv(t)
	env.m.deps.ReadRuntimeConfig = func() config.Plugins { return *cfg }
	env.m.RegisterRuntime("hosted", HostedRuntimeFactory(eng))
	env.m.client = &http.Client{Transport: dataRoundTripper(upstream)}
	return &stremioDeadlineEnv{env: env, cfg: cfg}
}

// install installs a hosted plugin running stremioForwarderJS; stremio sets
// ether.stremio.
func (s *stremioDeadlineEnv) install(t *testing.T, id string, stremio bool) Record {
	t.Helper()
	man := baseManifest()
	man.ID = id
	man.Ether.Stremio = stremio
	man.Ether.Permissions.Network = []string{"addon.example.test"}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	prev, err := s.env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte(stremioForwarderJS)}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := s.env.m.Install(ctx, prev, InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.env.m.SetEnabled(ctx, rec.ID, true); err != nil {
		t.Fatal(err)
	}
	return rec
}

// guestBody returns the guest's body, whether or not the runtime wrapped it
// as a JSON string.
func guestBody(raw []byte) []byte {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []byte(s)
	}
	return raw
}

func okJSON(r *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func TestStremioStreamRouteGetsSixtySecondsOthersUnchanged(t *testing.T) {
	s := newStremioDeadlineEnv(t, func(r *http.Request) (*http.Response, error) { return okJSON(r, `{"streams":[]}`), nil })
	addon := s.install(t, "community.example.stremio", true)
	plain := s.install(t, "community.example.plain", false)

	type reply struct {
		Deadline       string `json:"deadline"`
		UnitBudget     int64  `json:"unitBudget"`
		HeaderDeadline string `json:"headerDeadline"`
	}
	for _, tc := range []struct {
		plugin   string
		path     string
		deadline string
		units    int64
		advert   time.Duration
	}{
		// The stream route is the only one that changed.
		{addon.ID, "/stream/movie/tt0000001.json", "1m0s", 600000, 60 * time.Second},
		{addon.ID, "/stream/series/tt0000001:1:1.json", "1m0s", 600000, 60 * time.Second},
		{addon.ID, "/catalog/movie/top.json", "20s", 200000, 20 * time.Second},
		{addon.ID, "/meta/movie/tt0000001.json", "10s", 100000, 10 * time.Second},
		// An ordinary plugin keeps its 3 s viewer stream slice.
		{plain.ID, "/stream/movie/tt0000001.json", "3s", 30000, 3 * time.Second},
		{plain.ID, "/ether/open/x", "3s", 30000, 3 * time.Second},
	} {
		before := time.Now().UTC().Truncate(time.Second)
		resp, err := s.env.m.Call(context.Background(), tc.plugin, Request{Method: http.MethodGet, Path: tc.path, Query: map[string]string{"limits": "1"}})
		if err != nil {
			t.Fatalf("%s %s: %v", tc.plugin, tc.path, err)
		}
		var got reply
		if err := json.Unmarshal(guestBody(resp.Body), &got); err != nil {
			t.Fatalf("%s %s: decode %s: %v", tc.plugin, tc.path, resp.Body, err)
		}
		if got.Deadline != tc.deadline || got.UnitBudget != tc.units {
			t.Fatalf("%s %s: limits %+v, want %s / %d units", tc.plugin, tc.path, got, tc.deadline, tc.units)
		}
		hd, err := time.Parse(time.RFC3339, got.HeaderDeadline)
		if err != nil {
			t.Fatalf("%s %s: X-Ether-Deadline %q: %v", tc.plugin, tc.path, got.HeaderDeadline, err)
		}
		if d := hd.Sub(before); d < tc.advert-2*time.Second || d > tc.advert+5*time.Second {
			t.Fatalf("%s %s: advertised deadline in %v, want ~%v", tc.plugin, tc.path, d, tc.advert)
		}
	}
}

// The add-on request itself carries the plugin's 55 s budget: no layer
// between Manager.Call and the transport (call context, hosted execution,
// the http.fetch host call, the fetch client) cuts it to 20 s or 30 s.
func TestStremioStreamUpstreamKeepsItsFiftyFiveSeconds(t *testing.T) {
	var left time.Duration
	var path string
	s := newStremioDeadlineEnv(t, func(r *http.Request) (*http.Response, error) {
		if dl, ok := r.Context().Deadline(); ok {
			left = time.Until(dl)
		}
		path = r.URL.Path
		return okJSON(r, stremioSevenStreams), nil
	})
	addon := s.install(t, "community.example.stremio", true)
	resp, err := s.env.m.Call(context.Background(), addon.ID, Request{Method: http.MethodGet, Path: "/stream/movie/tt39131708.json"})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("stream call: resp=%+v err=%v", resp, err)
	}
	if path != "/stream/movie/tt39131708.json" {
		t.Fatalf("upstream path = %q", path)
	}
	if left < 50*time.Second || left > 56*time.Second {
		t.Fatalf("upstream request deadline in %v, want ~55s", left)
	}
	var got struct {
		Streams []struct{ URL string } `json:"streams"`
	}
	if err := json.Unmarshal(guestBody(resp.Body), &got); err != nil || len(got.Streams) != 7 {
		t.Fatalf("streams = %+v (err %v), want 7 from %s", got.Streams, err, resp.Body)
	}
}

// A real slow add-on: a 30 s answer (past the old 20 s limit) comes back
// whole. It runs in parallel and is skipped under -short.
func TestStremioStreamSlowAddonAnswerArrives(t *testing.T) {
	if testing.Short() {
		t.Skip("waits 30 s for a slow add-on")
	}
	t.Parallel()
	const delay = 30 * time.Second
	s := newStremioDeadlineEnv(t, func(r *http.Request) (*http.Response, error) {
		select {
		case <-time.After(delay):
			return okJSON(r, stremioSevenStreams), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	addon := s.install(t, "community.example.stremio", true)
	start := time.Now()
	resp, err := s.env.m.Call(context.Background(), addon.ID, Request{Method: http.MethodGet, Path: "/stream/movie/tt39131708.json"})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("slow stream call after %v: resp=%+v err=%v", time.Since(start), resp, err)
	}
	if took := time.Since(start); took < delay {
		t.Fatalf("answered in %v, before the add-on did", took)
	}
	if !bytes.Contains(guestBody(resp.Body), []byte(`"https://cdn.example.test/7.mp4"`)) {
		t.Fatalf("body = %s", resp.Body)
	}
}

// waitClosed fails the test unless ch closes within d.
func waitClosed(t *testing.T, ch <-chan struct{}, d time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatalf("%s did not happen within %v", what, d)
	}
}

// hangingAddon answers /stream/ only when its request is cancelled, and
// reports both moments; other paths answer at once.
func hangingAddon() (rt func(*http.Request) (*http.Response, error), arrived, cancelled chan struct{}) {
	arrived, cancelled = make(chan struct{}), make(chan struct{})
	var once bool
	return func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/hang.json") {
			return okJSON(r, `{"streams":[]}`), nil
		}
		if !once {
			once = true
			close(arrived)
		}
		<-r.Context().Done()
		close(cancelled)
		return nil, r.Context().Err()
	}, arrived, cancelled
}

// The deadline still ends a Stremio stream call and its add-on request.
// The owner's lower ceiling stands in for the 60 s route deadline so the
// test is fast; both meet in EffectiveDeadline.
func TestStremioStreamDeadlineStillCancelsTheAddonRequest(t *testing.T) {
	rt, arrived, cancelled := hangingAddon()
	s := newStremioDeadlineEnv(t, rt)
	// Set before install so the hosted runtime opens with the ceiling.
	s.cfg.RuntimeOverrides = map[string]config.PluginRuntimeLimits{"community.example.stremio": {Deadline: "1s"}}
	addon := s.install(t, "community.example.stremio", true)

	start := time.Now()
	_, err := s.env.m.Call(context.Background(), addon.ID, Request{Method: http.MethodGet, Path: "/stream/movie/hang.json"})
	waitClosed(t, arrived, time.Second, "the add-on request")
	var we *wasm.Error
	if err == nil || !(errors.As(err, &we) && we.Status == wasm.StatusTimeout || errors.Is(err, context.DeadlineExceeded)) {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("a 1 s deadline ended the call after %v", took)
	}
	waitClosed(t, cancelled, 2*time.Second, "cancelling the add-on request")
}

// A caller that leaves (a viewer closing Play) cancels the guest and the
// add-on request, and the plugin's pool slot is free for the next call.
func TestStremioStreamCallerCancelStopsTheAddonRequest(t *testing.T) {
	rt, arrived, cancelled := hangingAddon()
	s := newStremioDeadlineEnv(t, rt)
	addon := s.install(t, "community.example.stremio", true)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.env.m.Call(ctx, addon.ID, Request{Method: http.MethodGet, Path: "/stream/movie/hang.json"})
		done <- err
	}()
	waitClosed(t, arrived, 5*time.Second, "the add-on request")
	cancel()
	waitClosed(t, cancelled, 2*time.Second, "cancelling the add-on request")
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call kept running after its caller left")
	}
	for i := 0; i < 3; i++ {
		resp, err := s.env.m.Call(context.Background(), addon.ID, Request{Method: http.MethodGet, Path: "/stream/movie/tt0000001.json"})
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("call %d after a cancelled one: resp=%+v err=%v", i, resp, err)
		}
	}
}
