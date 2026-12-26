package store

import "testing"

// Debrid step 12 (Keep's removing-record and queued-entry partial indexes)
// is built after readiness on PostgreSQL; the steps around it are not.
func TestDeferredPostgresIndexesDebridStep12(t *testing.T) {
	step := func(version int, sql string) migration {
		return migration{component: "debrid", version: version, sql: sql, registered: true}
	}
	indexes := deferredPostgresIndexes(step(12, `CREATE INDEX debrid_claims_removing ON debrid_claims(claim_id) WHERE remove_state='removing' AND removed_at=0;
CREATE INDEX debrid_claims_queued ON debrid_claims(account_fp, alt_id, item_kind, item_id) WHERE item_kind='queued' AND item_id='';`))
	if len(indexes) != 2 || indexes[0].name != "debrid_claims_removing" || indexes[1].name != "debrid_claims_queued" {
		t.Fatalf("debrid 12 deferred as %+v, want both indexes", indexes)
	}
	for _, m := range []migration{
		step(11, `CREATE INDEX debrid_claims_account_sent ON debrid_claims(account_fp, sent_at);`),
		step(13, `ALTER TABLE debrid_claims ADD COLUMN remove_lookup_at INTEGER NOT NULL DEFAULT 0;`),
	} {
		if got := deferredPostgresIndexes(m); got != nil {
			t.Errorf("debrid %d deferred as %+v, want built at upgrade", m.version, got)
		}
	}
}
