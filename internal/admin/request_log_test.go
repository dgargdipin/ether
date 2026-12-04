package admin_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/debuggate"
)

func TestRequestDebugLog(t *testing.T) {
	store := newStore(t, seededConfig)
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	h := admin.NewHandler(admin.Deps{
		Config:       store,
		Logger:       logger,
		IsOwnerToken: storedOwner(store),
	})

	t.Run("logs normal API routes with route pattern and without secrets", func(t *testing.T) {
		buf.Reset()
		r := req(http.MethodGet, "/ether/api/users/7?token=secret-query-tok&key=secret-api-key", "")
		r.Header.Set("Authorization", "Bearer secret-bearer-tok")
		r.Header.Set("X-Plex-Token", ownerToken)

		rec := serve(h, r)
		if rec.Code == 0 {
			t.Fatal("expected non-zero status")
		}

		logged := buf.String()
		if !strings.Contains(logged, "level=DEBUG") || !strings.Contains(logged, "admin: request") {
			t.Fatalf("expected debug request log, got: %s", logged)
		}
		if !strings.Contains(logged, "method=GET") {
			t.Fatalf("expected method=GET in log, got: %s", logged)
		}
		if !strings.Contains(logged, "route=/api/users/{id}") {
			t.Fatalf("expected route pattern /api/users/{id} in log, got: %s", logged)
		}
		if !strings.Contains(logged, "status=") || !strings.Contains(logged, "duration=") {
			t.Fatalf("expected status and duration in log, got: %s", logged)
		}
		for _, secret := range []string{"secret-query-tok", "secret-api-key", ownerToken, "secret-bearer-tok", "/api/users/7", "token=", "key="} {
			if strings.Contains(logged, secret) {
				t.Fatalf("log leaked sensitive or raw value %q: %s", secret, logged)
			}
		}
	})

	t.Run("excludes /api/logs endpoints", func(t *testing.T) {
		for _, path := range []string{
			"/ether/api/logs",
			"/ether/api/logs?level=debug",
			"/ether/api/logs/download",
		} {
			buf.Reset()
			r := req(http.MethodGet, path, "")
			r.Header.Set("Authorization", "Bearer "+ownerToken)
			rec := serve(h, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
			}
			if strings.Contains(buf.String(), "admin: request") {
				t.Fatalf("expected %s to be excluded from request debug logs, got: %s", path, buf.String())
			}
		}
	})

	t.Run("excludes /api/logs/stream", func(t *testing.T) {
		buf.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := req(http.MethodGet, "/ether/api/logs/stream", "").WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+ownerToken)
		serve(h, r)
		if strings.Contains(buf.String(), "admin: request") {
			t.Fatalf("expected /api/logs/stream to be excluded from request debug logs, got: %s", buf.String())
		}
	})

	t.Run("does not log non-API routes", func(t *testing.T) {
		buf.Reset()
		r := req(http.MethodGet, "/ether/", "")
		serve(h, r)
		if strings.Contains(buf.String(), "admin: request") {
			t.Fatalf("expected non-API route not to emit admin: request log, got: %s", buf.String())
		}
	})

	t.Run("does not log unauthenticated API requests", func(t *testing.T) {
		buf.Reset()
		r := req(http.MethodGet, "/ether/api/users/7", "")
		serve(h, r)
		if strings.Contains(buf.String(), "admin: request") {
			t.Fatalf("expected unauthenticated request not to emit admin: request log, got: %s", buf.String())
		}
	})

	t.Run("does not log non-owner API requests", func(t *testing.T) {
		buf.Reset()
		r := req(http.MethodGet, "/ether/api/users/7", "")
		r.Header.Set("Authorization", "Bearer viewer-non-owner-token")
		serve(h, r)
		if strings.Contains(buf.String(), "admin: request") {
			t.Fatalf("expected non-owner request not to emit admin: request log, got: %s", buf.String())
		}
	})
}

func TestRequestDebugLogUsesConfiguredLevelAndExistingAuth(t *testing.T) {
	store := newStore(t, seededConfig)
	var buf bytes.Buffer
	var authCalls int
	h := admin.NewHandler(admin.Deps{
		Config: store,
		Logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		IsOwnerToken: func(ctx context.Context, credential string) bool {
			authCalls++
			return storedOwner(store)(ctx, credential)
		},
		Extensions: map[string]http.Handler{
			"owner-test": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				access, ok := admin.RequestAccess(r.Context())
				if !ok || !access.Owner {
					t.Error("extension did not receive verified owner access")
				}
				w.WriteHeader(http.StatusNoContent)
			}),
		},
	})
	t.Cleanup(func() { debuggate.Set(nil) })

	for _, debug := range []bool{false, true} {
		buf.Reset()
		authCalls = 0
		debuggate.Set(func(context.Context) bool { return debug })
		r := req(http.MethodPatch, "/ether/api/config/catalog?token=query-canary", `{"tmdbKey":"body-canary"}`)
		r.Header.Set("Authorization", "Bearer "+ownerToken)
		r.Header.Set("X-API-Key", "header-canary")
		if rec := serve(h, r); rec.Code != http.StatusOK {
			t.Fatalf("PATCH returned %d: %s", rec.Code, rec.Body)
		}
		if authCalls != 1 {
			t.Errorf("configured debug=%v: owner was authenticated %d times", debug, authCalls)
		}
		logged := buf.String()
		if strings.Contains(logged, "admin: request") != debug {
			t.Errorf("configured debug=%v, logs: %s", debug, logged)
		}
		for _, secret := range []string{ownerToken, "query-canary", "body-canary", "header-canary"} {
			if strings.Contains(logged, secret) {
				t.Errorf("found %q in log: %s", secret, logged)
			}
		}
	}

	// A request for the root of an extension goes through requireAuth twice.
	// The inner wrapper must reuse the verified owner and the existing recorder.
	buf.Reset()
	authCalls = 0
	r := req(http.MethodGet, "/ether/api/owner-test", "")
	r.Header.Set("Authorization", "Bearer "+ownerToken)
	if rec := serve(h, r); rec.Code != http.StatusNoContent {
		t.Fatalf("extension returned %d", rec.Code)
	}
	if authCalls != 1 || strings.Count(buf.String(), "admin: request") != 1 {
		t.Fatalf("extension root: %d auth calls, logs: %s", authCalls, &buf)
	}
}
