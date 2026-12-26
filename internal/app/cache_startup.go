package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/vault"
)

type cacheStartupIssue struct {
	dir    string
	reason error
}

func (a *App) openStartupCache(ctx context.Context, cfg config.Config) (vault.Store, error) {
	configured := cfg.Cache
	persistent := a.cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache)
	local, err := a.tryCacheBackend(ctx, configured, cfg.SharedCache != nil, !persistent)
	if err == nil {
		return local, nil
	}
	a.cacheStartupIssue = &cacheStartupIssue{dir: configured.Dir, reason: err}
	a.log.Warn("Could not open the configured cache folder", "folder", configured.Dir, "err", err)

	fallback := configured
	fallback.Dir = config.Defaults(a.opts.DataDir).Cache.Dir
	fallback.Storage = "local"
	fallback.NASShare, fallback.Username, fallback.Password = "", "", ""
	if persistent && filepath.Clean(fallback.Dir) != filepath.Clean(configured.Dir) {
		local, err = a.tryCacheBackend(ctx, fallback, false, false)
		if err == nil {
			return local, nil
		}
		a.log.Warn("Could not open the default cache folder", "folder", fallback.Dir, "err", err)
	}
	// Playback still needs the release library and other small files.
	// Keep them away from the unusable default folder in pass-through mode.
	fallback.Dir = filepath.Join(a.opts.DataDir, "cache-fallback")
	fallback.Mode = "off"
	return a.tryCacheBackend(ctx, fallback, false, true)
}

func (a *App) tryCacheBackend(ctx context.Context, policy config.Cache, sharedPolicy, passThrough bool) (vault.Store, error) {
	dir := policy.Dir
	var (
		cache *segcache.Cache
		err   error
	)
	switch {
	case passThrough:
		cache = segcache.OpenPassThrough(dir, a.log)
	case policy.Storage == "shared":
		if !sharedPolicy && policy.NASShare == "" {
			return nil, errors.New("Save the Shared NAS settings before starting Ether with this folder.")
		}
		if policy.NASShare == "" {
			cache, err = segcache.OpenShared(dir, policy.BudgetBytes, a.db, a.cacheNodeID(), a.log)
		} else {
			var offline error
			dir = filepath.Join(a.opts.DataDir, "cache-nas-local")
			cache, offline, err = segcache.OpenNAS(dir, cacheNAS(policy), policy.BudgetBytes, a.db, a.cacheNodeID(), a.log)
			if offline != nil {
				a.cacheStartupIssue = &cacheStartupIssue{dir: policy.NASShare, reason: offline}
				a.log.Warn("Could not open the shared NAS cache", "err", offline)
			}
		}
	default:
		if err = segcache.ValidateLocalMount(dir); err == nil {
			cache, err = segcache.Open(dir, policy.BudgetBytes, a.log)
		}
	}
	if err != nil {
		return nil, err
	}

	a.cache = cache
	shared := policy.Storage == "shared" && policy.NASShare == ""
	local, err := vault.Open(ctx, vault.Options{
		Dir: filepath.Join(dir, "vault"), DB: a.db, Sealer: a.cfg,
		NodeID: a.cacheNodeID(), Shared: shared, CapBytes: policy.LibraryBudgetBytes,
		Logger: a.log.With("component", "vault"), Events: a.eventBus,
		PinnedReleases: a.vaultPinnedReleases(shared),
	})
	if err != nil {
		_ = cache.Close()
		return nil, fmt.Errorf("open release library: %w", err)
	}
	disk := a.opts.diskUsage
	if disk == nil {
		disk = cache.NASDiskUsage()
	}
	if disk == nil {
		disk = func() (int64, int64, error) { return admin.DiskUsage(dir) }
	}
	closeStart := len(a.closers)
	a.closers = append(a.closers, func() {
		if err := cache.Close(); err != nil {
			a.log.Warn("close segment cache", "err", err)
		}
	})
	if err := a.openMediaFiles(disk); err != nil {
		a.closers = a.closers[:closeStart]
		_ = cache.Close()
		return nil, fmt.Errorf("open media cache: %w", err)
	}
	cache.SetDiskUsage(disk)
	cache.SetEventBus(a.eventBus)
	if passThrough {
		policy.NASShare, policy.Username, policy.Password = "", "", ""
		policy.Storage = "local"
	}
	a.cacheConfig.Store(&policy)
	a.vault = a.clusterVault(ctx, local, shared)
	a.syncProviderScope()
	a.configureCache(policy)
	return local, nil
}

// localCacheRoot is for node-local files whose usual home is the data
// directory's cache folder, even when the media cache uses a NAS.
func (a *App) localCacheRoot() string {
	if a.cache != nil && a.cache.Directory() == filepath.Join(a.opts.DataDir, "cache-fallback") {
		return a.cache.Directory()
	}
	return filepath.Join(a.opts.DataDir, "cache")
}

func cacheNAS(policy config.Cache) segcache.NAS {
	return segcache.NAS{Share: policy.NASShare, Username: policy.Username, Password: policy.Password}
}
