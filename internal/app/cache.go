package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/vault"
)

// cacheNodeID identifies the NAS writer. Standalone metadata stays in this
// server's SQLite database; the mount marker prevents unrelated servers from
// adopting the same pool. Cluster members use their registered node identity.
func (a *App) cacheNodeID() string {
	if id := a.clusterNodeID(); id != "" {
		return id
	}
	return "standalone"
}

// adoptMountedCache points a fresh install at the Docker /cache volume before
// the cache opens, so the wizard does not ask for a restart to use it.
func (a *App) adoptMountedCache(cfg config.Config) config.Config {
	if !a.cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache) || !admin.ShouldAdoptCacheVolume(cfg.SetupComplete, cfg.Cache.Storage, cfg.Cache.Dir, a.opts.DataDir, admin.CacheVolumeMounted()) {
		return cfg
	}
	// Setup can still be incomplete on a server that has cached playback.
	if !segcache.LocalDataEmpty(filepath.Join(a.opts.DataDir, "cache")) {
		return cfg
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		if admin.ShouldAdoptCacheVolume(c.SetupComplete, c.Cache.Storage, c.Cache.Dir, a.opts.DataDir, true) {
			c.Cache.Dir = "/cache"
		}
		return nil
	}); err != nil {
		a.log.Warn("cache: could not adopt the /cache volume", "err", err)
		return cfg
	}
	next := a.cfg.Read()
	next.Cache = next.EffectiveCache()
	return next
}

func (a *App) configureCache(c config.Cache) {
	a.memoryCache.SetBudget(c.MemoryBytes)
	// Keep the active backend and its policy together until the node restarts.
	if !cacheLocationMatches(c, a.runningCacheConfig()) {
		return
	}
	a.cacheConfig.Store(&c)
	a.cache.SetPolicy(segcache.Policy{Mode: c.Mode, Retention: time.Duration(c.RetentionDays) * 24 * time.Hour, ReplayBoost: time.Duration(c.ReplayBoostHours) * time.Hour})
	a.cache.SetBudget(c.BudgetBytes)
	if capper, ok := a.vault.(vault.Capper); ok {
		capper.SetCapBytes(c.LibraryBudgetBytes)
	}
}

func hasReleaseInfo(info core.ReleaseInfo) bool {
	return info.Height > 0 || info.Source != "" || info.VideoCodec != "" || info.AudioCodec != "" || info.HDR10 || info.DolbyVision || info.Atmos || info.Group != ""
}

// This extension is mounted behind the owner API's authentication and CSRF guard.
func (a *App) cacheHandler() http.Handler {
	a.cache.SetBlockCheck(a.resolver.LocalReleaseBlocked)
	mux := &route.Mux{}
	a.registerWarmingControls(mux)
	a.registerVaultAdmin(mux)
	a.registerArtworkStorage(mux)
	mux.HandleFunc("POST /clear-all", func(w http.ResponseWriter, r *http.Request) {
		protection := a.cachePlaybackProtection(r.Context(), "")
		if protection.playing {
			cacheConflict(w)
			return
		}
		result := a.evictCachedRelease(r.Context(), "", clearAllCache, protection.ids)
		a.invalidateCacheSnapshots()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"freedBytes": result.freed, "complete": result.complete(), "retainedLayers": result.retained,
		})
	})
	mux.HandleFunc("POST /clear-file", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			LibraryKey string        `json:"libraryKey"`
			Ref        blobcache.Ref `json:"ref"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil || body.LibraryKey == "" || strings.ContainsAny(body.LibraryKey, "/\\") || path.Clean(body.LibraryKey) != body.LibraryKey || strings.Trim(body.LibraryKey, ".") == "" {
			http.Error(w, "Invalid cached file", http.StatusBadRequest)
			return
		}
		if _, err := body.Ref.Hash(); err != nil {
			http.Error(w, "Invalid file reference", http.StatusBadRequest)
			return
		}
		if a.mediaFiles == nil {
			http.NotFound(w, r)
			return
		}
		freed, err := a.mediaFiles.EvictFile(body.LibraryKey, body.Ref)
		a.invalidateCacheSnapshots()
		switch {
		case errors.Is(err, blobcache.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, blobcache.ErrFileRetained):
			cacheActionConflict(w, "cache_file_retained", "This file contains saved data and cannot be cleared from the cache.")
		case errors.Is(err, blobcache.ErrFileInUse):
			cacheActionConflict(w, "cache_file_in_use", "This file is being played or cached right now. Try again when it is finished.")
		case err != nil:
			http.Error(w, "Could not clear file", http.StatusInternalServerError)
		default:
			libJSON(w, http.StatusOK, map[string]int64{"freedBytes": freed})
		}
	})
	mux.HandleFunc("POST /clear", func(w http.ResponseWriter, r *http.Request) { a.clearReleaseCache(w, r, false) })
	mux.HandleFunc("POST /clear-block", func(w http.ResponseWriter, r *http.Request) { a.clearReleaseCache(w, r, true) })
	mux.HandleFunc("GET /releases/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("id"))
		detail, ok := a.cache.ReleaseDetail(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(detail)
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		a.serveCacheSnapshot(w, r, r.URL.Query().Get("files") == "1")
	})
	mux.HandleFunc("POST /warm", func(w http.ResponseWriter, r *http.Request) {
		if !a.cfg.OperatorPolicy().AdmitHTTP(w, operatorpolicy.PersistentCache) {
			return
		}
		cfg := a.runningCacheConfig()
		if cfg.DisableSpeculation || cfg.Mode == "off" || !cfg.KeepInProgressWarm {
			cacheActionConflict(w, "cache_resume_warming_disabled", "Enable resume warming first.")
			return
		}
		if a.prefetch == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		a.prefetch.WarmNow()
		a.invalidateCacheSnapshots()
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /pin", func(w http.ResponseWriter, r *http.Request) {
		if !a.cfg.OperatorPolicy().AdmitHTTP(w, operatorpolicy.PersistentCache) {
			return
		}
		var body struct {
			ReleaseID string `json:"releaseId"`
			Pinned    bool   `json:"pinned"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&body) != nil || body.ReleaseID == "" {
			http.Error(w, "Invalid release", http.StatusBadRequest)
			return
		}
		found := false
		for _, item := range a.cache.Releases() {
			if item.ReleaseID == body.ReleaseID {
				found = true
				break
			}
		}
		if !found {
			http.Error(w, "Release no longer cached", http.StatusNotFound)
			return
		}
		var err error
		if body.Pinned {
			err = a.cache.Pin(body.ReleaseID, "owner")
			if err == nil {
				a.cache.RecordProvenance(core.CacheProvenance{ReleaseID: body.ReleaseID, Cause: core.CacheCauseOwnerPin})
			}
		} else {
			err = a.cache.Unpin(body.ReleaseID, "owner")
		}
		a.invalidateCacheSnapshots()
		if err != nil {
			http.Error(w, "Could not save pin", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /preload", func(w http.ResponseWriter, r *http.Request) {
		if !a.cfg.OperatorPolicy().AdmitHTTP(w, operatorpolicy.PersistentCache) {
			return
		}
		var body struct {
			Paused bool `json:"paused"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil {
			http.Error(w, "Invalid request", 400)
			return
		}
		if a.cachefill == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		err := a.cachefill.Pause(body.Paused)
		a.invalidateCacheSnapshots()
		if err != nil {
			http.Error(w, "Could not save preload pause", 500)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	return mux
}

// Cache learning defaults to the owner and active Plex Home members, never
// silently treating every remote friend as part of the household.
func (a *App) cacheHousehold(ctx context.Context, scope string) ([]core.User, error) {
	active, err := a.users.Users(ctx)
	if err != nil || scope == "all" {
		return active, err
	}
	all, err := a.users.AllUsers(ctx)
	if err != nil {
		return nil, err
	}
	home := map[int64]bool{}
	for _, u := range all {
		if u.Home || u.IsOwner {
			home[u.ID] = true
		}
	}
	out := make([]core.User, 0)
	for _, u := range active {
		if home[u.ID] {
			out = append(out, u)
		}
	}
	return out, nil
}

func (a *App) runningCacheConfig() config.Cache {
	if p := a.cacheConfig.Load(); p != nil {
		return *p
	}
	return a.cfg.Get().EffectiveCache()
}
func (a *App) cacheRestartRequired() bool {
	p := a.cfg.Get().EffectiveCache()
	return !cacheLocationMatches(p, a.runningCacheConfig()) || (a.cacheStartupIssue != nil && a.cache.NASDiskUsage() == nil)
}

func cacheLocationMatches(a, b config.Cache) bool {
	if (a.Storage == "shared") != (b.Storage == "shared") || a.NASShare != b.NASShare {
		return false
	}
	if a.Storage == "shared" && a.NASShare != "" {
		return a.Username == b.Username && a.Password == b.Password
	}
	return a.Dir == b.Dir
}

// clearReleaseCache is mounted only under the authenticated owner extension.
// It clears a release's cached bytes; with block it also rejects and blocks the
// release so it is never chosen for playback again.
func (a *App) clearReleaseCache(w http.ResponseWriter, r *http.Request, block bool) {
	var body struct {
		ReleaseID string `json:"releaseId"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || strings.TrimSpace(body.ReleaseID) == "" {
		http.Error(w, "Invalid release", 400)
		return
	}
	protection := a.cachePlaybackProtection(r.Context(), body.ReleaseID)
	if protection.playing {
		cacheConflict(w)
		return
	}
	title, pins, found, err := a.cache.EvictionTarget(body.ReleaseID)
	if err != nil {
		cacheConflict(w)
		return
	}
	if !found {
		http.Error(w, "Release no longer cached", 404)
		return
	}
	if slices.Contains(pins, playback.PinReasonLive) {
		cacheConflict(w)
		return
	}
	policy := clearOneCache
	if block {
		if err := a.playback.RejectReleaseID(r.Context(), body.ReleaseID); err != nil {
			a.invalidateCacheSnapshots()
			http.Error(w, "Could not persist release rejection", 500)
			return
		}
		if _, err := a.blockBadRelease(r.Context(), resolver.BlockRequest{ReleaseID: body.ReleaseID, Name: title}, "Cleared and blocked from Cache by owner"); err != nil {
			a.invalidateCacheSnapshots()
			http.Error(w, "Could not persist release block", 500)
			return
		}
		policy = blockReleaseCache
	}
	result := a.evictCachedRelease(r.Context(), body.ReleaseID, policy, protection.ids)
	a.invalidateCacheSnapshots()
	message := clearMessage(block, a.cache.Shared(), result.complete())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"blocked": block, "cleared": result.complete(), "message": message, "retainedLayers": result.retained,
	})
}

func clearMessage(block, shared, cleared bool) string {
	switch {
	case block && !cleared:
		return "Release blocked for future playback. Cached bytes remain protected or could not be removed; stop background warming and retry clearing."
	case block && shared:
		return "Release blocked for future playback. Current shared cache bytes cleared; writes already running on another node may still finish."
	case block:
		return "Release blocked for future playback and cached bytes cleared on this cache."
	case !cleared:
		return "Cached bytes remain protected or could not be removed; stop background warming and retry clearing."
	case shared:
		return "Current shared cache bytes cleared; writes already running on another node may still finish. The release can still be played and cached again."
	default:
		return "Cached bytes cleared on this cache. The release can still be played and cached again."
	}
}

func cacheConflict(w http.ResponseWriter) {
	cacheActionConflict(w, "playback_active", "Stop playback before clearing the cache.")
}

func cacheActionConflict(w http.ResponseWriter, code, message string) {
	libJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
