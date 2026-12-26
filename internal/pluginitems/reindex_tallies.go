package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// Each page holds only the dimensions affected by changed item fields.
// Recompute these exact dimensions from live rows, including representatives,
// without issuing one SQL statement per field value or person.
func reindexFieldTallies(ctx context.Context, tx *sql.Tx, pg bool, fields map[core.LibraryID]map[fieldTallyKey]*fieldTallyChange) error {
	var keys [][]any
	for lib, changes := range fields {
		if lib > 0 {
			for k := range changes {
				keys = append(keys, []any{int64(lib), k.level, k.field, k.text})
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	const cols = "library_id,level,field,v_text"
	page, payload, err := tallyRepairPage(pg, cols, []string{"BIGINT", "", "", ""}, keys)
	if err != nil {
		return err
	}
	textMatch := "f.v_text=p.v_text"
	if pg {
		textMatch += " AND md5(f.v_text)=md5(p.v_text)"
	}
	rows, err := tx.QueryContext(ctx, page+`, ranked AS (
 SELECT p.library_id,p.level,p.field,p.v_text,i.item_ref,i.released,i.added_at,i.year,
 COUNT(*) OVER (PARTITION BY p.library_id,p.level,p.field,p.v_text) AS n,
 ROW_NUMBER() OVER (PARTITION BY p.library_id,p.level,p.field,p.v_text
   ORDER BY i.released DESC,i.added_at DESC,i.year DESC,i.item_ref ASC) AS rn
 FROM page p JOIN plugin_item_fields f ON f.field=p.field AND `+textMatch+`
 JOIN plugin_items i ON i.item_ref=f.item_ref AND i.library_id=p.library_id AND i.level<>'' AND (p.level='' OR i.level=p.level)
 )
 SELECT library_id,level,field,v_text,n,item_ref,released,added_at,year FROM ranked WHERE rn=1`, payload)
	if err != nil {
		return err
	}
	defer rows.Close()
	type tallyKey struct {
		library            int64
		level, field, text string
	}
	byKey := make(map[tallyKey][]any, len(keys))
	for rows.Next() {
		var k tallyKey
		var n int64
		var rep tallyItemRank
		if err := rows.Scan(&k.library, &k.level, &k.field, &k.text, &n, &rep.ref, &rep.released, &rep.addedAt, &rep.year); err != nil {
			return err
		}
		byKey[k] = []any{k.library, k.level, k.field, k.text, n, strings.ToLower(k.text), FoldFieldText(k.text), rep.ref, rep.released, rep.addedAt, rep.year}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, k := range keys {
		key := tallyKey{k[0].(int64), k[1].(string), k[2].(string), k[3].(string)}
		if _, ok := byKey[key]; !ok {
			byKey[key] = append(k, int64(0), "", "", "", int64(0), int64(0), int64(0))
		}
	}
	batch := make([][]any, 0, len(byKey))
	for _, row := range byKey {
		batch = append(batch, row)
	}
	conflict := cols
	if pg {
		conflict = "library_id,level,field,md5(v_text)"
	}
	return writeRebuiltTallies(ctx, tx, pg, "plugin_item_field_tally", cols, conflict,
		"cnt,v_lower,v_fold,rep_ref,rep_released,rep_added,rep_year",
		[]string{"BIGINT", "", "", "", "BIGINT", "", "", "", "BIGINT", "BIGINT", "BIGINT"}, batch)
}

func reindexPersonTallies(ctx context.Context, tx *sql.Tx, pg bool, decl plugins.MediaKindMeta, people map[core.LibraryID]map[personTallyKey]*personTallyChange) error {
	type tallyKey struct {
		library, id  int64
		level, field string
	}
	type tally struct {
		cnt        int64
		label      string
		rep, thumb tallyItemRank
	}
	var keys [][]any
	result := map[tallyKey]tally{}
	for lib, changes := range people {
		if lib > 0 {
			for k := range changes {
				keys = append(keys, []any{int64(lib), k.level, k.field, k.vInt})
				result[tallyKey{int64(lib), k.vInt, k.level, k.field}] = tally{}
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	const cols = "library_id,level,field,v_int"
	page, payload, err := tallyRepairPage(pg, cols, []string{"BIGINT", "", "", "BIGINT"}, keys)
	if err != nil {
		return err
	}
	const heldBy = ` FROM page p
 JOIN plugin_item_fields f ON f.field=p.field AND f.v_int=p.v_int AND f.v_int<>0 AND f.v_text<>''
 JOIN plugin_items i ON i.item_ref=f.item_ref AND i.library_id=p.library_id AND i.level<>'' AND (p.level='' OR i.level=p.level)`
	label := "f.v_text"
	if pg {
		label += ` COLLATE "C"`
	}
	rows, err := tx.QueryContext(ctx, page+`, holders AS (
 SELECT p.library_id,p.level,p.field,p.v_int,i.item_ref,i.released,i.added_at,i.year,MIN(`+label+`) AS label
 `+heldBy+` GROUP BY p.library_id,p.level,p.field,p.v_int,i.item_ref,i.released,i.added_at,i.year
 ), ranked AS (
 SELECT *,MIN(label) OVER tally AS chosen_label,COUNT(*) OVER tally AS n,
 ROW_NUMBER() OVER (PARTITION BY library_id,level,field,v_int
  ORDER BY released DESC,added_at DESC,year DESC,item_ref ASC) AS rn
 FROM holders WINDOW tally AS (PARTITION BY library_id,level,field,v_int)
 ) SELECT library_id,level,field,v_int,chosen_label,n,item_ref,released,added_at,year FROM ranked WHERE rn=1`, payload)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k tallyKey
		var row tally
		if err := rows.Scan(&k.library, &k.level, &k.field, &k.id, &row.label, &row.cnt, &row.rep.ref, &row.rep.released, &row.rep.addedAt, &row.rep.year); err != nil {
			rows.Close()
			return err
		}
		result[k] = row
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// Portrait selection still uses the normal Go decoder, including
	// plugin-specific person IDs and all declared people fields.
	thumbRows, err := tx.QueryContext(ctx, page+`
 SELECT DISTINCT p.library_id,p.level,p.field,p.v_int,i.item_ref,i.released,i.added_at,i.year,i.fields
 `+heldBy+` WHERE LOWER(i.fields) LIKE '%thumb%'
 ORDER BY p.library_id,p.level,p.field,p.v_int,i.released DESC,i.added_at DESC,i.year DESC,i.item_ref ASC`, payload)
	if err != nil {
		return err
	}
	defer thumbRows.Close()
	peopleFields := declaredPeopleFields(decl)
	for thumbRows.Next() {
		var k tallyKey
		var rank tallyItemRank
		var raw string
		if err := thumbRows.Scan(&k.library, &k.level, &k.field, &k.id, &rank.ref, &rank.released, &rank.addedAt, &rank.year, &raw); err != nil {
			return err
		}
		row := result[k]
		if !row.thumb.valid() && itemHasPersonThumb(raw, peopleFields, k.id) {
			row.thumb = rank
			result[k] = row
		}
	}
	if err := thumbRows.Err(); err != nil {
		return err
	}
	thumbRows.Close()
	batch := make([][]any, 0, len(result))
	for k, row := range result {
		batch = append(batch, []any{k.library, k.level, k.field, k.id, row.cnt, row.label, strings.ToLower(row.label), FoldFieldText(row.label),
			row.rep.ref, row.rep.released, row.rep.addedAt, row.rep.year, row.thumb.ref, row.thumb.released, row.thumb.addedAt, row.thumb.year})
	}
	return writeRebuiltTallies(ctx, tx, pg, "plugin_item_person_tally", cols, cols,
		"cnt,label,label_lower,label_fold,rep_ref,rep_released,rep_added,rep_year,thumb_ref,thumb_released,thumb_added,thumb_year",
		[]string{"BIGINT", "", "", "BIGINT", "BIGINT", "", "", "", "", "BIGINT", "BIGINT", "BIGINT", "", "BIGINT", "BIGINT", "BIGINT"}, batch)
}

func tallyRepairPage(pg bool, cols string, pgTypes []string, keys [][]any) (string, string, error) {
	data, err := json.Marshal(keys)
	if err != nil {
		return "", "", err
	}
	exprs := make([]string, len(pgTypes))
	from := "json_each(?)"
	if pg {
		from = "jsonb_array_elements(CAST(? AS JSONB))"
	}
	for i, typ := range pgTypes {
		if pg {
			exprs[i] = "value->>" + strconv.Itoa(i)
			if typ != "" {
				exprs[i] = "CAST(" + exprs[i] + " AS " + typ + ")"
			}
		} else {
			exprs[i] = fmt.Sprintf("json_extract(value,'$[%d]')", i)
		}
	}
	return "WITH page(" + cols + ") AS MATERIALIZED (SELECT " + strings.Join(exprs, ",") + " FROM " + from + ") ", string(data), nil
}

func writeRebuiltTallies(ctx context.Context, tx *sql.Tx, pg bool, table, keys, conflict, columns string, pgTypes []string, data [][]any) error {
	cols := keys + "," + columns
	page, payload, err := tallyRepairPage(pg, cols, pgTypes, data)
	if err != nil {
		return err
	}
	selectKey := conflict
	if pg && keys != conflict {
		// The digest is the physical lookup key. Also compare the text.
		keys = conflict + ",v_text"
		selectKey = keys
	}
	if _, err := tx.ExecContext(ctx, page+`DELETE FROM `+table+` WHERE (`+keys+`) IN (SELECT `+selectKey+` FROM page WHERE cnt=0)`, payload); err != nil {
		return err
	}
	var assignments, changed []string
	for _, col := range strings.Split(columns, ",") {
		assignments = append(assignments, col+"=excluded."+col)
		changed = append(changed, table+"."+col+" IS DISTINCT FROM excluded."+col)
	}
	_, err = tx.ExecContext(ctx, page+`INSERT INTO `+table+`(`+cols+`) SELECT `+cols+` FROM page WHERE cnt>0
 ON CONFLICT(`+conflict+`) DO UPDATE SET `+strings.Join(assignments, ",")+
		" WHERE "+strings.Join(changed, " OR "), payload)
	return err
}
