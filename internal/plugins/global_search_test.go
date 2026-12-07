package plugins

import (
	"encoding/json"
	"testing"
)

func TestPluginGlobalSearchParticipation(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	rec := env.installHello(t, "1.0.0")
	saveDeclaration := func(declaration *SearchDecl) {
		t.Helper()
		rec.Manifest.Ether.Search = declaration
		raw, err := json.Marshal(rec.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		rec.ManifestRaw = raw
		if err := env.m.store.upsert(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if !env.m.PluginInGlobalSearch(ctx, rec.ID) {
		t.Fatal("an undeclared plugin should participate")
	}

	off := false
	saveDeclaration(&SearchDecl{Global: &off})
	if env.m.PluginInGlobalSearch(ctx, rec.ID) {
		t.Fatal("a plugin that declares global false should be excluded")
	}

	schema := json.RawMessage(`{"fields":[{"key":"includeInSearch","kind":"bool","default":true}]}`)
	saveDeclaration(&SearchDecl{GlobalSetting: "includeInSearch"})
	if err := validateGlobalSearchSetting(rec.Manifest, schema); err != nil {
		t.Fatal(err)
	}
	if err := validateGlobalSearchSetting(rec.Manifest, nil); err == nil {
		t.Fatal("a setting binding requires a declared boolean")
	}
	row, err := env.m.store.settings(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	row.Schema = schema
	if err := env.m.store.putSettings(ctx, rec.ID, row); err != nil {
		t.Fatal(err)
	}
	if !env.m.PluginInGlobalSearch(ctx, rec.ID) {
		t.Fatal("the bound setting defaults to enabled")
	}
	for _, enabled := range []bool{false, true} {
		if fields, err := env.m.Configure(ctx, rec.ID, map[string]any{"includeInSearch": enabled}); err != nil || len(fields) > 0 {
			t.Fatalf("configure: %v %v", fields, err)
		}
		if got := env.m.PluginInGlobalSearch(ctx, rec.ID); got != enabled {
			t.Fatalf("with setting %t, got %t", enabled, got)
		}
	}
}
