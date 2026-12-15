package personalize

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// migratePagePlacement makes stored pages explicit and converts order settings
// to pins. The store records the migration in the same transaction.
func migratePagePlacement(ctx context.Context, tx *sql.Tx) error {
	return migratePageDocuments(ctx, tx, convertLegacyPage)
}

func migratePagePinOrder(ctx context.Context, tx *sql.Tx) error {
	return migratePageDocuments(ctx, tx, func(_ context.Context, _ *sql.Tx, page *core.RowPage, _ string) (bool, error) {
		before := clonePage(*page)
		if page.Rows == nil {
			before.Rows = nil
		}
		page.NormalizePins()
		return !reflect.DeepEqual(before.Rows, page.Rows) || !reflect.DeepEqual(before.Variants, page.Variants), nil
	})
}

func migratePageDocuments(ctx context.Context, tx *sql.Tx, convert func(context.Context, *sql.Tx, *core.RowPage, string) (bool, error)) error {
	type pageDocument struct {
		key, document string
		revision      int64
	}
	var docs []pageDocument
	rows, err := tx.QueryContext(ctx, `SELECT page, document, revision FROM personalize_pages`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var d pageDocument
		if err := rows.Scan(&d.key, &d.document, &d.revision); err != nil {
			rows.Close()
			return err
		}
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, d := range docs {
		var page core.RowPage
		if err := json.Unmarshal([]byte(d.document), &page); err != nil {
			return fmt.Errorf("personalize: migrate page %s: %w", d.key, err)
		}
		page.Key, page.Revision = core.PageKey(d.key), d.revision
		changed, err := convert(ctx, tx, &page, d.document)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		page.Revision++
		doc, err := json.Marshal(page)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE personalize_pages SET document=?, revision=? WHERE page=? AND revision=?`, string(doc), page.Revision, d.key, d.revision)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrPageConflict
		}
	}
	return nil
}

func convertLegacyPage(ctx context.Context, tx *sql.Tx, page *core.RowPage, document string) (bool, error) {
	var legacy struct {
		Mode     string
		Picks    bool
		Variants []struct{ Mode string }
	}
	if err := json.Unmarshal([]byte(document), &legacy); err != nil {
		return false, err
	}
	var suggested []templateRow
	if legacy.Mode != "curated" && legacy.Picks {
		if page.Key == core.PageHome {
			suggested = homeTemplate
		} else if id, _, ok := page.Key.Library(); ok {
			var media core.MediaType
			var plugin string
			err := tx.QueryRowContext(ctx, `SELECT media_type, plugin_id FROM libraries WHERE id=?`, id).Scan(&media, &plugin)
			if err != nil && err != sql.ErrNoRows {
				return false, err
			}
			if err == nil && plugin == "" {
				suggested = libraryTemplate(media)
			}
		}
	}
	var modes []string
	for _, variant := range legacy.Variants {
		modes = append(modes, variant.Mode)
	}
	if legacy.Mode == "" && !legacy.Picks {
		return false, nil
	}
	convertPagePlacement(page, legacy.Mode == "curated", suggested, modes)
	return true, nil
}

func convertPagePlacement(page *core.RowPage, manual bool, suggested []templateRow, variantModes []string) {
	listed := make(map[string]bool, len(page.Rows))
	removed := make(map[string]bool)
	revealed := map[string][]int64{}
	for _, v := range page.Variants {
		for _, o := range v.Rows {
			if o.Row != "" && o.Placement != nil && o.Placement.Mode != core.PlacementHide && o.Placement.Audience.Includes(v.Viewer) {
				revealed[o.Row] = append(revealed[o.Row], v.Viewer)
			}
		}
	}
	for i := range page.Rows {
		row := &page.Rows[i]
		listed[row.Source.Kind] = true
		switch row.Placement.Mode {
		case core.PlacementHide:
			switch row.Placement.Audience.Mode {
			case core.AudienceOnly:
				row.Placement.Audience.Mode = core.AudienceExcept
			case core.AudienceExcept:
				row.Placement.Audience.Mode = core.AudienceOnly
			default:
				viewers := revealed[row.ID]
				if len(viewers) == 0 {
					removed[row.ID] = true
					continue
				}
				row.Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: viewers}
			}
			row.Placement.Mode, row.Placement.Position = core.PlacementAuto, 0
		case "show":
			row.Placement.Mode, row.Placement.Position = core.PlacementAuto, 0
		}
	}
	page.Rows = slices.DeleteFunc(page.Rows, func(row core.Row) bool { return removed[row.ID] })
	original := slices.Clone(page.Rows)
	if manual {
		pinRowsInOrder(page.Rows)
	}
	for _, row := range starterRows(page.Key, suggested) {
		if !listed[row.Source.Kind] {
			row.Placement.Mode, row.Placement.Position = core.PlacementAuto, 0
			page.Rows = append(page.Rows, row)
		}
	}
	for i := range page.Variants {
		v := &page.Variants[i]
		v.Rows = slices.DeleteFunc(v.Rows, func(o core.RowOverride) bool {
			return removed[o.Row] || o.Hub != "" && (o.Placement == nil || o.Placement.Mode != core.PlacementHide)
		})
		byRow := map[string]int{}
		for j := range v.Rows {
			o := &v.Rows[j]
			byRow[o.Row] = j
			if o.Placement != nil && o.Placement.Mode == "show" {
				o.Placement.Mode, o.Placement.Position = core.PlacementAuto, 0
			}
		}
		if i >= len(variantModes) {
			continue
		}
		curated := variantModes[i] == "curated"
		if !curated && !(manual && variantModes[i] == "personalized") {
			continue
		}
		effective := slices.Clone(original)
		for j := range effective {
			if n, ok := byRow[effective[j].ID]; ok && v.Rows[n].Placement != nil {
				effective[j].Placement = *v.Rows[n].Placement
			}
		}
		if curated {
			pinRowsInOrder(effective)
			// A viewer's curated list never included the page's old automatic rows.
			for _, suggested := range page.Rows[len(original):] {
				placement := suggested.Placement
				placement.Mode, placement.Position = core.PlacementHide, 0
				v.Rows = append(v.Rows, core.RowOverride{Row: suggested.ID, Placement: &placement})
			}
		}
		for _, row := range effective {
			if row.Placement.Mode == core.PlacementHide {
				continue
			}
			if n, ok := byRow[row.ID]; ok {
				v.Rows[n].Placement = &row.Placement
			} else {
				v.Rows = append(v.Rows, core.RowOverride{Row: row.ID, Placement: &row.Placement})
			}
		}
	}
	page.NormalizePins()
}

func pinRowsInOrder(rows []core.Row) {
	reserved := map[int]bool{}
	for _, row := range rows {
		if row.Placement.Mode == core.PlacementPinned {
			reserved[row.Placement.Position] = true
		}
	}
	position := 1
	for i := range rows {
		p := &rows[i].Placement
		if p.Mode != core.PlacementAuto {
			continue
		}
		for reserved[position] {
			position++
		}
		p.Mode, p.Position = core.PlacementPinned, position
		position++
	}
}
