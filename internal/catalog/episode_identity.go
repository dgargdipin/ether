package catalog

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog_episode_identity", 1, `CREATE INDEX IF NOT EXISTS catalog_titles_type_lower_original ON catalog_titles(type, LOWER(original_title), year);`)
}

// EpisodeIdentity reads the local mirror only. Every lookup uses a title or
// show index and a fixed row limit, independent of the library's size. It
// neither fetches missing episodes nor schedules background work.
func (c *Catalog) EpisodeIdentity(ctx context.Context, show core.RatingKey, order core.EpisodeOrder, season, episode int, names []string) (core.EpisodeIdentity, error) {
	if len(names) > 8 {
		names = names[:8]
	}
	var key strings.Builder
	fmt.Fprintf(&key, "catalog:episode-identity:%p:", c)
	for _, n := range []int64{int64(show), int64(season), int64(episode)} {
		key.WriteString(strconv.FormatInt(n, 10))
		key.WriteByte(':')
	}
	key.WriteString(strconv.Quote(string(order.Source)))
	key.WriteString(strconv.Quote(order.Kind))
	for _, name := range names {
		key.WriteString(strconv.Quote(name))
	}
	if reads, ok := ctx.Value(episodeTitleReadsKey{}).(*episodeTitleReads); ok {
		reads.identityMu.Lock()
		defer reads.identityMu.Unlock()
		if facts, ok := reads.identities[key.String()]; ok {
			return facts, nil
		}
		facts, err := c.episodeIdentity(ctx, show, order, season, episode, names)
		if err == nil {
			reads.identities[key.String()] = facts
		}
		return facts, err
	}
	return reqmemo.Do(ctx, key.String(), func() (core.EpisodeIdentity, error) {
		return c.episodeIdentity(ctx, show, order, season, episode, names)
	})
}

func (c *Catalog) episodeIdentity(ctx context.Context, show core.RatingKey, order core.EpisodeOrder, season, episode int, names []string) (core.EpisodeIdentity, error) {
	out := core.EpisodeIdentity{OtherShows: map[string][]core.EpisodeNamesake{}, Seasons: map[int]string{}, Episodes: map[int]string{}}
	type namesakeRef struct {
		name  string
		index int
	}
	byKey := map[int64][]namesakeRef{}
	keys := []any{int64(show)}
	keySeen := map[int64]bool{int64(show): true}
	seen := make([]map[int64]bool, len(names))
	var lookups []string
	var args []any
	// Each arm retains its own indexed lookup and row limit. Combining the
	// arms avoids a round trip for every spelling and title column.
	for n, name := range names {
		variants := namesakeTitleVariants(name)
		if len(variants) == 0 {
			continue
		}
		seen[n] = make(map[int64]bool)
		d := store.DialectOf(c.db)
		folded := make([]string, len(variants))
		allASCII := true
		for i, variant := range variants {
			folded[i] = strings.ToLower(variant)
			if !store.IsASCII(folded[i]) {
				allASCII = false
			}
		}
		for order, column := range []string{"title", "original_title"} {
			index := "catalog_titles_type_lower_title"
			if column == "original_title" {
				index = "catalog_titles_type_lower_original"
			}
			hint := ""
			if allASCII {
				hint = c.indexedBy(index)
			}
			pred, fArgs := store.FoldShadowInSQL(d, "s."+column, "s."+column+"_fold", folded)
			lookups = append(lookups, `SELECT * FROM (
				SELECT `+strconv.Itoa(n)+` AS name_index, `+strconv.Itoa(order)+` AS match_order,
				       s.key, s.`+column+` AS matched_title, s.year, s.language, s.released_ts
				FROM catalog_titles s`+hint+` WHERE s.type=? AND `+pred+` AND s.key<>? LIMIT 16) AS matches`)
			args = append(args, string(core.TypeShow))
			args = append(args, fArgs...)
			args = append(args, show)
		}
		if norm := releaseparse.NormalizeTitle(name); norm != "" {
			// Keep SQLite on the name index even when the planner would
			// otherwise start with every title of type show.
			lookups = append(lookups, `SELECT * FROM (
				SELECT `+strconv.Itoa(n)+` AS name_index, 2 AS match_order,
				       s.key, '' AS matched_title, s.year, s.language, s.released_ts
				FROM catalog_release_names rn CROSS JOIN catalog_titles s
				WHERE rn.name=? AND s.key=rn.key AND s.type=? AND s.key<>? LIMIT 16) AS matches`)
			args = append(args, norm, string(core.TypeShow), show)
		}
	}
	if len(lookups) > 0 {
		args = append(args, c.now().Unix(), season, episode)
		rows, err := c.db.QueryContext(ctx, `WITH matches AS (`+strings.Join(lookups, " UNION ALL ")+`)
			SELECT s.name_index, s.match_order, s.key, s.matched_title, s.year, s.language, s.released_ts > ?,
			       COALESCE((SELECT e.title FROM catalog_titles e`+c.indexedBy("catalog_titles_show")+`
			                 WHERE e.show_key=s.key AND e.season=? AND e.episode=? AND e.type='episode' LIMIT 1), '')
			FROM matches s ORDER BY s.name_index, s.match_order`, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var nameIndex, order int
			var key int64
			var title string
			var other core.EpisodeNamesake
			if err = rows.Scan(&nameIndex, &order, &key, &title, &other.Year, &other.Language, &other.Upcoming, &other.EpisodeTitle); err != nil {
				break
			}
			name := names[nameIndex]
			if seen[nameIndex][key] || (order != 2 && releaseparse.NormalizeTitle(title) != releaseparse.NormalizeTitle(name)) {
				continue
			}
			seen[nameIndex][key] = true
			byKey[key] = append(byKey[key], namesakeRef{name: name, index: len(out.OtherShows[name])})
			out.OtherShows[name] = append(out.OtherShows[name], other)
			if !keySeen[key] {
				keySeen[key] = true
				keys = append(keys, key)
			}
		}
		scanErr := rows.Err()
		rows.Close()
		if err != nil {
			return out, err
		}
		if scanErr != nil {
			return out, scanErr
		}
	}
	if len(byKey) > 0 || show > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
		grows, err := c.db.QueryContext(ctx, `SELECT key, genre FROM catalog_genres WHERE key IN (`+placeholders+`) ORDER BY key, genre`, keys...)
		if err != nil {
			return out, err
		}
		for grows.Next() {
			var key int64
			var genre string
			if err = grows.Scan(&key, &genre); err != nil {
				break
			}
			if key == int64(show) {
				out.Genres = append(out.Genres, genre)
			}
			for _, ref := range byKey[key] {
				out.OtherShows[ref.name][ref.index].Genres = append(out.OtherShows[ref.name][ref.index].Genres, genre)
			}
		}
		gscanErr := grows.Err()
		grows.Close()
		if err != nil {
			return out, err
		}
		if gscanErr != nil {
			return out, gscanErr
		}
		krows, err := c.db.QueryContext(ctx, `SELECT key, keyword FROM catalog_keywords WHERE key IN (`+placeholders+`) AND LOWER(keyword) IN ('anime', 'animation') ORDER BY key, keyword`, keys...)
		if err != nil {
			return out, err
		}
		for krows.Next() {
			var key int64
			var kw string
			if err = krows.Scan(&key, &kw); err != nil {
				break
			}
			if key == int64(show) {
				out.Keywords = append(out.Keywords, kw)
			}
			for _, ref := range byKey[key] {
				out.OtherShows[ref.name][ref.index].Keywords = append(out.OtherShows[ref.name][ref.index].Keywords, kw)
			}
		}
		kscanErr := krows.Err()
		krows.Close()
		if err != nil {
			return out, err
		}
		if kscanErr != nil {
			return out, kscanErr
		}
	}
	if err := c.episodeIdentitySeasons(ctx, show, order, out.Seasons); err != nil || season <= 0 {
		return out, err
	}
	// Sibling titles let the resolver reject a release that names another
	// episode of this season (TMDB segment vs broadcast numbering).
	eps, err := c.db.QueryContext(ctx, `SELECT episode, title FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE show_key=? AND season=? AND type='episode' LIMIT 512`, show, season)
	if err != nil {
		return out, err
	}
	for eps.Next() {
		var n int
		var title string
		if err := eps.Scan(&n, &title); err != nil {
			eps.Close()
			return out, err
		}
		if n != episode && title != "" {
			out.Episodes[n] = title
		}
	}
	err = eps.Err()
	eps.Close()
	if err != nil {
		return out, err
	}
	// The existing namesake facts remain usable if the subtitle lookup fails.
	if titles, err := c.StoredEpisodeTitles(ctx, show); err == nil {
		out.StoredTitles = titles
	}
	return out, nil
}

// Season rows in the base mirror can share keys with ordered rows and
// retain their original titles after a provider or order change.
func (c *Catalog) episodeIdentitySeasons(ctx context.Context, show core.RatingKey, order core.EpisodeOrder, seasons map[int]string) error {
	query := `SELECT season, title FROM catalog_titles` + c.indexedBy("catalog_titles_show") + `
		WHERE show_key=? AND type='season' ORDER BY season LIMIT 128`
	args := []any{show}
	if order.Source != "" && order != manualAired && (order != tmdbAired || show.Allocated()) {
		query = `SELECT season, title FROM catalog_order_seasons
			WHERE show_key=? AND provider=? AND order_kind=? ORDER BY season LIMIT 128`
		args = append(args, order.Source, order.Kind)
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n int
		var title string
		if err := rows.Scan(&n, &title); err != nil {
			return err
		}
		seasons[n] = title
	}
	return rows.Err()
}

type episodeTitleReadsKey struct{}

type episodeTitleReadKey struct {
	catalog *Catalog
	show    core.RatingKey
}

type episodeTitleReads struct {
	mu         sync.Mutex
	identityMu sync.Mutex
	identities map[string]core.EpisodeIdentity
	byShow     map[episodeTitleReadKey]episodeTitleRead
}

type episodeTitleRead struct {
	titles map[core.RatingKey][]string
	err    error
}

// WithEpisodeTitleReads shares local identity facts across an operation's ranking
// and admission checks. The caller owns the scope.
func WithEpisodeTitleReads(ctx context.Context) context.Context {
	if ctx.Value(episodeTitleReadsKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, episodeTitleReadsKey{}, &episodeTitleReads{
		identities: make(map[string]core.EpisodeIdentity),
		byShow:     make(map[episodeTitleReadKey]episodeTitleRead),
	})
}

// StoredEpisodeTitles reads only names already stored for episodes of show.
// Provider order rows use the same canonical keys as the episode mirror.
// Treat the returned map as read-only.
func (c *Catalog) StoredEpisodeTitles(ctx context.Context, show core.RatingKey) (map[core.RatingKey][]string, error) {
	if reads, ok := ctx.Value(episodeTitleReadsKey{}).(*episodeTitleReads); ok {
		key := episodeTitleReadKey{catalog: c, show: show}
		reads.mu.Lock()
		defer reads.mu.Unlock()
		if read, ok := reads.byShow[key]; ok {
			return read.titles, read.err
		}
		titles, err := c.storedEpisodeTitles(ctx, show)
		reads.byShow[key] = episodeTitleRead{titles: titles, err: err}
		return titles, err
	}
	return c.storedEpisodeTitles(ctx, show)
}

type episodeTitlesCacheKey struct {
	show core.RatingKey
	gen  uint64
}

func (c *Catalog) storedEpisodeTitles(ctx context.Context, show core.RatingKey) (map[core.RatingKey][]string, error) {
	gen := c.writeGen.Load()
	if c.episodeTitles != nil {
		c.cacheMu.Lock()
		cached, ok := c.episodeTitles.Get(episodeTitlesCacheKey{show: show, gen: gen})
		c.cacheMu.Unlock()
		if ok {
			return cached, nil
		}
	}
	const maxTitles = 8192
	qctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	reader := c.metadataReader(qctx)
	rows, err := store.QueryRead(qctx, reader, `SELECT key, title, original_title, english_title FROM catalog_titles`+c.indexedBy("catalog_titles_show")+` WHERE show_key=? AND type='episode' LIMIT ?`, show, maxTitles+1)
	if err != nil {
		return nil, err
	}
	titles := make(map[core.RatingKey][]string)
	var epKeys []core.RatingKey
	count := 0
	overflow := false
	for rows.Next() {
		var key core.RatingKey
		var title, orig, eng string
		if err := rows.Scan(&key, &title, &orig, &eng); err != nil {
			rows.Close()
			return nil, err
		}
		epKeys = append(epKeys, key)
		for _, candidate := range [3]string{title, orig, eng} {
			if candidate == "" {
				continue
			}
			if count >= maxTitles {
				overflow = true
				break
			}
			titles[key] = append(titles[key], candidate)
			count++
		}
		if overflow {
			break
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if overflow || len(epKeys) > maxTitles {
		return nil, nil
	}
	if len(epKeys) > 0 {
		keyFilter, keyArgs := ratingKeyMembership(c.db, "key", false, epKeys)
		if store.DialectOf(c.db) != store.Postgres && len(epKeys) > 1 {
			keyFilter = "key IN (SELECT value FROM json_each(?))"
			keyArgs = []any{ratingKeyJSON(epKeys)}
		}
		altRows, err := store.QueryRead(qctx, reader, `SELECT key, title FROM catalog_alt_titles WHERE `+keyFilter+` AND title<>'' LIMIT ?`, append(keyArgs, maxTitles-count+1)...)
		if err != nil {
			return nil, err
		}
		for altRows.Next() {
			var key core.RatingKey
			var title string
			if err := altRows.Scan(&key, &title); err != nil {
				altRows.Close()
				return nil, err
			}
			if count >= maxTitles {
				overflow = true
				break
			}
			titles[key] = append(titles[key], title)
			count++
		}
		err = altRows.Err()
		altRows.Close()
		if err != nil {
			return nil, err
		}
		if overflow {
			return nil, nil
		}
	}
	if c.hasEpisodeLayouts.Load() {
		ordRows, err := store.QueryRead(qctx, reader, `SELECT episode_key, title FROM catalog_order_episodes WHERE show_key=? AND title<>'' LIMIT ?`, show, maxTitles-count+1)
		if err != nil {
			return nil, err
		}
		for ordRows.Next() {
			var key core.RatingKey
			var title string
			if err := ordRows.Scan(&key, &title); err != nil {
				ordRows.Close()
				return nil, err
			}
			if count >= maxTitles {
				overflow = true
				break
			}
			titles[key] = append(titles[key], title)
			count++
		}
		err = ordRows.Err()
		ordRows.Close()
		if err != nil {
			return nil, err
		}
		if overflow {
			return nil, nil
		}
	}
	if c.episodeTitles != nil && c.writeGen.Load() == gen {
		c.cacheMu.Lock()
		c.episodeTitles.Add(episodeTitlesCacheKey{show: show, gen: gen}, titles)
		c.cacheMu.Unlock()
	}
	return titles, nil
}
