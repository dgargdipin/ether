package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// plainMembers reports whether every member of a build is a shared
// catalogue title: no pick kept only for viewers a per-user rule admits,
// and no plugin item. Such a collection serves a viewer a subset of its
// shared catalogue members, so a count of those under the viewer's filter
// is the whole answer.
func plainMembers(keys []core.RatingKey, unshared map[core.RatingKey]bool) bool {
	for _, k := range keys {
		if unshared[k] || k.IsPluginKey() {
			return false
		}
	}
	return true
}

// sharedCatalogueMembers reports whether serving only narrows the stored
// shared catalogue members of a published build.
func (r *specRow) sharedCatalogueMembers() bool {
	if r.membersPlain != 1 || r.lastBuilt.IsZero() || r.buildHash == "" || r.partialBuild || includesFuture(r.spec) {
		return false
	}
	if _, dynamic := etherSource(r.spec); dynamic {
		return false
	}
	_, facet := localFacetSpec(r.spec)
	return !facet
}

// membersPlainBatch bounds one backfill step's member read.
const membersPlainBatch = 64

// recordMembersPlain fills members_plain for builds stored before it was
// recorded, a batch of collections per statement. Builds record it
// themselves, and a build that lands meanwhile is never overwritten.
func (s *Service) recordMembersPlain(ctx context.Context) {
	if s.recordedPlain.Load() {
		return
	}
	for ctx.Err() == nil {
		done, err := s.recordMembersPlainBatch(ctx)
		if err != nil {
			s.log.Debug("collections: record plain members", "err", err)
			return
		}
		if done {
			s.recordedPlain.Store(true)
			return
		}
	}
}

func (s *Service) recordMembersPlainBatch(ctx context.Context) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM collections_specs WHERE members_plain<0 ORDER BY id LIMIT ?`, membersPlainBatch)
	if err != nil {
		return false, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return false, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(ids) == 0 {
		return true, nil
	}
	source, encoded, err := collectionIDSet(s.db, ids)
	if err != nil {
		return false, err
	}
	plain := make(map[int64]bool, len(ids))
	for _, id := range ids {
		plain[id] = true
	}
	members, err := s.db.QueryContext(ctx, `SELECT spec_id,key,shared FROM collections_members WHERE spec_id IN (`+source+`)`, encoded)
	if err != nil {
		return false, err
	}
	for members.Next() {
		var id, key int64
		var shared int
		if err := members.Scan(&id, &key, &shared); err != nil {
			members.Close()
			return false, err
		}
		if shared == 0 || core.RatingKey(key).IsPluginKey() {
			plain[id] = false
		}
	}
	members.Close()
	if err := members.Err(); err != nil {
		return false, err
	}
	var yes, no []int64
	for _, id := range ids {
		if plain[id] {
			yes = append(yes, id)
		} else {
			no = append(no, id)
		}
	}
	for value, set := range map[int][]int64{1: yes, 0: no} {
		if len(set) == 0 {
			continue
		}
		source, encoded, err := collectionIDSet(s.db, set)
		if err != nil {
			return false, err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE collections_specs SET members_plain=? WHERE members_plain<0 AND id IN (`+source+`)`, value, encoded); err != nil {
			return false, err
		}
	}
	return len(ids) < membersPlainBatch, nil
}
