package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDatabaseTransferCheckNamesAnOccupiedTable(t *testing.T) {
	target, ok := store.NewTestPostgresTarget(t)
	if !ok {
		t.Skip("requires a disposable PostgreSQL target")
	}
	db, err := sql.Open(store.PostgresDriverName, target)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), "CREATE TABLE catalog_titles (example TEXT)"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv(config.DatabaseModeEnv, "")
	a := setupTestApp(t, true)
	a.opts.clusterSetup.move = &databaseMove{status: databaseMoveStatus{State: "idle"}}
	a.opts.clusterSetup.check = clusterconfig.CheckSetup
	for _, tc := range []struct {
		handler http.Handler
		route   string
		code    string
	}{
		{a.handleDatabaseTransition("check"), "/database/check", "database_move"},
		{a.clusterSetupHandler(), "/setup/check", "cluster_setup"},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.route,
			strings.NewReader(`{"mode":"create","databaseUrl":`+quoteJSON(target)+`}`))
		res := httptest.NewRecorder()
		tc.handler.ServeHTTP(res, req)
		var body struct {
			Error struct {
				Code    string
				Message string
				Params  map[string]string
			}
		}
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || res.Code != http.StatusBadRequest ||
			body.Error.Code != tc.code || !strings.Contains(body.Error.Message, "{name}") ||
			len(body.Error.Params) != 1 || !strings.Contains(body.Error.Params["name"], "catalog_titles") ||
			strings.Contains(res.Body.String(), target) {
			t.Fatalf("%s did not return the named transfer notice: status %d, error code %q", tc.route, res.Code, body.Error.Code)
		}
	}
}

// A fresh server switched to PostgreSQL from the setup wizard keeps what
// setup wrote so far, skips the backup, and the wizard carries on against
// PostgreSQL. It runs the real Serve loop, so the switch goes through the
// same stop, copy, BeforeSwitch and restart path as a later move.
func TestFirstRunSwitchToPostgresKeepsSetupData(t *testing.T) {
	pgURL := firstRunSchemaURL(t)
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv(config.DatabaseModeEnv, "")
	dir := t.TempDir()
	var logs syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	base, _ := serveInBackgroundWithLogger(t, dir, freePort(t), logger)

	call := func(method, path, body, token string) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, base+"/ether/api"+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Ether-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("X-Ether-Admin-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	must := func(method, path, body, token string) []byte {
		t.Helper()
		code, raw := call(method, path, body, token)
		if code/100 != 2 {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	type databaseState struct {
		Engine        string             `json:"engine"`
		MoveAvailable bool               `json:"moveAvailable"`
		Move          databaseMoveStatus `json:"move"`
	}
	readDatabase := func(token string) (databaseState, bool) {
		code, raw := call("GET", "/database", "", token)
		var st databaseState
		return st, code == 200 && json.Unmarshal(raw, &st) == nil
	}

	deadline := time.Now().Add(2 * time.Minute)
	for {
		st, raw := fetchStatus(t, base)
		if st.Ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Ether did not start; last status %s", raw)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Before the owner exists the wizard reads the choice with setup access.
	if st, ok := readDatabase(""); !ok || st.Engine != "sqlite" || !st.MoveAvailable {
		t.Fatalf("first-run database state = %+v (read %v)", st, ok)
	}

	// The wizard steps before the database choice: the owner account and
	// the household language.
	var auth struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(must("POST", "/setup/local", `{"username":"first-owner","password":"first-owner-test-password"}`, ""), &auth); err != nil || auth.Token == "" {
		t.Fatalf("owner token: %v", err)
	}
	token := auth.Token
	var current struct {
		Config map[string]any `json:"config"`
	}
	if err := json.Unmarshal(must("GET", "/config", "", token), &current); err != nil {
		t.Fatal(err)
	}
	cfg := current.Config
	cfg["catalog"].(map[string]any)["language"] = "fr-FR"
	cfg["catalog"].(map[string]any)["region"] = "FR"
	body, _ := json.Marshal(cfg)
	must("PUT", "/config", string(body), token)
	putLanguages := func(audio string) {
		t.Helper()
		var prefs map[string]any
		if err := json.Unmarshal(must("GET", "/stream-preferences/0", "", token), &prefs); err != nil {
			t.Fatal(err)
		}
		prefs["audioLanguages"], prefs["subtitleLanguages"] = []string{audio}, []string{"en"}
		body, _ := json.Marshal(prefs)
		must("PUT", "/stream-preferences/0", string(body), token)
	}
	putLanguages("fr")

	// Once an owner exists, a tokenless request no longer reaches it.
	if code, _ := call("GET", "/database", "", ""); code == 200 {
		t.Fatal("database state readable without the owner token after the owner was created")
	}
	must("POST", "/database/check", `{"databaseUrl":`+quoteJSON(pgURL)+`}`, token)
	started := time.Now()
	var accepted databaseMoveStatus
	if err := json.Unmarshal(must("POST", "/database/move", `{"databaseUrl":`+quoteJSON(pgURL)+`}`, token), &accepted); err != nil {
		t.Fatal(err)
	}
	if !accepted.FirstRun || accepted.Stage != "prepare" || accepted.State != "running" {
		t.Fatalf("accepted move = %+v, want a first-run move without a backup stage", accepted)
	}
	if wait := time.Since(started); wait > 15*time.Second {
		t.Fatalf("the move request stayed open for %s", wait)
	}

	deadline = time.Now().Add(3 * time.Minute)
	for {
		st, ok := readDatabase(token)
		if ok && st.Move.State == "failed" {
			for line := range strings.Lines(logs.String()) {
				// These two records omit row values and connection details.
				if strings.Contains(line, `"msg":"database move: verification mismatch"`) ||
					strings.Contains(line, `"msg":"store: SQLite stopped recording changes for the database move"`) {
					t.Log(strings.TrimSpace(line))
				}
			}
			t.Fatalf("first-run switch failed: %+v", st.Move)
		}
		if ok && st.Engine == "postgres" && st.Move.State == "complete" {
			if !st.Move.FirstRun || st.MoveAvailable {
				t.Fatalf("after the switch = %+v", st)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("switch never completed; last %+v", st)
		}
		time.Sleep(200 * time.Millisecond)
	}

	if entries, err := os.ReadDir(filepath.Join(dir, "backups")); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".zip") {
				t.Fatalf("first-run switch made a backup: %s", entry.Name())
			}
		}
	}
	saved, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	onDisk := saved.Get().Database
	saved.Close()
	if !onDisk.IsPostgres() || onDisk.Mode != config.DatabaseModeStandalone {
		t.Fatalf("config.json database = %+v", onDisk.Redacted())
	}
	if _, err := os.Stat(filepath.Join(dir, "ether.db")); err != nil {
		t.Fatalf("the SQLite file must stay in the data folder: %v", err)
	}

	// The wizard resumes on PostgreSQL: the same owner token works, setup is
	// still open, and what the earlier steps wrote is there.
	var status struct {
		SetupComplete bool `json:"setupComplete"`
	}
	if err := json.Unmarshal(must("GET", "/setup/status", "", token), &status); err != nil || status.SetupComplete {
		t.Fatalf("setup status after the switch: complete=%v err=%v", status.SetupComplete, err)
	}
	var boot struct {
		OwnerConfigured bool `json:"ownerConfigured"`
	}
	if err := json.Unmarshal(must("GET", "/bootstrap", "", token), &boot); err != nil || !boot.OwnerConfigured {
		t.Fatalf("owner after the switch: %v %v", boot.OwnerConfigured, err)
	}
	var after struct {
		Config struct {
			Catalog struct {
				Language string `json:"language"`
				Region   string `json:"region"`
			} `json:"catalog"`
		} `json:"config"`
	}
	if err := json.Unmarshal(must("GET", "/config", "", token), &after); err != nil ||
		after.Config.Catalog.Language != "fr-FR" || after.Config.Catalog.Region != "FR" {
		t.Fatalf("catalogue language after the switch = %+v (%v)", after.Config.Catalog, err)
	}
	var prefs struct {
		AudioLanguages    []string `json:"audioLanguages"`
		SubtitleLanguages []string `json:"subtitleLanguages"`
	}
	if err := json.Unmarshal(must("GET", "/stream-preferences/0", "", token), &prefs); err != nil ||
		strings.Join(prefs.AudioLanguages, ",") != "fr" || strings.Join(prefs.SubtitleLanguages, ",") != "en" {
		t.Fatalf("household languages after the switch = %+v (%v)", prefs, err)
	}

	// The next wizard step writes to PostgreSQL.
	putLanguages("de")
	if err := json.Unmarshal(must("GET", "/stream-preferences/0", "", token), &prefs); err != nil || strings.Join(prefs.AudioLanguages, ",") != "de" {
		t.Fatalf("household languages written after the switch = %+v (%v)", prefs, err)
	}
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// firstRunSchemaURL is an empty schema whose search_path also reaches the
// test server's shared pg_trgm, as an owner's database does through public.
// The connection test requires the extension to be visible or installable,
// and on a shared test server another package has usually installed it.
func firstRunSchemaURL(t *testing.T) string {
	t.Helper()
	if base := os.Getenv(store.TestPostgresEnv); base != "" {
		if err := store.InstallTestPostgresExtensions(context.Background(), base); err != nil {
			t.Fatal(err)
		}
	}
	u, err := url.Parse(clusterSchemaURL(t))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", q.Get("search_path")+",ether_test_extensions")
	u.RawQuery = q.Encode()
	return u.String()
}
