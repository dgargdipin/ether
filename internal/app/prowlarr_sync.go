package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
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
	saved := a.cfg.Get().Prowlarr
	cfg := saved
	cfg.Tags = config.NormalizeProwlarrTags(cfg.Tags)
	if cfg.Disabled || strings.TrimSpace(cfg.URL) == "" || cfg.APIKey == "" || len(cfg.Tags) == 0 {
		return
	}
	_, _, _, _ = a.syncProwlarr(ctx, saved, cfg, true, false)
}

func (a *App) handleProwlarrStatus(w http.ResponseWriter, r *http.Request) {
	a.prowlarrMu.Lock()
	cfg := a.cfg.Get().Prowlarr
	state, kept := a.prowlarrStatusFor(cfg)
	a.prowlarrMu.Unlock()
	cfg.Revision = 0
	if cfg.APIKey != "" {
		cfg.APIKey = admin.RedactedSecret
	}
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
	cfg := a.resolveProwlarr(in.Config, a.cfg.Get().Prowlarr)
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
	saved := a.cfg.Get().Prowlarr
	cfg := a.resolveProwlarr(in.Config, saved)
	if cfg.DailyLimit < 0 || cfg.DailyGrabs < 0 || (cfg.UnlimitedDailyLimit && cfg.DailyLimit > 0) {
		http.Error(w, "invalid Prowlarr settings", http.StatusBadRequest)
		return
	}
	report, stopped, kept, err := a.syncProwlarr(r.Context(), saved, cfg, in.Import, in.Import)
	if err != nil {
		if errors.Is(err, errProwlarrChanged) {
			http.Error(w, "Prowlarr settings changed. Please try again.", http.StatusConflict)
			return
		}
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
				"indexers": report.Indexers,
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
	state := "ok"
	if cfg.Disabled {
		state = "disabled"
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
		"status":                 state,
	}
	if stopped > 0 {
		body["stopped"] = stopped
	}
	writeProwlarrJSON(w, http.StatusOK, body)
}

var (
	errProwlarrSave      = errors.New("prowlarr: save failed")
	errProwlarrChanged   = errors.New("prowlarr: settings changed during discovery")
	errProwlarrUnchanged = errors.New("prowlarr: indexers unchanged")
)

// syncProwlarr discovers outside the write path. The saved revision is
// checked in the update itself, including each shared-store retry.
func (a *App) syncProwlarr(ctx context.Context, expected, cfg config.Prowlarr, commit, ownerSave bool) (newznab.ProwlarrDiscovery, int, bool, error) {
	var report newznab.ProwlarrDiscovery
	var discoveryErr error
	if !cfg.Disabled {
		report, discoveryErr = newznab.DiscoverProwlarrReport(ctx, cfg, newznab.Options{Logger: a.log.With("component", "prowlarr")})
	}

	a.prowlarrMu.Lock()
	defer a.prowlarrMu.Unlock()
	current := a.cfg.Read()
	if !current.Prowlarr.Equal(expected) {
		return report, 0, false, errProwlarrChanged
	}
	sameConnection := expected.APIKey != "" && expected.APIKey == cfg.APIKey &&
		sameProwlarrBase(expected.URL, cfg.URL)
	if discoveryErr != nil {
		if commit && sameConnection && !expected.Disabled {
			report.Indexers = scopedProwlarrIndexers(current, cfg)
			a.noteProwlarrStatus(expected, "unreachable", true)
			a.log.Warn("prowlarr sync failed; keeping the last indexers", "err", discoveryErr)
			return report, 0, true, discoveryErr
		}
		return report, 0, false, discoveryErr
	}

	cfg.Revision = expected.Revision
	if ownerSave {
		cfg.Revision++
	}
	var effective []config.Indexer
	stopped := 0
	linkKey := a.cfg.EnvironmentLock("prowlarr.apiKey") != ""
	if commit {
		err := a.cfg.Update(func(c *config.Config) error {
			if !c.Prowlarr.Equal(expected) {
				return errProwlarrChanged
			}
			if cfg.Disabled {
				c.Prowlarr = cfg
			} else {
				previous := slices.Clone(c.Indexers)
				effective, stopped = applyProwlarrSync(c, cfg, report.Indexers, linkKey)
				if !ownerSave && reflect.DeepEqual(previous, c.Indexers) {
					return errProwlarrUnchanged
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, errProwlarrUnchanged) {
			return report, 0, false, fmt.Errorf("%w: %w", errProwlarrSave, err)
		}
		if !cfg.Disabled {
			a.noteProwlarrStatus(cfg, "ok", false)
		}
	} else if !cfg.Disabled {
		current.Indexers = slices.Clone(current.Indexers)
		effective, stopped = applyProwlarrSync(&current, cfg, report.Indexers, linkKey)
		if !expected.Disabled && sameConnection {
			a.noteProwlarrStatus(expected, "ok", false)
		}
	}
	report.Indexers = effective
	return report, stopped, false, nil
}

// applyProwlarrSync upserts found into c and records the connection.
// Tags empty: leave every other indexer as it was.
// Tags set: disable enabled indexers from this Prowlarr that are not in found.
func applyProwlarrSync(c *config.Config, cfg config.Prowlarr, found []config.Indexer, linkKey bool) (effective []config.Indexer, stopped int) {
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
		imported.CategoriesKnown = true
		imported.MovieCategories = slices.Clone(x.MovieCategories)
		imported.TVCategories = slices.Clone(x.TVCategories)
		x.ProwlarrImport = &imported
		if linkKey {
			x.APIKey = ""
			if i, ok := byID[x.ID]; ok {
				x.APIKey = c.Indexers[i].APIKey
			}
		}
		if i, ok := byID[x.ID]; ok {
			x = mergeProwlarrIndexer(c.Indexers[i], x)
			c.Indexers[i] = x
		} else {
			byID[x.ID] = len(c.Indexers)
			c.Indexers = append(c.Indexers, x)
		}
		effective = append(effective, x)
	}
	c.Prowlarr = cfg
	if len(cfg.Tags) == 0 || prefix == "" {
		return effective, 0
	}
	for i, x := range c.Indexers {
		if !strings.HasPrefix(x.ID, prefix) || kept[x.ID] || !x.Enabled {
			continue
		}
		// Re-enable when the tag returns without inventing an import baseline.
		c.Indexers[i].Enabled = false
		c.Indexers[i].ProwlarrTagStopped = true
		stopped++
	}
	return effective, stopped
}

// mergeProwlarrIndexer updates a stored Prowlarr indexer from a sync's
// fresh import. The owner's edits in Ether win: a daily limit, grab limit,
// priority, category list or enabled state that differs from what the previous sync wrote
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
	if !old.ProwlarrTagStopped && (prev == nil || old.Enabled != prev.Enabled) {
		fresh.Enabled = old.Enabled
	}
	if prev == nil || !prev.CategoriesKnown || !slices.Equal(old.MovieCategories, prev.MovieCategories) {
		fresh.MovieCategories = old.MovieCategories
	}
	if prev == nil || !prev.CategoriesKnown || !slices.Equal(old.TVCategories, prev.TVCategories) {
		fresh.TVCategories = old.TVCategories
	}
	fresh.Language = old.Language
	fresh.KindCategories = old.KindCategories
	fresh.TimeoutSeconds = old.TimeoutSeconds
	return fresh
}

func (a *App) resolveProwlarr(in, stored config.Prowlarr) config.Prowlarr {
	in.URL = strings.TrimSpace(in.URL)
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

func scopedProwlarrIndexers(c config.Config, cfg config.Prowlarr) []config.Indexer {
	prefix := newznab.ProwlarrIDPrefix(cfg)
	out := []config.Indexer{}
	if prefix == "" {
		return out
	}
	for _, x := range c.Indexers {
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

// Call with prowlarrMu held.
func (a *App) noteProwlarrStatus(cfg config.Prowlarr, state string, kept bool) {
	a.prowlarrHealth = cfg
	a.prowlarrState = state
	a.prowlarrKept = kept
}

func (a *App) prowlarrStatus() (state string, kept bool) {
	a.prowlarrMu.Lock()
	defer a.prowlarrMu.Unlock()
	return a.prowlarrStatusFor(a.cfg.Get().Prowlarr)
}

// Call with prowlarrMu held, using the same snapshot returned to the caller.
func (a *App) prowlarrStatusFor(cfg config.Prowlarr) (state string, kept bool) {
	if cfg.Disabled {
		return "disabled", false
	}
	if !cfg.Equal(a.prowlarrHealth) {
		return "", false
	}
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
