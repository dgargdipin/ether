package clientlaunch

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRuntimeAssetResponses(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	body := bytes.Repeat([]byte("binary fixture\x00\x01"), 1024)
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	access := Access{PluginID: "test-plugin", LibraryKey: "test-library"}
	allowed := true
	checks := 0
	s := Service{
		Now: func() time.Time { return now },
		Check: func(_ context.Context, viewer int64, item string) (Access, error) {
			checks++
			if viewer != 7 || item != "test-item" || !allowed {
				return Access{}, errors.New("not allowed")
			}
			return access, nil
		},
		Open: func(_ context.Context, got Access, _ Plan, name string) (Resource, error) {
			if got != access || name != "data/module.wasm" {
				t.Fatalf("unexpected open: %+v %q", got, name)
			}
			return Resource{Reader: testResource{bytes.NewReader(body)}, MIME: "application/wasm", Name: "module.wasm", Digest: digest}, nil
		},
	}
	const base = "https://ether.example"
	issued, err := s.Issue(7, "test-item", "test-title", Plan{Script: "entry.mjs", Descriptor: json.RawMessage(`{}`)}, base, base, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var reply launchResponse
	if err := json.Unmarshal(issued, &reply); err != nil {
		t.Fatal(err)
	}
	asset := strings.TrimSuffix(reply.PlayerURL, "player/") + "data/module.wasm"
	get := func(status int, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, asset, nil)
		for key, value := range headers {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("GET with %v returned %d, want %d", headers, w.Code, status)
		}
		return w
	}

	gz := get(http.StatusOK, map[string]string{"Accept-Encoding": "br, gzip;q=0.8"})
	if gz.Header().Get("Content-Encoding") != "gzip" || gz.Header().Get("Content-Length") != "" ||
		gz.Header().Get("Cache-Control") != "private, no-cache" ||
		!strings.Contains(strings.Join(gz.Header().Values("Vary"), ","), "Accept-Encoding") {
		t.Fatalf("unexpected gzip headers: %v", gz.Header())
	}
	compressedSize := gz.Body.Len()
	reader, err := gzip.NewReader(gz.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, body) || compressedSize >= len(body) {
		t.Fatalf("gzip did not round trip or shrink: %d encoded, %d decoded: %v", compressedSize, len(got), err)
	}
	t.Logf("fixture payload: %d identity bytes, %d gzip bytes", len(body), compressedSize)

	head := httptest.NewRequest(http.MethodHead, asset, nil)
	head.Header.Set("Accept-Encoding", "gzip")
	headResponse := httptest.NewRecorder()
	s.ServeHTTP(headResponse, head)
	if headResponse.Code != http.StatusOK || headResponse.Body.Len() != 0 ||
		headResponse.Header().Get("ETag") != gz.Header().Get("ETag") ||
		headResponse.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("unexpected HEAD: %d, %v, %d bytes", headResponse.Code, headResponse.Header(), headResponse.Body.Len())
	}

	partial := get(http.StatusPartialContent, map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=2-7"})
	identityTag := `"sha256-` + digest + `"`
	if partial.Header().Get("Content-Encoding") != "" || !bytes.Equal(partial.Body.Bytes(), body[2:8]) ||
		partial.Header().Get("Content-Range") != fmt.Sprintf("bytes 2-7/%d", len(body)) ||
		partial.Header().Get("ETag") != identityTag {
		t.Fatalf("unexpected range response: %v %q", partial.Header(), partial.Body)
	}
	gzipTag := gz.Header().Get("ETag")
	if !strings.HasPrefix(gzipTag, `"sha256-`+digest) || gzipTag == identityTag {
		t.Fatalf("gzip validator %q does not identify the encoded representation", gzipTag)
	}
	for _, headers := range []map[string]string{
		{"If-None-Match": identityTag, "Accept-Encoding": "*;q=1, gzip;q=0"},
		{"If-None-Match": gzipTag, "Accept-Encoding": "gzip"},
	} {
		w := get(http.StatusNotModified, headers)
		if w.Body.Len() != 0 || w.Header().Get("ETag") != headers["If-None-Match"] ||
			w.Header().Get("Cache-Control") != "private, no-cache" {
			t.Fatalf("unexpected 304: %v, %d bytes", w.Header(), w.Body.Len())
		}
	}

	allowed = false
	now = now.Add(accessTTL - time.Nanosecond)
	get(http.StatusNotModified, map[string]string{"If-None-Match": identityTag})
	if checks != 1 {
		t.Fatalf("warm ticket checked access %d times, want 1", checks)
	}
	now = now.Add(time.Nanosecond)
	get(http.StatusNotFound, map[string]string{"If-None-Match": identityTag})
	get(http.StatusNotFound, nil)
	if checks != 2 {
		t.Fatalf("expired verdict did not refresh exactly once: %d checks", checks)
	}

	allowed = true
	now = now.Add(accessTTL)
	get(http.StatusOK, nil)
	if checks != 3 {
		t.Fatalf("denial did not expire: %d checks", checks)
	}
	now = reply.ExpiresAt
	get(http.StatusNotFound, nil)
	if checks != 3 {
		t.Fatalf("expired ticket reached policy: %d checks", checks)
	}
}
