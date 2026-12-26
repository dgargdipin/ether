package episodeorder

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// homePositionsBackfill fills episodeorder_positions from the groups a
// server held when it installed the table.
const homePositionsBackfill = "episodeorder_home_positions_backfill"

// homePositionsDerived reads the positions from the groups themselves, by
// whether the database is PostgreSQL.
var homePositionsDerived map[bool]string

const homePositionsDDL = `
CREATE TABLE episodeorder_positions (
 group_id TEXT NOT NULL REFERENCES episodeorder_groups(id) ON DELETE CASCADE,
 aired_season INTEGER NOT NULL, aired_episode INTEGER NOT NULL,
 provider_id BIGINT NOT NULL, subgroup INTEGER NOT NULL, ordinal INTEGER NOT NULL, name TEXT NOT NULL,
 PRIMARY KEY(group_id,aired_season,aired_episode)
);
CREATE INDEX episodeorder_position_order ON episodeorder_positions(group_id,subgroup,ordinal);
CREATE UNIQUE INDEX episodeorder_position_provider ON episodeorder_positions(group_id,provider_id) WHERE provider_id>0;
`

func init() {
	store.RegisterAfter("episodeorder_home_positions", "episodeorder", "catalog")
	sqliteExtract := func(id, body string) string {
		return ` SELECT ` + id + ` AS group_id, CAST(json_extract(e.value,'$.season_number') AS INTEGER) AS aired_season,
 CAST(json_extract(e.value,'$.episode_number') AS INTEGER) AS aired_episode, COALESCE(json_extract(e.value,'$.id'),0) AS provider_id,
 DENSE_RANK() OVER (PARTITION BY ` + id + ` ORDER BY CAST(json_extract(g.value,'$.order') AS INTEGER)) - 1 AS subgroup,
 CAST(json_extract(e.value,'$.order') AS INTEGER) AS ordinal, COALESCE(json_extract(g.value,'$.name'),'') AS name
 FROM json_each(` + body + `,'$.groups') g LEFT JOIN json_each(g.value,'$.episodes') e
 ON json_type(e.value,'$.season_number')='integer' AND json_type(e.value,'$.episode_number')='integer'
 AND json_type(e.value,'$.order')='integer'
 WHERE json_type(g.value,'$.order')='integer'`
	}
	pgExtract := func(id, body string) string {
		return ` SELECT ` + id + `, CAST(e.value->>'season_number' AS INTEGER),CAST(e.value->>'episode_number' AS INTEGER),
 COALESCE(CAST(e.value->>'id' AS BIGINT),0),
 DENSE_RANK() OVER (PARTITION BY ` + id + ` ORDER BY CAST(g.value->>'order' AS INTEGER))-1,
 CAST(e.value->>'order' AS INTEGER),COALESCE(g.value->>'name','')
 FROM json_array_elements(CASE WHEN json_typeof(CAST(` + body + ` AS JSON)->'groups')='array' THEN CAST(` + body + ` AS JSON)->'groups' ELSE CAST('[]' AS JSON) END) g
 LEFT JOIN LATERAL json_array_elements(CASE WHEN json_typeof(g.value->'episodes')='array' THEN g.value->'episodes' ELSE CAST('[]' AS JSON) END) e
 ON e.value->>'season_number' IS NOT NULL AND e.value->>'episode_number' IS NOT NULL AND e.value->>'order' IS NOT NULL
 WHERE g.value->>'order' IS NOT NULL`
	}
	insert := func(query string, pg bool) string {
		const fields = "group_id, aired_season, aired_episode, provider_id, subgroup, ordinal, name"
		source := "(" + query + ") ranked"
		if pg {
			source += "(" + fields + ")"
		}
		return "INSERT INTO episodeorder_positions SELECT " + fields + " FROM " + source +
			" WHERE aired_episode IS NOT NULL ORDER BY group_id,subgroup,ordinal ON CONFLICT DO NOTHING;"
	}
	// The positions of the groups already saved are filled after the server
	// listens, a range of groups at a time; HomeSuccessors reads them from
	// the groups until then (homePositions).
	const groups = "(SELECT id,body FROM episodeorder_groups WHERE $range) src"
	backfill := func(query string, pg bool) string {
		return insert(strings.Replace(query, " FROM ", " FROM "+groups+" CROSS JOIN ", 1), pg)
	}
	homePositionsDerived = map[bool]string{
		false: strings.Replace(sqliteExtract("src.id", "src.body"), " FROM ", " FROM saved_groups src CROSS JOIN ", 1),
		true:  strings.Replace(pgExtract("src.id", "src.body"), " FROM ", " FROM saved_groups src CROSS JOIN ", 1),
	}
	const clear = "DELETE FROM episodeorder_positions WHERE group_id IN (SELECT id FROM episodeorder_groups WHERE $range)"
	pending := store.BackfillPending(homePositionsBackfill)
	store.RegisterRangeBackfill(homePositionsBackfill, "episodeorder_home_positions", 1, "episodeorder_groups", "id", 500,
		[]string{clear, backfill(sqliteExtract("src.id", "src.body"), false)},
		// The range's groups are held still while the chunk fills them: a
		// save already made commits first (each statement reads afresh),
		// and one made after waits and refills its group. A group added
		// meanwhile is filled by its own trigger, and the chunk's rows for
		// one that commits between the two statements are the same rows
		// (ON CONFLICT DO NOTHING).
		[]string{"SELECT 1 FROM episodeorder_groups WHERE $range ORDER BY id FOR SHARE", clear, backfill(pgExtract("src.id", "src.body"), true)})
	sqliteBody := insert(sqliteExtract("NEW.id", "NEW.body"), false)
	store.RegisterDialect("episodeorder_home_positions", 1, store.SQLite, homePositionsDDL+pending+
		`CREATE TRIGGER episodeorder_positions_insert AFTER INSERT ON episodeorder_groups BEGIN `+sqliteBody+` END;
CREATE TRIGGER episodeorder_positions_update AFTER UPDATE OF body ON episodeorder_groups WHEN OLD.body<>NEW.body BEGIN
 DELETE FROM episodeorder_positions WHERE group_id=NEW.id; `+sqliteBody+` END;`)
	pgBody := insert(pgExtract("NEW.id", "NEW.body"), true)
	store.RegisterDialect("episodeorder_home_positions", 1, store.Postgres, homePositionsDDL+pending+
		`CREATE FUNCTION rebuild_episodeorder_positions() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 DELETE FROM episodeorder_positions WHERE group_id=NEW.id; `+pgBody+`
 RETURN NEW;
END; $$;
CREATE TRIGGER episodeorder_positions_update AFTER INSERT OR UPDATE OF body ON episodeorder_groups
 FOR EACH ROW EXECUTE FUNCTION rebuild_episodeorder_positions();`)

}

// HomeSuccessors seeks past the anchor in the stored saved group. Unmapped
// episodes form the canonical remainder, exactly as in the detail order.
func (s *Service) HomeSuccessors(ctx context.Context, viewer *core.User, anchors map[core.RatingKey]core.RatingKey) (map[core.RatingKey]*core.Title, error) {
	out := make(map[core.RatingKey]*core.Title)
	if len(anchors) == 0 {
		return out, nil
	}
	requested := make([][2]core.RatingKey, 0, len(anchors))
	for anchor, show := range anchors {
		requested = append(requested, [2]core.RatingKey{anchor, show})
	}
	body, err := json.Marshal(requested)
	if err != nil {
		return nil, err
	}
	source := `SELECT CAST(json_extract(value,'$[0]') AS INTEGER), CAST(json_extract(value,'$[1]') AS INTEGER) FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
	}
	now := time.Now().Unix()
	finished := fmt.Sprintf(` AND NOT EXISTS (SELECT 1 FROM state_watch w
 WHERE w.user_id=a.viewer AND w.rating_key=t.key AND
 (w.view_count>0 OR (w.duration_ns>0 AND w.view_offset_ns>=%[1]g*w.duration_ns))
 AND NOT (w.view_offset_ns>0 AND (w.duration_ns<=0 OR w.view_offset_ns<%[1]g*w.duration_ns))
 LIMIT 1 OFFSET 0)`, core.WatchedThreshold)
	args := []any{string(body), userID(viewer), now}
	var sourceArgs []any
	if source, ok := s.catalog.(interface {
		HomeEpisodeSourcePredicate(context.Context) (string, []any)
	}); ok {
		if predicate, bind := source.HomeEpisodeSourcePredicate(ctx); predicate != "" {
			finished += " AND (" + predicate + ")"
			sourceArgs = bind
		}
	}
	args = append(args, sourceArgs...)
	args = append(args, now)
	args = append(args, sourceArgs...)
	// Until the Continue projection is filled after an upgrade, read its
	// rows from the history (state.ContinueTables).
	positions := ""
	if ready, err := store.Applied(ctx, s.db, homePositionsBackfill, 1); err != nil {
		return nil, err
	} else if !ready {
		// Decode only the effective saved groups for these anchors. Keep
		// the first of each episode as the stored table's keys would.
		const fields = "group_id,aired_season,aired_episode,provider_id,subgroup,ordinal,name"
		derived := "(" + homePositionsDerived[false] + ") derived"
		if store.DialectOf(s.db) == store.Postgres {
			derived = "(" + homePositionsDerived[true] + ") derived(" + fields + ")"
		}
		positions = `saved_groups AS MATERIALIZED (
 SELECT g.id,g.body FROM (SELECT DISTINCT group_id FROM prefs) chosen
 JOIN episodeorder_groups g ON g.id=chosen.group_id
),
episodeorder_positions(` + fields + `) AS (
SELECT ` + fields + ` FROM (SELECT ` + fields + `,
 ROW_NUMBER() OVER (PARTITION BY group_id,aired_season,aired_episode ORDER BY subgroup,ordinal) AS by_number,
 ROW_NUMBER() OVER (PARTITION BY group_id,CASE WHEN provider_id>0 THEN provider_id END ORDER BY subgroup,ordinal) AS by_id
 FROM ` + derived + `
 WHERE aired_episode IS NOT NULL) numbered
 WHERE by_number=1 AND (provider_id<=0 OR by_id=1)),
`
	}
	query, err := state.ContinueTables(ctx, s.db, `
WITH requested(anchor_key,show_key) AS (`+source+`), viewer(id) AS (SELECT CAST(? AS BIGINT)),
prefs AS (
 SELECT r.anchor_key,r.show_key,v.id AS viewer,
 COALESCE(u.group_id,o.group_id,'') AS group_id,COALESCE(u.specials,o.specials,'last') AS specials
 FROM requested r CROSS JOIN viewer v
 LEFT JOIN episodeorder_preferences u ON u.show_key=r.show_key AND u.user_id=v.id
 LEFT JOIN episodeorder_preferences o ON o.show_key=r.show_key AND o.user_id=0
),
`+positions+`
anchors AS (
 SELECT r.anchor_key,r.show_key,COALESCE(regular.season,t.season) AS season,COALESCE(regular.episode,t.episode) AS episode,
 r.viewer,r.group_id,
 COALESCE(by_id.subgroup,by_number.subgroup) AS subgroup,COALESCE(by_id.ordinal,by_number.ordinal) AS ordinal
 FROM prefs r JOIN catalog_titles t ON t.key=r.anchor_key
 LEFT JOIN catalog_titles regular ON regular.key=CASE WHEN t.season=0 AND (r.specials='hidden'
  OR (NOT EXISTS (SELECT 1 FROM episodeorder_positions mapped WHERE mapped.group_id=r.group_id
    AND mapped.provider_id=t.tmdb_id AND mapped.provider_id>0 LIMIT 1 OFFSET 0)
   AND NOT EXISTS (SELECT 1 FROM episodeorder_positions mapped WHERE mapped.group_id=r.group_id
    AND mapped.aired_season=t.season AND mapped.aired_episode=t.episode
    AND (mapped.provider_id=0 OR t.tmdb_id=0) LIMIT 1 OFFSET 0))) THEN (
   SELECT completed.key FROM state_continue_watch_candidates w JOIN catalog_titles completed ON completed.key=w.rating_key
   WHERE w.user_id=r.viewer AND w.series=r.show_key AND completed.season>0 AND completed.episode>0
   ORDER BY w.stamp DESC,w.source_id DESC LIMIT 1) END
 LEFT JOIN episodeorder_positions by_id ON by_id.group_id=r.group_id AND by_id.provider_id=COALESCE(regular.tmdb_id,t.tmdb_id) AND by_id.provider_id>0
 LEFT JOIN episodeorder_positions by_number ON by_number.group_id=r.group_id
  AND by_number.aired_season=COALESCE(regular.season,t.season) AND by_number.aired_episode=COALESCE(regular.episode,t.episode)
  AND (by_number.provider_id=0 OR COALESCE(regular.tmdb_id,t.tmdb_id)=0 OR by_number.provider_id=COALESCE(regular.tmdb_id,t.tmdb_id))
)
SELECT a.anchor_key,COALESCE(
 (SELECT t.key FROM episodeorder_positions p JOIN catalog_titles t ON t.key=COALESCE(
    (SELECT by_id.key FROM catalog_titles by_id WHERE by_id.show_key=a.show_key AND by_id.type='episode'
     AND by_id.tmdb_id=p.provider_id AND by_id.tmdb_id>0 LIMIT 1),
    (SELECT canonical.key FROM catalog_titles canonical WHERE canonical.show_key=a.show_key AND canonical.type='episode'
     AND canonical.season=p.aired_season AND canonical.episode=p.aired_episode
     AND (canonical.tmdb_id=0 OR p.provider_id=0 OR canonical.tmdb_id=p.provider_id) LIMIT 1))
  WHERE p.group_id=a.group_id AND (p.subgroup,p.ordinal)>(COALESCE(a.subgroup,-1),COALESCE(a.ordinal,-1))
   AND (a.subgroup IS NOT NULL OR a.season=0)
   AND t.season>0 AND t.episode>0 AND t.adult=0 AND t.release_known=1 AND t.released_ts<=?`+finished+`
  ORDER BY p.subgroup,p.ordinal LIMIT 1),
 (SELECT t.key FROM catalog_titles t WHERE t.show_key=a.show_key AND t.type='episode'
   AND t.season>0 AND t.episode>0 AND t.adult=0 AND t.release_known=1 AND t.released_ts<=?`+finished+`
   AND (t.season,t.episode)>(CASE WHEN a.subgroup IS NULL AND a.season>0 THEN a.season ELSE 0 END,
    CASE WHEN a.subgroup IS NULL AND a.season>0 THEN a.episode ELSE 0 END)
   AND NOT EXISTS(SELECT 1 FROM episodeorder_positions p WHERE p.group_id=a.group_id
     AND p.provider_id=t.tmdb_id AND p.provider_id>0 LIMIT 1 OFFSET 0)
   AND NOT EXISTS(SELECT 1 FROM episodeorder_positions p WHERE p.group_id=a.group_id
     AND p.aired_season=t.season AND p.aired_episode=t.episode AND (p.provider_id=0 OR t.tmdb_id=0 OR p.provider_id=t.tmdb_id) LIMIT 1 OFFSET 0)
  ORDER BY t.season,t.episode LIMIT 1),0)
FROM anchors a`)
	if err != nil {
		return nil, err
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]core.RatingKey, 0, len(anchors))
	next := make(map[core.RatingKey]core.RatingKey, len(anchors))
	for rows.Next() {
		var anchor, key core.RatingKey
		if err := rows.Scan(&anchor, &key); err != nil {
			return nil, err
		}
		if key != 0 {
			next[anchor] = key
			keys = append(keys, key)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if len(keys) == 0 {
		return out, nil
	}
	reader, ok := s.catalog.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	})
	if !ok {
		return nil, core.ErrUnsupported
	}
	titles, err := reader.CachedGetMany(ctx, keys)
	if err != nil {
		return nil, err
	}
	for anchor, key := range next {
		if title, ok := titles[key]; ok {
			out[anchor] = &title
		}
	}
	return out, nil
}

// HomeCardOrder returns positions for the displayed episode keys and SQL
// counts for their displayed shows. It never loads a show's episode records.
func (s *Service) HomeCardOrder(ctx context.Context, viewer *core.User, shows, episodes []core.RatingKey) (map[core.RatingKey]frontend.HomeEpisodeGroup, error) {
	return s.homeCardOrder(ctx, viewer, shows, episodes, "")
}

func (s *Service) HomeOwnedCardOrder(ctx context.Context, viewer *core.User, shows, episodes []core.RatingKey, source string) (map[core.RatingKey]frontend.HomeEpisodeGroup, error) {
	return s.homeCardOrder(ctx, viewer, shows, episodes, source)
}

func (s *Service) homeCardOrder(ctx context.Context, viewer *core.User, shows, episodes []core.RatingKey, source string) (map[core.RatingKey]frontend.HomeEpisodeGroup, error) {
	out := make(map[core.RatingKey]frontend.HomeEpisodeGroup, len(shows))
	if len(shows) == 0 {
		return out, nil
	}
	dialect := store.DialectOf(s.db)
	showKeys, showArg := store.IntegerKeyRows(dialect, shows)
	itemKeys, itemArg := store.IntegerKeyRows(dialect, episodes)
	now := time.Now().Unix()
	var ownedCTE, ownedWhere string
	args := []any{showArg, itemArg}
	if reader, ok := s.catalog.(interface {
		HomeOwnedEpisodeSource(string, []core.RatingKey) (string, []any)
	}); ok && source != "" {
		query, bind := reader.HomeOwnedEpisodeSource(source, shows)
		if query == "" {
			return nil, core.ErrUnsupported
		}
		ownedCTE = "owned(show_key,aired_season,key) AS (" + query + "),"
		ownedWhere = " WHERE EXISTS (SELECT 1 FROM owned o WHERE o.key=numbered.key AND o.show_key=numbered.show_key)"
		args = append(args, bind...)
	}
	args = append(args, userID(viewer), userID(viewer), now)
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `
WITH requested(show_key) AS (`+showKeys+`), cards(key) AS (`+itemKeys+`),
 `+ownedCTE+`prefs AS (
 SELECT r.show_key,COALESCE(u.group_id,o.group_id,'') AS group_id,COALESCE(u.specials,o.specials,'last') AS specials
 FROM requested r
 LEFT JOIN episodeorder_preferences u ON u.show_key=r.show_key AND u.user_id=?
 LEFT JOIN episodeorder_preferences o ON o.show_key=r.show_key AND o.user_id=0
 ), mapped AS (
 SELECT e.show_key,e.key,e.season AS aired_season,e.episode AS aired_number,
 COALESCE(by_id.subgroup,coordinates.subgroup) AS part,COALESCE(by_id.ordinal,coordinates.ordinal) AS ordinal,
 COALESCE(by_id.name,coordinates.name) AS name, CASE WHEN w.view_count>0 THEN 1 ELSE 0 END AS watched
 FROM prefs p CROSS JOIN catalog_titles e
 LEFT JOIN episodeorder_positions by_id ON by_id.group_id=p.group_id AND by_id.provider_id=e.tmdb_id AND by_id.provider_id>0
 LEFT JOIN episodeorder_positions coordinates ON coordinates.group_id=p.group_id AND coordinates.aired_season=e.season
   AND coordinates.aired_episode=e.episode AND (coordinates.provider_id=0 OR e.tmdb_id=0 OR coordinates.provider_id=e.tmdb_id)
 LEFT JOIN state_watch w ON w.user_id=? AND w.rating_key=e.key
 WHERE e.show_key=p.show_key AND e.type='episode' AND e.adult=0
  AND e.release_known=1 AND e.released_ts<=? AND (e.season>0 OR p.specials<>'hidden')
 ), numbered AS (
 SELECT *,CASE WHEN part IS NOT NULL THEN 9000+part WHEN aired_season=0 THEN 0 ELSE 9999 END AS season
 FROM mapped
 ), positions AS (
 SELECT *,ROW_NUMBER() OVER (PARTITION BY show_key,season ORDER BY ordinal,aired_season,aired_number,key) AS position
 FROM numbered
 )
 SELECT show_key,CAST(0 AS BIGINT),season,CAST(0 AS BIGINT),'',COUNT(*),SUM(watched)
 FROM numbered`+ownedWhere+` GROUP BY show_key,season
 UNION ALL
 SELECT p.show_key,p.key,p.season,CASE WHEN p.season=0 THEN p.aired_number ELSE p.position END,
 COALESCE(p.name,CASE WHEN p.season=0 THEN 'Specials' ELSE 'Other episodes' END),0,0
 FROM positions p JOIN cards c ON c.key=p.key`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var show, key core.RatingKey
		var season, number, aired, watched int
		var name string
		if err := rows.Scan(&show, &key, &season, &number, &name, &aired, &watched); err != nil {
			return nil, err
		}
		group := out[show]
		if group.Counts == nil {
			group.Counts = make(map[int]core.EpisodeTally)
			group.Positions = make(map[core.RatingKey]frontend.HomeEpisodePosition)
		}
		if key == 0 {
			group.Counts[season] = core.EpisodeTally{Aired: aired, Played: watched}
		} else {
			group.Positions[key] = frontend.HomeEpisodePosition{Season: season, Episode: number, Name: name}
		}
		out[show] = group
	}
	return out, rows.Err()
}
