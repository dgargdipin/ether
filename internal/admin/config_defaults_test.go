package admin_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plextv"
)

const configDefaultsFixture = "../../web/src/test/fixtures/config-defaults.json"
const configPathsFixture = "../../web/src/test/fixtures/config-paths.json"

func TestConfigComparisonDefaults(t *testing.T) {
	dataDir := t.TempDir()
	store, err := config.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	managedCert, managedKey := plextv.ManagedCertFiles(dataDir)
	customCert, customKey := filepath.Join(dataDir, "custom.crt"), filepath.Join(dataDir, "custom.key")
	for _, tc := range []struct {
		name, cert, key, defaultCert, defaultKey string
	}{
		{name: "unset"},
		{name: "managed", cert: managedCert, key: managedKey, defaultCert: managedCert, defaultKey: managedKey},
		{name: "custom", cert: customCert, key: customKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.Update(func(c *config.Config) error {
				seededConfig(c)
				c.SetupComplete = true
				c.Plex.CertFile, c.Plex.KeyFile = tc.cert, tc.key
				c.Server.FriendlyName = "Owner's server"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			r := req(http.MethodGet, "/ether/api/config?include=defaults", "")
			r.Header.Set("X-Plex-Token", ownerToken)
			rec := serve(h, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET config with defaults: %d %s", rec.Code, rec.Body)
			}
			var body struct {
				Config   config.Config `json:"config"`
				Defaults config.Config `json:"defaults"`
			}
			decode(t, rec, &body)
			if body.Config.Server.MachineIdentifier == "" ||
				body.Config.Server.MachineIdentifier != body.Defaults.Server.MachineIdentifier ||
				body.Config.Plex.ClientIdentifier != body.Defaults.Plex.ClientIdentifier {
				t.Fatal("comparison defaults must retain the generated identities")
			}
			if body.Config.Plex.CertFile != tc.cert || body.Config.Plex.KeyFile != tc.key ||
				body.Defaults.Plex.CertFile != tc.defaultCert || body.Defaults.Plex.KeyFile != tc.defaultKey {
				t.Fatalf("unexpected TLS paths in config or defaults: %+v", tc)
			}
			if body.Config.Server.FriendlyName == body.Defaults.Server.FriendlyName {
				t.Fatal("the owner-edited server name must differ from the default")
			}
		})
	}
}

func TestConfigDefaultsEndpoint(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	store, err := config.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *config.Config) error { seededConfig(c); c.SetupComplete = true; return nil }); err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})

	// Without the owner token it is refused like GET /api/config.
	if rec := serve(h, req(http.MethodGet, "/ether/api/config/defaults", "")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated defaults: %d, want 401", rec.Code)
	}
	// "defaults" is not a config section: the literal route must win.
	r := req(http.MethodGet, "/ether/api/config/defaults", "")
	r.Header.Set("X-Plex-Token", ownerToken)
	rec := serve(h, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET defaults: %d %s", rec.Code, rec.Body)
	}
	var env struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	decode(t, rec, &env)
	for _, k := range []string{"cache", "server"} {
		if len(env.Config[k]) == 0 {
			t.Fatalf("defaults missing config.%s", k)
		}
	}
	body := rec.Body.String()
	for _, secret := range []string{ownerToken, "pw-one", "ix-key", "tmdb-key", "llm-key", "os-key"} {
		if strings.Contains(body, secret) {
			t.Fatalf("secret %q in defaults", secret)
		}
	}

	fixture, err := configDefaultsFixtureJSON(body, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("UPDATE_FIXTURES") != "" {
		if err := os.WriteFile(configDefaultsFixture, fixture, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(configDefaultsFixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, fixture) {
		t.Fatal("web/src/test/fixtures/config-defaults.json is out of date; run with UPDATE_FIXTURES=1")
	}
}

func configDefaultsFixtureJSON(body, dataDir string) ([]byte, error) {
	// Replace the JSON-escaped directory prefix, including its native separator.
	// Windows paths contain doubled backslashes in the response body.
	dirJSON, _ := json.Marshal(dataDir + string(filepath.Separator))
	fixed := strings.ReplaceAll(body, string(dirJSON[1:len(dirJSON)-1]), "/var/lib/ether/")
	// Random identities are generated per run; keep them out of the fixture.
	fixed = regexp.MustCompile(`"(machineIdentifier|clientIdentifier)": ?"[0-9a-f]+"`).
		ReplaceAllString(fixed, `"$1":"fixed"`)
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, []byte(strings.TrimSpace(fixed)), "", "  "); err != nil {
		return nil, err
	}
	pretty.WriteByte('\n')
	return pretty.Bytes(), nil
}

// collectConfigPaths adds the dot path of every JSON field reachable in t by
// following structs and pointers to structs. Slices, maps and scalars are
// leaves. Embedded structs without a json name are flattened, like encoding/json.
func collectConfigPaths(t reflect.Type, prefix string, out map[string]bool, seen map[reflect.Type]bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || seen[t] {
		return
	}
	seen[t] = true
	defer delete(seen, t)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if f.Anonymous && name == "" {
			if ft.Kind() == reflect.Struct {
				collectConfigPaths(ft, prefix, out, seen)
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		path := prefix + name
		out[path] = true
		collectConfigPaths(ft, path+".", out, seen)
	}
}

func TestConfigPathsFixture(t *testing.T) {
	set := map[string]bool{}
	collectConfigPaths(reflect.TypeOf(config.Config{}), "", set, map[reflect.Type]bool{})
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if len(paths) < 50 || !set["cache.prefetchNextEpisode"] {
		t.Fatalf("path walk looks wrong: %d paths", len(paths))
	}
	got, err := json.MarshalIndent(paths, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if os.Getenv("UPDATE_FIXTURES") != "" {
		if err := os.WriteFile(configPathsFixture, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(configPathsFixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, got) {
		t.Fatal("web/src/test/fixtures/config-paths.json is out of date; run with UPDATE_FIXTURES=1")
	}
}
