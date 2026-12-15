package pluginitems

import (
	"context"
	"database/sql"
	"strings"
)

// Drive the backfill from the field rows. The lateral boundary keeps the
// item lookup on its unique item_ref even when PostgreSQL has no statistics.
// In particular, the planner cannot rescan a field-first lookup index for
// each item of a newly copied database.
const pgBackfillItemFieldSource = `plugin_item_fields f
CROSS JOIN LATERAL (
	SELECT * FROM plugin_items WHERE item_ref=f.item_ref OFFSET 0
) i`

const pgItemBackfillStats = "ANALYZE plugin_items,plugin_item_fields,plugin_kinds;\n"

// PostgreSQL upgrades and logical restores can load these tables in one
// transaction. Autoanalyze cannot see the new rows before it commits.
func analyzePostgresBackfill(ctx context.Context, tx *sql.Tx, tables ...string) error {
	_, err := tx.ExecContext(ctx, "ANALYZE "+strings.Join(tables, ","))
	return err
}
