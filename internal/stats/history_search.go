package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/store"
)

const historySearchLimit = 500

// A dimension key identifies the recorded label, including old names and
// titles without a catalogue key.
type historyDimension struct {
	name   string
	fields []string
}

var historyDimensions = [...]historyDimension{
	{"viewer", []string{"username"}},
	{"title", []string{"title"}},
	{"device", []string{"device", "platform", "decision"}},
	{"channel", []string{"channel_number", "channel_name", "live_source_name", "live_login_label"}},
}

func (d historyDimension) expression(alias string) string {
	if len(d.fields) == 1 {
		return alias + d.fields[0]
	}
	return `(` + alias + strings.Join(d.fields, ` || ' ' || `+alias) + `)`
}

func init() {
	var old, sqlite, postgres strings.Builder
	for _, dim := range historyDimensions {
		index := `stats_history_search_` + dim.name
		key := dim.expression("") + `,started DESC`
		old.WriteString(`CREATE INDEX ` + index + ` ON stats_plays(` + key + `);` + "\n")
		sqlite.WriteString(`DROP INDEX ` + index + `;`)
		postgres.WriteString(`DROP INDEX ` + index + `;`)
		for _, population := range []struct{ suffix, where string }{
			{"", historyRecorded}, {"_refused", historyRefused},
		} {
			create := `CREATE INDEX ` + index + population.suffix + ` ON stats_plays(` + key
			sqlite.WriteString(create + `,user_id,watched_ms,completed) WHERE ` + population.where + `;`)
			postgres.WriteString(create + `) INCLUDE (user_id,watched_ms,completed) WHERE ` + population.where + `;`)
		}
	}
	store.Register("stats", 31, old.String())
	store.RegisterDialect("stats", 31, store.Postgres, old.String()+namematch.PostgresFoldFunction())
	store.Register("stats", 34, sqlite.String())
	store.RegisterDialect("stats", 34, store.Postgres, postgres.String())
}

type historyLabelMatches struct {
	match, miss           []string
	matchPlays, missPlays int64
}

type historyFilter struct {
	clause string
	args   []any
	// When inverted, the clause describes the non-matches. The list negates
	// it, and the totals subtract their per-viewer counts from the whole period.
	complementDimension string
}

func (f historyFilter) listClause() string {
	if f.complementDimension != "" {
		return `NOT (` + f.clause + `)`
	}
	return f.clause
}

// labels says the label dictionary counts every play (historyLabelsBackfill),
// asked before tx began.
func (s *Service) historySearch(ctx context.Context, tx *sql.Tx, d store.Dialect, needle string, labels bool) (historyFilter, error) {
	query := `SELECT dimension,label,folded,plays FROM stats_history_labels`
	if !labels { // An upgrade is still counting the labels.
		var labels []string
		for _, dim := range historyDimensions {
			labels = append(labels, `SELECT '`+dim.name+`' AS dimension,`+dim.expression("")+` AS label,CAST(NULL AS TEXT) AS folded,COUNT(*) AS plays FROM stats_plays GROUP BY 2`)
		}
		query = strings.Join(labels, " UNION ALL ")
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return historyFilter{}, err
	}
	defer rows.Close()
	sets := make(map[string]*historyLabelMatches, len(historyDimensions))
	for _, dim := range historyDimensions {
		sets[dim.name] = &historyLabelMatches{}
	}
	previous := s.historyLabelFolds.Load()
	pending := make(map[string]string)
	for rows.Next() {
		var dimension, label string
		var folded sql.NullString
		var plays int64
		if err := rows.Scan(&dimension, &label, &folded, &plays); err != nil {
			return historyFilter{}, err
		}
		if !folded.Valid {
			// New labels arrive via SQL triggers, including on logical restores.
			// Fold each in Go once. The label and its count always come from tx.
			if previous != nil {
				folded.String, folded.Valid = (*previous)[label]
			}
			if !folded.Valid {
				folded.String = namematch.Fold(label)
			}
			pending[label] = folded.String
		}
		set := sets[dimension]
		if strings.Contains(folded.String, needle) {
			set.match = append(set.match, label)
			set.matchPlays += plays
		} else {
			set.miss = append(set.miss, label)
			set.missPlays += plays
		}
	}
	if err := rows.Err(); err != nil {
		return historyFilter{}, err
	}
	s.historyLabelFolds.Store(&pending)
	return historySearchFilter(d, sets), nil
}

func historySearchFilter(d store.Dialect, sets map[string]*historyLabelMatches) historyFilter {
	// A dimension that matches every stored label proves every play matches.
	// Otherwise a short, selective set of misses can drive exact subtraction.
	var anchor string
	for _, dim := range historyDimensions {
		set := sets[dim.name]
		if len(set.match) == 0 {
			continue
		}
		if len(set.miss) == 0 {
			return historyFilter{}
		}
		if len(set.miss) <= historySearchLimit && set.missPlays <= (set.matchPlays+set.missPlays)/4 &&
			(anchor == "" || set.missPlays < sets[anchor].missPlays) {
			anchor = dim.name
		}
	}
	filter := historyFilter{complementDimension: anchor}
	var terms []string
	for _, dim := range historyDimensions {
		set := sets[dim.name]
		if len(set.match) == 0 {
			continue
		}
		values, op := set.match, " IN "
		if anchor != "" {
			op = " NOT IN "
			if dim.name == anchor || len(set.miss) < len(set.match) {
				values, op = set.miss, " IN "
			}
		}
		term, args := historyMembership(d, dim.expression(""), op, values)
		terms, filter.args = append(terms, term), append(filter.args, args...)
	}
	switch {
	case len(terms) == 0:
		filter.clause = "1=0"
	case anchor != "":
		filter.clause = "(" + strings.Join(terms, " AND ") + ")"
	default:
		filter.clause = "(" + strings.Join(terms, " OR ") + ")"
	}
	return filter
}

func historyMembership(d store.Dialect, expr, op string, labels []string) (string, []any) {
	if len(labels) <= historySearchLimit {
		args := make([]any, len(labels))
		for i, label := range labels {
			args[i] = label
		}
		return expr + op + `(` + store.Placeholders(len(labels)) + `)`, args
	}
	// One bind variable keeps large sets below either driver's parameter limit.
	encoded, _ := json.Marshal(labels) // A slice of strings cannot fail to marshal.
	values := `SELECT value FROM json_each(?)`
	if d == store.Postgres {
		values = `SELECT jsonb_array_elements_text(CAST(? AS JSONB))`
	}
	return expr + op + `(` + values + `)`, []any{string(encoded)}
}
