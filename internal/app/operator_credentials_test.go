package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

func TestMetadataAndAICredentialRoutes(t *testing.T) {
	newProxy := func(key string, requests *atomic.Int64) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			var got, response string
			switch r.URL.Path {
			case "/tmdb/configuration":
				got = r.URL.Query().Get("api_key")
				response = "{}"
			case "/tvdb/login":
				var body struct {
					Key string `json:"apikey"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				got = body.Key
				response = `{"status":"success","data":{"token":"` + key + `"}}`
			case "/tvdb/search":
				got = r.Header.Get("Authorization")
				key := "Bearer " + key
				if got != key {
					t.Errorf("TVDB bearer = %q, want %q", got, key)
				}
				_, _ = io.WriteString(w, `{"status":"success","data":[]}`)
				return
			case "/ai/chat/completions":
				got = r.Header.Get("Authorization")
				if got != "Bearer "+key {
					t.Errorf("AI bearer = %q, want key %q", got, key)
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
				return
			default:
				t.Errorf("unexpected proxy request %s", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			if got != key {
				t.Errorf("%s received key %q, want %q", r.URL.Path, got, key)
			}
			_, _ = io.WriteString(w, response)
		}))
	}
	var operatorRequests, ownerRequests atomic.Int64
	operatorProxy := newProxy("operator-key", &operatorRequests)
	defer operatorProxy.Close()
	ownerProxy := newProxy("owner-key", &ownerRequests)
	defer ownerProxy.Close()
	ownerURL, err := url.Parse(ownerProxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	prev := egress.Current()
	t.Cleanup(func() { egress.Set(prev) })
	egress.Set(egress.Policy{Enabled: true, Metadata: true, Proxy: ownerURL})

	keyFile := filepath.Join(t.TempDir(), "metadata-key")
	if err := os.WriteFile(keyFile, []byte("operator-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_OPERATOR_PROXY", operatorProxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv(tmdb.APIKeyEnv, "")
	t.Setenv(tvdb.APIKeyEnv, "")
	t.Setenv(tmdb.DefaultAPIKeyEnv, "")
	t.Setenv(tmdb.DefaultAPIKeyEnv+"_FILE", keyFile)
	t.Setenv(tvdb.DefaultAPIKeyEnv, "operator-key")
	t.Setenv(tmdb.BaseURLEnv, "http://metadata.example.invalid/tmdb")
	t.Setenv(tvdb.BaseURLEnv, "http://metadata.example.invalid/tvdb")
	t.Setenv(config.AIBaseURLEnv, "http://models.example.invalid/ai")
	t.Setenv(config.AIModelEnv, "test-model")
	t.Setenv(config.AIAPIKeyEnv, "operator-key")

	tm := tmdb.NewFromConfig(config.Catalog{}, quietLog(), tmdb.WithMaxRetries(0))
	defer tm.Close()
	var savedTVDBKey string
	tv := tvdb.NewConfigSource(t.TempDir(), func() (string, string) { return savedTVDBKey, "en" })
	ai := llm.NewClient(llm.ClientOptions{})
	check := func(title string) {
		t.Helper()
		if err := tm.GetJSON(t.Context(), "/configuration", nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := tv.Search(t.Context(), core.MetadataSearch{Title: title}); err != nil {
			t.Fatal(err)
		}
		if _, err := ai.Chat(t.Context(), []llm.Message{{Role: "user", Content: "ping"}}, false); err != nil {
			t.Fatal(err)
		}
	}
	check("operator")
	tm.UpdateConfig(config.Catalog{TMDBKey: "owner-key"})
	savedTVDBKey = "owner-key"
	ai.UpdateConfig(config.LLM{Enabled: true, BaseURL: "http://models.example.invalid/ai", Model: "test-model", APIKey: "owner-key"})
	check("owner")
	if operatorRequests.Load() != 4 || ownerRequests.Load() != 4 {
		t.Fatalf("operator proxy requests %d, owner proxy requests %d", operatorRequests.Load(), ownerRequests.Load())
	}
}
