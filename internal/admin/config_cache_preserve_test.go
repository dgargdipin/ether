package admin_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

// A full-document save from another section must not copy the effective
// shared policy (what GET returns) into the node-local cache.
func TestPutConfigWithoutCacheKeepsStoredCachePolicies(t *testing.T) {
	nasDir := t.TempDir()
	s := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.Cache.Storage = "shared"
		c.Cache.Dir = nasDir
		c.Cache.BudgetBytes = 1 << 30
		p := c.Cache
		p.Dir, p.Storage = "", ""
		p.BudgetBytes = 100 << 30
		c.SharedCache = &p
	})
	h := admin.NewHandler(admin.Deps{Config: s, IsOwnerToken: storedOwner(s)})
	rec := serve(h, req(http.MethodGet, "/ether/api/config", ""))
	var env struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	decode(t, rec, &env)
	delete(env.Config, "cache")
	env.Config["server"] = mustReplace(t, env.Config["server"], "friendlyName", "Den")
	raw, _ := json.Marshal(env.Config)
	if rec := serve(h, req(http.MethodPut, "/ether/api/config", string(raw))); rec.Code != http.StatusOK {
		t.Fatalf("PUT config: %d %s", rec.Code, rec.Body)
	}
	got := s.Get()
	if got.Server.FriendlyName != "Den" {
		t.Fatalf("section not saved: %q", got.Server.FriendlyName)
	}
	if got.Cache.BudgetBytes != 1<<30 || got.Cache.Dir != nasDir || got.Cache.Storage != "shared" {
		t.Fatalf("node-local cache changed: %+v", got.Cache)
	}
	if got.SharedCache == nil || got.SharedCache.BudgetBytes != 100<<30 {
		t.Fatalf("shared policy changed: %+v", got.SharedCache)
	}
}

func mustReplace(t *testing.T, raw json.RawMessage, key string, value any) json.RawMessage {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	obj[key] = value
	out, _ := json.Marshal(obj)
	return out
}

func TestConcurrentConfigSectionsPreserveBothEdits(t *testing.T) {
	s := newStore(t, seededConfig)
	validatingServer := make(chan struct{})
	releaseServer := make(chan struct{})
	var first sync.Once
	h := admin.NewHandler(admin.Deps{
		Config: s, IsOwnerToken: storedOwner(s),
		ValidateExtra: func(c config.Config, _ []string) []admin.FieldError {
			if c.Server.FriendlyName == "Den" {
				first.Do(func() {
					close(validatingServer)
					<-releaseServer
				})
			}
			return nil
		},
	})
	serverStatus := make(chan int, 1)
	go func() {
		serverStatus <- serve(h, req(http.MethodPut, "/ether/api/config/server", `{"friendlyName":"Den"}`)).Code
	}()
	<-validatingServer
	extrasBodyRead := make(chan struct{})
	extras := req(http.MethodPut, "/ether/api/config/extras", `{"enabled":false}`)
	extras.Body = &configTestBody{ReadCloser: extras.Body, read: extrasBodyRead}
	extrasStatus := make(chan int, 1)
	go func() { extrasStatus <- serve(h, extras).Code }()
	<-extrasBodyRead
	close(releaseServer)
	if a, b := <-serverStatus, <-extrasStatus; a != http.StatusOK || b != http.StatusOK {
		t.Fatalf("server and extras statuses = %d, %d", a, b)
	}
	onDisk, err := config.Read(filepath.Dir(s.Path()))
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []config.Config{s.Read(), onDisk} {
		if got.Server.FriendlyName != "Den" || got.Extras.Enabled {
			t.Fatal("concurrent section saves did not preserve both edits")
		}
	}
}

type configTestBody struct {
	io.ReadCloser
	read chan struct{}
}

func (b *configTestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		close(b.read)
	}
	return n, err
}

func TestPutConfigPersistenceFailureLeavesLiveConfigUnchanged(t *testing.T) {
	s := newStore(t, seededConfig)
	h := admin.NewHandler(admin.Deps{Config: s, IsOwnerToken: storedOwner(s)})
	var env struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	decode(t, serve(h, req(http.MethodGet, "/ether/api/config", "")), &env)
	env.Config["server"] = mustReplace(t, env.Config["server"], "friendlyName", "failed-write")
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	before := s.Get().Server.FriendlyName
	gen := s.Generation()
	published := false
	s.Subscribe(func(config.Config) { published = true })
	// An occupied directory at the destination forces the final rename to fail.
	if err := os.Rename(s.Path(), s.Path()+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.Path(), "occupied"), 0o755); err != nil {
		t.Fatal(err)
	}
	if rec := serve(h, req(http.MethodPut, "/ether/api/config", string(raw))); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed PUT config status = %d", rec.Code)
	}
	if s.Get().Server.FriendlyName != before || s.Generation() != gen || published {
		t.Fatal("failed PUT config published the candidate")
	}
}
