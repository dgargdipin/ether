package plugins

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCredentialMigrationRetriesAfterContention(t *testing.T) {
	ctx := t.Context()
	env := newTestEnv(t)
	now := time.Now()
	env.m.now = func() time.Time { return now }
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = sealer
	rec := env.installHello(t, "1.0.0")
	db := env.m.store.db
	if _, err := db.ExecContext(ctx, `UPDATE plugins_settings SET settings='{"api_token":"fixture"}' WHERE plugin=?`, rec.ID); err != nil {
		t.Fatal(err)
	}
	createTrigger := `CREATE TRIGGER fixture_cas_conflict BEFORE UPDATE ON plugins_settings
		BEGIN SELECT RAISE(IGNORE); END`
	dropTrigger := `DROP TRIGGER fixture_cas_conflict`
	if store.DialectOf(db) == store.Postgres {
		// Returning NULL skips the row update, so the migration sees zero affected rows.
		if _, err := db.ExecContext(ctx, `CREATE FUNCTION fixture_cas_conflict_fn() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RETURN NULL; END;
		$$`); err != nil {
			t.Fatal(err)
		}
		createTrigger = `CREATE TRIGGER fixture_cas_conflict BEFORE UPDATE ON plugins_settings
			FOR EACH ROW EXECUTE FUNCTION fixture_cas_conflict_fn()`
		dropTrigger += ` ON plugins_settings`
	}
	if _, err := db.ExecContext(ctx, createTrigger); err != nil {
		t.Fatal(err)
	}
	if err := env.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !env.m.settingsQuarantined(rec.ID) {
		t.Fatal("plugin with unfinished migration started")
	}
	if _, err := db.ExecContext(ctx, dropTrigger); err != nil {
		t.Fatal(err)
	}
	env.m.runOnce(ctx, map[string]time.Time{})
	if !env.m.settingsQuarantined(rec.ID) {
		t.Fatal("scheduler retried before the initial backoff elapsed")
	}
	now = now.Add(settingsRetryInitial)
	env.m.runOnce(ctx, map[string]time.Time{})
	if env.m.settingsQuarantined(rec.ID) {
		t.Fatal("scheduler did not clear quarantine after migration")
	}
	row, err := env.m.store.settings(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, public := row.Settings["api_token"]; public || !config.IsSealed(row.Secrets["api_token"]) {
		t.Fatal("retry did not seal the credential")
	}
}

func TestSettingsRetryExhaustionAllowsConfigure(t *testing.T) {
	ctx := t.Context()
	env := newTestEnv(t)
	now := time.Now()
	env.m.now = func() time.Time { return now }
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = sealer
	rec := env.installHello(t, "1.0.0")
	if _, err := env.m.store.db.ExecContext(ctx, `UPDATE plugins_settings SET settings='{"api_token":"fixture"}' WHERE plugin=?`, rec.ID); err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = failingSettingsSealer{sealer}
	if err := env.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	lastHealth := map[string]time.Time{}
	for attempt := 1; attempt <= settingsRetryLimit; attempt++ {
		value, paused := env.m.settingsQuarantine.Load(rec.ID)
		if !paused {
			t.Fatal("failed migration cleared quarantine")
		}
		retry := value.(settingsRetryState)
		if retry.attempts != attempt-1 || !retry.nextRetry.After(now) {
			t.Fatal("failed migration did not schedule the next retry")
		}
		now = retry.nextRetry
		env.m.runOnce(ctx, lastHealth)
	}

	env.m.store.sealer = sealer
	now = now.Add(settingsRetryMaxDelay)
	env.m.runOnce(ctx, lastHealth)
	if !env.m.settingsQuarantined(rec.ID) {
		t.Fatal("scheduler retried after exhausting the budget")
	}
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"api_token": "replacement"}); err != nil {
		t.Fatal(err)
	}
	if env.m.settingsQuarantined(rec.ID) {
		t.Fatal("Configure did not clear quarantine")
	}
}
