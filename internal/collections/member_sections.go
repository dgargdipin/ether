package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// sectionMemberSets reads just the requested catalogue section of a published
// mixed collection. These sets are request-local, since other readers of the
// collection still need its complete membership.
func (s *Service) sectionMemberSets(ctx context.Context, rows []*specRow, sections []core.MediaType) ([]*memberSet, []*specRow, error) {
	if len(sections) == 0 || !core.PublishedCollectionReads(ctx) {
		return nil, rows, nil
	}
	sets := make([]*memberSet, len(rows))
	fullRows := make([]*specRow, 0, len(rows))
	sectionRows := make(map[core.MediaType][]int, 2)
	for i, row := range rows {
		_, dynamic := etherSource(row.spec)
		if i >= len(sections) || !sectionFirst(row.spec, sections[i]) || row.lastBuilt.IsZero() || dynamic {
			fullRows = append(fullRows, row)
			continue
		}
		if ms := s.cached(row.id); ms != nil && ms.builtAt.Equal(row.lastBuilt) && (row.buildHash == "" || ms.hash == row.buildHash) {
			sets[i] = ms
			continue
		}
		sectionRows[sections[i]] = append(sectionRows[sections[i]], i)
	}
	for section, indexes := range sectionRows {
		byID := make(map[int64]*memberSet, len(indexes))
		ids := make([]int64, 0, len(indexes))
		for _, i := range indexes {
			row := rows[i]
			if byID[row.id] == nil {
				byID[row.id] = s.newMemberSet(row.spec, nil, nil, row.lastBuilt, row.changedAt, row.buildHash)
				ids = append(ids, row.id)
			}
			sets[i] = byID[row.id]
		}
		if err := s.readSectionMembers(ctx, section, ids, byID); err != nil {
			return nil, nil, err
		}
	}
	return sets, fullRows, nil
}

func (s *Service) readSectionMembers(ctx context.Context, section core.MediaType, ids []int64, byID map[int64]*memberSet) error {
	lo, hi := core.MovieKey(0), core.ShowKey(0)
	if section == core.TypeShow {
		lo, hi = core.ShowKey(0), core.SeasonKey(0, 0)
	}
	source, encoded, err := collectionIDSet(s.db, ids)
	if err != nil {
		return err
	}
	// Key ranges match sectionKeys, including locally allocated catalogue
	// keys. The index skips the other sections before reading member rows.
	// Only plugin keys carry tokens, and neither range includes those keys.
	query := `SELECT spec_id,key,shared FROM collections_members INDEXED BY collections_members_profile_lookup
		WHERE spec_id IN (` + source + `) AND key>=? AND key<? ORDER BY spec_id,pos`
	if store.DialectOf(s.db) == store.Postgres {
		query = `SELECT requested.id,m.key,m.shared FROM (` + source + `) AS requested(id)
			CROSS JOIN LATERAL (SELECT key,shared,pos FROM collections_members
				WHERE spec_id=requested.id AND key>=? AND key<? OFFSET 0) AS m
			ORDER BY requested.id,m.pos`
	}
	rows, err := s.db.QueryContext(ctx, query, encoded, lo, hi)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var key core.RatingKey
		var shared int
		if err := rows.Scan(&id, &key, &shared); err != nil {
			return err
		}
		ms := byID[id]
		ms.keys = append(ms.keys, key)
		if shared == 0 {
			if ms.unshared == nil {
				ms.unshared = make(map[core.RatingKey]bool)
			}
			ms.unshared[key] = true
		}
	}
	return rows.Err()
}
