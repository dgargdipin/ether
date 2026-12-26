package pluginitems

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// KeyedItem pairs a stored KindItem with its owning LibraryID.
type KeyedItem struct {
	Item      core.KindItem
	LibraryID core.LibraryID
}

type prefixScanner struct {
	sc     rowScanner
	prefix []any
}

func (p prefixScanner) Scan(dest ...any) error {
	all := make([]any, 0, len(p.prefix)+len(dest))
	all = append(all, p.prefix...)
	all = append(all, dest...)
	return p.sc.Scan(all...)
}

// GetByKeys fetches stored KindItems and their hydrated artwork in bounded SQL
// batches rather than issuing one query per key.
func (s *Service) GetByKeys(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]KeyedItem, error) {
	return s.getByKeys(ctx, keys, true)
}

// GetByKeysWithoutArt supplies structural facts for source selection.
func (s *Service) GetByKeysWithoutArt(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]KeyedItem, error) {
	return s.getByKeys(ctx, keys, false)
}

func (s *Service) getByKeys(ctx context.Context, keys []core.RatingKey, artwork bool) (map[core.RatingKey]KeyedItem, error) {
	out := make(map[core.RatingKey]KeyedItem, len(keys))
	seqs := make([]int64, 0, len(keys))
	seen := make(map[int64]bool, len(keys))
	for _, key := range keys {
		if seq := key.PluginSeq(); seq > 0 && !seen[seq] {
			seen[seq] = true
			seqs = append(seqs, seq)
		}
	}
	if s == nil || s.db == nil || len(seqs) == 0 {
		return out, nil
	}
	set, arg := numberSet(store.DialectOf(s.db) == store.Postgres, seqs)
	err := s.readItemsBatch(ctx, "seq", set, arg, artwork, func(item KeyedItem) {
		out[item.Item.Key] = item
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetByRefs reads plugin items and artwork for a page of external references.
func (s *Service) GetByRefs(ctx context.Context, refs []core.ItemRef) (map[core.ItemRef]KeyedItem, error) {
	return s.getByRefs(ctx, refs, true)
}

// GetByRefsWithoutArt supplies structural facts for source selection.
func (s *Service) GetByRefsWithoutArt(ctx context.Context, refs []core.ItemRef) (map[core.ItemRef]KeyedItem, error) {
	return s.getByRefs(ctx, refs, false)
}

func (s *Service) getByRefs(ctx context.Context, refs []core.ItemRef, artwork bool) (map[core.ItemRef]KeyedItem, error) {
	out := make(map[core.ItemRef]KeyedItem, len(refs))
	values := make([]core.ItemRef, 0, len(refs))
	seen := make(map[core.ItemRef]bool, len(refs))
	for _, ref := range refs {
		if ref != "" && !seen[ref] {
			seen[ref] = true
			values = append(values, ref)
		}
	}
	if s == nil || s.db == nil || len(values) == 0 {
		return out, nil
	}
	set, arg := memberRefSource(store.DialectOf(s.db) == store.Postgres, values)
	err := s.readItemsBatch(ctx, "item_ref", set, arg, artwork, func(item KeyedItem) {
		out[item.Item.Ref] = item
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func numberSet(postgres bool, ids []int64) (string, string) {
	encoded, _ := json.Marshal(ids)
	if postgres {
		return "SELECT CAST(value AS BIGINT) FROM jsonb_array_elements_text(CAST(? AS jsonb))", string(encoded)
	}
	return "SELECT value FROM json_each(?)", string(encoded)
}

func (s *Service) readItemsBatch(ctx context.Context, column, set, arg string, artwork bool, accept func(KeyedItem)) error {
	if s == nil || s.db == nil {
		return nil
	}
	query := `SELECT ` + itemCols + ` FROM plugin_items WHERE ` + column + ` IN (` + set + `)`
	if store.DialectOf(s.db) == store.Postgres {
		// Both seq and item_ref are unique. Keep the lookup keyed to the
		// requested page even when the planner estimates a large key set.
		query = `SELECT item.* FROM (` + set + `) wanted(key)
CROSS JOIN LATERAL (
	SELECT ` + itemCols + ` FROM plugin_items WHERE ` + column + ` = wanted.key LIMIT 1
) item`
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, arg)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []core.KindItem
	var libs []core.LibraryID
	for rows.Next() {
		it, libID, _, scanErr := scanItemRow(rows)
		if scanErr != nil {
			return scanErr
		}
		items = append(items, it)
		libs = append(libs, libID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if artwork {
		if err := s.hydrateArtSlice(ctx, items); err != nil {
			return err
		}
	}
	for i, it := range items {
		accept(KeyedItem{Item: it, LibraryID: libs[i]})
	}
	return nil
}

// FilterVisibleRefs evaluates lib's visibility policy for refs in one batched
// SQL query per chunk, returning the subset of refs that are NOT hidden.
func (s *Service) FilterVisibleRefs(ctx context.Context, lib core.Library, refs []core.ItemRef) (map[core.ItemRef]bool, error) {
	return s.filterVisibleRefs(ctx, lib, refs, false)
}

// FilterDiscoveredRefs applies unlisting in addition to the library's Rules.
func (s *Service) FilterDiscoveredRefs(ctx context.Context, lib core.Library, refs []core.ItemRef) (map[core.ItemRef]bool, error) {
	return s.filterVisibleRefs(ctx, lib, refs, true)
}

func (s *Service) filterVisibleRefs(ctx context.Context, lib core.Library, refs []core.ItemRef, discovery bool) (map[core.ItemRef]bool, error) {
	visible := make(map[core.ItemRef]bool, len(refs))
	if s == nil || s.db == nil || len(refs) == 0 {
		return visible, nil
	}
	policy, err := s.LibraryPolicy(ctx, lib)
	if err != nil {
		return nil, err
	}
	if discovery {
		policy, err = s.ApplyDiscoveryScope(ctx, lib.ID, policy)
		if err != nil {
			return nil, err
		}
	}
	if policy.Passive() {
		for _, r := range refs {
			if r != "" {
				visible[r] = true
			}
		}
		return visible, nil
	}
	q, pArgs, err := s.policySQL(ctx, lib.ID, policy)
	if err != nil {
		return nil, err
	}
	isPG := store.DialectOf(s.db) == store.Postgres
	set, bound := memberRefSource(isPG, refs)
	query := `SELECT i.item_ref FROM plugin_items i WHERE i.library_id=? AND i.item_ref IN (` + set + `) AND NOT (` + q + `)`
	args := append([]any{lib.ID, bound}, pArgs...)
	if isPG {
		query = `SELECT visible.item_ref FROM (` + set + `) wanted
CROSS JOIN LATERAL (
	SELECT i.item_ref FROM plugin_items i
	WHERE i.item_ref = wanted.item_ref AND i.library_id = ? AND NOT (` + q + `)
	LIMIT 1
) visible`
		args = append([]any{bound, lib.ID}, pArgs...)
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref core.ItemRef
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		visible[ref] = true
	}
	return visible, rows.Err()
}

// FilterVisibleIDs evaluates lib's visibility policy for externalIDs belonging
// to (pluginID, kindKey) in bounded SQL chunks, returning the subset of stored
// external IDs allowed by lib's LibraryPolicy in deduplicated input order.
// Unknown or syntactically invalid IDs are omitted even when the policy is
// passive so behavior stays identical whether or not Rules are configured.
func (s *Service) FilterVisibleIDs(ctx context.Context, pluginID, kindKey string, lib core.Library, externalIDs []string) ([]string, error) {
	if s == nil || s.db == nil || len(externalIDs) == 0 {
		return []string{}, nil
	}
	policy, err := s.LibraryPolicy(ctx, lib)
	if err != nil {
		return nil, err
	}
	var (
		q     string
		pArgs []any
	)
	if !policy.Passive() {
		q, pArgs, err = s.policySQL(ctx, lib.ID, policy)
		if err != nil {
			return nil, err
		}
	}
	uniq := make([]string, 0, len(externalIDs))
	seen := make(map[string]bool, len(externalIDs))
	for _, id := range externalIDs {
		if core.ValidExternalID(id) && !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	if len(uniq) == 0 {
		return []string{}, nil
	}
	allowed := make(map[string]bool, len(uniq))
	const chunkSize = 500
	for start := 0; start < len(uniq); start += chunkSize {
		chunk := uniq[start:min(start+chunkSize, len(uniq))]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, 1+len(chunk)+len(pArgs))
		args = append(args, int64(lib.ID))
		for i, id := range chunk {
			placeholders[i] = "?"
			args = append(args, string(core.NewItemRef(pluginID, kindKey, id)))
		}
		sqlQuery := `SELECT i.external_id FROM plugin_items i WHERE i.library_id = ? AND i.item_ref IN (` + strings.Join(placeholders, ",") + `)`
		if !policy.Passive() {
			sqlQuery += ` AND NOT (` + q + `)`
			args = append(args, pArgs...)
		}
		rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var extID string
			if err := rows.Scan(&extID); err != nil {
				rows.Close()
				return nil, err
			}
			allowed[extID] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	out := make([]string, 0, len(allowed))
	for _, id := range uniq {
		if allowed[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// CollectionCardLibraryPolicy compiles the same plugin library visibility
// predicate used by FilterVisibleRefs for the current item alias i.
func (s *Service) CollectionCardLibraryPolicy(ctx context.Context, lib core.Library) (string, []any, error) {
	policy, err := s.LibraryPolicy(ctx, lib)
	if err != nil {
		return "", nil, err
	}
	if policy.Passive() {
		return "1=1", nil, nil
	}
	hidden, args, err := s.policySQL(ctx, lib.ID, policy)
	return "NOT (" + hidden + ")", args, err
}
