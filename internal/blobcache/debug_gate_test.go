package blobcache

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

type gateBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *gateBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *gateBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A cache on the default logger skips its debug records when the configured
// level doesn't want them, even though the default logger (behind the console
// buffer) reports Debug as enabled.
func TestDefaultLoggerCacheFollowsDebugGate(t *testing.T) {
	var out gateBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)
	defer debuggate.Set(nil)

	cache, err := Open(t.TempDir(), Options{Unified: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	ns := cache.Namespace("lib-gate", Quota{})

	debuggate.Set(func(context.Context) bool { return false })
	_, _ = ns.OpenByKey("missing")
	if strings.Contains(out.String(), "blobcache: miss") {
		t.Fatalf("debug record built although the configured level is Info: %q", out.String())
	}

	debuggate.Set(func(context.Context) bool { return true })
	_, _ = ns.OpenByKey("missing")
	if !strings.Contains(out.String(), "blobcache: miss") {
		t.Fatalf("expected a miss record at configured Debug, got %q", out.String())
	}
}
