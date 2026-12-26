package store

import "testing"

// A migration keeps everything it does but what it did to a retired index.
func TestWithoutRetired(t *testing.T) {
	retiredIndexMu.Lock()
	retiredIndexes[SQLite]["test_gone"] = true
	retiredIndexMu.Unlock()
	t.Cleanup(func() {
		retiredIndexMu.Lock()
		delete(retiredIndexes[SQLite], "test_gone")
		retiredIndexMu.Unlock()
	})
	for _, tc := range []struct{ name, script, want string }{
		{"other statements stay", "ALTER TABLE a ADD COLUMN b;\nCREATE INDEX test_gone ON a(b);\nCREATE INDEX kept ON a(b);", "ALTER TABLE a ADD COLUMN b;\n\nCREATE INDEX kept ON a(b);"},
		{"first statement", "CREATE UNIQUE INDEX IF NOT EXISTS \"test_gone\" ON a(b);SELECT 2;", "SELECT 2;"},
		{"nothing left", "CREATE INDEX test_gone ON a(b);\n-- done\n", "SELECT 1;"},
		{"a drop goes too", "DROP INDEX test_gone; SELECT 2;", " SELECT 2;"},
		{"a semicolon in a literal", "CREATE INDEX test_gone ON a(b) WHERE b<>';' AND c=1;SELECT 2;", "SELECT 2;"},
		{"last statement without a semicolon", "SELECT 2;CREATE INDEX test_gone ON a(b)", "SELECT 2;"},
		{"a longer name is another index", "CREATE INDEX test_gone_too ON a(b);", "CREATE INDEX test_gone_too ON a(b);"},
		{"a trigger stays whole", "CREATE TRIGGER t AFTER INSERT ON a BEGIN SELECT 1; SELECT 2; END;CREATE INDEX test_gone ON a(b);", "CREATE TRIGGER t AFTER INSERT ON a BEGIN SELECT 1; SELECT 2; END;"},
	} {
		if got := withoutRetired(SQLite, tc.script); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if script := "CREATE INDEX test_gone ON a(b);"; withoutRetired(Postgres, script) != script {
		t.Error("an index retired on SQLite only left the PostgreSQL script")
	}
}
