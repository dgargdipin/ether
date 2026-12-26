package app

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/logredact"
)

func TestConsoleOwnerReset(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.ResetOwnerPassword(ctx, "owner", "first password"); err != nil {
		t.Fatal(err)
	}
	if _, err := local.CreateViewer(ctx, "viewer", "viewer password"); err != nil {
		t.Fatal(err)
	}
	peer := "192.168.1.50:1234"
	call := func(method, path, body string, status int, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://192.168.1.10/ether/api/"+path, strings.NewReader(body))
		r.RemoteAddr = peer
		r.Header.Set("X-Ether-Request", "1")
		r.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		return w
	}

	if got := call("GET", "bootstrap", "", 200); !strings.Contains(got.Body.String(), `"ownerResetAvailable":true`) {
		t.Fatal("direct bootstrap did not advertise owner reset")
	}
	// Forwarded addresses from an untrusted peer fail at the LAN gate.
	// A trusted LAN proxy reaches bootstrap but still cannot offer a reset.
	call("GET", "bootstrap", "", 403, "X-Forwarded-For", "192.168.1.80")
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Server.TrustedProxyCIDRs = []string{"192.168.1.51/32"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer = "192.168.1.51:1234"
	if got := call("GET", "bootstrap", "", 200, "X-Forwarded-For", "192.168.1.80"); !strings.Contains(got.Body.String(), `"ownerResetAvailable":false`) {
		t.Fatal("proxied bootstrap advertised owner reset")
	}
	call("POST", "auth/owner-reset/request", "", 403, "X-Forwarded-For", "192.168.1.80")
	peer = "192.168.1.50:1234"
	call("POST", "auth/owner-reset/request", "", 403, "Origin", "https://example.org")
	call("POST", "auth/owner-reset/request", "", 403, "X-Ether-Request", "")

	request := call("POST", "auth/owner-reset/request", "", 200)
	raw, err := os.ReadFile(filepath.Join(a.opts.DataDir, "recovery-code.txt"))
	if err != nil {
		t.Fatal(err)
	}
	code := strings.Split(strings.TrimSpace(string(raw)), "\n")[1]
	if strings.Contains(request.Body.String(), code) || strings.Contains(request.Body.String(), "username") {
		t.Fatal("request exposed the recovery code or username")
	}
	verifyBody := fmt.Sprintf(`{"code":%q}`, code)
	call("POST", "auth/owner-reset/verify", verifyBody, 403, "Forwarded", "for=192.168.1.80")
	var verified struct{ Token, Username string }
	jsonBody(t, call("POST", "auth/owner-reset/verify", verifyBody, 200), &verified)
	if verified.Username != "owner" || verified.Token == "" {
		t.Fatal("verification did not return the owner username and reset token")
	}
	call("POST", "auth/owner-reset/verify", verifyBody, 401)
	call("POST", "auth/owner-reset/request", "", 429)
	reset := fmt.Sprintf(`{"token":%q,"username":"new-owner","password":"second password"}`, verified.Token)
	call("POST", "auth/owner-reset/complete", reset, 403, "X-Forwarded-Proto", "https")
	var session struct{ Token string }
	jsonBody(t, call("POST", "auth/owner-reset/complete", reset, 200), &session)
	if session.Token == "" {
		t.Fatal("reset did not sign in the owner")
	}
	if got := call("GET", "bootstrap", "", 200, "X-Plex-Token", session.Token); !strings.Contains(got.Body.String(), `"authenticated":true`) {
		t.Fatal("reset session did not authenticate")
	}
	call("POST", "auth/owner-reset/complete", reset, 401)
	call("POST", "auth/local", `{"username":"owner","password":"first password"}`, 401)
	call("POST", "auth/local", `{"username":"new-owner","password":"second password"}`, 200)
	if _, _, err := local.Authenticate(ctx, "viewer", "viewer password"); err != nil {
		t.Fatalf("viewer credential changed: %v", err)
	}
}

func TestConsoleOwnerResetCodeControls(t *testing.T) {
	a := setupTestAppOwner(t)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.ResetOwnerPassword(context.Background(), "owner", "first password"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"expiry", "single use", "rate limit", "proxy rejection", "log privacy"} {
		t.Run(name, func(t *testing.T) {
			var hostLog bytes.Buffer
			codes := newRecovery(t.TempDir(), nil, slog.New(logredact.Handler(slog.NewTextHandler(&hostLog, &slog.HandlerOptions{Level: slog.LevelError}))))
			now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			codes.now = func() time.Time { return now }
			s := &ownerConsoleReset{codes: codes, app: a, local: local}
			call := func(action, body, peer, header string, want int) {
				t.Helper()
				r := httptest.NewRequest("POST", "http://192.168.1.10/ether/api/auth/owner-reset/"+action, strings.NewReader(body))
				r.SetPathValue("action", action)
				r.RemoteAddr = peer
				if header != "" {
					r.Header.Set(header, "192.168.1.80")
				}
				w := httptest.NewRecorder()
				s.serve(w, r)
				if w.Code != want {
					t.Fatalf("%s: got %d, want %d: %s", action, w.Code, want, w.Body)
				}
			}
			const lan = "192.168.1.50:1234"
			issue := func() { call("request", "", lan, "", 200) }
			entered := func() string { return fmt.Sprintf(`{"code":%q}`, codes.code) }
			switch name {
			case "expiry":
				issue()
				code := entered()
				now = now.Add(15 * time.Minute)
				call("verify", code, lan, "", 401)
				issue()
				now = now.Add(15*time.Minute - time.Nanosecond)
				call("verify", entered(), lan, "", 200)
			case "single use":
				issue()
				code := entered()
				call("verify", code, lan, "", 200)
				call("verify", code, lan, "", 401)
				if _, err := os.Stat(filepath.Join(codes.dataDir, recoveryCodeFile)); !os.IsNotExist(err) {
					t.Fatalf("redeemed code file remains: %v", err)
				}
			case "rate limit":
				issue()
				call("request", "", "192.168.1.51:1234", "", 429)
				now = now.Add(time.Minute)
				previous := entered()
				issue()
				call("verify", previous, lan, "", 401)
				for range limitPerIP - 1 {
					call("verify", `{"code":"wrong"}`, lan, "", 401)
				}
				call("verify", entered(), lan, "", 429)
			case "proxy rejection":
				for _, action := range []string{"request", "verify", "complete"} {
					call(action, "{}", lan, "Forwarded", 403)
					call(action, "{}", "203.0.113.8:1234", "", 403)
				}
			case "log privacy":
				issue()
				if !strings.Contains(hostLog.String(), codes.code) {
					t.Fatal("host log did not contain the issued code")
				}
				if strings.Contains(logredact.String(hostLog.String()), codes.code) {
					t.Fatal("code survives HTTP log redaction")
				}
			}
		})
	}
}
