package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// readVisibilityRows returns one row per requested title with just the
// required policy facts. This keeps repeated title keys and fact tags out of
// the driver result and permits an indexed lookup for each selected facet.
type requestVisibilityRows struct {
	mu    sync.Mutex
	byKey map[core.RatingKey]core.Title
}

func (c *Catalog) readVisibilityRows(ctx context.Context, args []any, facts core.TitleFacts) ([]core.Title, error) {
	cache := core.SearchMemoFrom(ctx)
	if len(args) == 0 || cache == nil {
		return c.readVisibilityRowFacts(ctx, args, facts, facts != 0, false)
	}
	// Share raw projections, including misses, without sharing policy
	// decisions. Different fact sets and catalogue snapshots stay separate.
	keys := make([]core.RatingKey, len(args))
	for n, arg := range args {
		key, ok := arg.(int64)
		if !ok {
			return c.readVisibilityRowFacts(ctx, args, facts, facts != 0, false)
		}
		keys[n] = core.RatingKey(key)
	}
	id := fmt.Sprintf("catalog:visibility-rows:%p:%p:%d:%d", c, c.metadataReader(ctx), c.writeGen.Load(), facts)
	memo := cache.LoadOrStore(id, &requestVisibilityRows{byKey: make(map[core.RatingKey]core.Title)}).(*requestVisibilityRows)
	memo.mu.Lock()
	defer memo.mu.Unlock()
	var missing []any
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		if _, found := memo.byKey[key]; !found && !seen[key] {
			missing = append(missing, int64(key))
		}
		seen[key] = true
	}
	if len(missing) > 0 {
		rows, err := c.readVisibilityRowFacts(ctx, missing, facts, facts != 0, false)
		if err != nil {
			return nil, err
		}
		for _, value := range missing {
			memo.byKey[core.RatingKey(value.(int64))] = core.Title{}
		}
		for _, row := range rows {
			memo.byKey[row.Key] = row
		}
	}
	out := make([]core.Title, 0, len(seen))
	for _, key := range keys {
		if !seen[key] {
			continue
		}
		delete(seen, key)
		if row := memo.byKey[key]; row.Key != 0 {
			out = append(out, cloneTitle(row))
		}
	}
	return out, nil
}

func (c *Catalog) readVisibilityRowFacts(ctx context.Context, args []any, facts core.TitleFacts, episodeAir, parentPolicy bool) ([]core.Title, error) {
	return c.readVisibilityRowsWithParents(ctx, args, facts, episodeAir, parentPolicy, false)
}

func (c *Catalog) readVisibilityRowsWithParents(ctx context.Context, args []any, facts core.TitleFacts, episodeAir, parentPolicy, includeParents bool) ([]core.Title, error) {
	columns := []string{qualifiedTitleCols("t")}
	fields := [...]struct {
		fact          core.TitleFacts
		table, column string
	}{
		{core.FactGenres, "catalog_genres", "genre"},
		{core.FactStudios, "catalog_studios", "studio"},
		{core.FactCountries, "catalog_countries", "country"},
		{core.FactKeywords, "catalog_keywords", "keyword"},
	}
	for _, field := range fields {
		if facts&field.fact != 0 {
			columns = append(columns, textFactList(c.db, field.table, field.column, "t.key"))
		}
	}
	joins := ""
	if episodeAir {
		joins += ` LEFT JOIN catalog_episode_provider_air p ON p.key=t.key
			LEFT JOIN catalog_episode_release e ON e.key=t.key`
		columns = append(columns, `CASE WHEN t.type='episode'
			THEN COALESCE(p.air_ts,CASE WHEN e.earliest_ts=t.released_ts THEN 0 ELSE t.released_ts END)
			ELSE 0 END`)
	}
	if facts&core.FactHomeRelease != 0 {
		joins += " LEFT JOIN catalog_home_release h ON h.key=t.key"
		columns = append(columns, "COALESCE(h.checked,0)", "COALESCE(h.earliest_ts,0)", "COALESCE(h.fallback_admitted,0)")
	}
	// Playlist membership needs inherited policy, but only the rendered page
	// needs a separate lookup for full series identity and episode numbering.
	if parentPolicy {
		joins += " LEFT JOIN catalog_titles show ON show.key=t.show_key AND t.type IN ('season','episode')"
		columns = append(columns, "COALESCE(show.title,'')", "COALESCE(show.content_rating,'')",
			"COALESCE(show.enforcement_rating,'')", "COALESCE(show.certifications,'')",
			textFactList(c.db, "catalog_keywords", "keyword", "show.key"))
	}
	_, args = c.jsonHydrationKeys(args)
	cols := strings.Join(columns, ",")
	query := keyedTitleRows(c.db, cols, joins, "")
	if includeParents {
		// Discover and read only the parent rows of the requested children.
		// Both probes stay keyed even when the catalogue grows.
		parentProbe := "SELECT t.show_key FROM wanted w CROSS JOIN catalog_titles t ON t.key=w.key WHERE t.show_key<>0"
		read := "SELECT " + cols + " FROM expanded CROSS JOIN catalog_titles t ON t.key=expanded.key" + joins
		if store.DialectOf(c.db) == store.Postgres {
			parentProbe = "SELECT p.show_key FROM wanted w CROSS JOIN LATERAL (SELECT t.show_key FROM catalog_titles t WHERE t.key=w.key AND t.show_key<>0 OFFSET 0) p"
			read = "SELECT hit.* FROM expanded CROSS JOIN LATERAL (SELECT " + cols + " FROM catalog_titles t" + joins + " WHERE t.key=expanded.key OFFSET 0) hit"
		}
		query = "WITH wanted(key) AS (" + jsonIntegerRows(c.db) + "), expanded(key) AS (SELECT key FROM wanted UNION " + parentProbe + ") " + read
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	for rows.Next() {
		var raw [len(fields)]string
		var air, checked, earliest, admitted int64
		dest := make([]any, 0, len(fields)+4)
		for i, field := range fields {
			if facts&field.fact != 0 {
				dest = append(dest, &raw[i])
			}
		}
		if episodeAir {
			dest = append(dest, &air)
		}
		if facts&core.FactHomeRelease != 0 {
			dest = append(dest, &checked, &earliest, &admitted)
		}
		var show showPolicy
		var certificates, showKeywords string
		if parentPolicy {
			dest = append(dest, &show.title, &show.contentRating, &show.enforcementRating, &certificates, &showKeywords)
		}
		st, err := scanTitle(extraScan{rows, dest})
		if err != nil {
			return nil, err
		}
		t := &st.t
		for i, field := range []*[]string{&t.Genres, &t.Studios, &t.Countries, &t.Keywords} {
			if raw[i] == "" || raw[i] == "[]" {
				continue
			}
			if err := json.Unmarshal([]byte(raw[i]), field); err != nil {
				return nil, err
			}
			if i == 0 || i == 3 {
				*field = uniqueStrings(*field)
			}
			sort.Strings(*field)
		}
		if t.Type == core.TypeEpisode && episodeAir {
			t.EpisodeAirDate = time.Time{}
			if air != 0 {
				t.EpisodeAirDate = time.Unix(air, 0).UTC()
			}
		}
		t.HomeReleaseChecked, t.HomeReleaseFallbackAdmitted = checked != 0, admitted != 0
		if earliest != 0 {
			t.HomeReleased = time.Unix(earliest, 0).UTC()
		}
		if parentPolicy && t.ShowKey != 0 && (t.Type == core.TypeEpisode || t.Type == core.TypeSeason) {
			show.certifications = decodeCertifications(certificates)
			if showKeywords != "[]" {
				if err := json.Unmarshal([]byte(showKeywords), &show.keywords); err != nil {
					return nil, err
				}
				sort.Strings(show.keywords)
			}
			show.apply(t)
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func textFactList(db *sql.DB, table, column, key string) string {
	aggregate := "json_group_array(" + column + ")"
	if store.DialectOf(db) == store.Postgres {
		aggregate = "CAST(json_agg(" + column + ") AS TEXT)"
	}
	// The two engines differ on an aggregate over zero rows.
	return "COALESCE((SELECT " + aggregate + " FROM " + table + " WHERE " + table + ".key=" + key + "), '[]')"
}
