package silo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestConnectionAndAccountDiscovery(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	identity := frontendtest.Identity{
		ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
			if token != "grant" {
				return nil, frontend.ErrUnauthorized
			}
			return viewer, nil
		},
		ResolveDeviceFunc: func(_ context.Context, token string, d frontend.Device) (*frontend.Viewer, time.Time, error) {
			if token != "grant" || d.ID != "tv" {
				return nil, time.Time{}, frontend.ErrUnauthorized
			}
			return viewer, time.Now().Add(time.Hour), nil
		},
	}
	values := map[string]json.RawMessage{}
	host := frontend.Host{
		Identity:     identity,
		Sessions:     testScopedMedia{frontendtest.Sessions{}},
		Capabilities: frontendtest.Capabilities{},
		ClientIP: func(r *http.Request) (netip.Addr, bool) {
			ip, err := netip.ParseAddr(r.RemoteAddr)
			return ip, err == nil
		},
		ConnectionKey: []byte("test key"),
		Preferences: frontendtest.Preferences{
			GetFunc: func(_ context.Context, _ *frontend.Viewer, client, key string) (json.RawMessage, error) {
				if raw := values[client+key]; raw != nil {
					return raw, nil
				}
				return nil, frontend.ErrPreferencesNotFound
			},
			PutFunc: func(_ context.Context, _ *frontend.Viewer, client, key string, v json.RawMessage) error {
				values[client+key] = v
				return nil
			},
		},
	}
	inst, err := (Frontend{MachineID: "probe"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, token, peer, deviceID string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("X-Silo-Device-Id", deviceID)
		r.RemoteAddr = peer
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct{ path, match string }{
		{"/api/v2/auth/signup", `"enabled":false`},
		{"/api/v2/capabilities/password-reset", `"state":"unsupported"`},
	} {
		w := call("GET", tc.path, "", "", "", "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.match) {
			t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
	}
	if w := call("GET", "/api/v2/system/connections", "", "grant", "", ""); w.Code != 200 ||
		!strings.Contains(w.Body.String(), `"endpoints":[]`) || !strings.Contains(w.Body.String(), `"kind":"default"`) {
		t.Fatalf("system connections: %d %s", w.Code, w.Body)
	}
	const peer = "192.168.1.10"
	capabilities := call("GET", "https://media.example/silo/api/v2/playback/capabilities", "", "grant", peer, "tv")
	if capabilities.Code != 200 || !strings.Contains(capabilities.Body.String(), `"connection_speed_v1"`) ||
		!strings.Contains(capabilities.Body.String(), `https://media.example/silo/api/v2/playback/bandwidth-probe?media_path=true`) {
		t.Fatalf("probe capabilities: %d %s", capabilities.Code, capabilities.Body)
	}
	w := call("GET", playbackProbePath+"?media_path=true&size=4096", "", "grant", peer, "tv")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/octet-stream" ||
		w.Header().Get("Content-Length") != "4096" || w.Body.Len() != 4096 {
		t.Fatalf("probe: status %d headers %v bytes %d", w.Code, w.Header(), w.Body.Len())
	}
	if w := call("GET", playbackProbePath+"?size=1000000001", "", "grant", peer, "tv"); w.Code != 422 {
		t.Fatalf("oversize probe status %d", w.Code)
	}
	if w := call("GET", playbackProbePath+"?size=1", "", "", peer, "tv"); w.Code != 401 {
		t.Fatalf("anonymous probe status %d", w.Code)
	}
	const reading = `{"kbps":8000,"bytes":1000000,"duration_ms":1000,"transport":"wifi","lower_bound":true}`
	if w := call("POST", playbackProbePath+"/results", reading, "grant", peer, "other"); w.Code != 401 {
		t.Fatalf("foreign device report status %d", w.Code)
	}
	if w := call("POST", playbackProbePath+"/results", reading, "grant", peer, "tv"); w.Code != 204 {
		t.Fatalf("probe report: %d %s", w.Code, w.Body)
	}
	w = call("GET", "/api/v2/playback/connection", "", "grant", peer, "tv")
	for _, match := range []string{`"connection":"local"`, `"learned_limit":null`, `"kbps":8000`, `"auto_budget_kbps":6400`} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), match) {
			t.Fatalf("connection readback: %d %s", w.Code, w.Body)
		}
	}
	w = call("GET", "/api/v2/playback/connection", "", "grant", "192.168.2.10", "tv")
	if w.Code != 200 || strings.Contains(w.Body.String(), `"probe":`) {
		t.Fatalf("reading leaked to another connection: %d %s", w.Code, w.Body)
	}
}

func TestProbeQuotaRefundsAbandonedBytes(t *testing.T) {
	i := &instance{}
	now := time.Now()
	first, retry := i.acquireProbe(7, probeMaxBytes, now)
	if retry != 0 {
		t.Fatal(retry)
	}
	second, retry := i.acquireProbe(7, probeMaxBytes, now)
	if retry != 0 {
		t.Fatal(retry)
	}
	if _, retry := i.acquireProbe(7, 1, now); retry == 0 {
		t.Fatal("admitted a third concurrent probe")
	}
	i.releaseProbe(7, 0, first)
	if _, retry := i.acquireProbe(7, 1, now); retry != probeWindow {
		t.Fatalf("byte budget retry: %s", retry)
	}
	i.releaseProbe(7, probeMaxBytes-1, second)
	if _, retry := i.acquireProbe(7, probeMaxBytes-1, now); retry != 0 {
		t.Fatalf("unwritten bytes were not refunded: %s", retry)
	}
}
