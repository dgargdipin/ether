package store

import "testing"

func TestPostgresCatalogueCommitObserverWaitsForCommit(t *testing.T) {
	db := OpenTest(t)
	if DialectOf(db) != Postgres {
		t.Skip("PostgreSQL commit notices")
	}
	ctx := t.Context()
	wakes := 0
	policyWakes := 0
	stop := FollowPostgresMarkerCommits(db, func() { wakes++ }, func() { policyWakes++ })
	defer stop()

	const notice = `DO $$ BEGIN
	RAISE NOTICE USING ERRCODE = 'ET042', MESSAGE = 'Ether catalogue commit pending';
END $$`
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, notice); err != nil {
		t.Fatal(err)
	}
	if wakes != 0 {
		t.Fatal("observer woke before the transaction committed")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if wakes != 1 {
		t.Fatalf("commit woke the observer %d times, want 1", wakes)
	}

	rolledBack, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rolledBack.Rollback()
	if _, err := rolledBack.ExecContext(ctx, notice); err != nil {
		t.Fatal(err)
	}
	if err := rolledBack.Rollback(); err != nil {
		t.Fatal(err)
	}
	if wakes != 1 {
		t.Fatal("rollback woke the observer")
	}

	if _, err := db.ExecContext(ctx, notice); err != nil {
		t.Fatal(err)
	}
	if wakes != 2 {
		t.Fatalf("autocommit brought the wake count to %d, want 2", wakes)
	}

	if policyWakes != 0 {
		t.Fatalf("catalogue notices woke the policy fold %d times", policyWakes)
	}
	const policyNotice = `DO $$ BEGIN
	RAISE NOTICE USING ERRCODE = 'ET042', MESSAGE = 'Ether viewer policy commit pending';
END $$`
	if _, err := db.ExecContext(ctx, policyNotice); err != nil {
		t.Fatal(err)
	}
	if wakes != 2 || policyWakes != 1 {
		t.Fatalf("policy notice brought catalogue/policy wakes to %d/%d, want 2/1", wakes, policyWakes)
	}
}
