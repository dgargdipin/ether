package state

import (
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "state_history_projection"
	store.RegisterAfter(component, "state", "catalog_identity_ancestry")
	const newEvent = "SELECT new.id AS history_id,new.rating_key,new.user_id,new.viewed_at"
	project := `INSERT INTO state_history_events ` + historyEventProjection(newEvent) + ";"
	kind := store.RatingKeyKindSQL("new.rating_key")
	rollup := `
 INSERT INTO state_lifetime_events VALUES(new.history_id,new.rating_key,new.user_id,new.viewed_at)
 ON CONFLICT(history_id,rating_key) DO NOTHING;
 INSERT INTO state_history_rank
 SELECT new.rating_key,user_id,` + kind + `,1,1,new.viewed_at,new.viewed_at
 FROM (SELECT new.user_id AS user_id UNION SELECT 0) viewers WHERE true
 ON CONFLICT(rating_key,user_id) DO UPDATE SET history_views=state_history_rank.history_views+1,lifetime_views=state_history_rank.lifetime_views+1,
 last_history=MAXIMUM(state_history_rank.last_history,new.viewed_at),last_lifetime=MAXIMUM(state_history_rank.last_lifetime,new.viewed_at);
`

	backfill := ""
	for _, table := range []string{"state_history_events", "state_lifetime_events"} {
		// The old triggers wrote only the leaf for allocated episodes. Use
		// the surviving event in each table independently to retain lifetime
		// plays whose removable history was already cleared.
		source := fmt.Sprintf("SELECT * FROM %s WHERE rating_key>%d AND rating_key<%d",
			table, core.AllocatedEpisodeBase, core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq)
		backfill += "INSERT INTO " + table + " " + historyEventProjection(source) +
			" ON CONFLICT(history_id,rating_key) DO NOTHING;\n"
	}
	backfill += "DELETE FROM state_history_rank;\n" + historyRankInsert("") + ";\n"
	backfill += `CREATE INDEX state_history_events_kind_time ON state_history_events(
 ` + store.RatingKeyKindSQL("rating_key") + `,(viewed_at/1000000000),rating_key,user_id);
CREATE INDEX state_history_events_viewer ON state_history_events(user_id);
CREATE INDEX state_lifetime_events_viewer ON state_lifetime_events(user_id);
`

	store.Register(component, 1, `
DROP TRIGGER state_history_rank_add;
DROP TRIGGER state_history_event_add;
`+backfill+`
CREATE TRIGGER state_history_rank_add AFTER INSERT ON state_history BEGIN
 `+project+`
END;
CREATE TRIGGER state_history_event_add AFTER INSERT ON state_history_events BEGIN
 `+historyMaximum(rollup, "max")+`
END;
`)

	store.RegisterDialect(component, 1, store.Postgres, `
DROP TRIGGER state_history_event_add ON state_history_events;
`+backfill+`
CREATE OR REPLACE FUNCTION state_history_project() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN DELETE FROM state_history_events WHERE history_id=OLD.id; RETURN OLD; END IF;
 `+project+`
 RETURN NEW;
END; $$;
CREATE FUNCTION state_history_event_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 `+historyMaximum(rollup, "greatest")+`
 RETURN NEW;
END; $$;
CREATE TRIGGER state_history_event_add AFTER INSERT ON state_history_events FOR EACH ROW EXECUTE FUNCTION state_history_event_insert();
CREATE TRIGGER state_history_event_remove AFTER DELETE ON state_history_events FOR EACH ROW EXECUTE FUNCTION state_history_event_rollup();
`)
}

func historyMaximum(query, fn string) string {
	return strings.ReplaceAll(query, "MAXIMUM", fn)
}

// historyEventProjection expands a play to its leaf and, for an episode,
// its season and show. Allocated episodes use durable catalogue ancestry.
func historyEventProjection(source string) string {
	return `SELECT history_id,rating_key,user_id,viewed_at FROM (
 SELECT h.history_id,h.user_id,h.viewed_at,CASE level
  WHEN 0 THEN h.rating_key
  WHEN 1 THEN ` + historySeasonKeySQL("h.rating_key", "a.parent_key") + `
  WHEN 2 THEN ` + store.CatalogShowKeySQL("h.rating_key", "NULLIF(a.show_key,0)") + `
 END AS rating_key
 FROM (` + source + `) h
 LEFT JOIN catalog_allocated_child a ON a.key=h.rating_key
 JOIN (SELECT 0 AS level UNION ALL SELECT 1 UNION ALL SELECT 2) levels
  ON level=0 OR ` + store.RatingKeyKindSQL("h.rating_key") + `=4
) projected WHERE rating_key IS NOT NULL`
}

func historySeasonKeySQL(key, allocatedParent string) string {
	return fmt.Sprintf(`CASE
 WHEN %[3]s=3 THEN %[2]s
 WHEN %[1]s/1000000000000000=4 THEN 3000000000000000+((%[1]s%%1000000000000000)/10000000)*10000+((%[1]s%%1000000000000000)/10000)%%1000
 END`, key, allocatedParent, store.RatingKeyKindSQL(allocatedParent))
}

// historyRankInsert rebuilds ranks from the two event sets. The optional
// filter limits both sources to the keys affected by a title rematch.
func historyRankInsert(where string) string {
	kind := store.RatingKeyKindSQL("rating_key")
	return `WITH counts AS (
 SELECT rating_key,user_id,count(*) AS history_views,0 AS lifetime_views,max(viewed_at) AS last_history,0 AS last_lifetime
 FROM state_history_events` + where + ` GROUP BY rating_key,user_id
 UNION ALL
 SELECT rating_key,user_id,0,count(*),0,max(viewed_at)
 FROM state_lifetime_events` + where + ` GROUP BY rating_key,user_id
)
INSERT INTO state_history_rank
SELECT rating_key,user_id,` + kind + `,sum(history_views),sum(lifetime_views),max(last_history),max(last_lifetime)
FROM counts WHERE user_id<>0 GROUP BY rating_key,user_id
UNION ALL
SELECT rating_key,0,` + kind + `,sum(history_views),sum(lifetime_views),max(last_history),max(last_lifetime)
FROM counts GROUP BY rating_key`
}
