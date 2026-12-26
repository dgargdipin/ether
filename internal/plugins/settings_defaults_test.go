package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSettingsDefaultsPreserveExplicitValuesAndExcludeSecrets(t *testing.T) {
	schema := json.RawMessage(`{"fields":[{"key":"max","kind":"number","default":20},{"key":"zero","default":9},{"key":"off","default":true},{"key":"empty","default":"fallback"},{"key":"null","default":"fallback"},{"key":"token","kind":"secret","default":"synthetic"},{"key":"declared","default":"synthetic"},{"key":"object","default":{"key":"injected","default":123}}],"groups":[{"fields":[{"key":"year","default":1950}]}],"properties":{"label":{"type":"string","default":"hello"},"propertySecret":{"kind":"secret","default":"synthetic"}}}`)
	stored := map[string]any{"zero": 0, "off": false, "empty": "", "null": nil, "token": "stored-secret", "declared": "stored-secret", "propertySecret": "stored-secret"}
	got := NonSecretSettings(stored, schema, []string{"declared"})
	want := map[string]any{"max": float64(20), "year": float64(1950), "label": "hello", "zero": 0, "off": false, "empty": "", "null": nil, "object": map[string]any{"key": "injected", "default": float64(123)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("settings=%#v", got)
	}
	if len(stored) != 7 {
		t.Fatal("mutated stored settings")
	}
}

func TestInstalledSettingsDefaultsAgreeAcrossSetupRuntimeAndConfigure(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	row, err := env.m.store.settings(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	row.Schema = json.RawMessage(`{"fields":[{"key":"maxItems","kind":"number","required":true,"default":20},{"key":"minimumYear","kind":"number","default":1950},{"key":"token","kind":"secret","default":"must-not-appear"}]}`)
	row.Settings = map[string]any{}
	if err := env.m.store.putSettings(ctx, rec.ID, row); err != nil {
		t.Fatal(err)
	}
	setup, _, err := env.m.GetSettings(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := env.m.HostFor(rec.ID).Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	delivered, err := env.m.mergedSettings(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"maxItems": float64(20), "minimumYear": float64(1950)}
	for _, got := range []map[string]any{setup, runtime, delivered} {
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("settings=%#v", got)
		}
	}
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"maxItems": 0}); err != nil {
		t.Fatal(err)
	}
	runtime, err = env.m.HostFor(rec.ID).Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if runtime["maxItems"] != float64(0) || runtime["minimumYear"] != float64(1950) {
		t.Fatalf("configured=%#v", runtime)
	}
}

func TestConfigureAndMigrateSchemaSecrets(t *testing.T) {
	env := newTestEnv(t)
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = sealer
	ctx := context.Background()
	rec := env.installHello(t, "1.0.0")
	row, err := env.m.store.settings(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	row.Schema = json.RawMessage(`{"fields":[{"key":"token","type":"secret"}],"properties":{"password":{"kind":"secret"}}}`)
	row.Settings = map[string]any{"token": "old-token", "label": "keep"}
	row.Secrets["password"] = "old-password"
	if err := env.m.store.putSettings(ctx, rec.ID, row); err != nil {
		t.Fatal(err)
	}
	check := func(token, password string) {
		t.Helper()
		row, err := env.m.store.settings(ctx, rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(row.Settings, map[string]any{"label": "keep"}) ||
			!config.IsSealed(row.Secrets["token"]) || !config.IsSealed(row.Secrets["password"]) {
			t.Fatal("settings and sealed values were not stored separately")
		}
		public, _, err := env.m.GetSettings(ctx, rec.ID)
		if err != nil || public["token"] != savedSecret || public["password"] != savedSecret {
			t.Fatal("saved markers missing", err)
		}
		delivered, err := env.m.mergedSettings(ctx, rec.ID)
		if err != nil || delivered["token"] != token || delivered["password"] != password {
			t.Fatal("saved settings were not restored", err)
		}
	}
	before, err := env.m.store.readSettings(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = failingSettingsSealer{sealer}
	if err := env.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.m.mergedSettings(ctx, rec.ID); !errors.Is(err, ErrDisabled) {
		t.Fatal("migration failure did not quarantine settings", err)
	}
	after, err := env.m.store.readSettings(ctx, rec.ID)
	if err != nil || before != after {
		t.Fatal("failed migration changed stored settings", err)
	}
	env.m.store.sealer = sealer
	if _, ok := env.m.retryPluginSettings(ctx, rec.ID, false); !ok {
		t.Fatal("migration did not recover")
	}
	check("old-token", "old-password")
	first, err := env.m.store.readSettings(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.m.store.migrateSettingsSecrets(ctx, rec); err != nil {
		t.Fatal(err)
	}
	second, err := env.m.store.readSettings(ctx, rec.ID)
	if err != nil || first != second {
		t.Fatal("restarting changed migrated settings", err)
	}
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"token": savedSecret, "password": "new-password", "label": "keep"}); err != nil {
		t.Fatal(err)
	}
	check("old-token", "new-password")
}

func TestInstallUpdatesSavedCredentials(t *testing.T) {
	env := newTestEnv(t)
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = sealer
	ctx := t.Context()
	p, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: helloManifest("1.0.0"), Files: helloFiles()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ incoming, want string }{
		{savedSecret, ""}, {"first", "first"}, {"replacement", "replacement"},
		{savedSecret, "replacement"}, {"", ""},
	} {
		rec, err := env.m.Install(ctx, p, InstallOptions{Settings: map[string]any{"api_token": tc.incoming}})
		if err != nil {
			t.Fatal(err)
		}
		row, err := env.m.store.settings(ctx, rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, inPublic := row.Settings["api_token"]
		stored := row.Secrets["api_token"]
		if inPublic || (tc.want != "" && !config.IsSealed(stored)) {
			t.Fatal("credential was not kept separate and sealed")
		}
		merged, err := env.m.mergedSettings(ctx, rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := merged["api_token"].(string); got != tc.want {
			t.Fatal("install did not apply the expected credential")
		}
	}
}

var errTestSettingsSeal = errors.New("test settings sealing failure")

type failingSettingsSealer struct{ config.FieldSealer }

func (failingSettingsSealer) SealField(string, ...string) (string, error) {
	return "", errTestSettingsSeal
}

func TestRuntimeSettingsCacheAcrossNodes(t *testing.T) {
	ctx := context.Background()
	reads, stats := store.WithQueryStats(ctx)
	hub := clusterbus.NewHub()
	db := store.OpenTest(t)
	first, err := New(Deps{DB: db, Bus: hub.Node("first")})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	second, err := New(Deps{DB: db, Bus: hub.Node("second"), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	unsubscribe := second.SubscribeInvalidations()
	defer unsubscribe()

	write := func(value string) {
		t.Helper()
		row := settingsRow{Settings: map[string]any{"nested": map[string]any{"value": value}}}
		if err := first.store.putSettings(ctx, "test", row); err != nil {
			t.Fatal(err)
		}
	}
	read := func(want string) {
		t.Helper()
		row, err := second.store.requestSettings(reads, "test")
		if err != nil {
			t.Fatal(err)
		}
		nested, _ := row.Settings["nested"].(map[string]any)
		if nested["value"] != want {
			t.Fatalf("settings = %v, want %s", row.Settings, want)
		}
		nested["value"] = "caller mutation"
	}

	write("initial")
	for range 20 {
		read("initial")
	}
	if stats.Queries() > 2 {
		t.Fatalf("settings reads exceeded query ceiling: %d", stats.Queries())
	}
	write("saved on another node")
	read("saved on another node")
	hub.Kill("second")
	write("saved during disconnect")
	// While the second node's listener is down it cannot hear of the
	// write, so it honestly keeps serving the stale value.
	read("saved on another node")
	hub.Node("second")
	hub.Resync("second")
	read("saved during disconnect")
	hub.Kill("second")
	write("saved without notification")
	if store.DialectOf(db) == store.Postgres {
		// On PostgreSQL this cache stays correct through NOTIFY plus a
		// resync when the LISTEN connection reconnects. There is
		// deliberately no TTL fallback: no amount of elapsed time may
		// hide a missed invalidation, so the stale value is still
		// served until the node reconnects and resyncs.
		now = now.Add(time.Hour)
		read("saved during disconnect")
		hub.Node("second")
		hub.Resync("second")
		read("saved without notification")
		return
	}
	now = now.Add(second.store.settingsCacheTTL)
	read("saved without notification")
}
