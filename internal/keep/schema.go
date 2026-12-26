// Package keep holds what the household asked Ether to keep ready: a title
// (later a whole show) in one version slot, the release chosen for it, the
// provider accounts that hold that release, and the jobs that get it there.
//
// This package is the data and the rules only. Nothing here talks to a
// provider or an indexer: the jobs that add releases, the observer that
// reads account lists and the Play path that reads the in-memory mirror
// arrive in later changes.
package keep

import "github.com/braedonsaunders/ether/internal/store"

// Settings belong to the keep. Each monitored title has a permanent
// binding row, even while it has no hold. Jobs reference that row and
// capture both revisions. Holds can also exist before a keep is accepted.
func init() {
	store.Register("keep", 1, `
CREATE TABLE keep_titles(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 title_key INTEGER NOT NULL,
 scope TEXT NOT NULL DEFAULT 'title' CHECK(scope IN ('title','show')),
 slot TEXT NOT NULL DEFAULT 'auto',
 profile TEXT NOT NULL DEFAULT '',
 monitor TEXT NOT NULL DEFAULT '{}',
 target_providers TEXT NOT NULL DEFAULT '[]',
 revision INTEGER NOT NULL DEFAULT 1,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 UNIQUE(title_key, scope, slot)
);
CREATE TABLE keep_reasons(
 keep_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 reason TEXT NOT NULL,
 source TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL,
 PRIMARY KEY(keep_id, reason, source)
);
CREATE TABLE keep_holds(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 release_id TEXT NOT NULL DEFAULT '',
 size INTEGER NOT NULL DEFAULT 0,
 selections TEXT NOT NULL DEFAULT '[]',
 protocol TEXT NOT NULL,
 content_key TEXT NOT NULL,
 vault_key TEXT NOT NULL DEFAULT '',
 name TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL,
 verified_at INTEGER NOT NULL DEFAULT 0,
 UNIQUE(protocol,content_key)
);
CREATE TABLE keep_bindings(
 keep_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 hold_id INTEGER REFERENCES keep_holds(id),
 revision INTEGER NOT NULL DEFAULT 1,
 history_revision INTEGER NOT NULL DEFAULT 1,
 recent_losses TEXT NOT NULL DEFAULT '[]',
 put_backs INTEGER NOT NULL DEFAULT 0,
 file_path TEXT NOT NULL DEFAULT '',
 file_size INTEGER NOT NULL DEFAULT 0,
 bound_by TEXT NOT NULL DEFAULT '',
 bound_at INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(keep_id, title_key)
);
CREATE INDEX keep_bindings_title ON keep_bindings(title_key);
CREATE INDEX keep_bindings_hold ON keep_bindings(hold_id);
CREATE TABLE keep_routes(
 hold_id INTEGER NOT NULL REFERENCES keep_holds(id),
 provider_id TEXT NOT NULL,
 account_fp TEXT NOT NULL,
 selection TEXT NOT NULL DEFAULT '{}',
 item_id TEXT NOT NULL DEFAULT '',
 origin TEXT NOT NULL,
 status TEXT NOT NULL,
 seen_generation INTEGER NOT NULL DEFAULT 0,
 misses INTEGER NOT NULL DEFAULT 0,
 seen_at INTEGER NOT NULL DEFAULT 0,
 updated_at INTEGER NOT NULL,
 PRIMARY KEY(hold_id, provider_id, account_fp, item_id)
);
CREATE INDEX keep_routes_item ON keep_routes(provider_id, account_fp, item_id);
CREATE TABLE keep_account_reads(
 provider_id TEXT NOT NULL,
 account_fp TEXT NOT NULL,
 generation INTEGER NOT NULL DEFAULT 0,
 complete_at INTEGER NOT NULL DEFAULT 0,
 previous_complete_at INTEGER NOT NULL DEFAULT 0,
 attempted_at INTEGER NOT NULL DEFAULT 0,
 items INTEGER NOT NULL DEFAULT 0,
 updated_at INTEGER NOT NULL,
 PRIMARY KEY(provider_id,account_fp)
);
CREATE TABLE keep_jobs(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 keep_id INTEGER NOT NULL,
 title_key INTEGER NOT NULL,
 keep_revision INTEGER NOT NULL,
 binding_revision INTEGER NOT NULL,
 batch TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL,
 status TEXT NOT NULL,
 outcome TEXT NOT NULL DEFAULT '',
 reason TEXT NOT NULL DEFAULT '',
 adds INTEGER NOT NULL DEFAULT 0,
 tried INTEGER NOT NULL DEFAULT 0,
 attempts TEXT NOT NULL DEFAULT '[]',
 retry_at INTEGER NOT NULL DEFAULT 0,
 owner_node TEXT NOT NULL DEFAULT '',
 lease_until INTEGER NOT NULL DEFAULT 0,
 resume_release TEXT NOT NULL DEFAULT '',
 wait_until INTEGER NOT NULL DEFAULT 0,
 waiting_since INTEGER NOT NULL DEFAULT 0,
 revision INTEGER NOT NULL DEFAULT 1,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 FOREIGN KEY(keep_id,title_key) REFERENCES keep_bindings(keep_id,title_key) ON DELETE CASCADE ON UPDATE CASCADE
);
CREATE UNIQUE INDEX keep_jobs_active ON keep_jobs(keep_id,title_key) WHERE status IN ('queued','running','waiting');
CREATE INDEX keep_jobs_due ON keep_jobs(status,retry_at,wait_until,id) WHERE status IN ('queued','waiting');
CREATE INDEX keep_jobs_keep ON keep_jobs(keep_id);
CREATE INDEX keep_jobs_batch ON keep_jobs(batch) WHERE batch<>'';
`)
	// Which of Keep's own source refusals a job's last verdict was reached
	// under: known kinds only, sorted, comma-joined; no hosts or names.
	store.Register("keep", 2, `
ALTER TABLE keep_jobs ADD COLUMN coverage TEXT NOT NULL DEFAULT '';
`)
	// due_at is when a queued or waiting job may next be claimed, in
	// database milliseconds (dueAt). It is NULL for running and finished
	// jobs and for passive waits, which only a change or an owner action
	// ends, so the runner's earliest deadline and its due pages are read
	// from a partial index that never holds history or passive waits.
	// Running leases have their own indexes for the two recoveries, and
	// passive waits one for the runner's start. The index holds only work
	// the runner can act on: every write sets due_at as dueAt says, so only
	// a queued or timed waiting job has one, and the runner takes a
	// deadline its claim refuses out of the index (Unblock). Statuses stay
	// open (no CHECK), so a row a later version writes is handled the same.
	store.Register("keep", 3, `
ALTER TABLE keep_jobs ADD COLUMN due_at INTEGER;
ALTER TABLE keep_jobs ADD COLUMN park TEXT NOT NULL DEFAULT '';
UPDATE keep_jobs SET due_at=CASE
 WHEN status='queued' THEN retry_at
 WHEN status='waiting' AND wait_until<253402214400000 THEN CASE WHEN retry_at>wait_until THEN retry_at ELSE wait_until END
 END;
UPDATE keep_jobs SET park='evidence' WHERE status='waiting' AND wait_until>=253402214400000;
DROP INDEX keep_jobs_due;
CREATE INDEX keep_jobs_due_at ON keep_jobs(due_at,id) WHERE due_at IS NOT NULL;
CREATE INDEX keep_jobs_lease ON keep_jobs(lease_until,id) WHERE status='running';
CREATE INDEX keep_jobs_owner ON keep_jobs(owner_node,id) WHERE status='running';
CREATE INDEX keep_jobs_parked ON keep_jobs(keep_id,title_key) WHERE park='permanent';
`)
	// keep_dispatches holds one row per add Keep authorized and has not
	// settled (dispatches.go): open rows only, one per account and content
	// (the unique key leads with the content, which the removal gate knows),
	// with no reference to titles or jobs, so an Unkeep keeps the record of
	// an add that may have left. read_at is when its next account reading is
	// due: every open row has one. keep_dispatches_job counts a job's reserved sends.
	// keep_dispatches_keep finds a keep's open adds from the keep, which a
	// dispatch row copies and never changes.
	store.Register("keep", 4, `
CREATE TABLE keep_dispatches(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 dispatch_id TEXT NOT NULL UNIQUE,
 provider_id TEXT NOT NULL,
 provider_kind TEXT NOT NULL,
 account_fp TEXT NOT NULL,
 credential_fp TEXT NOT NULL,
 content_key TEXT NOT NULL,
 selection TEXT NOT NULL DEFAULT '',
 release_id TEXT NOT NULL DEFAULT '',
 release_name TEXT NOT NULL DEFAULT '',
 release_size INTEGER NOT NULL DEFAULT 0,
 private INTEGER NOT NULL DEFAULT 0,
 target TEXT NOT NULL DEFAULT '',
 purpose TEXT NOT NULL,
 cached_only INTEGER NOT NULL DEFAULT 0,
 backup INTEGER NOT NULL DEFAULT 0,
 job_id INTEGER NOT NULL,
 keep_id INTEGER NOT NULL,
 title_key INTEGER NOT NULL,
 claim_id TEXT NOT NULL,
 install_id TEXT NOT NULL,
 node TEXT NOT NULL,
 epoch INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL,
 charged INTEGER NOT NULL DEFAULT 0,
 item_kind TEXT NOT NULL DEFAULT '',
 item_id TEXT NOT NULL DEFAULT '',
 queue_id TEXT NOT NULL DEFAULT '',
 selected TEXT NOT NULL DEFAULT '[]',
 select_count INTEGER NOT NULL DEFAULT 0,
 authorized_at INTEGER NOT NULL,
 read_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 UNIQUE(content_key,account_fp)
);
CREATE INDEX keep_dispatches_job ON keep_dispatches(job_id);
CREATE INDEX keep_dispatches_item ON keep_dispatches(item_id) WHERE item_id<>'';
CREATE INDEX keep_dispatches_queue ON keep_dispatches(queue_id) WHERE queue_id<>'';
CREATE INDEX keep_dispatches_read ON keep_dispatches(read_at,id);
CREATE INDEX keep_dispatches_keep ON keep_dispatches(keep_id,id);
`)
	// The removal gate knows the item but not Keep's route key. Build
	// its index on existing routes after the server listens.
	store.Register("keep", 5, `
CREATE INDEX keep_routes_by_item ON keep_routes(item_id,hold_id) WHERE item_id<>'';
`)
	store.Register("keep", 6, `ALTER TABLE keep_routes ADD COLUMN claim_id TEXT;`)
	store.Register("keep", 7, `ALTER TABLE keep_jobs ADD COLUMN adopting_hash TEXT NOT NULL DEFAULT '';`)
	// Exclude empty hashes so this index cannot compete with the lease
	// and owner indexes for recovery of running jobs.
	store.Register("keep", 8, `
CREATE INDEX keep_jobs_adopting ON keep_jobs(adopting_hash) WHERE status='running' AND adopting_hash<>'';
`)
}
