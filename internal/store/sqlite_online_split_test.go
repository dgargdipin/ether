package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

const splitSeed = `INSERT INTO onlinesplit_items(id,kind) VALUES (1,'a'),(2,'b')`

func registerOnlineSplit(follower string) {
	Register("onlinesplit", 2, `ALTER TABLE onlinesplit_items ADD COLUMN note TEXT NOT NULL DEFAULT '';
CREATE INDEX onlinesplit_kind ON onlinesplit_items(kind, note);
CREATE TABLE onlinesplit_marks(id INTEGER PRIMARY KEY, item INTEGER NOT NULL);
CREATE INDEX onlinesplit_marks_item ON onlinesplit_marks(item);
CREATE TRIGGER onlinesplit_mark AFTER INSERT ON onlinesplit_items BEGIN
	INSERT INTO onlinesplit_marks(item) VALUES (NEW.id);
END;`)
	if follower != "" {
		Register("onlinesplit", 3, follower)
	}
}

// A migration that adds a column, a table and a trigger and builds a plain
// index on a table it does not create runs its other statements before the
// server listens and builds the index after, as an index-only migration
// does. A restart does not run the first part again, and an offline open of
// the begun migration builds the index inline.
func TestOnlineSplitMigrationBuildsItsIndexAfterListening(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlinesplit", 1, `CREATE TABLE onlinesplit_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL);`)
	path, twin := releasedDatabase(t, splitSeed), releasedDatabase(t, splitSeed)
	registerOnlineSplit("")

	since := KnownMigrations()
	since["onlinesplit"] = 1
	for _, script := range MigrationScripts(since) {
		if script.Component == "onlinesplit" && script.Version == 2 {
			for _, statement := range script.Statements {
				if strings.Contains(statement, "onlinesplit_kind") {
					t.Errorf("MigrationScripts runs %q before listening", statement)
				}
			}
			if len(script.Statements) != 4 {
				t.Errorf("MigrationScripts has %d statements before listening, want 4: %q", len(script.Statements), script.Statements)
			}
		}
	}

	opened := func(path string) {
		db := mustOpenOnline(t, path)
		if status := OnlineUpgrade(ctx, db); status.Steps != 1 || status.Done != 0 {
			t.Fatalf("after the open the upgrade is %+v, want the index left for afterwards", status)
		}
		wantApplied(t, db, "onlinesplit", 2, false)
		if !begun(t, db, "onlinesplit", 2) {
			t.Fatal("the split migration is not marked begun")
		}
		if got := indexSQL(t, db, "onlinesplit_kind"); got != "" {
			t.Errorf("the index was built before listening: %s", got)
		}
		if got := indexSQL(t, db, "onlinesplit_marks_item"); got == "" {
			t.Error("the index on the migration's own table was left out")
		}
		if got := onlineCount(t, db, `SELECT COUNT(*) FROM pragma_table_info('onlinesplit_items') WHERE name='note'`); got != 1 {
			t.Error("the column was not added before listening")
		}
		db.Close()
	}
	opened(path)
	// A restart finds the first part done and leaves it out.
	db := mustOpenOnline(t, path)
	if status := OnlineUpgrade(ctx, db); status.Steps != 1 || status.Done != 0 {
		t.Fatalf("after a restart the upgrade is %+v", status)
	}
	if err := FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
	wantApplied(t, db, "onlinesplit", 2, true)
	if begun(t, db, "onlinesplit", 2) {
		t.Error("the finished migration is still marked begun")
	}
	got := indexSQL(t, db, "onlinesplit_kind")
	if !strings.Contains(got, "(kind, note)") {
		t.Errorf("onlinesplit_kind is %q", got)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO onlinesplit_items(id,kind) VALUES (3,'c')`); err != nil {
		t.Fatal(err)
	}
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM onlinesplit_marks WHERE item=3`); n != 1 {
		t.Errorf("the trigger wrote %d marks", n)
	}

	// Begun online, finished by an offline open.
	opened(twin)
	offline, err := openSQLiteWithOptions(ctx, twin, Options{Logger: quietOnlineLog()})
	if err != nil {
		t.Fatalf("offline open of the begun migration: %v", err)
	}
	defer offline.Close()
	wantApplied(t, offline, "onlinesplit", 2, true)
	if begun(t, offline, "onlinesplit", 2) {
		t.Error("the offline open left the migration marked begun")
	}
	if want := indexSQL(t, offline, "onlinesplit_kind"); keptIndexShape(t, got) != keptIndexShape(t, want) {
		t.Errorf("the index is %q after the online upgrade and %q after the offline finish", got, want)
	}
}

// A migration begun by an earlier release whose index is retired since is
// recorded: its first part does not run again, online or offline.
func TestOnlineSplitMigrationWhoseIndexIsRetired(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlinesplit", 1, `CREATE TABLE onlinesplit_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL);`)
	online, offline := releasedDatabase(t, splitSeed), releasedDatabase(t, splitSeed)
	registerOnlineSplit("")
	for _, path := range []string{online, offline} {
		db := mustOpenOnline(t, path)
		if !begun(t, db, "onlinesplit", 2) {
			t.Fatal("the split migration is not marked begun")
		}
		db.Close()
	}
	retire := func(add bool) {
		retiredIndexMu.Lock()
		defer retiredIndexMu.Unlock()
		if delete(retiredIndexes[SQLite], "onlinesplit_kind"); add {
			retiredIndexes[SQLite]["onlinesplit_kind"] = true
		}
		retiredScripts.Clear() // read before the index was retired
	}
	retire(true)
	t.Cleanup(func() { retire(false) })
	db := mustOpenOnline(t, online)
	if err := FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatal(err)
	}
	other, err := openSQLiteWithOptions(ctx, offline, Options{Logger: quietOnlineLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for _, db := range []*sql.DB{db, other} {
		wantApplied(t, db, "onlinesplit", 2, true)
		if begun(t, db, "onlinesplit", 2) || indexSQL(t, db, "onlinesplit_kind") != "" {
			t.Error("the migration is still marked begun, or built the retired index")
		}
	}
}

// A later migration that names the index keeps the split migration in its
// place, applied whole before listening.
func TestOnlineSplitMigrationKeepsItsPlaceBeforeANamingFollower(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("onlinesplit", 1, `CREATE TABLE onlinesplit_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL);`)
	path := releasedDatabase(t, splitSeed)
	registerOnlineSplit(`DROP INDEX onlinesplit_kind; CREATE TABLE onlinesplit_more(id INTEGER PRIMARY KEY);`)
	db := mustOpenOnline(t, path)
	if status := OnlineUpgrade(ctx, db); status.Steps != 0 || status.Pending() {
		t.Fatalf("after the open the upgrade is %+v, want nothing left", status)
	}
	wantApplied(t, db, "onlinesplit", 2, true)
	wantApplied(t, db, "onlinesplit", 3, true)
	if begun(t, db, "onlinesplit", 2) {
		t.Error("the migration applied whole is marked begun")
	}
}

// A row statement that may need the index, by naming its table or through a
// trigger on what it writes, keeps the migration whole before listening.
func TestOnlineSplitMigrationKeepsItsPlaceWhenItsRowsNeedTheIndex(t *testing.T) {
	ctx := context.Background()
	for name, script := range map[string]string{
		"names the table": `CREATE TABLE onlinesplit_tally(n INTEGER NOT NULL);
CREATE INDEX onlinesplit_kind ON onlinesplit_items(kind);
INSERT INTO onlinesplit_tally SELECT COUNT(*) FROM onlinesplit_items WHERE kind='a';`,
		"through its trigger": `CREATE TABLE onlinesplit_words(word TEXT PRIMARY KEY);
CREATE TABLE onlinesplit_hits(id INTEGER);
CREATE TRIGGER onlinesplit_word AFTER INSERT ON onlinesplit_words BEGIN
	INSERT INTO onlinesplit_hits SELECT id FROM onlinesplit_items WHERE kind=NEW.word;
END;
CREATE INDEX onlinesplit_kind ON onlinesplit_items(kind);
INSERT INTO onlinesplit_words VALUES('a');`,
	} {
		t.Run(name, func(t *testing.T) {
			onlineTestRegistry(t)
			Register("onlinesplit", 1, `CREATE TABLE onlinesplit_items(id INTEGER PRIMARY KEY, kind TEXT NOT NULL);`)
			path := releasedDatabase(t, splitSeed)
			Register("onlinesplit", 2, script)
			db := mustOpenOnline(t, path)
			if status := OnlineUpgrade(ctx, db); status.Steps != 0 || status.Pending() {
				t.Fatalf("after the open the upgrade is %+v, want the migration applied whole", status)
			}
			wantApplied(t, db, "onlinesplit", 2, true)
			if indexSQL(t, db, "onlinesplit_kind") == "" {
				t.Error("the index is missing")
			}
		})
	}
}
