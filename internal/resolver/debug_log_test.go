package resolver

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type captureHandler struct {
	mu      *sync.Mutex
	records *[]capturedLog
}

func newCaptureHandler() (*captureHandler, *[]capturedLog) {
	recs := &[]capturedLog{}
	return &captureHandler{mu: &sync.Mutex{}, records: recs}, recs
}

func (h *captureHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= slog.LevelDebug
}

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	*h.records = append(*h.records, capturedLog{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(_ string) slog.Handler      { return h }

func TestResolverDebugLoggingLifecycle(t *testing.T) {
	handler, records := newCaptureHandler()
	logger := slog.New(handler)

	idx := &fakeIndexer{
		releases: []core.Release{
			{
				ID:      "rel-bad-quality",
				Name:    "The.Matrix.1999.2160p.BluRay.x265-TOO_HIGH",
				Indexer: "private-indexer-canary",
				Size:    20 * 1024 * 1024 * 1024,
				Info:    core.ReleaseInfo{Title: "The Matrix", Year: 1999, Height: 2160, VideoCodec: "hevc"},
			},
			{
				ID:      "rel-winner",
				Name:    "The.Matrix.1999.1080p.BluRay.x264-GOOD",
				Indexer: "private-indexer-canary",
				Size:    10 * 1024 * 1024 * 1024,
				Info:    core.ReleaseInfo{Title: "The Matrix", Year: 1999, Height: 1080, VideoCodec: "x264"},
			},
		},
	}
	health := fakeHealth{}
	cfg := testCfg()
	svc := New(idx, health, nil, cfg, Options{
		Logger: logger,
		Now:    func() time.Time { return time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC) },
	})

	title := &core.Title{
		Key:   42,
		Type:  core.MediaMovie,
		Title: "The Matrix",
		Year:  1999,
		IDs:   core.IDs{IMDB: "tt0133093"},
	}

	// 1. Live search resolution with one rejected candidate and one winner.
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{
		Title: title,
		Client: core.ClientCaps{
			MaxHeight: 1080,
		},
	})
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if res.Release.ID != "rel-winner" {
		t.Fatalf("expected rel-winner, got %s", res.Release.ID)
	}

	var sawStart, sawEnd bool
	for _, rec := range *records {
		for _, secret := range []string{"private-indexer-canary", "rel-winner", "TOO_HIGH", "x264-GOOD"} {
			if strings.Contains(fmt.Sprint(rec.attrs), secret) {
				t.Errorf("source identifier %q leaked into debug log: %+v", secret, rec.attrs)
			}
		}
		switch rec.msg {
		case "resolver: resolve start":
			sawStart = true
			if rec.attrs["title_key"] != core.RatingKey(42) {
				t.Errorf("unexpected title_key in resolve start: %v", rec.attrs["title_key"])
			}
		case "resolver: resolve end":
			sawEnd = true
			if rec.attrs["title_key"] != core.RatingKey(42) {
				t.Errorf("unexpected title_key in resolve end: %v", rec.attrs["title_key"])
			}
			if rec.attrs["chosen_ref"] != logredact.Fingerprint("rel-winner") {
				t.Errorf("expected opaque winner reference, got %v", rec.attrs["chosen_ref"])
			}
			if _, ok := rec.attrs["chosen_score"]; !ok {
				t.Error("expected chosen_score in resolve end")
			}
			if rec.attrs["candidates_total"] != int64(2) {
				t.Errorf("expected candidates_total=2, got %v", rec.attrs["candidates_total"])
			}
			if rec.attrs["candidates_rejected"] != int64(1) {
				t.Errorf("expected candidates_rejected=1, got %v", rec.attrs["candidates_rejected"])
			}
			if _, ok := rec.attrs["rejection_summary"]; !ok {
				t.Error("expected rejection_summary in resolve end")
			}
		}
	}
	if !sawStart {
		t.Error("expected 'resolver: resolve start' debug log")
	}
	if !sawEnd {
		t.Error("expected 'resolver: resolve end' debug log")
	}
}

func TestResolverDebugLoggingFollowsConfiguredLevelGate(t *testing.T) {
	defer debuggate.Set(nil)
	handler, records := newCaptureHandler()
	idx := &fakeIndexer{releases: []core.Release{{
		ID: "rel-winner", Name: "The.Matrix.1999.1080p.BluRay.x264-GOOD", Indexer: "private-indexer-canary", Size: 10 << 30,
		Info: core.ReleaseInfo{Title: "The Matrix", Year: 1999, Height: 1080, VideoCodec: "x264"},
	}}}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{
		Logger: slog.New(handler),
		Now:    func() time.Time { return time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC) },
	})
	title := &core.Title{Key: 42, Type: core.MediaMovie, Title: "The Matrix", Year: 1999, IDs: core.IDs{IMDB: "tt0133093"}}
	req := core.ResolveRequest{Title: title, Client: core.ClientCaps{MaxHeight: 1080}}

	debuggate.Set(func(context.Context) bool { return false })
	if _, err := svc.Resolve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	for _, rec := range *records {
		if rec.level == slog.LevelDebug {
			t.Fatalf("debug record built with the configured level at Info: %+v", rec)
		}
	}

	debuggate.Set(func(context.Context) bool { return true })
	if _, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: &core.Title{Key: 43, Type: core.MediaMovie, Title: "The Matrix", Year: 1999, IDs: core.IDs{IMDB: "tt0133093"}}, Client: core.ClientCaps{MaxHeight: 1080}}); err != nil {
		t.Fatal(err)
	}
	var sawDebug bool
	for _, rec := range *records {
		sawDebug = sawDebug || rec.level == slog.LevelDebug
	}
	if !sawDebug {
		t.Fatal("expected debug records once the configured level allows Debug")
	}
}
