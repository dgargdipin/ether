package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
)

// The declaration can project several values per field. JSON binds the
// entire page without using SQLite's parameter allowance per projected value.
func applyReindexFields(ctx context.Context, tx *sql.Tx, pg bool, deletes []reindexFieldDelete, inserts, updates []reindexFieldUpsert) error {
	const key = "f.item_ref=p.item_ref AND f.field=p.field AND f.v_text=p.v_text AND f.v_int=p.v_int"
	match, conflict := key, "item_ref,field,v_text,v_int"
	deleteKeys, sourceKeys := "(item_ref,field,v_text,v_int)", "item_ref,field,v_text,v_int"
	keyRows := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]'),json_extract(value,'$[3]')`
	extraRows := `,json_extract(value,'$[4]'),json_extract(value,'$[5]')`
	from := " FROM json_each(?)"
	if pg {
		match += " AND md5(f.v_text)=md5(p.v_text)"
		conflict = "item_ref,field,md5(v_text),v_int"
		deleteKeys, sourceKeys = "(item_ref,field,md5(v_text),v_int,v_text)", "item_ref,field,md5(v_text),v_int,v_text"
		keyRows = "SELECT value->>0,value->>1,value->>2,CAST(value->>3 AS BIGINT)"
		extraRows = ",CAST(value->>4 AS DOUBLE PRECISION),value->>5"
		from = " FROM jsonb_array_elements(CAST(? AS JSONB))"
	}
	if len(deletes) > 0 {
		rows := make([][]any, 0, len(deletes))
		for _, d := range deletes {
			rows = append(rows, []any{d.itemRef, d.pk.field, d.pk.text, d.pk.intV})
		}
		payload, err := json.Marshal(rows)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `WITH page(item_ref,field,v_text,v_int) AS (`+keyRows+from+`)
 DELETE FROM plugin_item_fields WHERE `+deleteKeys+` IN (SELECT `+sourceKeys+` FROM page)`, string(payload)); err != nil {
			return err
		}
	}
	encode := func(fields []reindexFieldUpsert) (string, error) {
		rows := make([][]any, 0, len(fields))
		for _, f := range fields {
			rows = append(rows, []any{f.itemRef, f.pk.field, f.pk.text, f.pk.intV, f.extra.realV, f.extra.fold})
		}
		data, err := json.Marshal(rows)
		return string(data), err
	}
	const cols = "item_ref,field,v_text,v_int,v_real,v_fold"
	page := "WITH page(" + cols + ") AS (" + keyRows + extraRows + from + ") "
	if len(inserts) > 0 {
		payload, err := encode(inserts)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, page+`INSERT INTO plugin_item_fields(`+cols+`) SELECT `+cols+` FROM page WHERE 1=1
 ON CONFLICT(`+conflict+`) DO UPDATE SET v_real=excluded.v_real,v_fold=excluded.v_fold
 WHERE plugin_item_fields.v_real IS DISTINCT FROM excluded.v_real OR plugin_item_fields.v_fold IS DISTINCT FROM excluded.v_fold`, payload); err != nil {
			return err
		}
	}
	if len(updates) > 0 {
		payload, err := encode(updates)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, page+`UPDATE plugin_item_fields AS f SET v_real=p.v_real,v_fold=p.v_fold
 FROM page p WHERE `+match+` AND (f.v_real IS DISTINCT FROM p.v_real OR f.v_fold IS DISTINCT FROM p.v_fold)`, payload); err != nil {
			return err
		}
	}
	return nil
}
