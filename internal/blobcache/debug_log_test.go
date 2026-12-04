package blobcache

import (
	"bytes"
	"context"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestBlobcacheDebugLogHashesKeysAndIsRaceFreeWithNamespace(t *testing.T) {
	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, buf: &buf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cache, err := Open(t.TempDir(), Options{Logger: logger, Unified: true, Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	const namespace = "private-namespace-12345"
	ns := cache.Namespace(namespace, Quota{})
	secretKey := "private/movie-secret-key-98765"

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				cache.Namespace(namespace, Quota{})
				runtime.Gosched()
			}
		}
	}()
	go func() {
		defer wg.Done()
		defer close(done)
		for range 20 {
			if _, err := ns.Put(context.Background(), secretKey, strings.NewReader("payload"), int64(len("payload"))); err != nil {
				t.Errorf("Put: %v", err)
				return
			}
			_, _ = ns.OpenByKey("missing-" + secretKey)
		}
	}()
	wg.Wait()

	if !cache.options.Unified {
		t.Fatal("test must exercise the unified put path")
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if !strings.Contains(out, "unified=true") {
		t.Fatalf("expected unified put debug output, got %q", out)
	}
	if !strings.Contains(out, "key_hash=") {
		t.Fatalf("expected key_hash in debug output, got %q", out)
	}
	if !strings.Contains(out, "namespace_hash=") || strings.Contains(out, namespace) || strings.Contains(out, secretKey) {
		t.Fatalf("expected hashed namespace and cache keys in debug output: %q", out)
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
