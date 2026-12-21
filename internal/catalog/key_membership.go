package catalog

import (
	"database/sql"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// inlineKeyLimit is the largest key list bound one placeholder per key.
const inlineKeyLimit = 256

// keyMembership renders col [NOT] IN keys. A short list binds one
// placeholder per key; a larger set (step aside excludes every title a
// Plex Media Server holds, often tens of thousands) binds a single JSON
// array, so the statement, its plan cache entry and the bind cost stay
// small and the database builds one lookup index for the whole set.
func (c *Catalog) keyMembership(col string, not bool, keys []core.RatingKey) (string, []any) {
	return ratingKeyMembership(c.db, col, not, keys)
}

func ratingKeyMembership(db *sql.DB, col string, not bool, keys []core.RatingKey) (string, []any) {
	op := " IN "
	if not {
		op = " NOT IN "
	}
	if len(keys) <= inlineKeyLimit {
		args := make([]any, len(keys))
		for i, k := range keys {
			args[i] = k
		}
		return col + op + "(" + placeholders(len(keys)) + ")", args
	}
	args := []any{ratingKeyJSON(keys)}
	if store.DialectOf(db) == store.Postgres {
		return col + op + "(SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON)))", args
	}
	return col + op + "(SELECT value FROM json_each(?))", args
}

// pgKeySource drives indexed lookups from the request's keys. A correlated
// lookup with OFFSET 0 keeps PostgreSQL from switching to a catalogue scan.
const pgKeySource = "(SELECT DISTINCT CAST(value AS BIGINT) AS key FROM json_array_elements_text(CAST(? AS JSON))) AS keys"

func ratingKeyJSON(keys []core.RatingKey) string {
	b := make([]byte, 0, len(keys)*18+2)
	b = append(b, '[')
	for i, k := range keys {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, int64(k), 10)
	}
	b = append(b, ']')
	return string(b)
}

func int64KeyJSON(keys []int64) string {
	b := make([]byte, 0, len(keys)*18+2)
	b = append(b, '[')
	for i, k := range keys {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, k, 10)
	}
	b = append(b, ']')
	return string(b)
}

func anyKeyJSON(keys []any) string {
	b := make([]byte, 0, len(keys)*18+2)
	b = append(b, '[')
	for i, raw := range keys {
		if i > 0 {
			b = append(b, ',')
		}
		switch k := raw.(type) {
		case int64:
			b = strconv.AppendInt(b, k, 10)
		case core.RatingKey:
			b = strconv.AppendInt(b, int64(k), 10)
		}
	}
	b = append(b, ']')
	return string(b)
}

func (c *Catalog) stepAsideCondition(column string, f core.Filter) (string, []any) {
	if f.StepAsideProtocol == "" {
		return "", nil
	}
	cond := "NOT EXISTS (SELECT 1 FROM media_server_hidden msh WHERE msh.protocol=? AND msh.key=" + column + ")"
	args := []any{f.StepAsideProtocol}
	if len(f.StepAsideKeepKeys) > 0 {
		keep, keys := c.keyMembership(column, false, f.StepAsideKeepKeys)
		cond = "(" + cond + " OR " + keep + ")"
		args = append(args, keys...)
	}
	return cond, args
}
