package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/startup"
)

func TestLegacyMediaCopyRunsAfterStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(dir, "media")
	if err := cfg.Update(func(c *config.Config) error {
		c.Cache.Dir = cacheDir
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// An existing destination forces the verified copy path without needing
	// two mounted filesystems in the test runner.
	if err := os.MkdirAll(filepath.Join(cacheDir, "plugin-media"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacyDir := filepath.Join(dir, "blobcache")
	legacy, err := blobcache.Open(legacyDir)
	if err != nil {
		t.Fatal(err)
	}
	const namespace, key = "example-library", "game.bin"
	ref, putErr := legacy.Namespace(namespace, blobcache.Quota{}).Put(ctx, key, strings.NewReader("data"), 4)
	closeErr := legacy.Close()
	if putErr != nil || closeErr != nil {
		t.Fatalf("write legacy media: %v, close: %v", putErr, closeErr)
	}
	digest, err := blobcache.ParseRef(string(ref))
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(legacyDir, namespace, digest[:2], digest)

	front := newFrontDoor(startup.NewTracker("test", nil), quietLog())
	server := cfg.Get().Server
	server.Port, server.ConsolePort, server.BindAddress = 0, 0, "127.0.0.1"
	if err := front.bind(server, false); err != nil {
		t.Fatal(err)
	}
	defer front.close()
	a, err := New(ctx, Options{DataDir: dir, Logger: quietLog(), front: front,
		diskUsage: func() (int64, int64, error) { return 1 << 40, 1 << 39, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("startup consumed the legacy file before serving: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for {
		if _, err := os.Stat(source); os.IsNotExist(err) {
			if !a.tracker.Snapshot().Ready {
				t.Fatal("legacy media moved before the server was ready")
			}
			break
		} else if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatal("background media import did not finish")
		}
	}
	if got, ok := a.mediaFiles.Namespace(namespace, blobcache.Quota{}).LookupKey(key); !ok || got != ref {
		t.Fatalf("imported reference = %q, want %q", got, ref)
	}
}

func TestMediaFileExplorerProtectsReadsAndClearsFile(t *testing.T) {
	a := setupTestApp(t, true)
	ns := a.mediaFiles.Namespace("test-games", blobcache.Quota{})
	ref, err := ns.Put(context.Background(), "test/game.iso", strings.NewReader("data"), 4)
	if err != nil {
		t.Fatal(err)
	}
	handler := a.cacheHandler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	r, err := ns.Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const snapshotPath = "/?files=1"
	w := call(http.MethodGet, snapshotPath, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("cold file snapshot: %d %s", w.Code, w.Body)
	}
	a.cacheSnapshots.mu.Lock()
	done := a.cacheSnapshots.withFiles.refreshDone
	a.cacheSnapshots.mu.Unlock()
	// The refresh may have finished before we read its channel.
	if done != nil {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("waiting for file snapshot: %v", ctx.Err())
		}
	}
	w = call(http.MethodGet, snapshotPath, "")
	if w.Code != http.StatusOK {
		t.Fatalf("ready file snapshot: %d %s", w.Code, w.Body)
	}
	var snap struct {
		Used, ProtectedBytes int64
		Files                []struct {
			Name, Library, Ref string
			InUse              bool
			Size               int64
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Used < 4 || snap.ProtectedBytes < 4 || len(snap.Files) != 1 || snap.Files[0].Ref != string(ref) || snap.Files[0].Name != "game.iso" || snap.Files[0].Library != "test-games" || !snap.Files[0].InUse || snap.Files[0].Size != 4 {
		t.Fatalf("unexpected snapshot %+v", snap)
	}
	body := `{"libraryKey":"test-games","ref":"` + string(ref) + `"}`
	if w := call(http.MethodPost, "/clear-file", body); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"cache_file_in_use"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if data, err := io.ReadAll(r); err != nil || string(data) != "data" {
		t.Fatalf("read protected file: got %q, err %v", data, err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodPost, "/clear-file", body); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"freedBytes":4`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, ok := ns.LookupKey("test/game.iso"); ok {
		t.Fatal("cleared file still present")
	}
}

func TestMediaFilesDebugMissFollowsConfiguredLevel(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		debuggate.Set(nil)
	})
	a := setupTestApp(t, true)
	ns := a.mediaFiles.Namespace("debug-level-test", blobcache.Quota{})
	if _, err := ns.OpenByKey("missing"); !errors.Is(err, blobcache.ErrNotFound) {
		t.Fatalf("cache miss: %v", err)
	}
	if got := a.logs.Entries(0, "", "blobcache: miss"); len(got) != 0 {
		t.Fatalf("app media cache emitted %d debug miss records at Info", len(got))
	}
}
