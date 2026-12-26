package plexwatch

import "github.com/braedonsaunders/ether/internal/store"

// Server-to-server sync with Plex Media Servers the owner runs. These tables
// are separate from the per-viewer account path (plexwatch_account and
// friends).
func init() {
	store.Register("plexwatch_pms", 7, `
ALTER TABLE plexwatch_pms_viewer ADD COLUMN in_boundary TEXT NOT NULL DEFAULT '';
`)

	store.Register("plexwatch_pms", 1, `
CREATE TABLE plexwatch_pms (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  base_url TEXT NOT NULL,
  token TEXT NOT NULL,
  machine_id TEXT NOT NULL,
  version TEXT NOT NULL DEFAULT '',
  owner_name TEXT NOT NULL DEFAULT '',
  checked_at INTEGER NOT NULL DEFAULT 0,
  problem TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX plexwatch_pms_machine ON plexwatch_pms(machine_id);
CREATE TABLE plexwatch_pms_viewer (
  server_id INTEGER NOT NULL,
  account_id INTEGER NOT NULL,
  account_name TEXT NOT NULL DEFAULT '',
  owner INTEGER NOT NULL DEFAULT 0,
  user_id INTEGER NOT NULL,
  token TEXT NOT NULL DEFAULT '',
  direction INTEGER NOT NULL DEFAULT 0,
  interval_min INTEGER NOT NULL DEFAULT 10,
  in_cursor INTEGER NOT NULL DEFAULT 0,
  in_skip INTEGER NOT NULL DEFAULT 0,
  out_cursor INTEGER NOT NULL DEFAULT 0,
  out_key INTEGER NOT NULL DEFAULT 0,
  out_baseline INTEGER NOT NULL DEFAULT 0,
  next_run INTEGER NOT NULL DEFAULT 0,
  next_allowed INTEGER NOT NULL DEFAULT 0,
  lease INTEGER NOT NULL DEFAULT 0,
  failures INTEGER NOT NULL DEFAULT 0,
  problem TEXT NOT NULL DEFAULT '',
  last_import INTEGER NOT NULL DEFAULT 0,
  last_send INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (server_id, account_id)
);
CREATE UNIQUE INDEX plexwatch_pms_viewer_user ON plexwatch_pms_viewer(server_id, user_id);
CREATE INDEX plexwatch_pms_viewer_due ON plexwatch_pms_viewer(next_run);
CREATE TABLE plexwatch_pms_item (
  server_id INTEGER NOT NULL,
  pms_key INTEGER NOT NULL,
  rating_key INTEGER NOT NULL DEFAULT 0,
  checked_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (server_id, pms_key)
);
CREATE INDEX plexwatch_pms_item_local ON plexwatch_pms_item(server_id, rating_key);
CREATE TABLE plexwatch_pms_sent (
  server_id INTEGER NOT NULL,
  user_id INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  pms_key INTEGER NOT NULL DEFAULT 0,
  remote_watched INTEGER NOT NULL DEFAULT 0,
  local_watched INTEGER NOT NULL DEFAULT 0,
  local_at INTEGER NOT NULL DEFAULT 0,
  offset_ms INTEGER NOT NULL DEFAULT 0,
  sent_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (server_id, user_id, rating_key)
);
CREATE TABLE plexwatch_pms_unmatched (
  server_id INTEGER NOT NULL,
  user_id INTEGER NOT NULL,
  dir TEXT NOT NULL,
  ref TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL,
  seen_at INTEGER NOT NULL,
  PRIMARY KEY (server_id, user_id, dir, ref)
);`)
	// Full-history backfill state and progress per mapping, one set of columns
	// per direction: 0 idle, 1 running in pages under lease, 2 queued to start.
	store.Register("plexwatch_pms", 2, `
ALTER TABLE plexwatch_pms_viewer ADD COLUMN in_backfill INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN in_backfill_read INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN in_backfill_total INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN in_backfill_done INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN out_backfill INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN out_backfill_key INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN out_backfill_sent INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN out_backfill_total INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_viewer ADD COLUMN out_backfill_done INTEGER NOT NULL DEFAULT 0;`)
	// Step-aside: per-server state for the held (warmed) snapshot.
	store.Register("plexwatch_pms", 3, `
ALTER TABLE plexwatch_pms ADD COLUMN step_aside INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms ADD COLUMN held_synced_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms ADD COLUMN held_next_run INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms ADD COLUMN held_next_allowed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms ADD COLUMN held_lease INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms ADD COLUMN held_failures INTEGER NOT NULL DEFAULT 0;
CREATE TABLE plexwatch_pms_held (
  server_id INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  show_key INTEGER NOT NULL DEFAULT 0,
  season INTEGER NOT NULL DEFAULT 0,
  episode INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (server_id, rating_key)
);
CREATE INDEX plexwatch_pms_held_key ON plexwatch_pms_held(rating_key);
CREATE INDEX plexwatch_pms_held_show ON plexwatch_pms_held(server_id, show_key);`)
	// Step-aside eligibility is independent of the identity used for watch sync.
	store.Register("plexwatch_pms", 4, `
CREATE TABLE plexwatch_pms_held_item (
  server_id INTEGER NOT NULL,
  pms_key INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  checked_at INTEGER NOT NULL,
  PRIMARY KEY (server_id, pms_key)
);`)
	store.Register("plexwatch_pms", 5, `
ALTER TABLE plexwatch_pms ADD COLUMN shares_uplink INTEGER NOT NULL DEFAULT 0;
`)

	store.Register("plexwatch_pms", 6, `
ALTER TABLE plexwatch_pms ADD COLUMN held_capped INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms_sent ADD COLUMN retry_at INTEGER NOT NULL DEFAULT 0;
CREATE INDEX plexwatch_pms_sent_retry ON plexwatch_pms_sent(server_id,user_id,retry_at,rating_key) WHERE retry_at>0;
`)
	store.Register("plexwatch_pms", 10, `
ALTER TABLE plexwatch_pms_held_item ADD COLUMN identity BLOB;
`)
	store.Register("plexwatch_pms", 11, `
ALTER TABLE plexwatch_pms ADD COLUMN unreachable_since INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plexwatch_pms ADD COLUMN held_inventory_rev BIGINT NOT NULL DEFAULT 0;
`)
}
