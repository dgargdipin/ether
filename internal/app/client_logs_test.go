package app

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/logfile"
)

func TestKeepClientLogWritesOneLine(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	var out bytes.Buffer
	a := &App{log: slog.New(slog.NewTextHandler(&out, nil)), clientLogs: logfile.NewClientLogs(dir)}
	in := frontend.ClientLog{
		Name: "clientlog-tv-20260102030405.log", Client: "Android TV\nlevel=ERROR " + strings.Repeat("x", 100), Version: "0.19.10",
		Viewer: "anna", Body: []byte("FATAL EXCEPTION: main\n"),
	}
	name, err := a.keepClientLog(context.Background(), in)
	if err != nil || name != in.Name {
		t.Fatalf("keep = %q, %v", name, err)
	}
	if body, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(body, in.Body) {
		t.Fatalf("stored %q, %v", body, err)
	}
	line := out.String()
	for _, want := range []string{`msg="Client sent a log"`, "Android TV", "version=0.19.10", "viewer=anna", "bytes=22", "file=" + name} {
		if !strings.Contains(line, want) {
			t.Errorf("log line lacks %q: %s", want, line)
		}
	}
	if strings.Count(line, "\n") != 1 || strings.Contains(line, "FATAL") || strings.Contains(line, strings.Repeat("x", 65)) {
		t.Fatalf("log line: %s", line)
	}

	// A file where the directory should be stands in for an unusable disk.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if name, err := a.keepClientLog(context.Background(), in); err == nil || name != "" {
		t.Fatalf("keep on an unusable disk = %q, %v", name, err)
	}
	if line := out.String(); strings.Count(line, "\n") != 1 || !strings.Contains(line, "level=WARN") {
		t.Fatalf("log line: %s", line)
	}
}

func TestMountedJellyfinKeepsClientLog(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{}, nil)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.CreateViewer(ctx, "viewer", "password-1234"); err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	inst, err := a.frontends.registry.Mount(ctx, "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	defer a.frontends.registry.Unmount(ctx, "jellyfin")
	call := func(path, body, token string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Android TV", Version="0.19.10", DeviceId="tv", Token="`+token+`"`)
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	var signed struct{ AccessToken string }
	login := call("/Users/AuthenticateByName", `{"Username":"viewer","Pw":"password-1234"}`, "")
	if login.Code != http.StatusOK || json.Unmarshal(login.Body.Bytes(), &signed) != nil || signed.AccessToken == "" {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}
	// The session token is masked wherever it stands, also without a name.
	report := "FATAL EXCEPTION: main\nGET /Items?api_key=" + signed.AccessToken + "\nsession " + signed.AccessToken + " ended\n"
	var reply struct{ FileName string }
	w := call("/ClientLog/Document", report, signed.AccessToken)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	path := filepath.Join(a.opts.DataDir, "logs", reply.FileName)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), signed.AccessToken) || !strings.HasPrefix(string(got), "FATAL EXCEPTION: main\nGET /Items?api_key=") {
		t.Fatalf("stored report: %q", got)
	}

	old := time.Now().Add(-logfile.ClientLogMaxAge - time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	for _, p := range a.pruners() {
		if p.name == "client_logs" {
			if n, err := p.prune(ctx); err != nil || n != 1 {
				t.Fatalf("daily clean-up removed %d, %v", n, err)
			}
			return
		}
	}
	t.Fatal("the daily clean-up does not cover client logs")
}
