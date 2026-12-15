package core

import (
	"fmt"
	"slices"
)

// ApplyPlaylistMutation edits membership while its caller holds the store's
// write lock. The caller must use a working copy or discard entries on error.
func ApplyPlaylistMutation[T any](entries []T, m PlaylistMutation, entryID func(T) int64, newEntry func(RatingKey) T) ([]T, int, error) {
	changed := 0
	switch m.Operation {
	case "add":
		if m.MaxItems > 0 && len(m.Items) > 0 && len(entries)+len(m.Items) > m.MaxItems {
			return nil, 0, ErrPlaylistTooLarge
		}
		for _, key := range m.Items {
			entries = append(entries, newEntry(key))
		}
		changed = len(m.Items)
	case "clear":
		entries = nil
	case "remove":
		ids := make(map[int64]struct{}, len(m.ItemIDs)+1)
		for _, id := range m.ItemIDs {
			ids[id] = struct{}{}
		}
		if m.ItemID != 0 {
			ids[m.ItemID] = struct{}{}
		}
		if len(ids) == 0 {
			return nil, 0, ErrNotFound
		}
		kept := entries[:0]
		for _, entry := range entries {
			if _, remove := ids[entryID(entry)]; remove {
				changed++
			} else {
				kept = append(kept, entry)
			}
		}
		if changed != len(ids) {
			return nil, 0, ErrNotFound
		}
		entries = kept
	case "move":
		from := slices.IndexFunc(entries, func(e T) bool { return entryID(e) == m.ItemID })
		if from < 0 {
			return nil, 0, ErrNotFound
		}
		to := 0
		if m.AfterID != 0 || m.BeforeID != 0 {
			anchor := m.AfterID
			if m.BeforeID != 0 {
				anchor = m.BeforeID
			}
			to = slices.IndexFunc(entries, func(e T) bool { return entryID(e) == anchor })
			if to < 0 {
				return nil, 0, ErrNotFound
			}
			if from == to || m.KeepOrder {
				break
			}
			if m.AfterID != 0 {
				to++
			}
			if from < to {
				to--
			}
		}
		if len(m.VisibleFront) > 0 {
			visible := make(map[int64]bool, len(m.VisibleFront))
			for _, id := range m.VisibleFront {
				visible[id] = true
			}
			to = slices.IndexFunc(entries, func(e T) bool { return visible[entryID(e)] })
			if to < 0 {
				return nil, 0, ErrNotFound
			}
		}
		item := entries[from]
		entries = slices.Delete(entries, from, from+1)
		entries = slices.Insert(entries, to, item)
	default:
		return nil, 0, fmt.Errorf("unsupported playlist operation")
	}
	return entries, changed, nil
}
