package artwork

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestUntrustedArtworkURLCannotReachLoopback(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
	}))
	defer srv.Close()
	images := NewImages(ImagesOptions{HTTPClient: srv.Client()})
	if _, _, err := images.GetUntrustedURL(context.Background(), srv.URL); err == nil || requests.Load() != 0 {
		t.Fatal("untrusted logo reached a loopback service")
	}
	if _, _, err := images.GetURL(context.Background(), srv.URL); err != nil || requests.Load() != 1 {
		t.Fatalf("owner-configured artwork changed: %v", err)
	}
}

func TestBlockedArtworkIsLoggedOnceAndNotNegativeCached(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><rect width="16" height="16" fill="blue"/></svg>`))
	}))
	defer srv.Close()

	var logs bytes.Buffer
	images := NewImages(ImagesOptions{
		HTTPClient: srv.Client(),
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	})
	defer images.Close()

	first := srv.URL + "/one.svg?credential=secret"
	second := srv.URL + "/two.svg"
	if _, _, err := images.GetUntrustedURL(context.Background(), first); err == nil {
		t.Fatal("untrusted loopback artwork was allowed")
	}
	if _, _, err := images.GetUntrustedURL(context.Background(), second); err == nil {
		t.Fatal("second untrusted loopback artwork was allowed")
	}
	if requests.Load() != 0 {
		t.Fatal("blocked artwork reached the private origin")
	}
	if got := strings.Count(logs.String(), "Remote artwork origin blocked by network safety policy"); got != 1 {
		t.Fatalf("blocked-origin log count = %d, want 1: %s", got, logs.String())
	}
	if strings.Contains(logs.String(), "credential") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("blocked-origin log leaked URL details: %s", logs.String())
	}

	if failing := images.FailingHosts(); len(failing) != 1 || failing[0].Loopback != "127.0.0.1" ||
		strings.Contains(failing[0].LastError, "secret") {
		t.Fatalf("guarded loopback diagnosis = %+v", failing)
	}

	trusted := safefetch.WithTrustedOriginFor(context.Background(), srv.URL, first)
	if data, ct, err := images.GetUntrustedURL(trusted, first); err != nil || ct != "image/png" || sniff(data) != ct {
		t.Fatalf("trusted SVG logo: content type %q, error %v; want PNG", ct, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("trusted artwork requests = %d, want 1", requests.Load())
	}

	// A listed host works too. What it loaded is not for anybody without the grant.
	listed := safefetch.WithTrustedHosts(context.Background(), []string{strings.TrimPrefix(srv.URL, "http://")})
	if _, _, err := images.GetUntrustedURL(listed, second); err != nil {
		t.Fatalf("artwork from a listed host: %v", err)
	}
	if _, _, err := images.GetUntrustedURL(context.Background(), second); err == nil {
		t.Fatal("artwork from a listed host was served without the grant")
	}
	if ctx, ok := safefetch.CopyTrustFor(context.Background(), listed, second); !ok {
		t.Fatal("a later refresh in the background loses the grant")
	} else if _, ok := safefetch.CopyTrustFor(context.Background(), ctx, "http://192.168.1.71/two.svg"); ok {
		t.Fatal("the grant covers another host")
	}
}
