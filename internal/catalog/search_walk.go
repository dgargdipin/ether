package catalog

import (
	"context"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A search's local candidates are the n most popular matching titles. The
// sorted query reads every match to rank them, so a common term (or a one-
// or two-letter query, which has no trigram index) ranks a large part of
// the catalogue on every keystroke. When a term matches many titles, the
// popularity index finds the same n titles by walking from the most popular
// down and testing each one, which stops after about n / (match density)
// titles.
const (
	// searchDenseMatches is the match count from which the walk is used.
	searchDenseMatches = 2000
	// searchWalkBatch is the matches read per step of one stream.
	searchWalkBatch = 64
)

// searchStream is one (type, browsable) slice of the popularity index.
type searchStream struct {
	typ       string
	browsable int
	buf       []searchHit
	lastPop   float64
	lastKey   int64
	started   bool
	done      bool
	maxPop    float64
}

type searchHit struct {
	key int64
	pop float64
}

func searchWalkCountQuery(d store.Dialect, adult, fts, query string, ftsArgs []any, denseLimit int, folded bool) (string, []any) {
	if d == store.Postgres {
		primary, alternate, primaryArgs, alternateArgs := postgresTitlePredicates("", query, folded)
		q := `SELECT COUNT(*) FROM (` +
			`(SELECT key FROM catalog_titles WHERE type IN ('movie','show','season','episode')` + adult + ` AND ` + searchWithoutAlias("catalog_titles.key") + ` AND ` + primary + ` LIMIT ?)` +
			` UNION ` +
			`(SELECT key FROM catalog_titles WHERE type IN ('movie','show','season','episode')` + adult + ` AND ` + searchWithoutAlias("catalog_titles.key") + ` AND catalog_titles.key IN (SELECT a.key FROM catalog_alt_titles a WHERE ` + alternate + `) LIMIT ?)` +
			` LIMIT ?) AS matches`
		args := append(primaryArgs, denseLimit)
		args = append(args, alternateArgs...)
		return q, append(args, denseLimit, denseLimit)
	}
	// Stream FTS hits into the threshold check. An IN over UNION sorts
	// every matching title and alias before the outer LIMIT can stop it.
	// CROSS JOIN keeps the stream first, and DISTINCT counts a title only
	// once even if multiple fields or alternate names matched.
	return `SELECT COUNT(*) FROM (SELECT DISTINCT hits.k FROM (` + fts + `
        LIMIT -1
    ) hits CROSS JOIN catalog_titles ON catalog_titles.key=hits.k
    WHERE type IN ('movie','show','season','episode')` + adult + ` AND ` + searchWithoutAlias("catalog_titles.key") + ` LIMIT ?) AS matches`, append(ftsArgs, denseLimit)
}

// searchByPopularity returns the keys of the n most popular titles of the
// four searchable types matching query, most popular first, exactly as the
// sorted query would choose and order them. ok is false when the walk does
// not apply or cannot prove that: a sparse term (the sorted query is cheap),
// or popularity ties among the chosen titles or at the cut, where the sorted
// query's order between equals is its own.
func (c *Catalog) searchByPopularity(ctx context.Context, query string, n int, unfiltered bool) ([]core.RatingKey, bool, error) {
	if n <= 0 {
		return nil, false, nil
	}
	like := "%" + escapeLike(query) + "%"
	d := store.DialectOf(c.db)
	folded := c.pgSearchReady.Load() && !store.IsASCII(query)
	op := store.Like(d)
	match := `(title ` + op + ` ? ESCAPE '\' OR original_title ` + op + ` ? ESCAPE '\' OR EXISTS (SELECT 1 FROM catalog_alt_titles a WHERE a.key=catalog_titles.key AND a.title ` + op + ` ? ESCAPE '\'))`
	matchArgs := []any{like, like, like}
	if d == store.Postgres && folded {
		match, matchArgs = postgresTitleMatchRow("catalog_titles.", query, folded)
	}
	adult := ""
	if unfiltered {
		adult = ` AND adult=0`
	}
	indexed := utf8.RuneCountInString(query) >= 3 && !strings.ContainsAny(query, `%_\`)
	if d == store.Postgres && folded {
		indexed = postgresTitleHasTrigrams(query, true)
	}
	if indexed {
		// Count matches through the trigram index, up to the threshold.
		var fts string
		var args []any
		if d == store.SQLite {
			fts = `SELECT rowid AS k FROM catalog_titles_fts WHERE title LIKE ?
        UNION ALL SELECT rowid FROM catalog_titles_fts WHERE original_title LIKE ?
        UNION ALL SELECT a.key FROM catalog_alt_titles_fts f
            CROSS JOIN catalog_alt_titles a ON a.rowid=f.rowid WHERE f.title LIKE ?`
			args = []any{like, like, like}
		}
		countQ, countArgs := searchWalkCountQuery(d, adult, fts, query, args, searchDenseMatches, folded)
		var count int
		if err := c.db.QueryRowContext(ctx, countQ, countArgs...).Scan(&count); err != nil {
			return nil, false, err
		}
		if count < searchDenseMatches {
			return nil, false, nil
		}
	}
	// Movies and shows walk the popularity rank (rank.go), whose order is
	// the popularity of the last rebuild; the sorted query then orders by
	// the same snapshot (searchPopularity). Seasons and episodes have no
	// TMDB popularity and walk their own small index.
	ranked := c.rankReady.Load()
	rankStream := func(typ string) bool { return ranked && (typ == "movie" || typ == "show") }
	var streams []*searchStream
	for _, typ := range []string{"movie", "show", "season", "episode"} {
		for _, b := range []int{0, 1} {
			s := &searchStream{typ: typ, browsable: b}
			var max *float64
			maxQ := `SELECT MAX(popularity) FROM catalog_titles WHERE type='` + typ + `' AND browsable=?`
			if rankStream(typ) {
				maxQ = `SELECT CAST(-MIN(rk) AS DOUBLE PRECISION) FROM catalog_rank WHERE type='` + typ + `' AND browsable=?`
			}
			if err := c.db.QueryRowContext(ctx, maxQ, b).Scan(&max); err != nil {
				return nil, false, err
			}
			if max == nil {
				continue
			}
			s.maxPop = *max
			streams = append(streams, s)
		}
	}
	bound := func(s *searchStream) float64 {
		if len(s.buf) > 0 {
			return s.buf[0].pop
		}
		if !s.started {
			return s.maxPop
		}
		return s.lastPop
	}
	gateWhere := ""
	var gateArgs []any
	if !unfiltered {
		if gc, ga := c.searchGateConds(ctx, "catalog_titles"); gc != "" {
			gateWhere = " AND " + gc
			gateArgs = ga
		}
	}
	fetch := func(s *searchStream) error {
		var q string
		args := append([]any{s.browsable}, matchArgs...)
		args = append(args, gateArgs...)
		if rankStream(s.typ) {
			radult := ""
			if adult != "" {
				radult = ` AND r.adult=0`
			}
			q = `SELECT r.key, CAST(-r.rk AS DOUBLE PRECISION) FROM catalog_rank r` + c.orderedJoin() + `catalog_titles ON catalog_titles.key=r.key WHERE r.type='` + s.typ + `' AND r.browsable=?` + radult + ` AND ` + searchWithoutAlias("catalog_titles.key") + ` AND ` + match + gateWhere
			if s.started {
				q += ` AND r.rk>=CAST(? AS DOUBLE PRECISION) AND (r.rk>CAST(? AS DOUBLE PRECISION) OR r.key>?)`
				args = append(args, -s.lastPop, -s.lastPop, s.lastKey)
			}
			q += ` ORDER BY r.rk ASC, r.key ASC LIMIT ?`
		} else {
			q = `SELECT key, popularity FROM catalog_titles WHERE type='` + s.typ + `' AND browsable=?` + adult + ` AND ` + searchWithoutAlias("catalog_titles.key") + ` AND ` + match + gateWhere
			if s.started {
				q += ` AND popularity<=? AND (popularity<? OR key>?)`
				args = append(args, s.lastPop, s.lastPop, s.lastKey)
			}
			q += ` ORDER BY popularity DESC, key ASC LIMIT ?`
		}
		rows, err := c.db.QueryContext(ctx, q, append(args, searchWalkBatch)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		read := 0
		for rows.Next() {
			var h searchHit
			if err := rows.Scan(&h.key, &h.pop); err != nil {
				return err
			}
			s.buf = append(s.buf, h)
			s.lastPop, s.lastKey = h.pop, h.key
			read++
		}
		s.started = true
		if read < searchWalkBatch {
			s.done = true
		}
		return rows.Err()
	}
	// Merge the streams most popular first, reading a stream only when its
	// next match could be the next pick, until n+1 picks are made.
	var picked []searchHit
	for len(picked) <= n {
		var best *searchStream
		for _, s := range streams {
			if len(s.buf) == 0 && s.done {
				continue
			}
			if best == nil || bound(s) > bound(best) {
				best = s
			}
		}
		if best == nil {
			break
		}
		if len(best.buf) == 0 {
			if err := fetch(best); err != nil {
				return nil, false, err
			}
			continue
		}
		// best's head is the next pick only if no stream with an unread
		// match could beat or tie it.
		head := best.buf[0]
		ready := true
		for _, s := range streams {
			if s != best && len(s.buf) == 0 && !s.done && bound(s) >= head.pop {
				if err := fetch(s); err != nil {
					return nil, false, err
				}
				ready = false
				break
			}
		}
		if !ready {
			continue
		}
		best.buf = best.buf[1:]
		picked = append(picked, head)
	}
	// Equal popularities leave the order to the sorted query.
	for i := 1; i < len(picked); i++ {
		if picked[i].pop == picked[i-1].pop {
			return nil, false, nil
		}
	}
	if len(picked) <= n {
		// Fewer matches than asked for: every match is a pick, so a tie with
		// an unpicked title cannot exist; but a sparse term is the sorted
		// query's case.
		return nil, false, nil
	}
	sort.SliceStable(picked, func(i, j int) bool { return picked[i].pop > picked[j].pop })
	out := make([]core.RatingKey, n)
	for i := range n {
		out[i] = core.RatingKey(picked[i].key)
	}
	return out, true, nil
}
