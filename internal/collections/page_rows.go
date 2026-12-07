package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// Page documents carry fields owned by Recommendations. Preserve them when
// removing collection references, including during a schema upgrade.
type pageDocument = map[string]json.RawMessage

func pruneCollectionPageRows(ctx context.Context, tx *sql.Tx, matchesSource func(core.RowSource) bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT page, document, revision FROM personalize_pages`)
	if err != nil {
		return err
	}
	type update struct {
		page, document string
		revision       int64
	}
	var updates []update
	for rows.Next() {
		var u update
		if err := rows.Scan(&u.page, &u.document, &u.revision); err != nil {
			rows.Close()
			return err
		}
		doc, changed, err := prunePageDocument(u.document, matchesSource, u.revision+1)
		if err != nil {
			rows.Close()
			return fmt.Errorf("remove collection rows from %s: %w", u.page, err)
		}
		if changed {
			u.document = doc
			updates = append(updates, u)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range updates {
		res, err := tx.ExecContext(ctx, `UPDATE personalize_pages SET document=?, revision=revision+1 WHERE page=? AND revision=?`, u.document, u.page, u.revision)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("page %s changed while removing collection rows", u.page)
		}
	}
	return nil
}

func prunePageDocument(raw string, matchesSource func(core.RowSource) bool, revision int64) (string, bool, error) {
	var doc pageDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return "", false, err
	}
	var rows []pageDocument
	if b := doc["rows"]; b != nil {
		if err := json.Unmarshal(b, &rows); err != nil {
			return "", false, err
		}
	}
	removed := map[string]bool{}
	matches := func(row pageDocument) bool {
		var src core.RowSource
		_ = json.Unmarshal(row["source"], &src)
		return matchesSource(src)
	}
	readString := func(b json.RawMessage) string {
		var s string
		_ = json.Unmarshal(b, &s)
		return s
	}
	rows = slices.DeleteFunc(rows, func(row pageDocument) bool {
		if matches(row) {
			removed[readString(row["id"])] = true
			return true
		}
		return false
	})
	changed := len(removed) != 0
	for i, row := range rows {
		if len(removed) != 0 && row["placement"] != nil {
			var placement pageDocument
			if err := json.Unmarshal(row["placement"], &placement); err != nil {
				return "", false, err
			}
			if readString(placement["mode"]) == "pinned" {
				placement["position"], _ = json.Marshal(i + 1)
				row["placement"], _ = json.Marshal(placement)
			}
		}
		if row["collectionPage"] == nil {
			continue
		}
		var layout pageDocument
		if err := json.Unmarshal(row["collectionPage"], &layout); err != nil {
			return "", false, err
		}
		var members []pageDocument
		if layout["rows"] == nil {
			continue
		}
		if err := json.Unmarshal(layout["rows"], &members); err != nil {
			return "", false, err
		}
		n := len(members)
		members = slices.DeleteFunc(members, matches)
		if len(members) != n {
			changed = true
			if len(members) == 0 {
				// A collection page must have at least one child row.
				delete(row, "collectionPage")
			} else {
				layout["rows"], _ = json.Marshal(members)
				row["collectionPage"], _ = json.Marshal(layout)
			}
		}
	}
	if b := doc["variants"]; b != nil {
		var variants []pageDocument
		if err := json.Unmarshal(b, &variants); err != nil {
			return "", false, err
		}
		for _, v := range variants {
			var overrides []pageDocument
			if v["rows"] == nil {
				continue
			}
			if err := json.Unmarshal(v["rows"], &overrides); err != nil {
				return "", false, err
			}
			n := len(overrides)
			overrides = slices.DeleteFunc(overrides, func(o pageDocument) bool {
				return removed[readString(o["row"])]
			})
			if len(overrides) != n {
				v["rows"], _ = json.Marshal(overrides)
				changed = true
			}
		}
		if changed {
			doc["variants"], _ = json.Marshal(variants)
		}
	}
	if !changed {
		return raw, false, nil
	}
	doc["rows"], _ = json.Marshal(rows)
	doc["revision"], _ = json.Marshal(revision)
	b, err := json.Marshal(doc)
	return string(b), true, err
}
