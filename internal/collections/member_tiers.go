package collections

import (
	"context"
	"fmt"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

type titlePromoter interface {
	PromoteTitles(ctx context.Context, keys []core.RatingKey) error
}

// promoteMembers ensures released collection members in catalog_titles belong
// to the library tier (browsable=1), even when they originally entered the
// database as search-only / on-demand long-tail rows (browsable=0).
func (s *Service) promoteMembers(ctx context.Context, keys []core.RatingKey) {
	catKeys, _ := splitPluginKeys(keys)
	if len(catKeys) == 0 {
		return
	}
	var p titlePromoter
	if tp, ok := s.cat.(titlePromoter); ok {
		p = tp
	} else if tp, ok := s.upserter.(titlePromoter); ok {
		p = tp
	}
	if p != nil {
		if err := p.PromoteTitles(ctx, catKeys); err != nil {
			s.log.Debug("collections: promote members", "err", err)
		}
	}
}

// repairMemberTiers heals existing collection members left in the search-only
// tier (browsable=0) or missing a catalog_titles row after a catalogue tier
// migration.
func (s *Service) repairMemberTiers(ctx context.Context) {
	if s.repairedTiers.Load() {
		return
	}
	// Collections reads only its own table: the catalogue decides which of
	// these rows it may promote, and the mirror says which have no row yet.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT key FROM collections_members`)
	if err != nil {
		return
	}
	var members []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return
		}
		rk := core.RatingKey(k)
		if !rk.IsPluginKey() {
			members = append(members, rk)
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return
	}
	if len(members) == 0 {
		s.repairedTiers.Store(true)
		return
	}
	s.promoteMembers(ctx, members)
	var missing []core.RatingKey
	const lookupBatch = 500
	for start := 0; start < len(members); start += lookupBatch {
		if ctx.Err() != nil {
			return
		}
		chunk := members[start:min(start+lookupBatch, len(members))]
		stored, err := s.mirror.ValidKeys(ctx, chunk, true)
		if err != nil {
			return
		}
		have := make(map[core.RatingKey]bool, len(stored))
		for _, k := range stored {
			have[k] = true
		}
		for _, k := range chunk {
			if !have[k] {
				missing = append(missing, k)
			}
		}
	}
	complete := true
	if len(missing) > 0 && s.cat != nil {
		const maxFetch = 500
		if len(missing) > maxFetch {
			missing = missing[:maxFetch]
			complete = false
		}
		var fetched []core.Title
		var fetchedKeys []core.RatingKey
		for _, k := range missing {
			if ctx.Err() != nil {
				return
			}
			t, err := s.cat.Get(ctx, k)
			if err != nil || t == nil {
				continue
			}
			fetched = append(fetched, *t)
			fetchedKeys = append(fetchedKeys, t.Key)
		}
		if len(fetched) > 0 {
			if s.upserter != nil {
				if batch, ok := s.upserter.(interface {
					UpsertCollectionTitles(context.Context, []core.Title) error
				}); ok {
					_ = batch.UpsertCollectionTitles(ctx, fetched)
				} else {
					for _, t := range fetched {
						_ = s.upserter.UpsertTitle(ctx, t, t.IsReleased(s.now()))
					}
				}
			}
			s.promoteMembers(ctx, fetchedKeys)
		}
	}
	if complete && ctx.Err() == nil {
		s.repairedTiers.Store(true)
	}
}

// servedEntries are the native titles one read request has hydrated for
// serving. A Home places many collections and proves its rows several times;
// each title's stored facts are read once for all of them.
type servedEntries struct {
	mu sync.Mutex
	m  map[core.RatingKey]*entry
}

func (s *Service) servedEntries(ctx context.Context, includeFuture bool) *servedEntries {
	if !reqmemo.Active(ctx) {
		return nil
	}
	shared, err := reqmemo.Do(ctx, fmt.Sprintf("collections:served-entries:%p:%t", s, includeFuture), func() (*servedEntries, error) {
		return &servedEntries{m: make(map[core.RatingKey]*entry)}, nil
	})
	if err != nil {
		return nil
	}
	return shared
}

// take adds the entries already read to snap and returns the keys left to
// read. A plugin's title can depend on the viewer asking, and a title that
// was missing may since have arrived, so both are always read.
func (r *servedEntries) take(keys []core.RatingKey, snap *snapshot) []core.RatingKey {
	if r == nil {
		return keys
	}
	var missing []core.RatingKey
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range keys {
		if e := r.m[key]; e != nil {
			snap.entries[key] = e
		} else {
			missing = append(missing, key)
		}
	}
	return missing
}

func (r *servedEntries) add(entries map[core.RatingKey]*entry) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, e := range entries {
		if !key.IsPluginKey() {
			r.m[key] = e
		}
	}
}

// snapshotForServe returns the entries serving a built collection reads:
// its own keys, hydrated by primary key. It never reads the catalogue
// beyond them. The entries are the same for every viewer; the caller applies
// the viewer's rules to them.
func (s *Service) snapshotForServe(ctx context.Context, keys []core.RatingKey, includeFuture bool) (*snapshot, error) {
	snap := &snapshot{entries: make(map[core.RatingKey]*entry, len(keys))}
	shared := s.servedEntries(ctx, includeFuture)
	keys = shared.take(keys, snap)
	if len(keys) == 0 {
		return snap, nil
	}
	titles, err := s.serveMemberTitles(ctx, keys, includeFuture)
	if err != nil {
		return nil, err
	}
	in := newInterner()
	now := s.now()
	read := make(map[core.RatingKey]*entry, len(titles))
	for _, t := range titles {
		e := entryFromTitle(t, in, now)
		snap.entries[t.Key], read[t.Key] = e, e
	}
	shared.add(read)
	return snap, nil
}

func init() {
	store.RegisterAfter("collections_member_lookup", "collections")
	store.Register("collections_member_lookup", 1, `CREATE INDEX collections_members_title ON collections_members(key);`)
}

// HasStoredMember reports whether a title or its parent is stored in a collection.
func (s *Service) HasStoredMember(ctx context.Context, key, parent core.RatingKey) bool {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM collections_members WHERE key IN (?,?))`, key, parent).Scan(&found)
	return err == nil && found
}
