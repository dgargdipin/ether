package collections

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/store"
)

// Plugin list rows: a plugin list source or Stremio add-on catalogue placed
// directly on a Recommendations page. No collection backs it. The list is
// read in the background the first time a page asks for it and kept for
// the list's refresh interval; a viewer request serves what is kept and
// never waits on the add-on. Nothing reads a list nobody shows.

const (
	// listRowLimit is how many titles a plugin list row keeps.
	listRowLimit = 100
	// listRowRetry is how long an incomplete or failed read waits before the next try.
	listRowRetry = 5 * time.Minute
	// listRowMax bounds the lists kept (distinct sources and parameters).
	listRowMax = 256
)

type listRowEntry struct {
	keys     []core.RatingKey
	media    string
	builtAt  time.Time
	failedAt time.Time
	building bool
	usedAt   time.Time
}

type listRows struct {
	mu      sync.Mutex
	entries map[string]*listRowEntry
}

func (s *Service) listRowCache() *listRows {
	s.listRowsOnce.Do(func() { s.listRows = &listRows{entries: map[string]*listRowEntry{}} })
	return s.listRows
}

// pluginListSpec is the ephemeral spec a plugin list row reads through.
func (s *Service) pluginListSpec(kind SourceKind, kindID string, params map[string]string) core.CollectionSpec {
	desc := kind.Describe()
	name := extend.ResolvePluginRowTitle(kindID, desc.Label.Resolved, nil)
	mediaType := MediaMixed
	if len(desc.MediaTypes) == 1 {
		switch desc.MediaTypes[0] {
		case "movie":
			mediaType = MediaMovie
		case "show":
			mediaType = MediaShow
		}
	}
	sp := core.CollectionSpec{
		Name: name, MediaType: mediaType,
		Sources: []core.CollectionSource{{Kind: kindID, Params: params}},
		Match:   MatchAll, Sort: "source", Limit: listRowLimit, Refresh: RefreshDaily,
	}
	Normalize(&sp)
	return sp
}

// pluginListRow serves a plugin list row for a viewer, or nil while the
// list has not been read yet.
func (s *Service) pluginListRow(ctx context.Context, user *core.User, id string) (*core.CollectionRow, error) {
	kindID, params, ok := core.ParsePluginListRowID(id)
	if !ok {
		return nil, core.ErrNotFound
	}
	kind, ok := s.kindRegistry().Lookup(kindID)
	if !ok {
		return nil, core.ErrNotFound
	}
	sig := core.PluginListRowID(kindID, params)
	ttl := time.Hour
	if timed, ok := kind.(interface{ MinRefresh() time.Duration }); ok && timed.MinRefresh() > ttl {
		ttl = timed.MinRefresh()
	}
	c := s.listRowCache()
	now := s.now()
	c.mu.Lock()
	e := c.entries[sig]
	if e == nil {
		if len(c.entries) >= listRowMax {
			c.evictOldestLocked()
		}
		e = &listRowEntry{}
		c.entries[sig] = e
	}
	e.usedAt = now
	stale := !e.failedAt.IsZero() || e.builtAt.IsZero() || now.Sub(e.builtAt) >= ttl
	if stale && !e.building && now.Sub(e.failedAt) >= listRowRetry {
		sp := s.pluginListSpec(kind, kindID, params)
		e.building = s.background.Start(func(ctx context.Context) { s.readPluginList(ctx, sig, sp) })
	}
	keys, media := e.keys, e.media
	c.mu.Unlock()
	if len(keys) == 0 {
		return nil, nil
	}
	snap, err := s.snapshotForServe(ctx, keys, false)
	if err != nil {
		return nil, err
	}
	present := make([]core.RatingKey, 0, len(keys))
	for _, k := range keys {
		if snap.entries[k] != nil {
			present = append(present, k)
		}
	}
	keys = s.filterForUser(ctx, present, personalRules{}, user, snap)
	if len(keys) == 0 {
		return nil, nil
	}
	items, scoped, more, err := layoutRowTitles(ctx, keys, media, s.mirror.Titles)
	if err != nil {
		return nil, err
	}
	title := extend.ResolvePluginRowTitle(kindID, kind.Describe().Label.Resolved, nil)
	hub := core.Hub{ID: sig, Title: title, Style: "shelf", Promoted: true, Items: items, More: more, Context: "hub.home.collection"}
	switch media {
	case MediaMovie:
		hub.Type = core.TypeMovie
	case MediaShow:
		hub.Type = core.TypeShow
	}
	return &core.CollectionRow{Hub: hub, CollectionID: sig, Scoped: scoped}, nil
}

// readPluginList reads one list in the background and keeps its titles.
func (s *Service) readPluginList(parent context.Context, sig string, sp core.CollectionSpec) {
	ctx, cancel := context.WithTimeout(parent, evaluationBudget(sp))
	defer cancel()
	res, err := s.evaluate(ctx, sp, evalOptions{seed: sig, persist: true})
	var keys []core.RatingKey
	if err == nil {
		keys = res.keys[:min(len(res.keys), listRowLimit)]
		if len(keys) > 0 {
			s.promoteMembers(ctx, keys)
		}
	}
	c := s.listRowCache()
	c.mu.Lock()
	e := c.entries[sig]
	if e == nil {
		c.mu.Unlock()
		return
	}
	e.building = false
	kept := len(e.keys)
	now := s.now()
	if err != nil || res.incomplete || len(keys) == 0 && kept > 0 {
		e.failedAt = now
	} else {
		e.failedAt = time.Time{}
		e.builtAt = now
	}
	if err != nil || len(keys) == 0 && kept > 0 || res.incomplete && (len(keys) == 0 || !e.builtAt.IsZero()) {
		c.mu.Unlock()
		if err != nil {
			s.log.Warn("collections: plugin list row", "source", sig, "err", err)
		} else {
			s.log.Warn("collections: plugin list row refresh did not replace previous titles", "source", sig, "incomplete", res.incomplete, "kept", kept)
		}
		return
	}
	changed := !slices.Equal(e.keys, keys) || (len(keys) > 0 && e.media != sp.MediaType)
	e.keys, e.media = keys, sp.MediaType
	c.mu.Unlock()
	if changed {
		s.notifyBuilt()
	}
}

func (c *listRows) evictOldestLocked() {
	var oldest string
	var at time.Time
	for k, e := range c.entries {
		if !e.building && (oldest == "" || e.usedAt.Before(at)) {
			oldest, at = k, e.usedAt
		}
	}
	if oldest != "" {
		delete(c.entries, oldest)
	}
}

// purgeSpecs deletes the collections matching where, with their members.
func (s *Service) purgeSpecs(ctx context.Context, where string, args ...any) error {
	// PostgreSQL runs the statement-level revision triggers even when a
	// DELETE matches nothing. Avoid the write on a no-op startup cleanup.
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM collections_specs WHERE `+where+`)`, args...).Scan(&exists); err != nil || !exists {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Match saveBuildWithRefs: take spec locks before member and index
	// locks. Delete all matching specs in one statement before clearing
	// members, so a bulk purge does not alternate between those locks.
	rows, err := tx.QueryContext(ctx, `DELETE FROM collections_specs WHERE `+where+` RETURNING id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var changed []core.RatingKey
	for _, id := range ids {
		prior, err := readPluginShelfMembers(ctx, tx, id)
		if err != nil {
			return err
		}
		changed = append(changed, changedPluginShelfMembers(prior, nil, nil)...)
		if err := s.clearStoredMembersTx(ctx, tx, id); err != nil {
			return err
		}
	}
	if err := store.MaintainPluginShelves(ctx, tx, store.DialectOf(s.db), changed...); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(ids) > 0 {
		s.forgetRowMemo(ctx)
	}
	for _, id := range ids {
		s.changed(id)
	}
	return nil
}
