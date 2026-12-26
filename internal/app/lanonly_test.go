package app

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestLANOnly(t *testing.T) {
	h := lanOnly(nil, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), nil, nil)
	for addr, want := range map[string]int{
		"127.0.0.1:5000":  http.StatusOK,
		"192.168.1.20:1":  http.StatusOK,
		"10.20.30.40:1":   http.StatusOK,
		"100.101.102.1:1": http.StatusOK, // Tailscale
		"[fd00::1]:1":     http.StatusOK,
		"203.0.113.9:1":   http.StatusForbidden,
		"[2001:db8::1]:1": http.StatusForbidden,
		"not-an-address":  http.StatusForbidden,
	} {
		r := httptest.NewRequest("GET", "/ether/", nil)
		r.RemoteAddr = addr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("%s: %d, want %d", addr, rec.Code, want)
		}
	}
}

func TestLANOnlyForwardedPublicClient(t *testing.T) {
	for _, header := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP"} {
		for _, peer := range []string{"127.0.0.1:1234", "10.0.0.2:1234"} {
			h := lanOnly(nil, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), func() []string { return []string{"10.0.0.2/32"} }, nil)
			r := httptest.NewRequest("GET", "/ether/", nil)
			r.RemoteAddr = peer
			value := "203.0.113.1"
			if header == "Forwarded" {
				value = "for=" + value
			}
			r.Header.Set(header, value)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s %s: %d", peer, header, w.Code)
			}
		}
	}
}

// A proxy on another LAN machine is an untrusted private peer; a public
// client it forwards must still be refused, as it is behind a same-host
// proxy. The owner's opt-in lets the console answer them (sign-in still
// gates it).
func TestLANOnlyRefusesForwardedOutsideClientsUnlessOptedIn(t *testing.T) {
	remote := false
	h := lanOnly(nil, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), nil, func() bool { return remote })
	try := func(peer, xff string) int {
		r := httptest.NewRequest("GET", "/ether/", nil)
		r.RemoteAddr = peer
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := try("192.168.1.50:1234", "203.0.113.1"); c != http.StatusForbidden {
		t.Fatalf("LAN proxy forwarding a public client: %d", c)
	}
	if c := try("192.168.1.50:1234", "192.168.1.20"); c != http.StatusForbidden {
		t.Fatalf("unconfigured proxy resolved a LAN client: %d", c)
	}
	if c := try("127.0.0.1:1234", "203.0.113.1"); c != http.StatusForbidden {
		t.Fatalf("same-host proxy forwarding a public client: %d", c)
	}
	remote = true
	for _, peer := range []string{"192.168.1.50:1234", "127.0.0.1:1234", "203.0.113.9:1"} {
		if c := try(peer, "203.0.113.1"); c != http.StatusOK {
			t.Fatalf("opted in, %s: %d", peer, c)
		}
	}
}

func TestLANOnlyRequiresUnambiguousForwarding(t *testing.T) {
	h := lanOnly(nil, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), nil, nil)
	for _, tc := range []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"matching private addresses", map[string]string{"X-Forwarded-For": "192.168.1.20:5000", "X-Real-IP": "192.168.1.20"}, http.StatusOK},
		{"inconsistent client addresses", map[string]string{"X-Forwarded-For": "192.168.1.20", "Forwarded": "for=192.168.1.30"}, http.StatusForbidden},
		{"address unavailable", map[string]string{"Forwarded": "for=unknown"}, http.StatusForbidden},
		{"vendor address alone", map[string]string{"True-Client-IP": "192.168.1.20"}, http.StatusForbidden},
		{"relay without client address", map[string]string{"Via": "1.1 local-proxy"}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/ether/", nil)
			r.RemoteAddr = "127.0.0.1:1234"
			for name, value := range tc.headers {
				r.Header.Set(name, value)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("got status %d, want %d", w.Code, tc.status)
			}
		})
	}
}

func TestLANOnlyLogsRefusalsPerPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logs, nil))
		front := newFrontDoorWithProxyAuth(nil, log, nil)
		a := &App{opts: Options{front: front}}
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
		console := front.consoleNetwork(next)
		mcp := lanOnly(log, a.lanRefusalLimiter(), next, nil, nil)
		try := func(h http.Handler, path, peer, forwarded string, want int) {
			t.Helper()
			r := httptest.NewRequest("GET", path, nil)
			r.RemoteAddr = peer
			r.Header.Set("Authorization", "Bearer header-secret")
			if forwarded != "" {
				r.Header.Set("X-Forwarded-For", forwarded)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != want {
				t.Fatalf("got status %d, want %d", w.Code, want)
			}
		}
		try(console, "/ether/?token=query-secret", "203.0.113.9:1", "", 403)
		try(mcp, "/ether/mcp", "203.0.113.9:2", "", 403)
		try(console, "/ether/api/flows/hooks/path-secret", "127.0.0.1:1", "203.0.113.10", 403)
		try(console, "/ether/", "127.0.0.1:1", "", 200)

		if got := strings.Count(logs.String(), "level=WARN"); got != 2 {
			t.Fatalf("got %d warnings, want 2: %s", got, logs.String())
		}
		time.Sleep(time.Minute)
		try(mcp, "/ether/mcp", "203.0.113.9:3", "", 403)
		line := logs.String()
		for _, want := range []string{"path=/ether/", "peer=203.0.113.9", "path=/ether/api/flows/hooks/[redacted]", "peer=203.0.113.10"} {
			if !strings.Contains(line, want) {
				t.Fatalf("log missing %q: %s", want, line)
			}
		}
		if strings.Count(line, "level=WARN") != 3 || strings.Contains(line, "secret") {
			t.Fatal(line)
		}
	})
}
