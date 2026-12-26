package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Track the series affected by catalogue writes, including imports and writes
// on another node. Unrelated title updates never invalidate episode counts.
func init() {
	const table = `CREATE TABLE catalog_step_aside_versions (show_key BIGINT PRIMARY KEY, version BIGINT NOT NULL);`
	bump := func(key string) string {
		return `INSERT INTO catalog_step_aside_versions(show_key,version) SELECT ` + key + `,1 WHERE (` + key + `)>0
 ON CONFLICT(show_key) DO UPDATE SET version=catalog_step_aside_versions.version+1;`
	}
	var sqlite, postgres strings.Builder
	sqlite.WriteString(table)
	postgres.WriteString(table)
	for _, spec := range []struct{ table, key, columns string }{
		{"catalog_titles", "(CASE WHEN row.type='show' THEN row.key WHEN row.type IN ('season','episode') THEN row.show_key ELSE 0 END)", "key,type,show_key,season,episode,released_ts,release_known,adult,child_count,manual_type"},
		{"catalog_episode_order", "row.show_key", "show_key,provider,order_kind"},
		{"catalog_order_episodes", "row.show_key", "show_key,provider,order_kind,episode_key,season,episode,air_date"},
		{"catalog_order_seasons", "row.show_key", "show_key,provider,order_kind,season,season_key"},
		{"catalog_title_overrides", "(SELECT show_key FROM catalog_titles WHERE key=row.key AND row.field='releaseDate')", "key,field"},
	} {
		name := spec.table + "_step_aside"
		oldKey := strings.ReplaceAll(spec.key, "row.", "OLD.")
		newKey := strings.ReplaceAll(spec.key, "row.", "NEW.")
		var differences []string
		for col := range strings.SplitSeq(spec.columns, ",") {
			differences = append(differences, "OLD."+col+" IS DISTINCT FROM NEW."+col)
		}
		changed := strings.Join(differences, " OR ")
		for _, event := range []struct{ name, action, when, body string }{
			{"insert", "INSERT", "", bump(newKey)},
			{"delete", "DELETE", "", bump(oldKey)},
			{"update", "UPDATE OF " + spec.columns, " WHEN " + changed, bump(oldKey) + bump(newKey)},
		} {
			sqlite.WriteString("CREATE TRIGGER " + name + "_" + event.name + " AFTER " + event.action + " ON " + spec.table + event.when + " BEGIN " + event.body + " END;\n")
		}
		postgres.WriteString("CREATE FUNCTION " + name + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
			"IF TG_OP = 'UPDATE' AND NOT (" + changed + ") THEN RETURN NULL; END IF; " +
			"IF TG_OP <> 'INSERT' THEN " + bump(oldKey) + " END IF; " +
			"IF TG_OP <> 'DELETE' THEN " + bump(newKey) + " END IF; RETURN NULL; END; $$;\n" +
			"CREATE TRIGGER " + name + " AFTER INSERT OR DELETE OR UPDATE OF " + spec.columns + " ON " + spec.table +
			" FOR EACH ROW EXECUTE FUNCTION " + name + "();\n")

	}
	store.RegisterAfter("catalog_step_aside", "catalog")
	store.Register("catalog_step_aside", 1, sqlite.String())
	store.RegisterDialect("catalog_step_aside", 1, store.Postgres, postgres.String())
	// Initial episode chunks and the final detail flag can commit separately.
	// Invalidate the schedule even when publication leaves the counts unchanged.
	detailChanged := "OLD.detail IS DISTINCT FROM NEW.detail AND NEW.type='season'"
	store.Register("catalog_step_aside", 2,
		"CREATE TRIGGER catalog_season_detail_step_aside AFTER UPDATE OF detail ON catalog_titles WHEN "+
			detailChanged+" BEGIN "+bump("NEW.show_key")+" END;")
	store.RegisterDialect("catalog_step_aside", 2, store.Postgres,
		"CREATE FUNCTION catalog_season_detail_step_aside() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN "+
			bump("NEW.show_key")+" RETURN NULL; END; $$;"+
			"CREATE TRIGGER catalog_season_detail_step_aside AFTER UPDATE OF detail ON catalog_titles "+
			"FOR EACH ROW WHEN ("+detailChanged+") EXECUTE FUNCTION catalog_season_detail_step_aside();")
}

func (c *Catalog) StepAsideEpisodeVersions(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey]uint64, error) {
	out := make(map[core.RatingKey]uint64, len(shows))
	for part := range store.Chunks(shows, 200) {
		args := make([]any, len(part))
		for i, show := range part {
			args[i] = show
		}
		rows, err := c.db.QueryContext(ctx, "SELECT show_key,version FROM catalog_step_aside_versions WHERE show_key IN ("+placeholders(len(args))+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			var version uint64
			if err := rows.Scan(&key, &version); err != nil {
				rows.Close()
				return nil, err
			}
			out[key] = version
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
