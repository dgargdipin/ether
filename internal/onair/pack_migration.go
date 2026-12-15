package onair

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Older saves removed the pack marker from the style but left its indexed ID
// behind. Detach those styles and keep the most recent linked style per pack.
func alignStylePackageIDs(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT id, pack_id, data FROM onair_looks WHERE pack_id<>'' ORDER BY pack_id, updated_at DESC, id")
	if err != nil {
		return err
	}
	defer rows.Close()

	type detachedStyle struct{ id, data string }
	var detached []detachedStyle
	linked := map[string]bool{}
	for rows.Next() {
		var id, packID, data string
		if err := rows.Scan(&id, &packID, &data); err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(data), &fields); err != nil {
			return err
		}
		var pack Pack
		if raw := fields["pack"]; raw != nil {
			if err := json.Unmarshal(raw, &pack); err != nil {
				return err
			}
		}
		if pack.ID == packID && !linked[packID] {
			linked[packID] = true
			continue
		}
		if _, ok := fields["pack"]; ok {
			delete(fields, "pack")
			b, err := json.Marshal(fields)
			if err != nil {
				return err
			}
			data = string(b)
		}
		detached = append(detached, detachedStyle{id, data})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()

	for _, style := range detached {
		if _, err := tx.ExecContext(ctx, "UPDATE onair_looks SET pack_id='', data=? WHERE id=?", style.data, style.id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "CREATE UNIQUE INDEX onair_looks_pack_id ON onair_looks(pack_id) WHERE pack_id<>''")
	return err
}
