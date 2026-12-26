package catalog

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SnapshotWhere is SnapshotAt for the browsable titles that also satisfy
// predicate, a SQL condition on catalog_titles aliased t whose placeholders
// take args. The titles carry the same facts as SnapshotAt's, in the same
// order (most popular first, then key). Evaluators that do not inspect
// credits can omit them.
//
// The matching keys are read in one statement and the titles are then read
// mirrorSnapshotChunk at a time, so the statements grow with the titles
// that match, not with the catalogue.
func (m *Mirror) SnapshotWhere(ctx context.Context, now time.Time, predicate string, args []any, withCredits bool) ([]MirrorItem, error) {
	cond := ""
	if predicate != "" {
		cond = " AND (" + predicate + ")"
	}
	keys, err := m.snapshotCandidateKeys(ctx, SnapshotWhereKeys(predicate), args...)
	if err != nil {
		return nil, err
	}
	// Unordered, so the plan can start from whichever index the condition
	// is most selective on.
	slices.Sort(keys)
	var items []*MirrorItem
	byKey := make(map[core.RatingKey]*MirrorItem, len(keys))
	for start := 0; start < len(keys); start += mirrorSnapshotChunk {
		end := min(start+mirrorSnapshotChunk, len(keys))
		lo, hi := int64(keys[start])-1, int64(keys[end-1])
		part := append(append([]any{}, args...), lo, hi)
		if err := m.snapshotRows(ctx, cond+` AND t.key>? AND t.key<=?`, part, &items, byKey, withCredits); err != nil {
			return nil, err
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Title.Popularity != items[j].Title.Popularity {
			return items[i].Title.Popularity > items[j].Title.Popularity
		}
		return items[i].Title.Key < items[j].Title.Key
	})
	titles := make([]core.Title, len(items))
	for i, item := range items {
		titles[i] = item.Title
	}
	if err := applyAirAddedTimes(ctx, m.db, titles, now); err != nil {
		return nil, err
	}
	out := make([]MirrorItem, len(items))
	for i, item := range items {
		item.Title.AddedAt = titles[i].AddedAt
		out[i] = *item
	}
	return out, nil
}

// SnapshotWhereKeys is the statement SnapshotWhere reads the matching keys
// with, for plan checks.
func SnapshotWhereKeys(predicate string) string {
	cond := ""
	if predicate != "" {
		cond = " AND (" + predicate + ")"
	}
	return `SELECT t.key FROM catalog_titles t WHERE ` + mirrorBrowsableWhere + cond
}

// MirrorPersonPredicate matches titles credited to personID in the given role.
// The key subquery can start from the person index instead of scanning titles.
func MirrorPersonPredicate(personID int64, role string) (string, []any) {
	kinds := ""
	switch role {
	case "cast":
		kinds = " AND c.kind NOT IN ('director','writer','crew')"
	case "director":
		kinds = " AND c.kind='director'"
	case "writer":
		kinds = " AND c.kind='writer'"
	case "crew":
		kinds = " AND c.kind IN ('director','writer','crew')"
	}
	return "t.key IN (SELECT c.key FROM catalog_credits c WHERE c.person_tmdb=?" + kinds + ")", []any{personID}
}

// MirrorReleasedPredicate matches titles released within the given Unix seconds.
func MirrorReleasedPredicate(lo, hi int64) (string, []any) {
	return mirrorDateWindow("t.released_ts", lo, hi)
}

// MirrorAddedPredicate matches titles added within the given Unix seconds.
func MirrorAddedPredicate(lo, hi int64) (string, []any) {
	return mirrorDateWindow("t.added_at", lo, hi)
}

// MirrorDisplayAddedPredicate matches titles released in the window and shows
// with any episode released in the window. Callers can then check the actual
// display date, which for a show uses its latest aired episode.
func MirrorDisplayAddedPredicate(lo, hi int64) (string, []any) {
	released, args := mirrorDateWindow("t.released_ts", lo, hi)
	episode, episodeArgs := mirrorDateWindow("e.released_ts", lo, hi)
	return "(" + released + ") OR (t.type='show' AND t.key IN (SELECT e.show_key FROM catalog_titles e WHERE e.type='episode' AND e.release_known=1 AND " + episode + "))",
		append(args, episodeArgs...)
}

// MinInt64 and MaxInt64 omit the lower and upper bounds, respectively.
func mirrorDateWindow(col string, lo, hi int64) (string, []any) {
	conds := []string{col + "<>0"}
	var args []any
	if lo != math.MinInt64 {
		conds = append(conds, col+">=?")
		args = append(args, lo)
	}
	if hi != math.MaxInt64 {
		conds = append(conds, col+"<=?")
		args = append(args, hi)
	}
	return strings.Join(conds, " AND "), args
}

// KeysWhere reads the keys of the browsable titles that satisfy predicate
// (see SnapshotWhere), most popular first then by key when byPopularity.
func (m *Mirror) KeysWhere(ctx context.Context, predicate string, args []any, byPopularity bool) ([]core.RatingKey, error) {
	query := SnapshotWhereKeys(predicate)
	if byPopularity {
		query += ` ORDER BY t.popularity DESC, t.key`
	}
	return m.snapshotCandidateKeys(ctx, query, args...)
}

// CountWhere counts the browsable titles that satisfy predicate.
func (m *Mirror) CountWhere(ctx context.Context, predicate string, args []any) (int, error) {
	var n int
	err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+SnapshotWhereKeys(predicate)+`) matches`, args...).Scan(&n)
	return n, err
}

// PopularitySample reads up to n positive popularity scores spread across the
// browsable titles: each type's keys are cut into equal ranges, as many as
// the type's share of the key space, and each range gives its first
// browsable title with a positive score. Two statements whatever the
// catalogue's size, for hints that need only the scores' spread.
func (m *Mirror) PopularitySample(ctx context.Context, n int) ([]float64, error) {
	if n <= 0 {
		return nil, nil
	}
	type span struct{ lo, hi int64 }
	types := []span{
		{int64(core.MovieKey(1)), int64(core.ShowKey(0))},
		{int64(core.ShowKey(1)), 2*int64(core.ShowKey(0)) - int64(core.MovieKey(0))},
	}
	var last [2]sql.NullInt64
	const lastKey = `(SELECT t.key FROM catalog_titles t WHERE t.key>=? AND t.key<? ORDER BY t.key DESC LIMIT 1)`
	if err := m.db.QueryRowContext(ctx, `SELECT `+lastKey+`,`+lastKey,
		types[0].lo, types[0].hi, types[1].lo, types[1].hi).Scan(&last[0], &last[1]); err != nil {
		return nil, err
	}
	var width [2]int64
	for i := range types {
		if last[i].Valid {
			types[i].hi = last[i].Int64 + 1
			width[i] = types[i].hi - types[i].lo
		}
	}
	total := width[0] + width[1]
	if total == 0 {
		return nil, nil
	}
	const probe = `SELECT (SELECT t.popularity FROM catalog_titles t WHERE t.key>=? AND t.key<? AND ` + mirrorBrowsableWhere + ` AND t.popularity>0 ORDER BY t.key LIMIT 1) AS p`
	var parts []string
	var args []any
	for i, sp := range types {
		if width[i] == 0 {
			continue
		}
		cuts := max(1, int(int64(n)*width[i]/total))
		for c := 0; c < cuts; c++ {
			lo := sp.lo + width[i]*int64(c)/int64(cuts)
			hi := sp.lo + width[i]*int64(c+1)/int64(cuts)
			if hi <= lo {
				continue
			}
			parts = append(parts, probe)
			args = append(args, lo, hi)
		}
	}
	rows, err := m.db.QueryContext(ctx, `SELECT p FROM (`+strings.Join(parts, ` UNION ALL `)+`) probes WHERE p IS NOT NULL`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []float64
	for rows.Next() {
		var p float64
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
