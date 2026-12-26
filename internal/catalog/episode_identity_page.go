package catalog

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// EpisodeIdentityRequest describes local facts that a page's release ranking
// may need. Names are exact lookup inputs. Ranking still chooses its own names.
type EpisodeIdentityRequest struct {
	Show            core.RatingKey
	Order           core.EpisodeOrder
	Season, Episode int
	Names           []string
}

type episodeIdentityPageKey struct{}

type episodeIdentityPage struct {
	catalog    *Catalog
	generation uint64
	facts      episodeIdentityFacts
}

type identityNamesakeKey struct {
	show            core.RatingKey
	season, episode int
	name            string
}

type identitySeasonKey struct {
	show  core.RatingKey
	order core.EpisodeOrder
}

type identitySiblingKey struct {
	show   core.RatingKey
	season int
}

type identityNamesakeRow struct {
	key      core.RatingKey
	released int64
	other    core.EpisodeNamesake
}

type identityTags struct{ genres, keywords []string }

type episodeIdentityFacts struct {
	namesakes map[identityNamesakeKey][]identityNamesakeRow
	seasons   map[identitySeasonKey]map[int]string
	siblings  map[identitySiblingKey]map[int]string
	tags      map[core.RatingKey]identityTags
	stored    map[core.RatingKey]map[core.RatingKey][]string
}

// Keep every indexed LIMIT inside its own lookup. A batch only combines
// those bounded reads into statements. The chunk bounds query text and binds.
const (
	episodeIdentityPageChunk = 32
	episodeIdentityNameChunk = 256
	episodeIdentityMaxTitles = 8192
)

// WithEpisodeIdentityPage attaches only local catalogue facts to this request.
// A failed batch leaves the covered lookups on their usual read path.
func (c *Catalog) WithEpisodeIdentityPage(ctx context.Context, requests []EpisodeIdentityRequest) context.Context {
	if len(requests) < 2 || ctx.Err() != nil {
		return ctx
	}
	generation := c.ContentGeneration()
	facts := newEpisodeIdentityFacts()
	for chunk := range store.Chunks(requests, episodeIdentityPageChunk) {
		read, err := c.readEpisodeIdentityFacts(ctx, chunk)
		if err != nil {
			return ctx
		}
		if err := c.readEpisodeIdentityStoredPage(ctx, read.stored); err != nil {
			// Stored subtitles are optional. Let the scalar lookup retry.
			clear(read.stored)
		}
		maps.Copy(facts.namesakes, read.namesakes)
		maps.Copy(facts.seasons, read.seasons)
		maps.Copy(facts.siblings, read.siblings)
		maps.Copy(facts.tags, read.tags)
		maps.Copy(facts.stored, read.stored)
	}
	if generation != c.ContentGeneration() {
		return ctx
	}
	return context.WithValue(ctx, episodeIdentityPageKey{}, &episodeIdentityPage{c, generation, facts})
}

func newEpisodeIdentityFacts() episodeIdentityFacts {
	return episodeIdentityFacts{
		namesakes: make(map[identityNamesakeKey][]identityNamesakeRow),
		seasons:   make(map[identitySeasonKey]map[int]string),
		siblings:  make(map[identitySiblingKey]map[int]string),
		tags:      make(map[core.RatingKey]identityTags),
		stored:    make(map[core.RatingKey]map[core.RatingKey][]string),
	}
}

func (f episodeIdentityFacts) identityWithoutNames(r EpisodeIdentityRequest) (core.EpisodeIdentity, bool) {
	seasons, ok := f.seasons[identitySeasonKey{r.Show, r.Order}]
	siblings, hasSiblings := f.siblings[identitySiblingKey{r.Show, r.Season}]
	if !ok || (r.Season > 0 && !hasSiblings) {
		return core.EpisodeIdentity{}, false
	}
	out := core.EpisodeIdentity{
		OtherShows: make(map[string][]core.EpisodeNamesake),
		Seasons:    maps.Clone(seasons),
		Episodes:   make(map[int]string),
		Genres:     slices.Clone(f.tags[r.Show].genres),
		Keywords:   slices.Clone(f.tags[r.Show].keywords),
	}
	if r.Season > 0 {
		for number, title := range siblings {
			if number != r.Episode {
				out.Episodes[number] = title
			}
		}
		out.StoredTitles = f.stored[r.Show]
	}
	return out, true
}

func (c *Catalog) addEpisodeIdentityNames(ctx context.Context, r EpisodeIdentityRequest, facts episodeIdentityFacts, out *core.EpisodeIdentity) error {
	var missing map[identityNamesakeKey][]identityNamesakeRow
	var keys []identityNamesakeKey
	for _, name := range r.Names {
		key := identityNamesakeKey{r.Show, r.Season, r.Episode, name}
		if _, read := facts.namesakes[key]; !read {
			if missing == nil {
				missing = make(map[identityNamesakeKey][]identityNamesakeRow)
			}
			if _, queued := missing[key]; !queued {
				keys = append(keys, key)
				missing[key] = nil
			}
		}
	}
	var missingTags map[core.RatingKey]identityTags
	if len(keys) > 0 {
		if err := c.readIdentityNamesakes(ctx, keys, missing); err != nil {
			return err
		}
		var err error
		missingTags, err = c.readIdentityTags(ctx, nil, missing)
		if err != nil {
			return err
		}
	}
	now := c.now().Unix()
	for _, name := range r.Names {
		key := identityNamesakeKey{r.Show, r.Season, r.Episode, name}
		rows, read := facts.namesakes[key]
		tags := facts.tags
		if !read {
			rows, tags = missing[key], missingTags
		}
		for _, row := range rows {
			other := row.other
			other.Upcoming = row.released > now
			other.Genres = slices.Clone(tags[row.key].genres)
			other.Keywords = slices.Clone(tags[row.key].keywords)
			out.OtherShows[name] = append(out.OtherShows[name], other)
		}
	}
	return nil
}

func (c *Catalog) readEpisodeIdentityFacts(ctx context.Context, requests []EpisodeIdentityRequest) (episodeIdentityFacts, error) {
	facts := newEpisodeIdentityFacts()
	var names []identityNamesakeKey
	var seasons []identitySeasonKey
	var siblings []identitySiblingKey
	var shows []core.RatingKey
	showSeen := make(map[core.RatingKey]bool)
	for _, r := range requests {
		for _, name := range r.Names {
			key := identityNamesakeKey{r.Show, r.Season, r.Episode, name}
			if _, seen := facts.namesakes[key]; !seen {
				names = append(names, key)
				facts.namesakes[key] = nil
			}
		}
		season := identitySeasonKey{r.Show, r.Order}
		if _, seen := facts.seasons[season]; !seen {
			seasons = append(seasons, season)
			facts.seasons[season] = make(map[int]string)
		}
		if r.Show > 0 && !showSeen[r.Show] {
			shows = append(shows, r.Show)
			showSeen[r.Show] = true
		}
		if r.Season > 0 {
			sibling := identitySiblingKey{r.Show, r.Season}
			if _, seen := facts.siblings[sibling]; !seen {
				siblings = append(siblings, sibling)
				facts.siblings[sibling] = make(map[int]string)
			}
			facts.stored[r.Show] = nil
		}
	}
	for chunk := range store.Chunks(names, episodeIdentityNameChunk) {
		if err := c.readIdentityNamesakes(ctx, chunk, facts.namesakes); err != nil {
			return facts, err
		}
	}
	tags, err := c.readIdentityTags(ctx, shows, facts.namesakes)
	if err != nil {
		return facts, err
	}
	facts.tags = tags
	var seasonReads, siblingReads identityReads
	for i, key := range seasons {
		query := `SELECT season, title FROM catalog_titles` + c.indexedBy("catalog_titles_show") + `
			WHERE show_key=? AND type='season' ORDER BY season LIMIT 128`
		args := []any{key.show}
		if order := key.order; order.Source != "" && order != manualAired && (order != tmdbAired || key.show.Allocated()) {
			query = `SELECT season, title FROM catalog_order_seasons
				WHERE show_key=? AND provider=? AND order_kind=? ORDER BY season LIMIT 128`
			args = append(args, order.Source, order.Kind)
		}
		seasonReads.add(i, query, args...)
	}
	if err := c.readIdentityNumbered(ctx, seasonReads, func(i, n int, title string) {
		facts.seasons[seasons[i]][n] = title
	}); err != nil {
		return facts, err
	}
	for i, key := range siblings {
		siblingReads.add(i, `SELECT episode, title FROM catalog_titles`+c.indexedBy("catalog_titles_show")+
			` WHERE show_key=? AND season=? AND type='episode' LIMIT 512`, key.show, key.season)
	}
	err = c.readIdentityNumbered(ctx, siblingReads, func(i, n int, title string) {
		if title != "" {
			facts.siblings[siblings[i]][n] = title
		}
	})
	return facts, err
}

type identityReads struct {
	parts []string
	args  []any
}

func (q *identityReads) add(index int, statement string, args ...any) {
	q.parts = append(q.parts, `SELECT `+strconv.Itoa(index)+` AS input_index, r.* FROM (`+statement+`) AS r`)
	q.args = append(q.args, args...)
}

func (c *Catalog) readIdentityRows(ctx context.Context, reads identityReads, scan func(*sql.Rows) error) error {
	if len(reads.parts) == 0 {
		return nil
	}
	rows, err := c.db.QueryContext(ctx, strings.Join(reads.parts, " UNION ALL "), reads.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (c *Catalog) readIdentityNumbered(ctx context.Context, reads identityReads, keep func(int, int, string)) error {
	return c.readIdentityRows(ctx, reads, func(rows *sql.Rows) error {
		var index, number int
		var title string
		if err := rows.Scan(&index, &number, &title); err != nil {
			return err
		}
		keep(index, number, title)
		return nil
	})
}

func (c *Catalog) readIdentityNamesakes(ctx context.Context, keys []identityNamesakeKey, out map[identityNamesakeKey][]identityNamesakeRow) error {
	var reads identityReads
	dialect := store.DialectOf(c.db)
	for i, key := range keys {
		variants := namesakeTitleVariants(key.name)
		if len(variants) == 0 {
			continue
		}
		folded := make([]string, len(variants))
		allASCII := true
		for j, variant := range variants {
			folded[j] = strings.ToLower(variant)
			allASCII = allASCII && store.IsASCII(folded[j])
		}
		var arms []string
		var args []any
		for order, field := range []struct{ column, index string }{
			{"title", "catalog_titles_type_lower_title"},
			{"original_title", "catalog_titles_type_lower_original"},
		} {
			column := field.column
			hint := ""
			if allASCII {
				hint = c.indexedBy(field.index)
			}
			pred, fArgs := store.FoldShadowInSQL(dialect, "s."+column, "s."+column+"_fold", folded)
			arms = append(arms, `SELECT * FROM (
				SELECT `+strconv.Itoa(order)+` AS match_order,
				       s.key, s.`+column+` AS matched_title, s.year, s.language, s.released_ts
				FROM catalog_titles s`+hint+` WHERE s.type=? AND `+pred+` AND s.key<>? LIMIT 16) AS matches`)
			args = append(args, string(core.TypeShow))
			args = append(args, fArgs...)
			args = append(args, key.show)
		}
		if norm := releaseparse.NormalizeTitle(key.name); norm != "" {
			arms = append(arms, `SELECT * FROM (
				SELECT 2 AS match_order, s.key, '' AS matched_title, s.year, s.language, s.released_ts
				FROM catalog_release_names rn CROSS JOIN catalog_titles s
				WHERE rn.name=? AND s.key=rn.key AND s.type=? AND s.key<>? LIMIT 16) AS matches`)
			args = append(args, norm, string(core.TypeShow), key.show)
		}
		args = append(args, key.season, key.episode)
		reads.add(i, `WITH matches AS (`+strings.Join(arms, " UNION ALL ")+`)
			SELECT s.match_order, s.key, s.matched_title, s.year, s.language, s.released_ts,
			       COALESCE((SELECT e.title FROM catalog_titles e`+c.indexedBy("catalog_titles_show")+`
			                 WHERE e.show_key=s.key AND e.season=? AND e.episode=? AND e.type='episode' LIMIT 1), '')
			FROM matches s ORDER BY s.match_order`, args...)
	}
	type hit struct {
		index int
		key   core.RatingKey
	}
	seen := make(map[hit]bool)
	return c.readIdentityRows(ctx, reads, func(rows *sql.Rows) error {
		var i, order int
		var title string
		var row identityNamesakeRow
		if err := rows.Scan(&i, &order, &row.key, &title, &row.other.Year, &row.other.Language, &row.released, &row.other.EpisodeTitle); err != nil {
			return err
		}
		key := keys[i]
		id := hit{i, row.key}
		if !seen[id] && (order == 2 || releaseparse.NormalizeTitle(title) == releaseparse.NormalizeTitle(key.name)) {
			seen[id] = true
			out[key] = append(out[key], row)
		}
		return nil
	})
}

func (c *Catalog) readIdentityTags(ctx context.Context, shows []core.RatingKey, namesakes map[identityNamesakeKey][]identityNamesakeRow) (map[core.RatingKey]identityTags, error) {
	var keys []core.RatingKey
	tags := make(map[core.RatingKey]identityTags)
	add := func(key core.RatingKey) {
		if _, seen := tags[key]; !seen {
			keys = append(keys, key)
			tags[key] = identityTags{}
		}
	}
	for _, show := range shows {
		add(show)
	}
	for _, rows := range namesakes {
		for _, row := range rows {
			add(row.key)
		}
	}
	if len(keys) == 0 {
		return tags, nil
	}
	dialect := store.DialectOf(c.db)
	for _, field := range []struct{ table, column, filter string }{
		{"catalog_genres", "genre", ""},
		{"catalog_keywords", "keyword", " WHERE LOWER(keyword) IN ('anime', 'animation')"},
	} {
		query, arg := store.IntegerKeyLookup(dialect, keys, field.table, "key", "key, "+field.column)
		rows, err := c.db.QueryContext(ctx, "SELECT * FROM ("+query+") AS tags"+field.filter+" ORDER BY key, "+field.column, arg)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			var value string
			if err := rows.Scan(&key, &value); err != nil {
				rows.Close()
				return nil, err
			}
			tag := tags[key]
			if field.column == "genre" {
				tag.genres = append(tag.genres, value)
			} else {
				tag.keywords = append(tag.keywords, value)
			}
			tags[key] = tag
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return tags, nil
}

func (c *Catalog) episodeIdentityStoredTitlesSQL() string {
	// Every arm reads from the show's episodes: alternate titles are probed
	// by episode key, never scanned and matched to the episodes.
	return `WITH episodes AS (
		SELECT key, title, original_title, english_title FROM catalog_titles` + c.indexedBy("catalog_titles_show") + `
		WHERE show_key=? AND type='episode' LIMIT ?
	)
	SELECT key, title FROM episodes
	UNION ALL SELECT key, original_title FROM episodes WHERE original_title<>''
	UNION ALL SELECT key, english_title FROM episodes WHERE english_title<>''
	UNION ALL SELECT e.key, a.title FROM episodes e` + c.orderedJoin() + `catalog_alt_titles a ON a.key=e.key
	UNION ALL SELECT episode_key, title FROM catalog_order_episodes WHERE show_key=? AND title<>''
	LIMIT ?`
}

func (c *Catalog) readEpisodeIdentityStoredPage(ctx context.Context, out map[core.RatingKey]map[core.RatingKey][]string) error {
	var reads identityReads
	shows := make([]core.RatingKey, 0, len(out))
	for show := range out {
		shows = append(shows, show)
	}
	for i, show := range shows {
		reads.add(i, c.episodeIdentityStoredTitlesSQL(), show, episodeIdentityMaxTitles+1, show, episodeIdentityMaxTitles+1)
		out[show] = make(map[core.RatingKey][]string)
	}
	counts := make([]int, len(shows))
	return c.readIdentityRows(ctx, reads, func(rows *sql.Rows) error {
		var i int
		var key core.RatingKey
		var title string
		if err := rows.Scan(&i, &key, &title); err != nil {
			return err
		}
		show := shows[i]
		counts[i]++
		// An incomplete result could omit a title of the requested episode.
		if counts[i] > episodeIdentityMaxTitles {
			out[show] = nil
		} else if title != "" {
			out[show][key] = append(out[show][key], title)
		}
		return nil
	})
}
