package artwork

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestPluginArtworkRedirectPolicyScopesCachedBytes(t *testing.T) {
	const original = "http://covers.example.test/cover?id=a%26b"
	const redirected = "http://archive.example.test/cover.png?key=c%26d"
	data := testPNG(t, color.RGBA{R: 80, A: 255})
	var archiveRequests atomic.Int32
	covers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("id") != "a&b" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, redirected, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(covers.Close)
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		archiveRequests.Add(1)
		if r.URL.Query().Get("key") != "c&d" || r.Referer() != "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	}))
	t.Cleanup(archive.Close)
	images := NewImages(ImagesOptions{Guard: testGuard(map[string]*httptest.Server{
		"covers.example.test": covers, "archive.example.test": archive,
	})})
	t.Cleanup(images.Close)
	allow := func(allowArchive bool) func(context.Context, *url.URL) (context.Context, error) {
		return func(ctx context.Context, u *url.URL) (context.Context, error) {
			if u.Host == "covers.example.test" || (allowArchive && u.Host == "archive.example.test") {
				return ctx, nil
			}
			return ctx, errors.New("host permission denied")
		}
	}
	ctx := context.Background()
	if got, ct, err := images.GetPluginArtworkURL(ctx, original, "both-hosts", allow(true)); err != nil || ct != "image/png" || !bytes.Equal(got, data) {
		t.Fatalf("permitted redirect: content type %q, error %v", ct, err)
	}
	if got, _, err := images.GetPluginArtworkURL(ctx, original, "original-host", allow(false)); err == nil || len(got) != 0 {
		t.Fatalf("denied redirect served %d bytes with error %v", len(got), err)
	}
	if got := archiveRequests.Load(); got != 1 {
		t.Fatalf("redirect target received %d requests, want 1", got)
	}
}

func TestPluginArtworkAuthorizationDenialNotNegativeCached(t *testing.T) {
	const original = "http://covers.example.test/cover.png"
	const redirected = "http://archive.example.test/cover.png"
	data := testPNG(t, color.RGBA{G: 140, B: 200, A: 255})
	covers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirected, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(covers.Close)
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(data)
	}))
	t.Cleanup(archive.Close)
	images := NewImages(ImagesOptions{Guard: testGuard(map[string]*httptest.Server{
		"covers.example.test": covers, "archive.example.test": archive,
	})})
	t.Cleanup(images.Close)

	allowArchive := false
	authorize := func(ctx context.Context, u *url.URL) (context.Context, error) {
		if u.Host == "covers.example.test" || (allowArchive && u.Host == "archive.example.test") {
			return ctx, nil
		}
		return ctx, errors.New("host permission denied")
	}

	ctx := context.Background()
	if _, _, err := images.GetPluginArtworkURL(ctx, original, "same-scope", authorize); err == nil {
		t.Fatalf("expected denied redirect to fail")
	}
	allowArchive = true
	got, ct, err := images.GetPluginArtworkURL(ctx, original, "same-scope", authorize)
	if err != nil || ct != "image/png" || !bytes.Equal(got, data) {
		t.Fatalf("retry after authorization allowed: ct=%q err=%v (denial must not be negative-cached)", ct, err)
	}
}
