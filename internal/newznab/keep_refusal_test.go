package newznab

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type skippedSource struct{ funcBackend }

func (skippedSource) SkipKeep(context.Context) bool { return true }

// A policy refusal before dispatch is neither an answer nor a failed probe.
func TestKeepRefusalBreaker(t *testing.T) {
	for _, reason := range []string{"no session", "tunnel", "single allowance", "plugin allowance", "daily share", "empty answer"} {
		for _, probe := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/probe=%t", reason, probe), func(t *testing.T) {
				now := time.Unix(1800000000, 0)
				ctx := core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep)
				cfg := testConfig("https://index.invalid")
				cfg.Kind, cfg.Definition = config.IndexerKindCardigann, "private"
				cfg.DailyLimit = 10
				cfg.UnlimitedDailyLimit = false
				backend := funcBackend{search: func(ctx context.Context, _ core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
					switch reason {
					case "tunnel", "single allowance":
						t.Fatal("skipped source ran")
					case "no session":
						return nil, nil
					case "plugin allowance":
						return nil, core.ErrBudgetExhausted
					}
					return nil, reserve(ctx, "hit")
				}}
				var source Backend = backend
				if reason == "tunnel" || reason == "single allowance" {
					source = skippedSource{backend}
				}
				c := New(cfg, nil, Options{Now: func() time.Time { return now }, Backend: func(config.Indexer) (Backend, error) { return source, nil }})
				if reason == "daily share" {
					for range 5 {
						if err := c.reserve(ctx, "hit"); err != nil {
							t.Fatal(err)
						}
					}
				}
				br := c.searchBreaker(ctx)
				br.failures = 1
				if probe {
					br.openUntil = now.Add(-time.Second)
					br.trips = 1
					br.outageAt = now.Add(-time.Minute)
				}
				state := func() string {
					return fmt.Sprint(br.failures, br.trips, br.openUntil, br.outageAt, br.probing, br.rampLimit, br.rampOK, br.inFlight, br.epoch, br.n, c.Health(ctx))
				}
				before := state()
				var verdict bool
				c.setOnEvent(func(e Event) {
					if !e.BudgetExhausted && e.Kind == "search" {
						verdict = true
					}
				})
				rows, err := c.Search(ctx, core.SearchRequest{Title: "Signal", Type: core.TypeMovie, Year: 1999})
				if len(rows) != 0 || err != nil && !errors.Is(err, core.ErrBudgetExhausted) {
					t.Fatal(rows, err)
				}
				if reason == "empty answer" {
					if !verdict || br.failures != 0 || !br.openUntil.IsZero() {
						t.Fatal("real answer lost", state())
					}
				} else if after := state(); after != before || verdict {
					t.Fatalf("before %s after %s health event %v", before, after, verdict)
				}
			})
		}
	}
}
