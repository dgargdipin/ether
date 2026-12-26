package store

import (
	"slices"
	"testing"
)

func TestMigrationScriptsReportsPostgresStartupPart(t *testing.T) {
	const add = `ALTER TABLE split_items ADD COLUMN note TEXT NOT NULL DEFAULT ''`
	const alterRows = `UPDATE split_config SET flag=1`
	const index = `CREATE INDEX split_items_note ON split_items(note)`
	for _, tc := range []struct {
		name     string
		follower string
		want     []string
	}{
		{"split", "", []string{add, alterRows}},
		{"index referenced by follower", `DROP INDEX split_items_note`, []string{add, alterRows, index}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onlineTestRegistry(t)
			Register("split", 1, `CREATE TABLE split_items (id BIGINT PRIMARY KEY);
				CREATE TABLE split_config (flag BIGINT NOT NULL);`)
			Register("split", 2, add+";\n"+alterRows+";\n"+index+";")
			if tc.follower != "" {
				Register("split", 3, tc.follower+";")
			}
			scripts := MigrationScripts(map[string]int{"split": 1})
			for _, script := range scripts {
				if script.Component != "split" || script.Version != 2 {
					continue
				}
				if script.PostgresDeferred || script.Released || !slices.Equal(script.Postgres, tc.want) {
					t.Fatalf("startup script %q (deferred=%t, released=%t), want %q", script.Postgres, script.PostgresDeferred, script.Released, tc.want)
				}
				return
			}
			t.Fatal("split/2 missing from migration inspection")
		})
	}
}
