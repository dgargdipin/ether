package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/newznab"
)

// A saved Prowlarr connection with tags is refreshed on save and, lightly,
// on this interval. The first wait keeps startup from calling Prowlarr in
// the same burst as every other leader job. Discovery only reads the
// indexer list; it never searches or downloads.
const (
	prowlarrSyncFirstWait = time.Minute
	prowlarrSyncInterval  = 15 * time.Minute
)

func (a *App) runProwlarrSync(ctx context.Context) {
	timer := time.NewTimer(prowlarrSyncFirstWait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			a.syncSavedProwlarr(ctx)
			timer.Reset(prowlarrSyncInterval)
		}
	}
}

// syncSavedProwlarr refreshes the saved connection when the owner has chosen
// tags. An empty tag list is today's manual import: nothing runs in the
// background, and a save stays additive.
func (a *App) syncSavedProwlarr(ctx context.Context) {
	if a == nil || a.cfg == nil {
		return
	}
	cfg := a.cfg.Get().Prowlarr
	cfg.Tags = config.NormalizeProwlarrTags(cfg.Tags)
	if cfg.Disabled || strings.TrimSpace(cfg.URL) == "" || cfg.APIKey == "" || len(cfg.Tags) == 0 {
		return
	}
	_, _, _, _ = a.syncProwlarr(ctx, cfg, true)
}

func (a *App) handleProwlarrStatus(w http.ResponseWriter, r *http.Request) {
	cfg := a.cfg.Get().Prowlarr
	if cfg.APIKey != "" {
		cfg.APIKey = admin.RedactedSecret
	}
	state, kept := a.prowlarrStatus()
	writeProwlarrJSON(w, http.StatusOK, map[string]any{
		"config": cfg,
		"status": state,
		"kept":   kept,
	})
}

func (a *App) handleProwlarrTags(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Config config.Prowlarr `json:"config"`
	}
	if !decodeProwlarr(w, r, &in) {
		return
	}
	cfg := a.resolveProwlarr(in.Config)
	tags, err := newznab.ListProwlarrTags(r.Context(), cfg, newznab.Options{Logger: a.log.With("component", "prowlarr")})
	if err != nil {
		a.writeProwlarrDiscoveryError(w, err)
		return
	}
	if tags == nil {
		tags = []newznab.ProwlarrTag{}
	}
	writeProwlarrJSON(w, http.StatusOK, map[string]any{"tags": tags})
}

func (a *App) handleProwlarrSync(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Config config.Prowlarr `json:"config"`
		Import bool            `json:"import"`
	}
	if !decodeProwlarr(w, r, &in) {
		return
	}
	cfg := a.resolveProwlarr(in.Config)
	if cfg.DailyLimit < 0 || cfg.DailyGrabs < 0 || (cfg.UnlimitedDailyLimit && cfg.DailyLimit > 0) {
		http.Error(w, "invalid Prowlarr settings", http.StatusBadRequest)
		return
	}
	report, stopped, kept, err := a.syncProwlarr(r.Context(), cfg, in.Import)
	if err != nil {
		var lock *config.OperatorLockError
		if errors.As(err, &lock) {
			http.Error(w, lock.Error(), http.StatusForbidden)
			return
		}
		if kept {
			var rl *newznab.RateLimitError
			if errors.As(err, &rl) {
				if h := prowlarrRetryAfterHeader(rl.RetryAfter); h != "" {
					w.Header().Set("Retry-After", h)
				}
			}
			writeProwlarrJSON(w, http.StatusOK, map[string]any{
				"indexers": a.scopedProwlarrIndexers(cfg),
				"imported": false,
				"status":   "unreachable",
				"kept":     true,
			})
			return
		}
		if !errors.Is(err, errProwlarrSave) {
			a.writeProwlarrDiscoveryError(w, err)
			return
		}
		http.Error(w, "could not save indexers", http.StatusInternalServerError)
		return
	}
	if !in.Import && a.savedProwlarrMatches(cfg) {
		a.noteProwlarrStatus("ok", false)
	}
	indexers := report.Indexers
	if indexers == nil {
		indexers = []config.Indexer{}
	}
	for i := range indexers {
		if indexers[i].APIKey != "" {
			indexers[i].APIKey = admin.RedactedSecret
		}
	}
	body := map[string]any{
		"indexers":               indexers,
		"imported":               in.Import,
		"skippedUnknownProtocol": report.SkippedUnknownProtocol,
		"warnings":               report.Warnings,
		"status":                 "ok",
	}
	if stopped > 0 {
		body["stopped"] = stopped
	}
	writeProwlarrJSON(w, http.StatusOK, body)
}

var errProwlarrSave = errors.New("prowlarr: save failed")

// syncProwlarr reads Prowlarr and, when commit is set, upserts the indexers.
// With tags chosen, indexers from this Prowlarr that no longer carry one
// are disabled (they stop being used) but are not deleted. With no tags the
// update is additive, matching import before tag sync existed.
// A failed read leaves the stored indexers alone. When a previous set exists,
// kept is true and status is "unreachable".
func (a *App) syncProwlarr(ctx context.Context, cfg config.Prowlarr, commit bool) (newznab.ProwlarrDiscovery, int, bool, error) {
	if cfg.Disabled {
		if commit {
			err := a.cfg.Update(func(c *config.Config) error { c.Prowlarr = cfg; return nil })
			if err != nil {
				return newznab.ProwlarrDiscovery{}, 0, false, fmt.Errorf("%w: %w", errProwlarrSave, err)
			}
			return newznab.ProwlarrDiscovery{}, 0, true, nil
		}
		return newznab.ProwlarrDiscovery{}, 0, true, nil
	}
	report, err := newznab.DiscoverProwlarrReport(ctx, cfg, newznab.Options{Logger: a.log.With("component", "prowlarr")})
	if err != nil {
		if commit && a.hasLastProwlarrSet(cfg) {
			a.noteProwlarrStatus("unreachable", true)
			if a.log != nil {
				a.log.Warn("prowlarr sync failed; keeping the last indexers", "err", err)
			}
			return report, 0, true, err
		}
		if commit {
			a.noteProwlarrStatus("unreachable", false)
		}
		return report, 0, false, err
	}
	if !commit {
		return report, 0, false, nil
	}
	stopped := 0
	err = a.cfg.Update(func(c *config.Config) error {
		stopped = applyProwlarrSync(c, cfg, report.Indexers, a.cfg.EnvironmentLock("prowlarr.apiKey") != "")
		return nil
	})
	if err != nil {
		return report, 0, false, fmt.Errorf("%w: %w", errProwlarrSave, err)
	}
	a.noteProwlarrStatus("ok", false)
	return report, stopped, false, nil
}

// applyProwlarrSync upserts found into c and records the connection.
// Tags empty: leave every other indexer as it was.
// Tags set: disable enabled indexers from this Prowlarr that are not in found.
func applyProwlarrSync(c *config.Config, cfg config.Prowlarr, found []config.Indexer, linkKey bool) (stopped int) {
	cfg.Tags = config.NormalizeProwlarrTags(cfg.Tags)
	prefix := newznab.ProwlarrIDPrefix(cfg)
	byID := map[string]int{}
	for i, x := range c.Indexers {
		byID[x.ID] = i
	}
	kept := map[string]bool{}
	for _, x := range found {
		kept[x.ID] = true
		imported := config.IndexerImport{DailyLimit: x.DailyLimit, UnlimitedDailyLimit: x.UnlimitedDailyLimit, DailyGrabs: x.DailyGrabs, Priority: x.Priority, Enabled: x.Enabled, ConnectionKey: linkKey}
		x.ProwlarrImport = &imported
		if linkKey {
			x.APIKey = ""
			if i, ok := byID[x.ID]; ok {
				x.APIKey = c.Indexers[i].APIKey
			}
		}
		if i, ok := byID[x.ID]; ok {
			c.Indexers[i] = mergeProwlarrIndexer(c.Indexers[i], x)
		} else {
			byID[x.ID] = len(c.Indexers)
			c.Indexers = append(c.Indexers, x)
		}
	}
	c.Prowlarr = cfg
	if len(cfg.Tags) == 0 || prefix == "" {
		return 0
	}
	for i, x := range c.Indexers {
		if !strings.HasPrefix(x.ID, prefix) || kept[x.ID] || !x.Enabled {
			continue
		}
		// The sync's own stop: re-enabled when the tag comes back.
		imported := config.IndexerImport{DailyLimit: x.DailyLimit, UnlimitedDailyLimit: x.UnlimitedDailyLimit, DailyGrabs: x.DailyGrabs, Priority: x.Priority}
		if x.ProwlarrImport != nil {
			imported = *x.ProwlarrImport
		}
		imported.Enabled = false
		c.Indexers[i].Enabled = false
		c.Indexers[i].ProwlarrImport = &imported
		stopped++
	}
	return stopped
}

// mergeProwlarrIndexer updates a stored Prowlarr indexer from a sync's
// fresh import. The owner's edits in Ether win: a daily limit, grab limit,
// priority or enabled state that differs from what the previous sync wrote
// (old.ProwlarrImport) is the owner's and is kept; a value the owner never
// touched follows Prowlarr. With no record of the previous sync (an indexer
// imported before it was kept), every stored value is kept. Request identity
// rules match by indexer ID and survive sync automatically.
func mergeProwlarrIndexer(old, fresh config.Indexer) config.Indexer {
	prev := old.ProwlarrImport
	if prev == nil || old.DailyLimit != prev.DailyLimit || old.UnlimitedDailyLimit != prev.UnlimitedDailyLimit {
		fresh.DailyLimit = old.DailyLimit
		fresh.UnlimitedDailyLimit = old.UnlimitedDailyLimit
	}
	if prev == nil || old.DailyGrabs != prev.DailyGrabs {
		fresh.DailyGrabs = old.DailyGrabs
	}
	if prev == nil || old.Priority != prev.Priority {
		fresh.Priority = old.Priority
	}
	if prev == nil || old.Enabled != prev.Enabled {
		fresh.Enabled = old.Enabled
	}
	fresh.TimeoutSeconds = old.TimeoutSeconds
	return fresh
}

func (a *App) resolveProwlarr(in config.Prowlarr) config.Prowlarr {
	in.URL = strings.TrimSpace(in.URL)
	stored := a.cfg.Get().Prowlarr
	locked := a.cfg.LockedSettings()
	if slices.Contains(locked, "prowlarr") {
		return stored
	}
	if a.cfg.EnvironmentLock("prowlarr.url") != "" || slices.Contains(locked, "prowlarr.url") {
		in.URL = stored.URL
	}
	if a.cfg.EnvironmentLock("prowlarr.apiKey") != "" || slices.Contains(locked, "prowlarr.apiKey") {
		in.APIKey = stored.APIKey
	}
	if slices.Contains(locked, "prowlarr.disabled") {
		in.Disabled = stored.Disabled
	}
	if slices.Contains(locked, "prowlarr.dailyLimit") {
		in.DailyLimit = stored.DailyLimit
	}
	if slices.Contains(locked, "prowlarr.unlimitedDailyLimit") {
		in.UnlimitedDailyLimit = stored.UnlimitedDailyLimit
	}
	if slices.Contains(locked, "prowlarr.dailyGrabs") {
		in.DailyGrabs = stored.DailyGrabs
	}
	if slices.Contains(locked, "prowlarr.priority") {
		in.Priority = stored.Priority
	}
	if slices.Contains(locked, "prowlarr.tags") {
		in.Tags = slices.Clone(stored.Tags)
	}
	in.Tags = config.NormalizeProwlarrTags(in.Tags)
	if in.APIKey == "" || in.APIKey == admin.RedactedSecret {
		if stored.APIKey != "" && sameProwlarrBase(stored.URL, in.URL) {
			in.APIKey = stored.APIKey
		} else {
			in.APIKey = ""
		}
	}
	return in
}

func (a *App) savedProwlarrMatches(cfg config.Prowlarr) bool {
	if a.cfg == nil {
		return false
	}
	stored := a.cfg.Get().Prowlarr
	return stored.URL != "" && sameProwlarrBase(stored.URL, cfg.URL)
}

func (a *App) hasLastProwlarrSet(cfg config.Prowlarr) bool {
	prefix := newznab.ProwlarrIDPrefix(cfg)
	if prefix == "" || a.cfg == nil {
		return false
	}
	for _, x := range a.cfg.Get().Indexers {
		if strings.HasPrefix(x.ID, prefix) {
			return true
		}
	}
	stored := a.cfg.Get().Prowlarr
	return stored.APIKey != "" && sameProwlarrBase(stored.URL, cfg.URL)
}

func (a *App) scopedProwlarrIndexers(cfg config.Prowlarr) []config.Indexer {
	prefix := newznab.ProwlarrIDPrefix(cfg)
	out := []config.Indexer{}
	if prefix == "" || a.cfg == nil {
		return out
	}
	for _, x := range a.cfg.Get().Indexers {
		if !strings.HasPrefix(x.ID, prefix) {
			continue
		}
		if x.APIKey != "" {
			x.APIKey = admin.RedactedSecret
		}
		out = append(out, x)
	}
	return out
}

func sameProwlarrBase(a, b string) bool {
	return strings.TrimRight(strings.TrimSpace(a), "/") == strings.TrimRight(strings.TrimSpace(b), "/")
}

func (a *App) noteProwlarrStatus(state string, kept bool) {
	a.prowlarrMu.Lock()
	a.prowlarrState = state
	a.prowlarrKept = kept
	a.prowlarrMu.Unlock()
}

func (a *App) prowlarrStatus() (state string, kept bool) {
	a.prowlarrMu.Lock()
	defer a.prowlarrMu.Unlock()
	return a.prowlarrState, a.prowlarrKept
}

func (a *App) writeProwlarrDiscoveryError(w http.ResponseWriter, err error) {
	var rl *newznab.RateLimitError
	if errors.As(err, &rl) {
		if h := prowlarrRetryAfterHeader(rl.RetryAfter); h != "" {
			w.Header().Set("Retry-After", h)
		}
	}
	http.Error(w, "Prowlarr discovery failed", http.StatusBadGateway)
}

func decodeProwlarr(w http.ResponseWriter, r *http.Request, dst any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil {
		http.Error(w, "invalid Prowlarr settings", http.StatusBadRequest)
		return false
	}
	return true
}

func writeProwlarrJSON(w http.ResponseWriter, code int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
