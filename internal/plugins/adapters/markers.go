package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/plugins"
)

const maxMarkerLogEntries = 2048

type markerLogKey struct {
	key    core.RatingKey
	reason string
}

type markerJob struct {
	key      core.RatingKey
	duration time.Duration
}
type markerWork struct {
	job  markerJob
	done chan struct{}
}
type MarkerBridge struct {
	mgr      *plugins.Manager
	svc      *markers.Service
	catalog  core.Catalog
	log      *slog.Logger
	selected func(string) bool
	skipdb   func() (enabled bool, apiKey, baseURL string)
	mu       sync.Mutex
	active   map[string]bool
	recent   map[markerJob]time.Time
	logged   map[markerLogKey]struct{}
	jobs     chan markerWork
	done     chan struct{}
}

// MarkerBridgeOptions configure the built-in marker sources the bridge
// refreshes alongside plugin sources.
type MarkerBridgeOptions struct {
	// Logger receives one-time diagnostics for skipped or failed marker fetches.
	Logger *slog.Logger
	// Selected reports whether a plugin source is in the owner's source order.
	Selected func(string) bool
	// SkipDB reports the built-in SkipDB source's live settings.
	SkipDB func() (enabled bool, apiKey, baseURL string)
}

func AttachMarkers(ctx context.Context, mgr *plugins.Manager, svc *markers.Service, catalog core.Catalog, opts MarkerBridgeOptions) *MarkerBridge {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	b := &MarkerBridge{
		mgr:      mgr,
		svc:      svc,
		catalog:  catalog,
		log:      log,
		selected: opts.Selected,
		skipdb:   opts.SkipDB,
		active:   map[string]bool{},
		recent:   map[markerJob]time.Time{},
		logged:   map[markerLogKey]struct{}{},
		jobs:     make(chan markerWork, 128),
		done:     make(chan struct{}),
	}
	mgr.OnSync(b.sync)
	mgr.OnUninstall(func(ctx context.Context, id string) {
		_ = b.svc.DeletePlugin(ctx, extend.PluginID(id, "markers"))
	})
	go b.run(ctx)
	return b
}

func (b *MarkerBridge) logOnce(level slog.Level, key core.RatingKey, reason, msg string, args ...any) {
	if b == nil || b.log == nil {
		return
	}
	lk := markerLogKey{key: key, reason: reason}
	b.mu.Lock()
	if _, seen := b.logged[lk]; seen {
		b.mu.Unlock()
		return
	}
	if len(b.logged) >= maxMarkerLogEntries {
		clear(b.logged)
	}
	b.logged[lk] = struct{}{}
	b.mu.Unlock()
	b.log.Log(context.Background(), level, msg, args...)
}
func (b *MarkerBridge) sync(ctx context.Context, r plugins.Record) {
	b.mu.Lock()
	if r.Enabled && r.Manifest.Ether != nil && r.Manifest.HasCapability(plugins.CapMarkers) {
		b.active[r.ID] = true
	} else {
		delete(b.active, r.ID)
	}
	enabled := b.active[r.ID]
	if !enabled && !r.Removed {
		_ = b.svc.DeletePlugin(ctx, extend.PluginID(r.ID, "markers"))
	}
	b.mu.Unlock()
}

// Schedule queues work without contacting a plugin on the caller's path.
func (b *MarkerBridge) Schedule(key core.RatingKey, d time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if d <= 0 {
		close(done)
		return done
	}
	select {
	case b.jobs <- markerWork{markerJob{key, d}, done}:
	default:
		close(done)
	}
	return done
}
func (b *MarkerBridge) run(ctx context.Context) {
	defer close(b.done)
	if targets, err := b.svc.RefreshTargets(ctx); err == nil {
		for _, target := range targets {
			b.recent[markerJob{target.Key, target.Duration}] = target.LastPlayed
		}
	}
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case work := <-b.jobs:
			j := work.job
			b.mu.Lock()
			b.recent[j] = time.Now()
			_ = b.svc.RememberRefreshTarget(ctx, j.key, j.duration)
			b.mu.Unlock()
			b.refresh(ctx, j)
			if j.key.Kind() == core.KindEpisode {
				if next, err := b.catalog.NextEpisode(ctx, j.key); err == nil && next != nil {
					duration := next.Runtime
					if duration <= 0 {
						duration = j.duration
					}
					nextJob := markerJob{next.Key, duration}
					b.mu.Lock()
					b.recent[nextJob] = time.Now()
					b.mu.Unlock()
					_ = b.svc.RememberRefreshTarget(ctx, next.Key, duration)
					b.refresh(ctx, nextJob)
				}
			}
			close(work.done)
		case <-ticker.C:
			b.mu.Lock()
			var jobs []markerJob
			for j, at := range b.recent {
				if time.Since(at) > 30*24*time.Hour {
					delete(b.recent, j)
				} else {
					jobs = append(jobs, j)
				}
			}
			b.mu.Unlock()
			for _, j := range jobs {
				b.refresh(ctx, j)
			}
		}
	}
}
func (b *MarkerBridge) refresh(ctx context.Context, j markerJob) {
	title, err := b.catalog.Get(ctx, j.key)
	if errors.Is(err, core.ErrNotFound) {
		// Catalog.Get also reports hidden titles as not found. Confirm
		// absence from stored metadata before deleting refresh targets.
		if stored, ok := b.catalog.(core.StoredTitleLookup); ok {
			_, storedErr := stored.StoredTitle(ctx, j.key)
			if errors.Is(storedErr, core.ErrNotFound) {
				if err := b.svc.ForgetRefreshTarget(ctx, j.key); err != nil {
					b.logOnce(slog.LevelDebug, j.key, "forget-refresh-target", "could not drop missing marker refresh target", "key", j.key, "err", err)
					return
				}
				b.mu.Lock()
				for r := range b.recent {
					if r.key == j.key {
						delete(b.recent, r)
					}
				}
				b.mu.Unlock()
				return
			}
		}
	}
	if err != nil || title == nil {
		b.logOnce(slog.LevelDebug, j.key, "catalog-get", "marker refresh skipped: title unavailable", "key", j.key, "err", err)
		return
	}
	typ, id, imdb, ok := contentID(title)
	if !ok || !imdb {
		b.logOnce(slog.LevelDebug, j.key, "no-imdb", "marker refresh skipped: title has no IMDb id", "key", j.key, "title", title.Title)
		return
	}
	b.mu.Lock()
	ids := make([]string, 0, len(b.active))
	for id := range b.active {
		if b.selected != nil && !b.selected(extend.PluginID(id, "markers")) {
			continue
		}
		ids = append(ids, id)
	}
	b.mu.Unlock()
	for _, pluginID := range ids {
		resp, err := b.mgr.Call(ctx, pluginID, plugins.Request{Method: "GET", Path: "/ether/markers/" + url.PathEscape(typ) + "/" + url.PathEscape(id) + ".json"})
		if err != nil {
			continue
		}
		if resp.Status >= 400 {
			b.mgr.RecordResponseFailure(ctx, pluginID, resp, fmt.Sprintf("markers HTTP %d", resp.Status))
			continue
		}
		var result struct {
			Markers *[]struct {
				Kind  string  `json:"kind"`
				Start float64 `json:"start"`
				End   float64 `json:"end"`
			} `json:"markers"`
		}
		if json.Unmarshal(resp.Body, &result) != nil || result.Markers == nil {
			b.mgr.RecordFailure(ctx, pluginID, "invalid markers response")
			continue
		}
		ranges := make([]markers.Marker, 0, len(*result.Markers))
		for _, item := range *result.Markers {
			ranges = append(ranges, markers.Marker{Type: item.Kind, StartMS: int64(item.Start * 1000), EndMS: int64(item.End * 1000), Final: item.Kind == "credits" && int64(item.End*1000) >= j.duration.Milliseconds()-1000})
		}
		b.mu.Lock()
		active := b.active[pluginID]
		if active {
			err = b.svc.PutPlugin(ctx, j.key, j.duration, extend.PluginID(pluginID, "markers"), ranges)
		}
		b.mu.Unlock()
		if err != nil {
			b.mgr.RecordFailure(ctx, pluginID, "invalid marker ranges")
		}
	}
	b.refreshSkipDB(ctx, j, imdbID(id))
}

// refreshSkipDB fetches the built-in SkipDB source in the background, off
// the playback path, and caches it like a plugin source. Failures are
// quiet: a missing range never blocks playback.
func (b *MarkerBridge) refreshSkipDB(ctx context.Context, j markerJob, imdb string) {
	if b.skipdb == nil || imdb == "" {
		return
	}
	enabled, apiKey, baseURL := b.skipdb()
	if !enabled {
		return
	}
	season, episode := 0, 0
	if j.key.Kind() == core.KindEpisode {
		season, episode = j.key.Season(), j.key.Episode()
	}
	ranges, err := markers.FetchSkipDB(ctx, baseURL, apiKey, imdb, season, episode, j.duration)
	if err != nil {
		b.logOnce(slog.LevelInfo, j.key, "skipdb-err", "skipdb marker fetch failed", "key", j.key, "imdb", imdb, "err", err)
		return
	}
	if len(ranges) == 0 {
		b.logOnce(slog.LevelDebug, j.key, "skipdb-empty", "skipdb returned no markers", "key", j.key, "imdb", imdb)
		return
	}
	if err := b.svc.PutPlugin(ctx, j.key, j.duration, markers.SkipDBSource, ranges); err != nil {
		b.logOnce(slog.LevelWarn, j.key, "skipdb-put", "skipdb marker cache write failed", "key", j.key, "imdb", imdb, "err", err)
	}
}

// imdbID takes the bare IMDb id from a content id ("tt0903747" or
// "tt0903747:1:2"), or "" when the id is not an IMDb id.
func imdbID(id string) string {
	if i := strings.IndexByte(id, ':'); i >= 0 {
		id = id[:i]
	}
	if !strings.HasPrefix(id, "tt") {
		return ""
	}
	return id
}

// Wait waits for the background worker to stop after its context is cancelled.
func (b *MarkerBridge) Wait() { <-b.done }
