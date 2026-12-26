package store

import "strings"

// PostgresCacheInvalidationSQL publishes after the statement's transaction
// commits. PostgreSQL folds identical payloads within a transaction. Table
// and topic are migration constants. The cluster listener scopes events to
// the schema it serves.
func PostgresCacheInvalidationSQL(table, topic string, updateColumns ...string) string {
	name := "ether_cache_" + table
	update := "UPDATE"
	if len(updateColumns) > 0 {
		update += " OF " + strings.Join(updateColumns, ",")
	}
	return `
CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	PERFORM pg_notify('ether_cache_invalidation', TG_TABLE_SCHEMA || chr(10) || '` + topic + `');
	RETURN NULL;
END $$;
CREATE TRIGGER ` + name + ` AFTER INSERT OR ` + update + ` OR DELETE OR TRUNCATE ON ` + table + `
	FOR EACH STATEMENT EXECUTE FUNCTION ` + name + `();
`
}
