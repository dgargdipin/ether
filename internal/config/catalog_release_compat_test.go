package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatalogReleaseMigration(t *testing.T) {
	for _, mode := range []string{ModePlayable, ModeDigital, ModeImmediate} {
		for _, gate := range []bool{false, true} {
			dir := t.TempDir()
			defaults := Defaults(dir)
			raw, _ := json.Marshal(map[string]any{"catalog": map[string]any{"gateMoviesByHomeRelease": gate, "showUpcomingEpisodes": true}, "availability": map[string]any{"mode": mode}})
			cfg, changed, err := decodeStartupConfig(defaults, raw, nil)
			want := mode
			if gate && mode == ModeImmediate {
				want = ModeDigital
			}
			if err != nil || !changed || cfg.Availability.EffectiveMode() != want || cfg.Catalog.ReleaseMode != want || !cfg.Catalog.ShowUpcomingEpisodes || cfg.Catalog.ShowUpcomingMovies {
				t.Fatalf("migration: %+v %v", cfg, err)
			}
			// Round-trip the actual settings file. The runtime config marshals
			// Automatic as -1, which startup deliberately rewrites on disk.
			store := &Store{path: filepath.Join(dir, "config.json"), credentialKey: make([]byte, 32)}
			if err := store.saveCfg(cfg); err != nil {
				t.Fatal(err)
			}
			encoded, err := os.ReadFile(store.path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "gateMoviesByHomeRelease") {
				t.Fatal("legacy field persisted")
			}
			plain, _, err := openDocument(encoded, store.credentialKey)
			if err != nil {
				t.Fatal(err)
			}
			again, changed, err := decodeStartupConfig(defaults, plain, nil)
			if err != nil || changed || again.Availability.EffectiveMode() != want {
				t.Fatalf("mode %s, legacy gate %t: reopened as %s (rewrite=%t, err=%v), want %s without a rewrite",
					mode, gate, again.Availability.EffectiveMode(), changed, err, want)
			}
		}
	}
}

func TestReleaseMigrationPersistsAndDefaultsAreOptIn(t *testing.T) {
	dir := t.TempDir()
	def := Defaults(dir)
	if def.Catalog.ShowUpcomingMovies || def.Catalog.ShowUpcomingEpisodes {
		t.Fatal("upcoming defaults enabled")
	}
	raw := []byte(`{"catalog":{"gateMoviesByHomeRelease":true},"availability":{"disableMovieEvidenceGate":true}}`)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if store.Get().Availability.EffectiveMode() != ModeDigital {
		t.Fatal("legacy immediate not migrated")
	}
	saved, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "gateMoviesByHomeRelease") {
		t.Fatal("legacy field kept")
	}
	loaded, err := Read(dir)
	if err != nil || loaded.Availability.EffectiveMode() != ModeDigital {
		t.Fatal("migration not persistent", err)
	}
}
