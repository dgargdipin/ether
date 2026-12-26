package logfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func clientLogFiles(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "clientlog-*"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestClientLogsSaveRedactsAndSharesLogPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	const secret = "s3cretvalue0123456789"
	body := "FATAL EXCEPTION: main\n" +
		"GET http://10.0.0.2:8096/Videos/1/stream?static=true&api_key=" + secret + "\n" +
		"wss://host/socket?ApiKey=" + secret + "&deviceId=tv\n" +
		"Authorization: MediaBrowser Client=\"Android TV\", Token=\"" + secret + "\"\r\n" +
		"{\"AccessToken\":\"" + secret + "\"}\n" +
		"\tat org.jellyfin.Main.onCreate(Main.kt:12)"
	name, err := NewClientLogs(dir).Save("clientlog-jellyfin-android-tv-20260102030405.log", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	got := readFile(t, path)
	if strings.Contains(got, secret) {
		t.Fatalf("stored a credential: %q", got)
	}
	for _, want := range []string{"FATAL EXCEPTION: main\n", "static=true", "deviceId=tv", "\tat org.jellyfin.Main.onCreate(Main.kt:12)"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %q: %q", want, got)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	w, err := Open(filepath.Join(dir, MainLogName), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	main, err := os.Stat(w.Path())
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode() != main.Mode() {
		t.Fatalf("mode = %v, %v; ether.log has %v", st.Mode(), err, main.Mode())
	}
}

func TestClientLogsNamesNeverReplaceOrEscape(t *testing.T) {
	dir := t.TempDir()
	c := NewClientLogs(dir)
	const name = "clientlog-tv-20260102030405.log"
	for i, want := range []string{name, "clientlog-tv-20260102030405-2.log", "clientlog-tv-20260102030405-3.log"} {
		got, err := c.Save(name, fmt.Appendf(nil, "report %d", i))
		if err != nil || got != want {
			t.Fatalf("save %d = %q, %v; want %q", i, got, err, want)
		}
		if text := readFile(t, filepath.Join(dir, got)); text != fmt.Sprintf("report %d", i) {
			t.Fatalf("%s = %q", got, text)
		}
	}
	for _, bad := range []string{"", MainLogName, "../" + name, "clientlog-../x-20260102030405.log", "clientlog-TV-20260102030405.log", name + ".1", name + "\n"} {
		if got, err := c.Save(bad, []byte("x")); err == nil {
			t.Errorf("Save(%q) = %q", bad, got)
		}
	}
	if files := clientLogFiles(t, dir); len(files) != 3 {
		t.Fatalf("files = %v", files)
	}
}

func TestClientLogsStayWithinLimits(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, MainLogName)
	if err := os.WriteFile(other, []byte("server log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewClientLogs(dir)
	save := func(body string) string {
		t.Helper()
		name, err := c.Save("clientlog-tv-20260102030405.log", []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, name)
	}
	// Uploads in one second reuse freed names; only the times order them.
	start := time.Now().Add(-time.Hour)
	for i := range ClientLogKeep + 15 {
		path := save(fmt.Sprintf("report %d", i))
		at := start.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	files := clientLogFiles(t, dir)
	if len(files) != ClientLogKeep {
		t.Fatalf("kept %d files, want %d", len(files), ClientLogKeep)
	}
	for _, path := range files {
		var n int
		if _, err := fmt.Sscanf(readFile(t, path), "report %d", &n); err != nil || n < 15 {
			t.Errorf("%s holds report %d, an old one (%v)", path, n, err)
		}
	}

	for i := range 12 {
		path := filepath.Join(dir, fmt.Sprintf("clientlog-big-202601020304%02d.log", i))
		if err := os.WriteFile(path, make([]byte, 1<<20), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	last := save("newest")
	var total int64
	for _, path := range clientLogFiles(t, dir) {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		total += st.Size()
	}
	if total > ClientLogMaxTotal {
		t.Fatalf("kept %d bytes, over %d", total, ClientLogMaxTotal)
	}
	if _, err := os.Stat(last); err != nil {
		t.Fatalf("newest upload was dropped: %v", err)
	}

	c.now = func() time.Time { return time.Now().Add(ClientLogMaxAge + time.Hour) }
	if n, err := c.Prune(); err != nil || n == 0 {
		t.Fatalf("prune = %d, %v", n, err)
	}
	if files := clientLogFiles(t, dir); len(files) != 0 {
		t.Fatalf("kept expired uploads: %v", files)
	}
	if got := readFile(t, other); got != "server log\n" {
		t.Fatalf("pruning touched %s: %q", MainLogName, got)
	}
}

func TestClientLogsCapWhatMaskingAdds(t *testing.T) {
	dir := t.TempDir()
	name, err := NewClientLogs(dir).Save("clientlog-tv-20260102030405.log", []byte("?"+strings.Repeat("&r=x", 85_000)))
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(dir, name)); err != nil || st.Size() != clientLogMaxSize {
		t.Fatalf("stored size = %v, %v", st, err)
	}
}

func TestClientLogsUnusableDirectory(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "logs")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if name, err := NewClientLogs(blocked).Save("clientlog-tv-20260102030405.log", []byte("x")); err == nil {
		t.Fatalf("saved %q under a file", name)
	}
	missing := filepath.Join(t.TempDir(), "logs")
	if n, err := NewClientLogs(missing).Prune(); n != 0 || err != nil {
		t.Fatalf("prune without a directory = %d, %v", n, err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("prune created the directory: %v", err)
	}
}
