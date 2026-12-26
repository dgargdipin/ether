package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

const (
	moveAccountTrigger = "ether_online_move_account_row"
	moveAccountLog     = "ether_online_move_account_log"
)

const moveAccountBody = `
			BEGIN
				IF TG_OP <> 'INSERT' THEN
					INSERT INTO pg_temp.` + moveAccountLog + ` VALUES (TG_ARGV[0], -1, OLD::text);
				END IF;
				IF TG_OP <> 'DELETE' THEN
					INSERT INTO pg_temp.` + moveAccountLog + ` VALUES (TG_ARGV[0], 1, NEW::text);
				END IF;
				RETURN NULL;
			END;
			`

func moveAccountingInstalled(ctx context.Context, q queryer, schema string) (bool, error) {
	var body string
	err := q.QueryRowContext(ctx, `SELECT prosrc FROM pg_proc WHERE oid=to_regprocedure(?)`,
		postgresTransferName(schema, moveAccountTrigger)+"()").Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if body != moveAccountBody {
		return false, transferCollision(schema, moveAccountTrigger)
	}
	return true, nil
}

// Prepare a session-local log for replay. The trigger function lives with
// the move so that already verified tables keep their triggers on resume.
func (m *OnlineMove) prepareAccounting(ctx context.Context) error {
	tx := m.tx()
	schema, err := postgresTransferSchema(ctx, tx)
	if err != nil {
		return err
	}
	installed, err := moveAccountingInstalled(ctx, tx, schema)
	if err != nil {
		return err
	}
	if !installed {
		// An older move may have checkpointed inaccurate totals. Verify
		// it again while SQLite is still serving, using the existing copy.
		if _, err := tx.ExecContext(ctx, `UPDATE `+moveTablesTable+` SET verified=false WHERE verified`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE FUNCTION `+postgresTransferName(schema, moveAccountTrigger)+
			`() RETURNS trigger LANGUAGE plpgsql AS $$`+moveAccountBody+`$$`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE `+moveAccountLog+` (tbl text, delta bigint, image text) ON COMMIT DELETE ROWS;
		CREATE INDEX ON pg_temp.`+moveAccountLog+`(tbl)`); err != nil {
		return err
	}
	if _, err := m.step(ctx); err != nil {
		return err
	}
	if !installed {
		for _, t := range m.tables {
			t.verified = false
		}
	}
	return nil
}

func (t *moveTable) installAccounting(ctx context.Context, tx *sql.Tx) error {
	tableArg := "'" + strings.ReplaceAll(t.name, "'", "''") + "'"
	_, err := tx.ExecContext(ctx, `CREATE OR REPLACE TRIGGER `+moveAccountTrigger+` AFTER INSERT OR UPDATE OR DELETE ON `+quoteIdent(t.name)+`
		FOR EACH ROW WHEN (current_setting('ether.online_move_accounting', true) = 'on')
		EXECUTE FUNCTION `+moveAccountTrigger+`(`+tableArg+`)`)
	return err
}

func dropMoveAccounting(ctx context.Context, tx *sql.Tx) error {
	schema, err := postgresTransferSchema(ctx, tx)
	if err != nil {
		return err
	}
	var moving bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass(?) IS NOT NULL`, postgresTransferName(schema, moveStateTable)).Scan(&moving); err != nil || !moving {
		return err
	}
	installed, err := moveAccountingInstalled(ctx, tx, schema)
	if err != nil || !installed {
		return err
	}
	function := postgresTransferName(schema, moveAccountTrigger)
	rows, err := tx.QueryContext(ctx, `SELECT c.relname FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
		WHERE t.tgname=? AND t.tgfoid=to_regprocedure(?) AND c.relnamespace=current_schema()::regnamespace`, moveAccountTrigger, function+"()")
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			rows.Close()
			return err
		}
		if postgresTransferTables[table] {
			tables = append(tables, table)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER `+moveAccountTrigger+` ON `+postgresTransferName(schema, table)); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DROP FUNCTION `+function+`() RESTRICT`)
	return restrictPostgresTransfer(err, function)
}

type moveTotals struct {
	count int64
	sum   uint64
}

// accountReplay records every actual row change, including cascades and
// trigger writes outside the source batch. Subtransaction rollback removes
// the effects of refused writes from the log. Decode the row images back
// into their PostgreSQL types so hashing uses the same values as the baseline.
func (m *OnlineMove) accountReplay(ctx context.Context, tx *sql.Tx, pending map[string]map[string]bool) (map[*moveTable]moveTotals, error) {
	if _, err := m.exec(ctx, tx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return nil, err
	}
	rows, err := m.query(ctx, tx, `SELECT DISTINCT tbl FROM pg_temp.`+moveAccountLog)
	if err != nil {
		return nil, err
	}
	var changed []*moveTable
	if err := scanRows(rows, 1, func(v []any) error {
		if t := m.byName[asString(v[0])]; t != nil && t.verified {
			changed = append(changed, t)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	totals := make(map[*moveTable]moveTotals, len(changed))
	for _, t := range changed {
		cols := make([]string, len(t.dstCols))
		for i, col := range t.dstCols {
			cols[i] = "r." + quoteIdent(col)
		}
		rows, err := m.query(ctx, tx, `SELECT `+strings.Join(cols, ",")+`, d.delta FROM pg_temp.`+moveAccountLog+` d
			CROSS JOIN LATERAL unnest(ARRAY[CAST(d.image AS `+quoteIdent(t.name)+`)]) AS r WHERE d.tbl=?`, t.name)
		if err != nil {
			return nil, err
		}
		keys := pending[t.name]
		if keys == nil {
			keys = map[string]bool{}
			pending[t.name] = keys
		}
		total := moveTotals{count: t.count, sum: t.sum}
		if err := scanRows(rows, len(t.dstCols)+1, func(vals []any) error {
			r := t.row(vals[:len(t.dstCols)])
			delta := vals[len(t.dstCols)].(int64)
			total.count += delta
			total.sum += uint64(delta) * r.hash
			keys[r.key] = true
			return nil
		}); err != nil {
			return nil, err
		}
		if _, err := m.exec(ctx, tx, `UPDATE `+moveTablesTable+` SET cnt=?, sum=? WHERE name=?`, total.count, int64(total.sum), t.name); err != nil {
			return nil, err
		}
		totals[t] = total
	}
	return totals, nil
}
