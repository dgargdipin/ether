package transcode

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/google/uuid"
)

const capabilityKeysBackfill = "transcode_capability_keys_backfill"

func init() {
	// The legacy rows are rekeyed after the server listens. A lookup that
	// misses a legacy row measures again; the measurement it saves wins
	// over the legacy row, as a previously adopted result always did.
	store.Register("transcode", 6, store.BackfillPending(capabilityKeysBackfill))
	store.RegisterBackfill(capabilityKeysBackfill, "transcode", 6,
		capabilityKeysChunk("-rowid", "CAST(rowid AS TEXT)", "rowid=CAST(? AS BIGINT)", false),
		capabilityKeysChunk("CAST(age(xmin) AS BIGINT)", "CAST(ctid AS TEXT)", "ctid=CAST(? AS tid)", true))
}

var capabilityTables = []struct{ name, scope, columns string }{
	{"transcode_decode_caps", "source", "supported, reason, retry_at, attempts"},
	{"transcode_tone_speed", "device_scope", `source_range, encoder, ten_bit, full_range, input_height, output_height, fps,
			gpu_method, cpu_factor, gpu_factor, software_decode, hardware_scale`},
}

// capabilityKeysCursor is where the rekeying stopped: the table, and in it
// the last SQLite row read, or how many PostgreSQL legacy rows were kept
// because they have no stable key.
type capabilityKeysCursor struct {
	Table   int    `json:"t"`
	Recency int64  `json:"r"`
	Locator string `json:"l"`
	Kept    int    `json:"k"`
}

// Legacy rows have no measurement timestamp. Visit SQLite rows in reverse
// insertion order and PostgreSQL rows in reverse transaction order, using the
// physical location to break ties. A previously adopted result takes priority.
// A moved row is deleted, so PostgreSQL, whose transaction ages and row
// locations move between chunks, skips only the rows it kept.
func capabilityKeysChunk(order, locator, locate string, postgres bool) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, raw string) (string, bool, error) {
		cursor := capabilityKeysCursor{Recency: -1 << 63}
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &cursor); err != nil {
				return "", false, fmt.Errorf("transcode: capability key cursor %q: %w", raw, err)
			}
		}
		table := capabilityTables[cursor.Table]
		limit := store.ChunkRows(ctx, 128)
		legacy := fmt.Sprintf(`SELECT %s AS scope, %s AS recency, %s AS locator FROM %s WHERE %s LIKE '[4,%%'`,
			table.scope, order, locator, table.name, table.scope)
		read := "SELECT scope, recency, locator FROM (" + legacy + ") AS legacy WHERE (recency, locator) > (?, ?) ORDER BY recency, locator LIMIT ?"
		args := []any{cursor.Recency, cursor.Locator, limit}
		if postgres {
			read = "SELECT scope, recency, locator FROM (" + legacy + ") AS legacy ORDER BY recency, locator OFFSET ? LIMIT ?"
			args = []any{cursor.Kept, limit}
		}
		type legacyRow struct {
			scope, locator string
			recency        int64
		}
		rows, err := tx.QueryContext(ctx, read, args...)
		if err != nil {
			return "", false, err
		}
		var batch []legacyRow
		for rows.Next() {
			var row legacyRow
			if err := rows.Scan(&row.scope, &row.recency, &row.locator); err != nil {
				rows.Close()
				return "", false, err
			}
			batch = append(batch, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", false, err
		}
		if postgres {
			keys := make([]capabilityUpgradeRow, 0, len(batch))
			for _, row := range batch {
				if key, ok := stableLegacyCapabilityKey(row.scope); ok {
					keys = append(keys, capabilityUpgradeRow{row.locator, key, len(keys)})
				}
			}
			if err := upgradePostgresCapabilityBatch(ctx, tx, table.name, table.scope, table.columns, keys); err != nil {
				return "", false, err
			}
			cursor.Kept += len(batch) - len(keys)
		} else {
			copyRow := fmt.Sprintf(`INSERT INTO %s (build, %s, %s)
			SELECT build, ?, %s FROM %s WHERE %s ON CONFLICT DO NOTHING`,
				table.name, table.scope, table.columns, table.columns, table.name, locate)
			deleteRow := fmt.Sprintf("DELETE FROM %s WHERE %s", table.name, locate)
			for _, row := range batch {
				key, ok := stableLegacyCapabilityKey(row.scope)
				if !ok {
					continue
				}
				if _, err := tx.ExecContext(ctx, copyRow, key, row.locator); err != nil {
					return "", false, err
				}
				if _, err := tx.ExecContext(ctx, deleteRow, row.locator); err != nil {
					return "", false, err
				}
			}
		}
		if len(batch) > 0 {
			last := batch[len(batch)-1]
			cursor.Recency, cursor.Locator = last.recency, last.locator
		}
		if len(batch) < limit {
			if cursor.Table+1 == len(capabilityTables) {
				return raw, true, nil
			}
			cursor = capabilityKeysCursor{Table: cursor.Table + 1, Recency: -1 << 63}
		}
		next, err := json.Marshal(cursor)
		return string(next), false, err
	}
}

type capabilityUpgradeRow struct {
	Locator string `json:"locator"`
	Key     string `json:"stable_key"`
	Order   int    `json:"ordinal"`
}

func upgradePostgresCapabilityBatch(ctx context.Context, tx *sql.Tx, table, scope, columns string, keys []capabilityUpgradeRow) error {
	if len(keys) == 0 {
		return nil
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	// The ORDER BY preserves the old first-writer precedence when several
	// legacy scopes map to the same key. A previously adopted result wins.
	query := fmt.Sprintf(`WITH mapping AS (
	SELECT * FROM jsonb_to_recordset(CAST(? AS JSONB)) AS m(locator TEXT,stable_key TEXT,ordinal INTEGER)
), moved AS (
	DELETE FROM %s t USING mapping m WHERE t.ctid=CAST(m.locator AS tid)
	RETURNING build, m.stable_key, m.ordinal, %s
)
INSERT INTO %s(build, %s, %s)
SELECT build, stable_key, %s FROM moved ORDER BY ordinal ON CONFLICT DO NOTHING`,
		table, columns, table, scope, columns, columns)
	_, err = tx.ExecContext(ctx, query, string(data))
	return err
}

func stableLegacyCapabilityKey(source string) (string, bool) {
	// Version 4 used the same benchmark and encoded its scope as
	// [version, node, hostname, release, device identity, operation, ...].
	var legacy []any
	if json.Unmarshal([]byte(source), &legacy) != nil || len(legacy) < 13 || legacy[0] != float64(4) {
		return "", false
	}
	identity, ok := legacy[4].(string)
	if !ok {
		return "", false
	}
	if legacy[7] == string(AccelVAAPI) || legacy[7] == string(AccelQSV) {
		if last := strings.LastIndexByte(identity, ':'); last >= 0 {
			fingerprint, boot := identity[:last], identity[last+1:]
			if _, err := uuid.Parse(boot); err == nil || boot == "" {
				identity = fingerprint
			}
		}
	}
	key, err := json.Marshal(append([]any{capabilityKeyFormat, 4, legacy[1], identity}, legacy[5:]...))
	return string(key), err == nil
}
