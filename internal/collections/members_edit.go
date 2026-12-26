package collections

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// maxExcludedKeys bounds a collection's hand-removed titles.
const maxExcludedKeys = 5000

// maxMemberEdit bounds one membership edit.
const maxMemberEdit = 2000

func excludedKeySet(keys []string) map[core.RatingKey]bool {
	if len(keys) == 0 {
		return nil
	}
	out := make(map[core.RatingKey]bool, len(keys))
	for _, raw := range keys {
		if key, err := core.ParseRatingKey(raw); err == nil {
			out[key] = true
		}
	}
	return out
}

// EditMembers adds titles to a collection and removes titles from it by
// hand. Removals take effect in the stored membership immediately, and
// the next queued build evaluates the updated collection.
//
// An added title joins the collection's hand-picked source. A removed title
// stays excluded after every rebuild until an add or restore clears it.
func (s *Service) EditMembers(ctx context.Context, id string, add, remove, restore []core.RatingKey) (*MemberEdit, error) {
	if len(add)+len(remove)+len(restore) > maxMemberEdit {
		return nil, &ValidationError{Fields: map[string]string{"keys": "Change at most 2000 titles at once"}}
	}
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, dynamic := etherSource(row.spec); dynamic || row.owner != 0 {
		return nil, &ValidationError{Fields: map[string]string{"id": "Choose an editable collection"}}
	}
	sp := cloneSpec(row.spec)
	out := &MemberEdit{}
	removed := applyMemberEdit(&sp, add, remove, restore, out)
	if out.Added+out.Removed+out.Restored == 0 {
		v := row.view()
		out.Collection = &v
		return out, nil
	}
	if err := s.prepareUpdate(ctx, row, &sp); err != nil {
		return nil, err
	}
	if err := s.saveMemberEdit(ctx, row, sp, removed); err != nil {
		return nil, err
	}
	s.forgetRowMemo(ctx)
	s.changed(row.id)
	out.Collection, err = s.GetSpec(ctx, row.publicID())
	if err != nil {
		return nil, err
	}
	return out, nil
}

// saveMemberEdit persists manual exclusions and removes the affected
// stored members together. The expected spec also fences an old rebuild.
func (s *Service) saveMemberEdit(ctx context.Context, row *specRow, sp core.CollectionSpec, removed []core.RatingKey) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.writeSpecUpdateOn(ctx, tx, row.id, sp, false, nil, false, row); err != nil {
		return err
	}
	var removedCount int64
	for _, key := range removed {
		result, err := tx.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id=? AND key=?`, row.id, int64(key))
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		removedCount += count
	}
	if removedCount > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET item_count=CASE WHEN item_count>=? THEN item_count-? ELSE 0 END,changed_at=?
			WHERE id=?`, removedCount, removedCount, s.now().Unix(), row.id); err != nil {
			return err
		}
	}
	if err := store.MaintainPluginShelves(ctx, tx, store.DialectOf(s.db), removed...); err != nil {
		return err
	}
	return tx.Commit()
}

// MemberEdit reports a membership edit: the saved collection, how many
// titles were added and removed, and how many did not fit its media type.
type MemberEdit struct {
	Collection *core.CollectionSpec `json:"collection"`
	Added      int                  `json:"added"`
	Removed    int                  `json:"removed"`
	Restored   int                  `json:"restored"`
	Skipped    int                  `json:"skipped"`
}

// applyMemberEdit counts distinct changes and returns the keys to delete
// from the stored build. Add and restore take precedence over remove.
func applyMemberEdit(sp *core.CollectionSpec, add, remove, restore []core.RatingKey, out *MemberEdit) []core.RatingKey {
	fits := func(key core.RatingKey) bool {
		return key.IsTitleKey() && (key.Kind() == core.KindMovie && sp.MediaType != MediaShow ||
			key.Kind() == core.KindShow && sp.MediaType != MediaMovie)
	}
	skipped := make(map[core.RatingKey]bool)
	retained := make(map[core.RatingKey]bool)
	for _, key := range restore {
		retained[key] = true
	}

	excluded := excludedKeySet(sp.ExcludeKeys)
	if excluded == nil {
		excluded = make(map[core.RatingKey]bool, len(remove))
	}
	first := -1
	listed := make(map[core.RatingKey]bool)
	for i, source := range sp.Sources {
		if source.Kind != "titles" {
			continue
		}
		if first < 0 {
			first = i
		}
		for _, raw := range source.Keys {
			if key, err := core.ParseRatingKey(raw); err == nil {
				listed[key] = true
			}
		}
	}
	cleared := make(map[core.RatingKey]bool)
	for _, key := range add {
		if !fits(key) {
			skipped[key] = true
			continue
		}
		retained[key] = true
		wasExcluded := excluded[key]
		if wasExcluded {
			cleared[key] = true
			delete(excluded, key)
		}
		if listed[key] {
			continue
		}
		if first < 0 {
			first = len(sp.Sources)
			sp.Sources = append(sp.Sources, core.CollectionSource{Kind: "titles"})
		}
		sp.Sources[first].Keys = append(sp.Sources[first].Keys, key.String())
		listed[key] = true
		if !wasExcluded {
			out.Added++
		}
	}
	for _, key := range restore {
		if excluded[key] {
			cleared[key] = true
		}
	}
	if len(cleared) != 0 {
		sp.ExcludeKeys = slices.DeleteFunc(sp.ExcludeKeys, func(raw string) bool {
			key, err := core.ParseRatingKey(raw)
			return err == nil && cleared[key]
		})
	}
	var removed []core.RatingKey
	for _, key := range remove {
		if !fits(key) {
			skipped[key] = true
			continue
		}
		if !retained[key] && !excluded[key] {
			sp.ExcludeKeys = append(sp.ExcludeKeys, key.String())
			excluded[key] = true
			removed = append(removed, key)
		}
	}
	if len(sp.ExcludeKeys) == 0 {
		sp.ExcludeKeys = nil
	}
	out.Removed, out.Restored, out.Skipped = len(removed), len(cleared), len(skipped)
	return removed
}
