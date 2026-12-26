package store

import (
	"context"
	"database/sql"
	"testing"
)

// A background section entered before a hold writes through the hold: a
// hold that begins while a section holds a client-shared lock must not
// park it there.
func TestBackgroundSectionPassesALaterHold(t *testing.T) {
	ctx := WithSQLiteBackgroundWriter(context.Background())
	// A data directory: only a file database has the write gate.
	db, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE zz_section(x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	section, err := BackgroundSection(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	release := HoldBackgroundWriters(ctx, db)
	defer release()
	waits := BackgroundHoldWaits(ctx, db)
	if err := RunBackgroundTx(section, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(section, `INSERT INTO zz_section VALUES (1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := BackgroundHoldWaits(ctx, db); got != waits {
		t.Fatalf("the section waited for the hold %d times", got-waits)
	}
}
