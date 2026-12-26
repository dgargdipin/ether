package networkindex

import "strings"

func postgresMemberTriggers() string {
	const keyLookup = "PERFORM 1 FROM catalog_titles WHERE key="
	// Compare the values the projection actually stores. A change of
	// release_epoch alone only matters if it changes browse eligibility.
	const structuralChange = "(OLD.key IS DISTINCT FROM NEW.key OR OLD.type IS DISTINCT FROM NEW.type OR " +
		"OLD.adult IS DISTINCT FROM NEW.adult OR OLD.content_rating_rank IS DISTINCT FROM NEW.content_rating_rank OR " +
		"(OLD.manual_type='') IS DISTINCT FROM (NEW.manual_type='') OR " +
		"GREATEST(OLD.manual_library,0) IS DISTINCT FROM GREATEST(NEW.manual_library,0) OR " +
		"(OLD.browsable=1 AND OLD.release_known=1) IS DISTINCT FROM (NEW.browsable=1 AND NEW.release_known=1))"
	deltaTriggers := func(table, columns, remove, insert string) string {
		trigger := "a_network_" + table
		function := "network_delta_" + table
		var changed []string
		for _, col := range strings.Split(columns, ",") {
			changed = append(changed, "OLD."+col+" IS DISTINCT FROM NEW."+col)
		}
		return "CREATE FUNCTION " + function + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
			"IF TG_OP<>'INSERT' THEN " + keyLookup + "OLD.key FOR NO KEY UPDATE; " + remove + " END IF;" +
			"IF TG_OP<>'DELETE' THEN " + keyLookup + "NEW.key FOR NO KEY UPDATE; " + insert + " END IF;" +
			"RETURN NULL; END $$;" +
			"CREATE OR REPLACE TRIGGER " + trigger + " AFTER INSERT OR DELETE ON " + table + " FOR EACH ROW EXECUTE FUNCTION " + function + "();" +
			"CREATE OR REPLACE TRIGGER " + trigger + "_update AFTER UPDATE OF " + columns + " ON " + table +
			" FOR EACH ROW WHEN (" + strings.Join(changed, " OR ") + ") EXECUTE FUNCTION " + function + "();"
	}
	// Accumulate each statement's changes by bucket. A bulk delete, and an
	// INSERT selecting every scope of a studio, each touch a bucket once.
	const dimensions = "scope,studio,eligible,rating_rank"
	countTrigger := func(event, transition, delta, cleanup string) string {
		name := "network_count_" + event
		return "CREATE FUNCTION " + name + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
			"INSERT INTO network_index_counts(" + dimensions + ",titles) SELECT " + dimensions + "," + delta +
			" FROM changed GROUP BY " + dimensions + " ORDER BY " + dimensions +
			" ON CONFLICT(" + dimensions + ") DO UPDATE SET titles=network_index_counts.titles+excluded.titles;" +
			pgBumpChangedPresence + cleanup + " RETURN NULL; END $$;" +
			"CREATE OR REPLACE TRIGGER " + name + " AFTER " + event + " ON network_index_members REFERENCING " +
			transition + " TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION " + name + "();"
	}
	return countTrigger("insert", "new", "COUNT(*)", "") +
		countTrigger("delete", "old", "-COUNT(*)", "DELETE FROM network_index_counts n USING (SELECT DISTINCT "+dimensions+
			" FROM changed) d WHERE n.scope=d.scope AND n.studio=d.studio AND n.eligible=d.eligible AND n.rating_rank=d.rating_rank AND n.titles=0;") +
		deltaTriggers("catalog_studios", "key,studio", removeStudio(), projection+memberRows("NEW.key", "NEW.studio")+memberIgnore) +
		postgresLinkMemberTriggers() +
		"CREATE FUNCTION network_rank_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE network_index_members" +
		" SET popularity=NEW.popularity,score=NEW.rating WHERE key=NEW.key" +
		" AND (popularity IS DISTINCT FROM NEW.popularity OR score IS DISTINCT FROM NEW.rating); RETURN NULL; END $$;" +
		"CREATE OR REPLACE TRIGGER network_rank_update AFTER UPDATE OF popularity,rating ON catalog_titles FOR EACH ROW" +
		" WHEN (NEW.type='show' AND (OLD.popularity IS DISTINCT FROM NEW.popularity OR OLD.rating IS DISTINCT FROM NEW.rating)) EXECUTE FUNCTION network_rank_update();" +
		"CREATE FUNCTION network_refresh_key(target BIGINT) RETURNS void LANGUAGE plpgsql AS $$ BEGIN " +
		keyLookup + "target FOR NO KEY UPDATE;" +
		"DELETE FROM network_index_members WHERE key=target;" +
		"IF EXISTS(SELECT 1 FROM catalog_studios WHERE key=target AND studio<>'' LIMIT 1) THEN " +
		projection + memberRows("target", "") + "; END IF; END $$;" +
		"CREATE FUNCTION network_refresh_trigger() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
		"IF TG_OP='DELETE' THEN PERFORM network_refresh_key(OLD.key); ELSE PERFORM network_refresh_key(NEW.key); END IF; RETURN NULL; END $$;" +
		"CREATE OR REPLACE TRIGGER a_network_catalog_titles_insert AFTER INSERT ON catalog_titles FOR EACH ROW WHEN (NEW.type='show')" +
		" EXECUTE FUNCTION network_refresh_trigger();" +
		"CREATE OR REPLACE TRIGGER a_network_catalog_titles_delete AFTER DELETE ON catalog_titles FOR EACH ROW WHEN (OLD.type='show')" +
		" EXECUTE FUNCTION network_refresh_trigger();" +
		"CREATE FUNCTION network_refresh_changed_show() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
		"IF " + structuralChange + " THEN " +
		"IF OLD.key<>NEW.key AND OLD.type='show' THEN PERFORM network_refresh_key(OLD.key); END IF;" +
		"PERFORM network_refresh_key(NEW.key); ELSE " +
		"UPDATE network_index_members SET released_ts=NEW.released_ts WHERE key=NEW.key AND released_ts IS DISTINCT FROM NEW.released_ts;" +
		"END IF; RETURN NULL; END $$;" +
		"CREATE OR REPLACE TRIGGER a_network_catalog_titles_update AFTER UPDATE OF " + titleColumns + " ON catalog_titles FOR EACH ROW WHEN (" +
		"(OLD.type='show' OR NEW.type='show') AND (" + structuralChange +
		" OR OLD.released_ts IS DISTINCT FROM NEW.released_ts)) EXECUTE FUNCTION network_refresh_changed_show();"
}

func postgresLinkMemberTriggers() string {
	const table = "network_index_links"
	const lock = "PERFORM 1 FROM catalog_titles WHERE key IN (SELECT key FROM changed) AND type='show' ORDER BY key FOR NO KEY UPDATE;"
	insert := projection + "SELECT DISTINCT c.scope,LOWER(s.studio)," + memberData +
		" FROM changed c JOIN catalog_titles t ON t.key=c.key JOIN catalog_studios s ON s.key=t.key" +
		" WHERE " + networkTitle + " AND s.studio<>''" + memberIgnore
	const remove = "DELETE FROM network_index_members m USING changed c WHERE m.key=c.key AND m.scope=c.scope;"
	const update = "a_network_network_index_links_update"
	return postgresScopeStatement("a_network_network_index_links_insert", "INSERT", table, "NEW", lock+insert) +
		postgresScopeStatement("a_network_network_index_links_delete", "DELETE", table, "OLD", lock+remove) +
		postgresTriggerFunction(update, "PERFORM 1 FROM catalog_titles WHERE key IN (OLD.key,NEW.key) AND type='show' ORDER BY key FOR NO KEY UPDATE;"+removeLink+addLink()) +
		"CREATE OR REPLACE TRIGGER " + update + " AFTER UPDATE OF key,scope ON " + table +
		" FOR EACH ROW WHEN (OLD.key IS DISTINCT FROM NEW.key OR OLD.scope IS DISTINCT FROM NEW.scope)" +
		" EXECUTE FUNCTION " + update + "();"
}
