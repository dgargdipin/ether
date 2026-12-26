package store

import "testing"

func TestPostgresSplitPlanIgnoresSQLiteOnlyRetirement(t *testing.T) {
	const index = "split_rank_idx"
	build := migration{component: "split_rank", version: 1, sql: "CREATE INDEX " + index + " ON split_items(rank);"}
	key := migrationVersion{build.component, build.version}
	t.Run("SQLite retirement", func(t *testing.T) {
		retire := migration{
			component: build.component, version: 2,
			sql: "DROP INDEX IF EXISTS " + index + ";", overrides: map[Dialect]string{Postgres: "SELECT 1;"},
			retires: true,
		}
		split := postgresSplitPlan([]migration{build, retire})[key]
		if split.schema != "" || len(split.indexes) != 1 || split.indexes[0].name != index {
			t.Fatalf("PostgreSQL must defer the index build: %+v", split)
		}
	})
	t.Run("PostgreSQL rename", func(t *testing.T) {
		rename := migration{
			component: build.component, version: 2, sql: "SELECT 1;",
			overrides: map[Dialect]string{Postgres: "ALTER INDEX " + index + " RENAME TO split_rank_new_idx;"},
		}
		if _, deferred := postgresSplitPlan([]migration{build, rename})[key]; deferred {
			t.Fatal("the PostgreSQL rename needs the index before listening")
		}
	})
}
