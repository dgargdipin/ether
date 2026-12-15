package newznab

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// seasonFake answers every search of a season lookup from one season request
// that the source answers with a rate limit.
type seasonFake struct {
	fakeBackend
	ended func(context.Context)
}

func (f *seasonFake) AnswersSeason(context.Context) bool                   { return true }
func (f *seasonFake) ReadsSeason(context.Context, core.SearchRequest) bool { return true }

func (f *seasonFake) Search(ctx context.Context, _ core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	err := GuardSeasonRequest(ctx, func(ctx context.Context) (int, error) {
		if err := reserve(ctx, "hit"); err != nil {
			return 0, err
		}
		return 0, &RateLimitError{RetryAfter: "3600", Err: errors.New("429 Too Many Requests")}
	})
	f.ended(ctx)
	return nil, err
}

// The season request records its rate limit before it ends, so the next
// request of the lookup sees it, and records it once.
func TestSeasonRequestRecordsItsRateLimitBeforeItEnds(t *testing.T) {
	var logs bytes.Buffer
	fb := &seasonFake{}
	cfg := config.Indexer{ID: "addon", Name: "Add-on", Kind: config.IndexerKindAddon, Enabled: true}
	c := New(cfg, nil, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil)), Backend: func(config.Indexer) (Backend, error) { return fb, nil }})
	var until time.Time
	fb.ended = func(ctx context.Context) { until, _ = c.rateLimitUntil(ctx) }
	_, err := c.Search(core.WithSeasonLookup(t.Context()), core.SearchRequest{Type: core.TypeEpisode, Title: "Show", Season: 1, Episode: 2})
	if !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("err = %v, want the rate limit", err)
	}
	if !until.After(time.Now()) {
		t.Fatal("the rate limit was not recorded when the season request ended")
	}
	if n := strings.Count(logs.String(), "indexer asked Ether to slow down"); n != 1 {
		t.Fatalf("rate limit recorded %d times, want once", n)
	}
}
