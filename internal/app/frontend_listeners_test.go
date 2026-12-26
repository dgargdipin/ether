package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/requestlog"
)

type listenerFrontend struct {
	addr   string
	closed *int
}

func (f listenerFrontend) Describe() frontend.Descriptor { return frontend.Descriptor{ID: "test"} }
func (f listenerFrontend) Mount(context.Context, frontend.Host) (frontend.Instance, error) {
	return listenerInstance(f), nil
}

type listenerInstance struct {
	addr   string
	closed *int
}

func (i listenerInstance) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
}
func (i listenerInstance) Listeners() []frontend.ListenerSpec {
	return []frontend.ListenerSpec{{Address: i.addr}}
}
func (i listenerInstance) Discovery() []frontend.Announcer { return nil }
func (i listenerInstance) Status(context.Context) frontend.Status {
	return frontend.Status{TargetVersion: "1"}
}
func (i listenerInstance) Close(context.Context) error { *i.closed++; return nil }

type namedListenerFrontend struct {
	id   frontend.Protocol
	addr string
}

func (f namedListenerFrontend) Describe() frontend.Descriptor { return frontend.Descriptor{ID: f.id} }
func (f namedListenerFrontend) Mount(context.Context, frontend.Host) (frontend.Instance, error) {
	closed := 0
	return listenerInstance{addr: f.addr, closed: &closed}, nil
}

func TestFrontendListeners(t *testing.T) {
	ctx := context.Background()
	closed := 0
	reg := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	if err := reg.Register(listenerFrontend{"127.0.0.1:0", &closed}); err != nil {
		t.Fatal(err)
	}
	m := newFrontendListeners(reg)
	if err := m.start(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	st := m.status(ctx, "test")
	if len(st.Addresses) != 1 || st.TargetVersion != "1" {
		t.Fatal(st)
	}
	res, err := http.Get("http://" + st.Addresses[0])
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	if err := m.close(ctx); err != nil || closed != 1 {
		t.Fatal(err, closed)
	}
}
func TestFrontendListenerConflict(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	closed := 0
	reg := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	if err := reg.Register(listenerFrontend{ln.Addr().String(), &closed}); err != nil {
		t.Fatal(err)
	}
	m := newFrontendListeners(reg)
	if err := m.start(context.Background(), "test"); err == nil || closed != 1 {
		t.Fatal(err, closed)
	}
	if st := m.status(context.Background(), "test"); st.Error == "" {
		t.Fatal(st)
	}
}

func TestFrontendDefaultFallback(t *testing.T) {
	var tried []string
	listen := func(_ string, addr string) (net.Listener, error) {
		tried = append(tried, addr)
		if len(tried) == 1 {
			return nil, syscall.EADDRINUSE
		}
		return net.Listen("tcp", "127.0.0.1:0")
	}
	ln, err := listenFrontendWith("silo", "127.0.0.1:8090", listen)
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	if len(tried) != 2 || tried[1] != "127.0.0.1:8091" {
		t.Fatal(tried)
	}
	tried = nil
	ln, err = listenFrontendWith("plex", "127.0.0.1:32400", listen)
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	if tried[1] != "127.0.0.1:32450" {
		t.Fatal(tried)
	}
	tried = nil
	_, err = listenFrontendWith("silo", "127.0.0.1:9090", listen)
	if !errors.Is(err, syscall.EADDRINUSE) || len(tried) != 1 {
		t.Fatal(tried, err)
	}
}

func TestFrontendBusyPortStatusAndHolder(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:8090")
	if err != nil {
		t.Skipf("port 8090 unavailable for test setup: %v", err)
	}
	defer blocker.Close()

	prev := portHolderLookup
	calls := 0
	portHolderLookup = func(_ context.Context, port int) string {
		calls++
		if port == 8090 {
			return "Jellyfin Server"
		}
		return ""
	}
	defer func() { portHolderLookup = prev }()

	ctx := context.Background()
	reg := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	if err := reg.Register(namedListenerFrontend{id: "silo", addr: "127.0.0.1:8090"}); err != nil {
		t.Fatal(err)
	}
	m := newFrontendListeners(reg)
	defer m.close(ctx)
	if err := m.start(ctx, "silo"); err != nil {
		t.Fatal(err)
	}
	st := m.status(ctx, "silo")
	_, actualPortText, splitErr := net.SplitHostPort(st.Addresses[0])
	if splitErr != nil {
		t.Fatal(splitErr)
	}
	actualPort, _ := strconv.Atoi(actualPortText)
	if st.BusyPort != 8090 || st.ActualPort != actualPort || st.BusyPortHolder != "Jellyfin Server" {
		t.Fatalf("status = %+v, want BusyPort=8090 ActualPort=%d BusyPortHolder=Jellyfin Server", st, actualPort)
	}
	// Repeated status reads must never re-run OS process lookup.
	_ = m.status(ctx, "silo")
	if calls != 1 {
		t.Fatalf("portHolderLookup called %d times, want 1", calls)
	}
}

func TestPortHolderParsers(t *testing.T) {
	if got := parseLsofHolder("p100\ncether\np200\ncJellyfin\\x20Server\n", 100); got != "Jellyfin Server" {
		t.Fatalf("parseLsofHolder = %q", got)
	}
	netstatOut := "  TCP    0.0.0.0:8096           0.0.0.0:0              LISTENING       4242\r\n"
	if pid := parseNetstatListeningPID(netstatOut, 8096, 100); pid != "4242" {
		t.Fatalf("parseNetstatListeningPID = %q", pid)
	}
	if name := parseTasklistCSV("\"jellyfin.exe\",\"4242\",\"Services\",\"0\",\"120,000 K\"\r\n"); name != "jellyfin" {
		t.Fatalf("parseTasklistCSV = %q", name)
	}
}

func TestFrontendConnectionURLs(t *testing.T) {
	addresses := []net.Addr{
		&net.IPNet{IP: net.ParseIP("fd79:f184::1"), Mask: net.CIDRMask(64, 128)},
		&net.IPNet{IP: net.ParseIP("10.255.0.2"), Mask: net.CIDRMask(32, 32)},
		&net.IPNet{IP: net.ParseIP("192.168.1.2"), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
	}
	// An IPv4-only unspecified bind (0.0.0.0) omits IPv6 interface addresses and ranks 192.168/16 first.
	got := connectionURLs("0.0.0.0:8090", "/silo", addresses)
	if len(got) != 2 || got[0] != "http://192.168.1.2:8090/silo" || got[1] != "http://10.255.0.2:8090/silo" {
		t.Fatal(got)
	}
	// A dual-stack unspecified bind ([::]) includes IPv6 interface addresses after IPv4.
	dual := connectionURLs("[::]:8090", "/silo", addresses)
	if len(dual) != 3 || dual[0] != "http://192.168.1.2:8090/silo" || dual[2] != "http://[fd79:f184::1]:8090/silo" {
		t.Fatal(dual)
	}
	if got := connectionURLs("127.0.0.1:8090", "", addresses); len(got) != 0 {
		t.Fatal(got)
	}
	if got := connectionURLs("[2001:db8::1]:8090", "", nil); len(got) != 1 || got[0] != "http://[2001:db8::1]:8090" {
		t.Fatal(got)
	}
	if best := reachableAddress([]string{"http://192.168.1.2:32550/jellyfin", "http://192.168.1.2:8096"}); best != "http://192.168.1.2:8096" {
		t.Fatalf("reachableAddress = %q, want dedicated listener port", best)
	}
}

type sharedFrontend struct {
	id     frontend.Protocol
	prefix string
}

func (f sharedFrontend) Describe() frontend.Descriptor { return frontend.Descriptor{ID: f.id} }
func (f sharedFrontend) Mount(context.Context, frontend.Host) (frontend.Instance, error) {
	return sharedInstance(f), nil
}

type sharedInstance sharedFrontend

func (i sharedInstance) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, string(i.id)) })
}
func (i sharedInstance) Listeners() []frontend.ListenerSpec {
	return []frontend.ListenerSpec{{Shared: true, PathPrefix: i.prefix}}
}
func (i sharedInstance) Discovery() []frontend.Announcer        { return nil }
func (i sharedInstance) Status(context.Context) frontend.Status { return frontend.Status{} }
func (i sharedInstance) Close(context.Context) error            { return nil }
func TestAdapterListenerPathRegistration(t *testing.T) {
	ctx := context.Background()
	reg := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	m := newFrontendListeners(reg)
	for _, test := range []struct {
		path      string
		wantError bool
	}{
		{"/identity/detail", true},
		{"/api", true},
		{"/api/reader", false},
	} {
		t.Run(test.path, func(t *testing.T) {
			const id frontend.Protocol = "plugin:reader:catalog"
			if err := reg.Register(sharedFrontend{id, test.path}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := reg.Unregister(id); err != nil {
					t.Error(err)
				}
			})
			if err := m.start(ctx, id); (err != nil) != test.wantError {
				t.Fatalf("start returned %v", err)
			}
			if test.wantError {
				if _, ok := reg.Instance(id); ok {
					t.Fatal("listener rejection left an instance mounted")
				}
			} else if err := m.stop(ctx, id); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSharedFrontendPaths(t *testing.T) {
	ctx := context.Background()
	reg := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	m := newFrontendListeners(reg)
	for _, f := range []sharedFrontend{{"files", "/files"}, {"nested", "/files/media"}, {"conflict", "/files"}, {"owner", "/ether/test"}} {
		if err := reg.Register(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.start(ctx, "files"); err != nil {
		t.Fatal(err)
	}
	if err := m.start(ctx, "nested"); err != nil {
		t.Fatal(err)
	}
	if err := m.start(ctx, "conflict"); err == nil {
		t.Fatal("duplicate prefix accepted")
	}
	if err := m.start(ctx, "owner"); err == nil {
		t.Fatal("owner console path accepted")
	}
	for path, want := range map[string]string{"/files": "files", "/files/media/x": "nested"} {
		handler := m.sharedHandler(path)
		if handler == nil {
			t.Fatal(path)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Body.String() != want {
			t.Fatal(path, w.Body.String())
		}
	}
	if m.sharedHandler("/files-other") != nil || m.sharedHandler("/else") != nil {
		t.Fatal("matched outside prefix")
	}
	if err := m.close(ctx); err != nil {
		t.Fatal(err)
	}
}

type longFrontend struct{ entered chan struct{} }

func (f longFrontend) Describe() frontend.Descriptor { return frontend.Descriptor{ID: "long"} }
func (f longFrontend) Mount(context.Context, frontend.Host) (frontend.Instance, error) {
	return longInstance(f), nil
}

type longInstance longFrontend

func (i longInstance) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(i.entered); <-r.Context().Done() })
}
func (i longInstance) Listeners() []frontend.ListenerSpec {
	return []frontend.ListenerSpec{{Address: "127.0.0.1:0"}}
}
func (i longInstance) Discovery() []frontend.Announcer        { return nil }
func (i longInstance) Status(context.Context) frontend.Status { return frontend.Status{} }
func (i longInstance) Close(context.Context) error            { return nil }
func TestFrontendStopForcesLongRequestsClosed(t *testing.T) {
	ctx := context.Background()
	reg := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	entered := make(chan struct{})
	if err := reg.Register(longFrontend{entered}); err != nil {
		t.Fatal(err)
	}
	m := newFrontendListeners(reg)
	if err := m.start(ctx, "long"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.Get("http://" + m.status(ctx, "long").Addresses[0])
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("request did not start")
	}
	deadline, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := m.stop(deadline, "long"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("request survived forced close")
	}
	if _, ok := reg.Instance("long"); ok {
		t.Fatal("frontend still mounted")
	}
}

func TestFrontendToggleUnderLoad(t *testing.T) {
	ctx := context.Background()
	closed := 0
	reg := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	if err := reg.Register(sharedFrontend{id: "files", prefix: "/files"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(listenerFrontend{"127.0.0.1:0", &closed}); err != nil {
		t.Fatal(err)
	}
	m := newFrontendListeners(reg)
	defer m.close(ctx)
	for _, id := range []frontend.Protocol{"test", "files"} {
		for cycle := 0; cycle < 3; cycle++ {
			if err := m.start(ctx, id); err != nil {
				t.Fatal(err)
			}
			if !m.status(ctx, id).Mounted {
				t.Fatal("not mounted")
			}
			done := make(chan struct{})
			entered := make(chan struct{}, 8)
			var wg sync.WaitGroup
			for n := 0; n < 8; n++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					first := true
					for {
						select {
						case <-done:
							return
						default:
						}
						if id == "files" {
							if h := m.sharedHandler("/files"); h != nil {
								h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/files", nil))
							}
						} else {
							st := m.status(ctx, id)
							if len(st.Addresses) > 0 {
								resp, err := http.Get("http://" + st.Addresses[0])
								if err == nil {
									io.Copy(io.Discard, resp.Body)
									resp.Body.Close()
								}
							}
						}
						if first {
							entered <- struct{}{}
							first = false
						}
					}
				}()
			}
			for n := 0; n < 8; n++ {
				<-entered
			}
			if err := m.stop(ctx, id); err != nil {
				t.Fatal(err)
			}
			close(done)
			wg.Wait()
			if m.status(ctx, id).Mounted {
				t.Fatal("still mounted")
			}
			if id == "files" && m.sharedHandler("/files") != nil {
				t.Fatal("disabled shared handler")
			}
		}
	}
}

func TestFrontendUnauthorizedLogThrottle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := make(frontendtest.LogLines, 8)
		m := newFrontendListeners(frontend.NewRegistry(nil))
		m.log = slog.New(slog.NewTextHandler(logs, nil))
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "Unauthorized", 401) })
		trackers := map[frontend.Protocol]*requestlog.UnauthorizedSummary{
			"silo":     requestlog.NewUnauthorizedSummary(m.log.With("frontend", "silo")),
			"jellyfin": requestlog.NewUnauthorizedSummary(m.log.With("frontend", "jellyfin")),
		}
		for _, tracker := range trackers {
			defer tracker.Close()
		}
		refuse := func(id frontend.Protocol, peer string) {
			// Recreating wrappers must preserve the protocol's current window.
			h := m.observeTraffic(id, "", next, trackers[id])
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/library?token=secret", nil)
			r.RemoteAddr = peer
			h.ServeHTTP(w, r)
			if w.Code != 401 || w.Body.String() != "Unauthorized\n" {
				t.Fatal("wire changed")
			}
		}

		for n := 0; n < 100; n++ {
			refuse("silo", "192.0.2.1:1000")
		}
		refuse("jellyfin", "192.0.2.1:1001")
		refuse("jellyfin", "192.0.2.2:1001")
		synctest.Wait()
		if len(logs) != 0 {
			t.Fatal("unexpected log before the window closed", <-logs)
		}

		firstWindow := (<-logs) + (<-logs)
		for _, want := range []string{
			"100 unauthorized requests from 1 address in the last minute",
			"2 unauthorized requests from 2 addresses in the last minute",
		} {
			if !strings.Contains(firstWindow, want) {
				t.Fatalf("log missing %q: %s", want, firstWindow)
			}
		}

		refuse("jellyfin", "192.0.2.2:1002")
		trackers["jellyfin"].Close()
		refuse("jellyfin", "192.0.2.2:1003")
		refuse("silo", "192.0.2.2:1002")
		secondWindow := <-logs
		if !strings.Contains(secondWindow, "1 unauthorized request from 1 address in the last minute") ||
			!strings.Contains(secondWindow, "frontend=silo") {
			t.Fatal(secondWindow)
		}
		synctest.Wait()
		if len(logs) != 0 || strings.Contains(firstWindow+secondWindow, "secret") {
			t.Fatal(firstWindow + secondWindow)
		}
	})
}

func TestFrontendNon2xxLogsRouteStatusReason(t *testing.T) {
	var logs bytes.Buffer
	m := newFrontendListeners(frontend.NewRegistry(nil))
	m.log = slog.New(slog.NewTextHandler(&logs, nil))
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Playback unavailable", http.StatusServiceUnavailable)
	})
	h := m.observe("jellyfin", "", next, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/Items/abc/PlaybackInfo?api_key=secret", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatal(w.Code)
	}
	out := logs.String()
	if !strings.Contains(out, "frontend response") || !strings.Contains(out, "route=/Items/abc/PlaybackInfo") || !strings.Contains(out, "status=503") || !strings.Contains(out, "Playback unavailable") {
		t.Fatal(out)
	}
	if strings.Contains(out, "secret") || strings.Contains(out, "api_key") {
		t.Fatal(out)
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	before := logs.Len()
	m.observe("jellyfin", "", ok, nil).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/Items/abc", nil))
	if logs.Len() != before {
		t.Fatal(logs.String()[before:])
	}
}

func TestPlaybackDiscoveryRoute(t *testing.T) {
	for _, tc := range []struct {
		id                  frontend.Protocol
		method, path        string
		scoped, progressive bool
	}{
		{"jellyfin", "POST", "/Items/one/PlaybackInfo", true, false},
		{"emby", "POST", "/Emby/Items/one/PlaybackInfo", true, false},
		{"vela", "POST", "/vela/v0/playback", true, false},
		{"vela", "POST", "/vela/v0/sessions/one/commands", true, false},
		{"vela", "GET", "/vela/v0/playback", false, false},
		{"plex", "GET", "/video/:/transcode/universal/decision", true, false},
		{"plex", "GET", "/video/:/transcode/universal/start.m3u8", true, false},
		{"plex", "GET", "/video/:/transcode/universal/start.mpd", true, false},
		{"plex", "GET", "/video/:/transcode/universal/start.mkv", true, true},
		{"plex", "GET", "/music/:/transcode/universal/start", true, true},
		{"plex", "GET", "/library/metadata/one?checkFiles=1&includeChapters=1", true, false},
		{"plex", "HEAD", "/library/metadata/one?includeChapters=1", true, false},
		{"plex", "GET", "/library/metadata/one", true, false},
		{"plex", "GET", "/library/metadata/one,two?checkFiles=1", true, false},
		{"plex", "GET", "/library/metadata/one,two?checkFiles=0", false, false},
		{"plex", "GET", "/library/metadata/one/children?checkFiles=1", false, false},
		{"plex", "GET", "/video/:/transcode/universal/session/one/base/index.m3u8", false, false},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			scoped, progressive := playbackDiscoveryRoute(tc.id, httptest.NewRequest(tc.method, tc.path, nil))
			if scoped != tc.scoped || progressive != tc.progressive {
				t.Fatalf("got (%t, %t), want (%t, %t)", scoped, progressive, tc.scoped, tc.progressive)
			}
		})
	}
}

func TestProgressivePlaybackDiscoveryFinishesAtResponseStart(t *testing.T) {
	rec := httptest.NewRecorder()
	finished := 0
	w := &playbackDiscoveryWriter{ResponseWriter: rec, finish: func() { finished++ }}
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write([]byte("media"))
	w.Flush()
	if finished != 1 || rec.Code != http.StatusPartialContent || rec.Body.String() != "media" || !rec.Flushed {
		t.Fatalf("unexpected response or verdict handoff: status=%d body=%q flushed=%t finished=%d", rec.Code, rec.Body.String(), rec.Flushed, finished)
	}
}
