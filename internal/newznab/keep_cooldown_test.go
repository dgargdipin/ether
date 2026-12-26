package newznab

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepAddonCooldown(t *testing.T) {
	for _, who := range []string{"keep", "play"} {
		calls := map[string]int{}
		limited := true
		backend := funcBackend{search: func(ctx context.Context, _ core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
			if err := reserve(ctx, "hit"); err != nil {
				return nil, err
			}
			if core.KeepWork(ctx) {
				calls["keep"]++
			} else {
				calls["play"]++
			}
			if limited {
				return nil, &RateLimitError{RetryAfter: "600"}
			}
			return []core.Release{{ID: "r", Name: "Film.2020.1080p", GUID: "g"}}, nil
		}}
		cfg := testConfig("https://addon.invalid")
		cfg.Kind, cfg.Definition = "addon", "plugin"
		clock := &fakeClock{t: time.Unix(1800000000, 0)}
		c := New(cfg, store.OpenTest(t), Options{Now: clock.now, Backend: func(config.Indexer) (Backend, error) { return backend, nil }})
		first := core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep)
		if who == "play" {
			first, _ = playCtx(core.WithExplicitPlay(t.Context()))
		}
		_, err := c.Search(first, core.SearchRequest{Type: core.TypeMovie, Title: "Other", Year: 2019})
		if !errors.Is(err, core.ErrBudgetExhausted) || !core.SourceRetryAt(err).Equal(clock.now().Add(10*time.Minute)) {
			t.Fatal(who, err)
		}
		limited = false
		play, _ := playCtx(core.WithExplicitPlay(t.Context()))
		next := core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2020}
		if _, err := c.Search(first, next); !errors.Is(err, core.ErrBudgetExhausted) {
			t.Error("no cooldown", who, err)
		}
		if who == "keep" {
			if rows, err := c.Search(play, next); err != nil || len(rows) != 1 || rows[0].ID != "r" || calls["play"] == 0 {
				t.Error("Play inherited Keep pause", rows, err)
			}
		}
		clock.add(11 * time.Minute)
		before := calls[who]
		if rows, err := c.Search(first, core.SearchRequest{Type: core.TypeMovie, Title: "Recovered", Year: 2021}); err != nil || len(rows) != 1 || rows[0].ID != "r" || calls[who] == before {
			t.Fatal("no recovery", who, rows, err)
		}
	}
}
