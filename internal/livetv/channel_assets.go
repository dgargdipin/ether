package livetv

import "github.com/braedonsaunders/ether/internal/store"

// Keep the reverse index current even for channel writes outside SaveChannel
// (guide import, bulk edits, backups and provider refresh).
func init() {
	const schema = `CREATE TABLE livetv_channel_assets(
		channel_id TEXT NOT NULL REFERENCES livetv_channels(id) ON DELETE CASCADE,
		digest TEXT NOT NULL, PRIMARY KEY(channel_id,digest));
		CREATE INDEX livetv_channel_assets_digest ON livetv_channel_assets(digest,channel_id);`
	const backfill = `INSERT INTO livetv_channel_assets(channel_id,digest)
		SELECT c.id, refs.digest FROM livetv_channels c JOIN livetv_channel_asset_refs refs ON refs.id=c.id;`
	const sqlite = `CREATE VIEW livetv_channel_asset_refs AS
		SELECT c.id, a.value AS digest FROM livetv_channels c, json_each(c.data,'$.look.momentAssets') a WHERE a.type='text' AND length(a.value)=64
		UNION
		SELECT c.id, a.value FROM livetv_channels c, json_each(c.data,'$.pins') p, json_each(p.value,'$.breaks.momentAssets') a WHERE p.type='object' AND a.type='text' AND length(a.value)=64
		UNION
		SELECT c.id, substr(a.value,-64) FROM livetv_channels c, json_each(c.data) a WHERE a.key IN ('logo','providerLogo')
			AND a.type='text' AND (length(a.value)=64 OR (length(a.value)=88 AND substr(a.value,1,24)='/ether/api/onair/assets/'));`
	const sync = `INSERT INTO livetv_channel_assets(channel_id,digest)
		SELECT id,digest FROM livetv_channel_asset_refs WHERE id=NEW.id;`
	store.Register("livetv", 37, schema+sqlite+backfill+`
		CREATE TRIGGER livetv_channel_assets_insert AFTER INSERT ON livetv_channels BEGIN `+sync+` END;
		CREATE TRIGGER livetv_channel_assets_update AFTER UPDATE OF data ON livetv_channels BEGIN
			DELETE FROM livetv_channel_assets WHERE channel_id=OLD.id;`+sync+` END;`)
	store.RegisterDialect("livetv", 37, store.Postgres, schema+`
		CREATE VIEW livetv_channel_asset_refs AS
			SELECT c.id, a.value #>> '{}' AS digest FROM livetv_channels c,
				jsonb_path_query(c.data::jsonb,'$.look.momentAssets.*') a(value)
			WHERE jsonb_typeof(a.value)='string' AND length(a.value #>> '{}')=64
			UNION
			SELECT c.id, a.value #>> '{}' FROM livetv_channels c,
				jsonb_path_query(c.data::jsonb,'$.pins[*].breaks.momentAssets.*') a(value)
			WHERE jsonb_typeof(a.value)='string' AND length(a.value #>> '{}')=64
			UNION
			SELECT c.id, right(a.value,64) FROM livetv_channels c,
				jsonb_each_text(c.data::jsonb) a WHERE a.key IN ('logo','providerLogo')
				AND (length(a.value)=64 OR (length(a.value)=88 AND left(a.value,24)='/ether/api/onair/assets/'));`+
		backfill+`CREATE FUNCTION livetv_sync_channel_assets() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				DELETE FROM livetv_channel_assets WHERE channel_id=NEW.id;
				`+sync+`
				RETURN NULL;
			END $$;
			CREATE TRIGGER livetv_channel_assets_sync AFTER INSERT OR UPDATE OF data ON livetv_channels
			FOR EACH ROW EXECUTE FUNCTION livetv_sync_channel_assets();`)
}
