package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/vault"
)

const vaultStreamPrefix = "vault-record:"

func (a *App) vaultPinnedReleases(shared bool) func(context.Context, *sql.Tx) ([]core.Release, error) {
	return func(ctx context.Context, tx *sql.Tx) ([]core.Release, error) {
		query := `SELECT release_id, release_json FROM resolver_pins`
		var args []any
		var pins []core.Release
		if shared {
			query += ` UNION ALL SELECT release_id, '' FROM segcache_pins WHERE expires=0 OR expires>?`
			args = append(args, time.Now().Unix())
		} else {
			for id := range a.cache.Pins() {
				pins = append(pins, core.Release{ID: id})
			}
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var pin core.Release
			var id, raw string
			if err := rows.Scan(&id, &raw); err != nil {
				return nil, err
			}
			if raw != "" {
				if err := json.Unmarshal([]byte(raw), &pin); err != nil {
					return nil, err
				}
			}
			pin.ID = id
			pins = append(pins, pin)
		}
		return pins, rows.Err()
	}
}

func (a *App) vaultStreamOptions(cfg config.Config) stream.Options {
	o := stream.OptionsFromConfig(cfg)
	o.MemoryCache = a.memoryCache
	cacheDir := filepath.Join(a.opts.DataDir, "cache")
	if a.cache != nil {
		cacheDir = a.cache.Directory()
	}
	o.DiscLayoutCacheDir = filepath.Join(cacheDir, "disc-menus")
	// Cache metadata only this node writes: node-local even when the cache
	// folder is shared by a cluster.
	if a.opts.DataDir != "" {
		o.FileHomesDir = filepath.Join(a.opts.DataDir, "file-homes")
	}
	o.WantLayout = func(id string) bool { return strings.HasPrefix(id, vaultStreamPrefix) }
	o.OnLayout = func(id string, l vault.Layout) {
		if k, ok := strings.CutPrefix(id, vaultStreamPrefix); ok && a.vault != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = a.vault.SetLayout(ctx, vault.Key(k), l)
		}
	}
	o.OnMissing = func(id string) {
		if k, ok := strings.CutPrefix(id, vaultStreamPrefix); ok && a.vault != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			scope, locked := a.fetcher.Scope()
			// The fetch may have run on the providers the stream opened with:
			// if those changed since, the miss proves nothing about these.
			opened, known := a.streamScopes.get(vault.Key(k))
			_ = vault.MarkPlaybackMissing(ctx, a.vault, vault.Key(k), scope, locked || !known || opened != scope)
		}
	}
	// A genuine healthy read may clear a Dead seen mid-play; ordinary
	// playback bookkeeping cannot.
	o.OnHealthy = func(id string) {
		if k, ok := strings.CutPrefix(id, vaultStreamPrefix); ok && a.vault != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = vault.MarkHealthyRead(ctx, a.vault, vault.Key(k))
		}
	}
	return o
}

func (a *App) checkReleaseResolution(ctx context.Context, res *core.Resolution) error {
	r := res.Release
	if strings.HasPrefix(r.GUID, localmedia.GUIDPrefix) {
		if svc := a.localMediaService(); svc != nil {
			return svc.CheckPlaybackRelease(ctx, r)
		}
		return core.ErrSourceUnavailable
	}
	if core.IsOwnerPinnedRelease(ctx, r.ID) || a.releaseHealth == nil || (r.Protocol != "" && r.Protocol != core.ProtocolUsenet) || debrid.IsPayload(res.NZB) {
		return nil
	}
	if releasehealth.PlaybackContext(ctx) {
		ctx = releasehealth.WithLookupBudget(ctx)
		if err := a.releaseHealth.CheckSearch(ctx, r); err != nil {
			return err
		}
		return a.releaseHealth.CheckNZB(ctx, r, res.NZB)
	}
	return a.releaseHealth.CheckBlocklist(r, res.NZB)
}

func (a *App) openVaultResolution(ctx context.Context, res *core.Resolution) (src core.MediaSource, resultErr error) {
	r := res.Release
	observationData := res.NZB
	if a.releaseHealth != nil && (r.Protocol == core.ProtocolUsenet || r.Protocol == "") && !debrid.IsPayload(res.NZB) {
		if a.releaseHealth.Observing() &&
			releasehealth.PlaybackContext(ctx) {
			var evidence *core.ReleaseEvidence
			ctx, evidence = core.WithReleaseEvidence(ctx)
			defer func() {
				a.releaseHealth.ObserveOpen(ctx, r, observationData, evidence, resultErr, src != nil, res.HealthVerified, res.StagedHealth)
			}()
		}
	}
	backend := playbackEngine(a)
	fallback := func() (core.MediaSource, error) {
		observationData = res.NZB
		src, err := backend.Open(ctx, res.Release.ID, res.NZB)
		if errors.Is(err, localmedia.ErrRootOffline) {
			return src, core.ErrLocalRootOffline
		}
		if err != nil {
			return src, err
		}
		return stream.ExpandDiscSource(ctx, src)
	}
	if debrid.IsPayload(res.NZB) || a.vault == nil || a.engine == nil || backend != a.media || r.Protocol != core.ProtocolUsenet {
		return fallback()
	}
	key := vault.KeyOf(r)
	if key == "" {
		id := r.ID
		if r.Target != nil && r.Target.PackID != "" {
			id = r.Target.PackID
		}
		var err error
		key, _, err = a.vault.ByAlias(ctx, r.IndexerID, id)
		if key == "" && err == nil && id != r.ID {
			key, _, err = a.vault.ByAlias(ctx, r.IndexerID, r.ID)
		}
		if err != nil {
			return nil, err
		}
	}
	if key == "" {
		return fallback()
	}
	defer vault.Hold(a.vault, string(key))()
	defer vault.HoldRelease(a.vault, r)()
	rec, err := a.vault.Get(ctx, key)
	if errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrPayloadMissing) {
		return fallback()
	}
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.NZB == nil {
		return fallback()
	}
	if len(res.NZB) == 0 {
		observationData = rec.XML
		if a.releaseHealth != nil && !core.IsOwnerPinnedRelease(ctx, r.ID) {
			if err := a.releaseHealth.CheckBlocklist(r, rec.XML); err != nil {
				return nil, err
			}
		}
	}
	copyRec := *rec
	doc := *rec.NZB
	if t := r.Target; t != nil {
		doc.Meta = maps.Clone(doc.Meta)
		if doc.Meta == nil {
			doc.Meta = map[string][]string{}
		}
		if t.Episode > 0 {
			h := nzb.EpisodeHint{Season: t.Season, Episode: t.Episode, Absolute: t.AbsoluteEpisode, SingleOK: !r.Info.FullSeason}
			for _, v := range t.Aliases {
				h.Aliases = append(h.Aliases, [2]int{v.Season, v.Episode})
			}
			doc.Meta[nzb.MetaEpisode] = []string{h.String()}
		} else if len(t.MovieTitles)+len(t.WantedLanguages) > 0 {
			h := nzb.MovieHint{Titles: t.MovieTitles, Year: t.MovieYear, WantedLanguages: t.WantedLanguages, OriginalLanguage: t.OriginalLanguage}
			doc.Meta[nzb.MetaMovie] = []string{h.String()}
		}
	}
	copyRec.NZB = &doc
	var target []byte
	if len(res.NZB) == 0 && r.UsenetEpisodePack() && r.Target != nil && r.Target.Episode > 0 {
		// A record-only resume has no resolver payload. Recreate the same
		// episode selection as FetchNZB so subsequent warmers see its slots.
		target, err = debrid.PackEpisodeNZB(rec.XML, r)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(target, rec.XML) {
			target = nil // a pack with one playable unit stays whole
		} else {
			selected := *res
			selected.NZB = target
			if err := a.checkReleaseResolution(ctx, &selected); err != nil {
				return nil, err
			}
		}
	} else if !bytes.Equal(res.NZB, rec.XML) {
		target = res.NZB
	}
	if len(target) > 0 {
		observationData = target
	}
	a.streamScopes.note(key, a.fetcher)
	src, err = a.engine.OpenRecordAlias(ctx, r.ID, vaultStreamPrefix+string(key), &copyRec, target)
	if errors.Is(err, stream.ErrInvalidNZB) && len(target) > 0 {
		return fallback()
	}
	// A resolver may have isolated an episode by its outer archive filename.
	// Its narrowed payload remains authoritative when the inner names are opaque.
	if errors.Is(err, stream.ErrNoPlayableFile) && r.Target != nil && len(res.NZB) > 0 {
		return fallback()
	}
	return src, err
}

// openVaultedForProbe opens a Usenet release whose NZB is already stored in
// the vault for low-priority background header probing. It never queries any
// indexer or grabs an NZB; releases absent from the vault return (nil, nil, nil).
func (a *App) openVaultedForProbe(ctx context.Context, r core.Release) (core.MediaSource, []byte, error) {
	if a.vault == nil || a.engine == nil || (r.Protocol != core.ProtocolUsenet && r.Protocol != "") {
		return nil, nil, nil
	}
	key := vault.KeyOf(r)
	if key == "" && strings.HasPrefix(r.ContentID, nzb.ContentIDPrefix) {
		key = vault.Key(r.ContentID)
	}
	if key == "" {
		idx := r.IndexerID
		if idx == "" {
			idx = vault.LegacyAliasIndexer
		}
		id := r.ID
		if r.Target != nil && r.Target.PackID != "" {
			id = r.Target.PackID
		}
		var err error
		if id != "" {
			key, _, err = a.vault.ByAlias(ctx, idx, id)
		}
		if key == "" && err == nil && r.ID != "" && r.ID != id {
			key, _, err = a.vault.ByAlias(ctx, idx, r.ID)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	if key == "" {
		return nil, nil, nil
	}
	defer vault.Hold(a.vault, string(key))()
	defer vault.HoldRelease(a.vault, r)()
	rec, err := a.vault.Get(ctx, key)
	if errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrPayloadMissing) || rec == nil || rec.NZB == nil {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	copyRec := *rec
	doc := *rec.NZB
	if t := r.Target; t != nil {
		doc.Meta = maps.Clone(doc.Meta)
		if doc.Meta == nil {
			doc.Meta = map[string][]string{}
		}
		if t.Episode > 0 {
			h := nzb.EpisodeHint{Season: t.Season, Episode: t.Episode, Absolute: t.AbsoluteEpisode, SingleOK: !r.Info.FullSeason}
			for _, v := range t.Aliases {
				h.Aliases = append(h.Aliases, [2]int{v.Season, v.Episode})
			}
			doc.Meta[nzb.MetaEpisode] = []string{h.String()}
		} else if len(t.MovieTitles)+len(t.WantedLanguages) > 0 {
			h := nzb.MovieHint{Titles: t.MovieTitles, Year: t.MovieYear, WantedLanguages: t.WantedLanguages, OriginalLanguage: t.OriginalLanguage}
			doc.Meta[nzb.MetaMovie] = []string{h.String()}
		}
	}
	copyRec.NZB = &doc
	var target []byte
	if r.UsenetEpisodePack() && r.Target != nil && r.Target.Episode > 0 {
		target, err = debrid.PackEpisodeNZB(rec.XML, r)
		if err != nil {
			return nil, nil, err
		}
		if bytes.Equal(target, rec.XML) {
			target = nil // a pack with one playable unit stays whole
		}
	}
	bgCtx := ctx
	if !core.IsBackgroundCheck(bgCtx) {
		bgCtx = core.WithBackgroundBudget(bgCtx, func(context.Context, string, string, int64) error { return nil })
	}
	a.streamScopes.note(key, a.fetcher)
	src, err := a.engine.OpenRecordAlias(bgCtx, r.ID, vaultStreamPrefix+string(key), &copyRec, target)
	if err != nil {
		return nil, nil, err
	}
	return src, rec.XML, nil
}

// openCachedDebridForProbe opens an already-cached debrid or non-on-demand
// HTTP release for low-priority header probing without touching any indexer
// or queuing uncached downloads.
func (a *App) openCachedDebridForProbe(ctx context.Context, r core.Release) (core.MediaSource, error) {
	if a.debrid == nil || a.media == nil {
		return nil, nil
	}
	bgCtx := ctx
	if !core.IsBackgroundCheck(bgCtx) {
		bgCtx = core.WithBackgroundBudget(bgCtx, func(context.Context, string, string, int64) error { return nil })
	}
	payload, ok := a.debrid.ProbePayload(bgCtx, r)
	if !ok || len(payload) == 0 {
		return nil, nil
	}
	return a.media.Open(bgCtx, r.ID, payload)
}

// streamScopes remembers the provider scope each vault stream opened with,
// so a missing article reported later is tied to those providers only.
type streamScopes struct {
	mu     sync.Mutex
	scopes map[vault.Key]string
}

func (s *streamScopes) note(k vault.Key, f *usenet.Fetcher) {
	scope, _ := f.Scope()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scopes == nil || len(s.scopes) >= 4096 {
		s.scopes = map[vault.Key]string{} // forgotten streams report no scope
	}
	s.scopes[k] = scope
}

func (s *streamScopes) get(k vault.Key) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, ok := s.scopes[k]
	return scope, ok
}
