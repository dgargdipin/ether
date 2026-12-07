package personalize

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// splitAvailabilityRows upgrades the stored source that controlled both
// availability shelves. Keep the original ID for movies and allocate a stable
// ID for episodes so a preview of an old draft agrees with its eventual save.
func splitAvailabilityRows(p core.RowPage) (core.RowPage, bool) {
	if !slices.ContainsFunc(p.Rows, func(row core.Row) bool { return row.Source.Kind == KindNewlyAvail }) {
		return p, false
	}
	p = clonePage(p)
	pairs := make(map[string]string)
	used := make(map[string]bool, len(p.Rows))
	for _, row := range p.Rows {
		used[row.ID] = true
	}
	var rows []core.Row
	var nextID uint64
	for _, row := range p.Rows {
		if row.Source.Kind != KindNewlyAvail {
			rows = append(rows, row)
			continue
		}
		row.Source.Kind = KindNewlyAvailMovies
		episodes := row
		episodes.Source.Kind = KindNewlyAvailEpisodes
		for {
			nextID++
			episodes.ID = fmt.Sprintf("r%08x", nextID)
			if !used[episodes.ID] {
				break
			}
		}
		used[episodes.ID] = true
		pairs[row.ID] = episodes.ID
		rows = append(rows, row, episodes)
	}
	p.Rows = rows
	for i := range p.Variants {
		var overrides []core.RowOverride
		for _, override := range p.Variants[i].Rows {
			overrides = append(overrides, override)
			if id, ok := pairs[override.Row]; ok {
				override.Row = id
				if override.Placement != nil {
					placement := *override.Placement
					override.Placement = &placement
				}
				overrides = append(overrides, override)
			}
		}
		p.Variants[i].Rows = overrides
	}
	// Insert the second pin immediately after the first and make room for it
	// with the same collision handling as a page edit.
	p.NormalizePins()
	return p, true
}

func migrateAvailabilityRows(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT page, document FROM personalize_pages WHERE document LIKE ?`, `%"newly-available"%`)
	if err != nil {
		return err
	}
	defer rows.Close()
	updates := map[string][]byte{}
	for rows.Next() {
		var key, doc string
		if err := rows.Scan(&key, &doc); err != nil {
			return err
		}
		var p core.RowPage
		if err := json.Unmarshal([]byte(doc), &p); err != nil {
			return fmt.Errorf("personalize: page %s: %w", key, err)
		}
		if p, changed := splitAvailabilityRows(p); changed {
			b, err := encodeAvailabilityUpgrade(doc, p)
			if err != nil {
				return err
			}
			updates[key] = b
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for key, doc := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE personalize_pages SET document=? WHERE page=?`, string(doc), key); err != nil {
			return err
		}
	}
	return nil
}

func encodeAvailabilityUpgrade(original string, page core.RowPage) ([]byte, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal([]byte(original), &document); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(page.Rows)
	if err != nil {
		return nil, err
	}
	document["rows"] = encoded
	var variants []map[string]json.RawMessage
	if raw := document["variants"]; raw != nil {
		if err := json.Unmarshal(raw, &variants); err != nil {
			return nil, err
		}
		for i, variant := range page.Variants {
			encoded, err := json.Marshal(variant.Rows)
			if err != nil {
				return nil, err
			}
			variants[i]["rows"] = encoded
		}
		encoded, err := json.Marshal(variants)
		if err != nil {
			return nil, err
		}
		document["variants"] = encoded
	}
	return json.Marshal(document)
}
