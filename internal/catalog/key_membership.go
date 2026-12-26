package catalog

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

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

// jsonIntegerRows expands one bound array of integer IDs on either database.
func jsonIntegerRows(db *sql.DB) string {
	if store.DialectOf(db) == store.Postgres {
		return "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
	}
	return "SELECT value FROM json_each(?)"
}

// pgKeySource drives indexed lookups from the request's keys. A correlated
// lookup with OFFSET 0 keeps PostgreSQL from switching to a catalogue scan.
const pgKeySource = "(SELECT DISTINCT CAST(value AS BIGINT) AS key FROM json_array_elements_text(CAST(? AS JSON))) AS keys"

// keyedTitleRows keeps visibility predicates inside the lookup for each
// requested title. The catalogue primary key drives both dialects, including
// when the policy joins large membership and source tables.
func keyedTitleRows(db *sql.DB, columns, joins, predicate string) string {
	if predicate != "" {
		predicate = " AND (" + predicate + ")"
	}
	if store.DialectOf(db) == store.Postgres {
		return "SELECT hit.* FROM " + pgKeySource + " CROSS JOIN LATERAL (SELECT " + columns +
			" FROM catalog_titles t" + joins + " WHERE t.key=keys.key" + predicate + " OFFSET 0) hit"
	}
	return "WITH keys AS (SELECT DISTINCT value FROM json_each(?)) SELECT " + columns + " FROM keys" +
		" CROSS JOIN catalog_titles t ON t.key=keys.value" + joins + " WHERE 1=1" + predicate
}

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

func (c *Catalog) stepAsideCondition(heldColumn, itemColumn string, f core.Filter) (string, []any) {
	if f.StepAsideProtocol == "" {
		return "", nil
	}
	cond := "NOT EXISTS (SELECT 1 FROM media_server_hidden msh WHERE msh.protocol=? AND msh.key=" + heldColumn + " LIMIT 1 OFFSET 0)"
	args := []any{f.StepAsideProtocol}
	if len(f.StepAsideSessionKeys) > 0 {
		keep, keys := c.keyMembership(itemColumn, false, f.StepAsideSessionKeys)
		cond = "(" + cond + " OR " + keep + ")"
		args = append(args, keys...)
	}
	return cond, args
}

// HomeMembershipWhere compiles indexed catalogue membership for a caller's
// correlated point lookup against catalog_titles t.
func (c *Catalog) HomeMembershipWhere(ctx context.Context, f core.Filter) (string, []any, error) {
	return c.browseWhereForCandidates(ctx, membershipFilter(f), true, browseAllTiers, c.config(), c.now().Unix(), false, true)
}

// CatchUpTitleAdmission checks a linked guide title and its parent under the
// indexed viewer predicates. The guide query supplies the outer key expression.
func (c *Catalog) CatchUpTitleAdmission(ctx context.Context, key string, filters []core.Filter) (string, []any, error) {
	var conditions []string
	var args []any
	for _, f := range filters {
		f = c.viewerPaging(ctx, normalizeConsoleFilter(f))
		child := f.Type == core.TypeEpisode || f.Type == core.TypeSeason
		where, bind, err := c.browseWhereForCandidates(ctx, f, child, browseAllTiers, c.config(), c.now().Unix(), false, true)
		if err != nil {
			return "", nil, err
		}
		if child {
			rules, ruleArgs := c.browseViewerRules(ctx, f)
			if len(rules) != 0 {
				where += " AND " + strings.Join(rules, " AND ")
				bind = append(bind, ruleArgs...)
			}
			if f.Type == core.TypeEpisode {
				where += " AND t.release_known=1 AND t.released_ts<=?"
				bind = append(bind, c.now().Unix())
			}
		}
		conditions = append(conditions, "("+where+")")
		args = append(args, bind...)
	}
	if len(conditions) == 0 {
		return "0=1", nil, nil
	}
	policy := "(" + strings.Join(conditions, " OR ") + ")"
	const title = "SELECT 1 FROM catalog_titles t WHERE t.adult=0 AND "
	return "EXISTS (SELECT 1 FROM catalog_titles linked WHERE linked.key=" + key +
			" AND EXISTS (" + title + "t.key=linked.key AND " + policy + " LIMIT 1 OFFSET 0)" +
			" AND (linked.show_key=0 OR EXISTS (" + title + "t.key=linked.show_key AND " + policy + " LIMIT 1 OFFSET 0)) LIMIT 1 OFFSET 0)",
		append(append([]any(nil), args...), args...), nil
}
