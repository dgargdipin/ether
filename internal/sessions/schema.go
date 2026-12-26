// Package sessions owns protocol-independent playback sessions.
package sessions

import (
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const embyDevices = "emby_session_device_ids"
	store.RegisterAfter(embyDevices, "sessions", "frontend_compact_ids")
	// Seeding reads every session and device, so it runs after the server
	// listens. A device not reached yet reports no InternalDeviceId.
	store.Register(embyDevices, 1, compactids.SeedPending("emby", "device", embyDevices+"_backfill"))
	compactids.RegisterSeedBackfill(embyDevices+"_backfill", embyDevices, 1, "emby", "device", []compactids.SeedSource{
		{Table: "plex_sessions", Order: "id", Ref: "r.device_id", Where: "r.device_id IS NOT NULL"},
		{Table: "sessions_devices", Order: "viewer_id,protocol,device_id", Ref: "r.device_id", Where: "1=1"},
	})

	store.RegisterAfter("sessions", "plex") // Historical migration identity.
	store.RegisterAfter("plex_playqueue_client", "plex")
	store.Register("plex_playqueue_client", 1, `CREATE INDEX plex_playqueues_client ON plex_playqueues(user_id, (`+sqliteQueueClient+`));`)
	store.RegisterDialect("plex_playqueue_client", 1, store.Postgres, `CREATE INDEX plex_playqueues_client ON plex_playqueues(user_id, (`+postgresQueueClient+`));`)
	store.Register("plex_playqueue_client", 2, `
CREATE TRIGGER plex_playqueue_replace AFTER INSERT ON plex_playqueues
WHEN CASE WHEN json_valid(NEW.data) THEN json_extract(NEW.data,'$.retirePrevious')=1 ELSE 0 END
BEGIN
 DELETE FROM plex_playqueues WHERE user_id=NEW.user_id AND (`+sqliteQueueClient+`)=COALESCE(json_extract(NEW.data,'$.clientID'),'') AND id<>NEW.id;
END;`)
	store.RegisterDialect("plex_playqueue_client", 2, store.Postgres, "")
	// Keep the historical Plex migration unchanged, including play queues.

	store.Register("plex", 2 /* Historical migration identity. */, `
CREATE TABLE plex_sessions (
	id          TEXT    PRIMARY KEY,
	node_id     TEXT    NOT NULL,
	user_id     INTEGER NOT NULL,
	session_key INTEGER NOT NULL,
	data        TEXT    NOT NULL,
	updated_at  INTEGER NOT NULL
);
CREATE INDEX plex_sessions_node ON plex_sessions(node_id);
CREATE TABLE plex_counters (
	name  TEXT    PRIMARY KEY,
	value INTEGER NOT NULL
);
INSERT INTO plex_counters(name, value) VALUES ('session_key', 0);
INSERT INTO plex_counters(name, value) VALUES ('playqueue_item', 0);
CREATE TABLE plex_playqueues (
	id         INTEGER PRIMARY KEY,
	user_id    INTEGER NOT NULL,
	rev        INTEGER NOT NULL,
	data       TEXT    NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX plex_playqueues_user ON plex_playqueues(user_id);
CREATE INDEX plex_playqueues_updated ON plex_playqueues(updated_at);
`)
	// Historical names, protocol-neutral content. Old nodes use the original
	// columns during a rolling upgrade; standalone brokers can create them too.
	store.Register("sessions", 1, `
ALTER TABLE plex_sessions ADD COLUMN protocol TEXT;
ALTER TABLE plex_sessions ADD COLUMN surface TEXT;
ALTER TABLE plex_sessions ADD COLUMN device_id TEXT;
ALTER TABLE plex_sessions ADD COLUMN device_data TEXT;
`)
	store.Register("sessions", 2, `ALTER TABLE plex_sessions ADD COLUMN report_sequence TEXT;`)
	store.Register("sessions", 3, `CREATE TABLE sessions_devices (
		viewer_id BIGINT NOT NULL,
		protocol TEXT NOT NULL,
		device_id TEXT NOT NULL,
		capabilities TEXT NOT NULL,
		updated_at BIGINT NOT NULL,
		PRIMARY KEY (viewer_id, protocol, device_id)
	);`)
	store.Register("sessions", 4, `
ALTER TABLE plex_sessions ADD COLUMN active INTEGER NOT NULL DEFAULT 1;
UPDATE plex_sessions SET active=0
WHERE protocol IS NOT NULL AND protocol<>'plex' AND surface IS NOT NULL AND device_id IS NOT NULL
AND EXISTS (SELECT 1 FROM plex_sessions newer WHERE newer.user_id=plex_sessions.user_id
 AND newer.surface=plex_sessions.surface AND newer.device_id=plex_sessions.device_id
 AND newer.protocol IS NOT NULL AND newer.protocol<>'plex'
 AND (newer.session_key>plex_sessions.session_key OR (newer.session_key=plex_sessions.session_key AND newer.id>plex_sessions.id)));
CREATE UNIQUE INDEX sessions_active_device ON plex_sessions(user_id,surface,device_id)
 WHERE active=1 AND protocol IS NOT NULL AND protocol<>'plex' AND surface IS NOT NULL AND device_id IS NOT NULL;
`)
	store.Register("sessions", 5, `CREATE TABLE sessions_lazy_streams (
		hash TEXT PRIMARY KEY,
		protocol TEXT NOT NULL,
		viewer_id BIGINT NOT NULL,
		grant_reference TEXT NOT NULL,
		request TEXT NOT NULL,
		expires BIGINT NOT NULL
	); CREATE INDEX sessions_lazy_streams_expiry ON sessions_lazy_streams(expires);`)

	store.Register("sessions", 6, `CREATE TABLE sessions_version_handles (
		handle TEXT PRIMARY KEY,
		viewer_id BIGINT NOT NULL,
		surface TEXT NOT NULL,
		device_id TEXT NOT NULL,
		item_id BIGINT NOT NULL,
		release_id TEXT NOT NULL,
		UNIQUE(viewer_id,surface,device_id,item_id,release_id)
	);`)
	store.Register("sessions", 7, `CREATE TABLE sessions_detail_sources (
		handle TEXT PRIMARY KEY,
		viewer_id BIGINT NOT NULL,
		surface TEXT NOT NULL,
		device_id TEXT NOT NULL,
		item_id BIGINT NOT NULL,
		release_id TEXT NOT NULL,
		revision TEXT NOT NULL,
		expires BIGINT NOT NULL,
		UNIQUE(viewer_id,surface,device_id,item_id,revision)
	); CREATE INDEX sessions_detail_sources_expiry ON sessions_detail_sources(expires);`)
	store.Register("sessions", 9, `
CREATE TABLE sessions_delivery_tokens (
	id INTEGER PRIMARY KEY AUTOINCREMENT
);
CREATE TABLE sessions_delivery_authority (
	viewer_id BIGINT NOT NULL,
	item_id BIGINT NOT NULL,
	surface TEXT NOT NULL,
	device_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	generation BIGINT NOT NULL,
	release_id TEXT NOT NULL,
	source_revision TEXT NOT NULL,
	token BIGINT NOT NULL,
	header_digest TEXT NOT NULL,
	PRIMARY KEY (viewer_id, item_id, surface, device_id)
);`)

	// Historical row identity backfill; runtime ownership uses the stored capability.
	store.Register("sessions", 10, `ALTER TABLE plex_sessions ADD COLUMN broker_managed INTEGER NOT NULL DEFAULT 0;
 UPDATE plex_sessions SET broker_managed=1 WHERE protocol IS NOT NULL AND protocol<>'plex';`)

	store.Register("sessions", 11, `
ALTER TABLE plex_sessions ADD COLUMN multiview_group TEXT NOT NULL DEFAULT '';
ALTER TABLE plex_sessions ADD COLUMN multiview_tile INTEGER NOT NULL DEFAULT -1;
DROP INDEX IF EXISTS sessions_active_device;
CREATE UNIQUE INDEX sessions_active_device ON plex_sessions(user_id,surface,device_id,multiview_tile)
 WHERE active=1 AND protocol IS NOT NULL AND protocol<>'plex' AND surface IS NOT NULL AND device_id IS NOT NULL;
`)
	// WebDAV file lifetimes are managed by each broker's lazy range binding.
	// Preserve the device election constraint for player-based surfaces.
	store.Register("sessions", 12, `
DROP INDEX IF EXISTS sessions_active_device;
CREATE UNIQUE INDEX sessions_active_device ON plex_sessions(user_id,surface,device_id,multiview_tile)
 WHERE active=1 AND protocol IS NOT NULL AND protocol NOT IN ('plex','webdav') AND surface IS NOT NULL AND device_id IS NOT NULL;
`)

	store.Register("sessions", 13, `
ALTER TABLE plex_sessions ADD COLUMN static_read INTEGER NOT NULL DEFAULT 0;
DROP INDEX IF EXISTS sessions_active_device;
CREATE UNIQUE INDEX sessions_active_device ON plex_sessions(user_id,surface,device_id,multiview_tile)
 WHERE active=1 AND static_read=0 AND protocol IS NOT NULL AND protocol NOT IN ('plex','webdav') AND surface IS NOT NULL AND device_id IS NOT NULL;
`)

	// Legacy Plex tracker snapshots have no surface and expire separately.
	// The index is built after the server listens; the cluster heartbeat
	// (expireExternal) retires the snapshots that went idle before it.
	store.Register("sessions", 15, `CREATE INDEX sessions_external_active_updated ON plex_sessions(updated_at)
 WHERE broker_managed=0 AND surface IS NOT NULL AND active=1;`)
}
