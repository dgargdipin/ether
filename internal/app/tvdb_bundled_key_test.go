package app

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

// An existing server with no TheTVDB key upgrades to a build that carries
// one. Its libraries keep the metadata provider and episode order they had;
// TheTVDB only becomes available to choose.
func TestBundledTVDBKeyKeepsExistingOrderingSource(t *testing.T) {
	prev := tvdb.BundledKey
	t.Cleanup(func() { tvdb.BundledKey = prev })
	t.Setenv(tvdb.APIKeyEnv, "")
	t.Setenv(tvdb.DefaultAPIKeyEnv, "")
	t.Setenv(tmdb.APIKeyEnv, "")
	t.Setenv(tmdb.DefaultAPIKeyEnv, "")

	for _, tc := range []struct {
		name    string
		catalog func(*config.Catalog)
	}{
		{"TMDB on", func(c *config.Catalog) { c.TMDBKey = "owner-tmdb-key" }},
		// The case that would flip: no other provider, so TheTVDB would
		// become the default if its key counted as "configured".
		{"TMDB off", func(c *config.Catalog) { c.TMDBDisabled = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tvdb.BundledKey = ""
			a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { tc.catalog(&c.Catalog) })
			libs := []core.Library{
				{ID: 1, Name: "TV", MediaType: core.TypeShow},
				{ID: 2, Name: "Movies", MediaType: core.TypeMovie},
				{ID: 3, Name: "Mixed"},
				// Chosen while an owner key existed, then the key was cleared.
				{ID: 4, Name: "Anime", MediaType: core.TypeShow, MetadataSource: string(core.MetadataTVDB)},
			}
			type state struct {
				source core.MetadataSourceID
				order  core.EpisodeOrder
			}
			snapshot := func() []state {
				out := make([]state, len(libs))
				for i, lib := range libs {
					out[i] = state{a.metadataSourceForLibrary(lib), a.episodeOrderForLibrary(lib).LibraryDefault}
				}
				return out
			}
			before := snapshot()

			tvdb.BundledKey = "bundled-tvdb-test-key"
			after := snapshot()
			for i := range before {
				if before[i] != after[i] {
					t.Fatalf("library %q changed from %+v to %+v when the build carried a TheTVDB key", libs[i].Name, before[i], after[i])
				}
				if after[i].source == core.MetadataTVDB || after[i].order.Source == core.MetadataTVDB {
					t.Fatalf("library %q moved to TheTVDB on its own", libs[i].Name)
				}
			}
			if a.validLibraryMetadataSource(core.TypeShow, string(core.MetadataTVDB)) {
				t.Fatal("TheTVDB counted as configured before the owner turned it on")
			}
			if a.cfg.Read().Catalog.TVDBBuiltIn {
				t.Fatal("the upgrade turned the built-in TheTVDB key on")
			}

			// The owner turns TheTVDB on: no key entry, and now it can be chosen.
			if err := a.cfg.Update(func(c *config.Config) error { c.Catalog.TVDBBuiltIn = true; return nil }); err != nil {
				t.Fatal(err)
			}
			if !a.validLibraryMetadataSource(core.TypeShow, string(core.MetadataTVDB)) {
				t.Fatal("TheTVDB was not available after the owner turned it on")
			}
			if got := a.metadataSourceForLibrary(libs[3]); got != core.MetadataTVDB {
				t.Fatalf("library that chose TheTVDB uses %q", got)
			}
			if tc.name == "TMDB on" {
				if got := a.metadataSourceForLibrary(libs[0]); got != core.MetadataTMDB {
					t.Fatalf("turning TheTVDB on moved a TMDB library to %q", got)
				}
			}
		})
	}
}

// Support bundles and problem reports scrub the keys a build carries.
func TestSupportSecretsCoverBundledKeys(t *testing.T) {
	prevTV, prevTM := tvdb.BundledKey, tmdb.BundledKey
	t.Cleanup(func() { tvdb.BundledKey, tmdb.BundledKey = prevTV, prevTM })
	tvdb.BundledKey, tmdb.BundledKey = "bundled-tvdb-secret", "bundled-tmdb-secret"
	secrets := strings.Join(supportSecrets(config.Config{}), "\n")
	for _, key := range []string{"bundled-tvdb-secret", "bundled-tmdb-secret"} {
		if !strings.Contains(secrets, key) {
			t.Fatalf("support redaction misses %q", key)
		}
	}
}
