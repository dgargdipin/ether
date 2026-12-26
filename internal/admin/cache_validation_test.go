package admin_test

import (
	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"testing"
)

func TestCachePolicyValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*config.Cache)
		field  string
	}{
		{"bad content", func(c *config.Cache) { c.PreloadContent = "all-files" }, "cache.preloadContent"},
		{"bad blend", func(c *config.Cache) { v := 101; c.PreloadHouseholdWeight = &v }, "cache.preloadHouseholdWeight"},
		{"bad household", func(c *config.Cache) { c.PreloadHouseholdScope = "everybody" }, "cache.preloadHouseholdScope"},
		{"no chosen viewers", func(c *config.Cache) { c.PreloadEnabled = true; c.PreloadHouseholdScope = "viewers" }, "cache.preloadHouseholdViewers"},
		{"too many chosen viewers", func(c *config.Cache) { c.PreloadHouseholdViewers = make([]int64, 65) }, "cache.preloadHouseholdViewers"},
		{"oversized episode window", func(c *config.Cache) { c.PreloadEpisodesAhead = 25 }, "cache.preloadEpisodesAhead"},
		{"unbounded history", func(c *config.Cache) { c.PreloadHistoryDays = 731 }, "cache.preloadHistoryDays"},
		{"bad mode", func(c *config.Cache) { c.Mode = "infinite-magic" }, "cache.mode"},
		{"negative retention", func(c *config.Cache) { c.RetentionDays = -1 }, "cache.retentionDays"},
		{"oversized warm", func(c *config.Cache) { c.DetailBytes = 65 << 20 }, "cache.detailBytes"},
		{"shelf exceeds total", func(c *config.Cache) { c.PreloadBudgetBytes = c.BudgetBytes + 1 }, "cache.preloadBudgetBytes"},
		{"shelf without disk", func(c *config.Cache) { c.Mode = "off"; c.PreloadEnabled = true; c.PreloadBudgetBytes = 1 << 30 }, "cache.preloadEnabled"},
		{"unbounded count", func(c *config.Cache) { c.PreloadMaxTitles = 5001 }, "cache.preloadMaxTitles"},
		{"oversized playback read-ahead", func(c *config.Cache) { v := 31; c.PlaybackReadAheadMinutes = &v }, "cache.playbackReadAheadMinutes"},
		{"negative playback read-ahead", func(c *config.Cache) { v := -1; c.PlaybackReadAheadMinutes = &v }, "cache.playbackReadAheadMinutes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults(t.TempDir())
			tc.mutate(&cfg.Cache)
			for _, e := range admin.ValidateConfig(cfg) {
				if e.Field == tc.field {
					return
				}
			}
			t.Fatalf("missing validation for %s", tc.field)
		})
	}
	cfg := config.Defaults(t.TempDir())
	cfg.Cache.BudgetBytes = 20 << 40
	cfg.Cache.PreloadEnabled = true
	cfg.Cache.PreloadBudgetBytes = 18 << 40
	cfg.Cache.PreloadMaxTitles = 2500
	cfg.Cache.PreloadSource = "smart"
	cfg.Cache.PreloadContent = "mixed"
	zero := 0
	cfg.Cache.PreloadHouseholdWeight = &zero
	cfg.Cache.PreloadEpisodesAhead = 24
	cfg.Cache.PreloadHouseholdScope = "home"
	if errs := admin.ValidateConfig(cfg); len(errs) > 0 {
		t.Fatal(errs)
	}
}

func TestPassThroughAndUnlimitedCacheDoNotReopenSetup(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	cfg.Cache.BudgetBytes = 0
	for _, mode := range []string{"off", "demand"} {
		cfg.Cache.Mode = mode
		steps, _ := admin.SetupStatus(cfg)
		for _, step := range steps {
			if step.ID == "cache" && !step.Complete {
				t.Fatalf("mode %s reopened cache setup", mode)
			}
		}
	}
}

func TestUsenetParallelismValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*config.Usenet)
		field  string
	}{
		{"oversized read-ahead", func(u *config.Usenet) { u.ReadAheadParallel = config.MaxUsenetReadAheadParallel + 1 }, "usenet.readAheadParallel"},
		{"negative read", func(u *config.Usenet) { u.ReadParallel = -1 }, "usenet.readParallel"},
		{"oversized prefetch", func(u *config.Usenet) { u.PrefetchParallel = config.MaxUsenetPrefetchParallel + 1 }, "usenet.prefetchParallel"},
		{"oversized share", func(u *config.Usenet) { u.PrefetchSharePercent = 91 }, "usenet.prefetchSharePercent"},
		{"share below the minimum", func(u *config.Usenet) { u.PrefetchSharePercent = config.MinUsenetPrefetchSharePercent - 1 }, "usenet.prefetchSharePercent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults(t.TempDir())
			tc.mutate(&cfg.Usenet)
			for _, e := range admin.ValidateConfig(cfg) {
				if e.Field == tc.field {
					return
				}
			}
			t.Fatalf("missing validation for %s", tc.field)
		})
	}
	cfg := config.Defaults(t.TempDir())
	cfg.Usenet.ReadAheadParallel, cfg.Usenet.ReadParallel, cfg.Usenet.PrefetchParallel, cfg.Usenet.PrefetchSharePercent = 32, 32, 16, 50
	for _, e := range admin.ValidateConfig(cfg) {
		if len(e.Field) > 7 && e.Field[:7] == "usenet." && e.Field != "usenet.providers" {
			t.Errorf("valid parallelism rejected: %+v", e)
		}
	}
}
