package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestCacheStartupFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		storage      string
		blockDefault bool
	}{
		{name: "local folder unavailable", storage: "local"},
		{name: "NAS folder unavailable", storage: "shared"},
		{name: "default folder also unavailable", storage: "shared", blockDefault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var unavailable, fallback string
			a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) {
				fallback = cfg.Cache.Dir
				unavailable = filepath.Join(filepath.Dir(fallback), "unavailable-cache")
				if tc.storage == "local" {
					if err := os.WriteFile(unavailable, nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.blockDefault {
					if err := os.WriteFile(fallback, nil, 0600); err != nil {
						t.Fatal(err)
					}
					fallback = filepath.Join(filepath.Dir(fallback), "cache-fallback")
				}
				policy := cfg.Cache
				policy.Dir, policy.Storage = unavailable, tc.storage
				cfg.SetCachePolicy(policy)
			})
			if a.cache.Directory() != fallback || a.cache.Shared() || a.cache.HasDiskBackend() == tc.blockDefault {
				t.Fatalf("unexpected cache backend: folder %q, shared %v, pass-through %v",
					a.cache.Directory(), a.cache.Shared(), !a.cache.HasDiskBackend())
			}
			if issue := a.cacheStartupIssue; issue == nil || issue.dir != unavailable || issue.reason == nil {
				t.Fatalf("missing startup issue for %q: %+v", unavailable, issue)
			}
			if saved := a.cfg.Read().Cache.Dir; saved != unavailable {
				t.Fatalf("saved folder was replaced with %q", saved)
			}
		})
	}
}
