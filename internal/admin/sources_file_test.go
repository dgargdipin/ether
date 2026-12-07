package admin_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestSourcesFileConsoleRoundTrip(t *testing.T) {
	dir := t.TempDir()
	open := func() *config.Store {
		t.Helper()
		store, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	saved := open()
	if err := saved.Update(func(c *config.Config) error {
		seededConfig(c)
		c.Debrid.Providers = []config.DebridProvider{{ID: "account", Name: "Saved debrid", Kind: "torbox", APIKey: "saved-key"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_TEST_NEWS_PASSWORD", "mounted-\"news-password")
	write("account.key", "mounted-debrid-key\r\n")
	path := write("sources.json", `{
		"usenet":{"providers":[{"id":"p1","name":"Mounted news","host":"file.example.com","port":563,"tls":true,"password":"${ETHER_TEST_NEWS_PASSWORD}","connections":10,"priority":15}]},
		"debrid":{"providers":[{"id":"account","name":"Mounted debrid","kind":"torbox","apiKeyFile":"account.key","priority":20}]},
		"indexers":[{"id":"i1","name":"Mounted indexer","url":"https://file.example.com?apikey=mounted-url-key","apiKey":"mounted-indexer-key","priority":30,"timeoutSeconds":75},{"id":"torrent","name":"Mounted Torznab","url":"https://torrent.example.com","protocol":"torrent","priority":40}]
	}`)
	t.Setenv(config.SourcesFileEnv, path)
	store := open()
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	bootReq := req(http.MethodGet, "/ether/api/bootstrap", "")
	bootReq.Header.Set("Authorization", "Bearer "+ownerToken)
	boot := serve(h, bootReq)
	if !strings.Contains(boot.Body.String(), `"sourcesFile":{"usenet":["p1"],"debrid":["account"],"indexers":["i1","torrent"]}`) {
		t.Fatal("bootstrap did not identify mounted rows")
	}
	before := store.Get()
	for _, p := range before.Usenet.Providers {
		if p.ID == "p1" && p.Password != "mounted-\"news-password" {
			t.Fatal("environment password was not resolved")
		}
	}
	if before.Debrid.Providers[0].APIKey != "mounted-debrid-key" {
		t.Fatal("secret file was not resolved")
	}
	target := "/ether/api/config"
	response := serve(h, req(http.MethodGet, target, ""))
	var envelope struct{ Config map[string]json.RawMessage }
	decode(t, response, &envelope)
	if strings.Contains(response.Body.String(), "mounted-indexer-key") || strings.Contains(response.Body.String(), "mounted-debrid-key") || strings.Contains(response.Body.String(), "news-password") || strings.Contains(response.Body.String(), "mounted-url-key") {
		t.Fatal("console exposed a mounted credential")
	}
	for section, body := range map[string]string{
		"/usenet": `{"providers":[]}`, "/debrid": `{"providers":[]}`, "/indexers": `[]`,
	} {
		rec := serve(h, req(http.MethodPut, target+section, body))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "set by the sources file") {
			t.Fatalf("%s lock response: %d %s", section, rec.Code, rec.Body)
		}
	}
	var indexers []json.RawMessage
	if err := json.Unmarshal(envelope.Config["indexers"], &indexers); err != nil {
		t.Fatal(err)
	}
	if len(indexers) == 0 || !strings.Contains(string(indexers[0]), `"timeoutSeconds":75`) {
		t.Fatalf("console did not receive the mounted indexer timeout: %s", envelope.Config["indexers"])
	}
	indexers[0] = mustReplace(t, indexers[0], "timeoutSeconds", 90)
	edited, err := json.Marshal(indexers)
	if err != nil {
		t.Fatal(err)
	}
	rejected := serve(h, req(http.MethodPut, target+"/indexers", string(edited)))
	if rejected.Code != http.StatusBadRequest || !strings.Contains(rejected.Body.String(), "set by the sources file") {
		t.Fatalf("mounted timeout edit: %d %s", rejected.Code, rejected.Body)
	}
	// Echo the redacted rows unchanged alongside a real edit, as the console does.
	envelope.Config["debrid"] = mustReplace(t, envelope.Config["debrid"], "cachedOnly", true)
	body, err := json.Marshal(envelope.Config)
	if err != nil {
		t.Fatal(err)
	}
	rec := serve(h, req(http.MethodPut, target, string(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("console save failed: %d %s", rec.Code, rec.Body)
	}
	restarted := open().Get()
	if !restarted.Debrid.CachedOnly || !reflect.DeepEqual(restarted.Indexers, before.Indexers) {
		t.Fatal("restart did not retain declarations and the unrelated edit")
	}
	t.Setenv(config.SourcesFileEnv, "")
	restored := open().Get()
	original := saved.Get()
	if !reflect.DeepEqual(restored.Indexers, original.Indexers) ||
		!reflect.DeepEqual(restored.Usenet.Providers, original.Usenet.Providers) ||
		!reflect.DeepEqual(restored.Debrid.Providers, original.Debrid.Providers) {
		t.Fatal("removing the file did not restore the saved source lists exactly")
	}
	t.Setenv(config.SourcesFileEnv, path)
	t.Setenv(operatorpolicy.FileEnv, write("policy.json", `{"lock":{"usenet.providers":[]}}`))
	if _, err := config.Open(dir); err == nil || !strings.Contains(err.Error(), "usenet.providers conflicts") {
		t.Fatalf("competing whole-list lock did not fail at startup: %v", err)
	}
}

func TestEnvironmentProviderConsoleLock(t *testing.T) {
	t.Setenv(config.DebridProvidersEnv, `[{"id":"environment-account","kind":"torbox","apiKey":"test-account-key"}]`)
	store, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *config.Config) error {
		c.Plex.Token = ownerToken
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	bootReq := req(http.MethodGet, "/ether/api/bootstrap", "")
	bootReq.Header.Set("Authorization", "Bearer "+ownerToken)
	boot := serve(h, bootReq)
	if !strings.Contains(boot.Body.String(), `"debridEnvironment":["environment-account"]`) ||
		strings.Contains(boot.Body.String(), "test-account-key") {
		t.Fatal("bootstrap did not identify the environment-owned account safely")
	}
	target := "/ether/api/config/debrid"
	response := serve(h, req(http.MethodGet, "/ether/api/config", ""))
	if !strings.Contains(response.Body.String(), "environment-account") || strings.Contains(response.Body.String(), "test-account-key") {
		t.Fatal("console did not receive the masked environment-owned account")
	}
	rejected := serve(h, req(http.MethodPut, target, `{"providers":[]}`))
	if rejected.Code != http.StatusBadRequest || !strings.Contains(rejected.Body.String(), config.DebridProvidersEnv) {
		t.Fatalf("removing an environment-owned row returned %d: %s", rejected.Code, rejected.Body)
	}
}

func TestConsoleIndexerTimeoutPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *config.Config) error {
		seededConfig(c)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	put := func(seconds int) *httptest.ResponseRecorder {
		t.Helper()
		rows := store.Clone().Indexers
		rows[0].TimeoutSeconds = seconds
		body, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		return serve(h, req(http.MethodPut, "/ether/api/config/indexers", string(body)))
	}
	for _, invalid := range []int{-1, 301} {
		if rec := put(invalid); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "indexers[0].timeoutSeconds") {
			t.Fatalf("timeout %d: %d %s", invalid, rec.Code, rec.Body)
		}
	}
	if rec := put(75); rec.Code != http.StatusOK {
		t.Fatalf("save timeout: %d %s", rec.Code, rec.Body)
	}
	reopened, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Get().Indexers[0].TimeoutSeconds; got != 75 {
		t.Fatalf("timeout after restart = %d, want 75", got)
	}
}
