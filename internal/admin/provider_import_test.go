package admin_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/usenet"
)

func TestProviderImportNZBGet(t *testing.T) {
	const (
		previewPath  = "/ether/api/provider-import/preview?source=nzbget&mode=connect"
		applyPath    = "/ether/api/provider-import/apply"
		controlUser  = "fixture-admin"
		controlPass  = "fixture-control-password"
		providerPass = "fixture-provider-password"
	)
	nzbget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Method string
		}
		user, password, ok := r.BasicAuth()
		if !ok || user != controlUser || password != controlPass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/download/jsonrpc" || r.Method != http.MethodPost ||
			json.NewDecoder(r.Body).Decode(&call) != nil || call.Method != "config" {
			http.Error(w, "expected config JSON-RPC", http.StatusBadRequest)
			return
		}
		type option struct{ Name, Value string }
		options := []option{
			{"ControlPassword", controlPass},
			{"Server1.Host", "news.example.com"}, {"Server1.Port", "563"}, {"Server1.Username", "u1"},
			{"Server2.Name", "Good"}, {"Server2.Host", "good.example.net"}, {"Server2.Port", "563"},
			{"Server2.Username", "fixture-account"}, {"Server2.Password", providerPass},
			{"Server2.Level", "2"}, {"Server2.Encryption", "yes"}, {"Server2.Connections", "18"},
			{"Server3.Host", "bad.example.net"}, {"Server3.Username", "fixture-account"}, {"Server3.Password", providerPass},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": options, "error": nil, "id": 1})
	}))
	defer nzbget.Close()

	store := newStore(t, seededConfig)
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), TestUsenet: func(_ context.Context, p config.UsenetProvider) error {
		if p.Password != providerPass {
			return errors.New("wrong fixture credential")
		}
		if p.Host == "bad.example.net" {
			return &usenet.ProviderError{Kind: usenet.ProblemAuth, Message: "deliberately unsafe tester error " + p.Password}
		}
		return nil
	}})
	input, _ := json.Marshal(map[string]string{"url": nzbget.URL + "/download/", "username": controlUser, "password": controlPass})
	previewReq := req("POST", previewPath, string(input))
	if got := serve(h, previewReq).Code; got != http.StatusForbidden {
		t.Fatalf("tokenless setup preview status = %d", got)
	}
	previewReq.Header.Set("X-Ether-Admin-Token", ownerToken)
	previewReq.Header.Del("X-Ether-Request")
	if got := serve(h, previewReq).Code; got != http.StatusForbidden {
		t.Fatalf("preview without CSRF status = %d", got)
	}
	previewReq.Header.Set("X-Ether-Request", "1")
	w := serve(h, previewReq)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), controlPass) || strings.Contains(w.Body.String(), providerPass) {
		t.Fatalf("preview unsuccessful or disclosed a secret, status %d", w.Code)
	}
	var preview struct {
		Token string
		Rows  []struct {
			Index     int
			Host      string
			Secret    string
			Duplicate bool
			Backfill  bool
		}
	}
	decode(t, w, &preview)
	if len(preview.Rows) != 3 || preview.Token == "" || !preview.Rows[0].Duplicate ||
		preview.Rows[2].Secret != "••••word" || !preview.Rows[2].Backfill {
		t.Fatal("preview did not mask credentials, flag the duplicate or map the backup level")
	}

	payload, _ := json.Marshal(map[string]any{"token": preview.Token, "indexes": []int{0, 1, 2}})
	apply := func() *httptest.ResponseRecorder {
		r := req("POST", applyPath, string(payload))
		r.Header.Set("X-Ether-Admin-Token", ownerToken)
		return serve(h, r)
	}
	w = apply()
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), providerPass) {
		t.Fatalf("apply unsuccessful or disclosed a secret, status %d", w.Code)
	}
	var applied struct {
		Results []struct {
			Status, Reason, ID string
		}
	}
	decode(t, w, &applied)
	if len(applied.Results) != 3 || applied.Results[0].Status != "present" ||
		applied.Results[1].Status != "failed" || applied.Results[1].Reason != "auth" ||
		applied.Results[2].Status != "added" || applied.Results[2].ID == "" {
		t.Fatal("expected present, failed and added results")
	}
	providers := store.Get().Usenet.Providers
	if len(providers) != 3 || providers[2].ID != applied.Results[2].ID || providers[2].Host != "good.example.net" ||
		providers[2].Password != providerPass || !providers[2].TLS || !providers[2].Backfill || providers[2].Connections != 18 {
		t.Fatal("the checked account was not persisted with complete settings")
	}
	if got := apply().Code; got != http.StatusGone {
		t.Fatalf("replayed apply status = %d", got)
	}
}

func TestOperatorPolicyRejectsDebridProviderImportBeforeProbe(t *testing.T) {
	t.Setenv(operatorpolicy.DebridKindsEnv, "torbox")
	store := newStore(t, seededConfig)
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), TestDebrid: func(_ context.Context, _ config.DebridProvider) error {
		t.Error("blocked provider reached probe")
		return nil
	}})
	ownerReq := func(path, body string) *http.Request {
		r := req("POST", path, body)
		r.Header.Set("X-Ether-Admin-Token", ownerToken)
		return r
	}
	rec := serve(h, ownerReq("/api/provider-import/preview?source=decypharr", `{"debrids":[{"provider":"realdebrid","api_key":"test-key"}]}`))
	var preview struct {
		Token string
		Rows  []struct{ Problem string }
	}
	decode(t, rec, &preview)
	if rec.Code != 200 || len(preview.Rows) != 1 || preview.Rows[0].Problem != "operator_policy" {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	rec = serve(h, ownerReq("/api/provider-import/apply", `{"token":"`+preview.Token+`","indexes":[0]}`))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"reason":"operator_policy"`) {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
}
