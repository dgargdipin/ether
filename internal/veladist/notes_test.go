package veladist

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestNotes(t *testing.T) {
	if got := githubNotesURL("0.1.42"); got != "https://api.github.com/repos/braedonsaunders/vela/releases/tags/v0.1.42" {
		t.Fatalf("githubNotesURL = %q", got)
	}
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"body":         "## Vela\n\nNew player.",
			"html_url":     "https://github.com/braedonsaunders/vela/releases/tag/v0.1.42",
			"published_at": "2026-11-01T12:00:00Z",
		})
	}))
	defer srv.Close()

	m := New(t.TempDir(), "0.3.13", nil)
	m.client = srv.Client()
	m.notesURL = func(string) string { return srv.URL }
	if err := os.MkdirAll(m.live(), 0755); err != nil {
		t.Fatal(err)
	}
	stored, _ := json.Marshal(Release{Version: "0.1.42", PublishedAt: time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)})
	if err := os.WriteFile(filepath.Join(m.live(), ".ether-release.json"), stored, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.live(), "app.version.json"), []byte(`{"version":"0.1.42"}`), 0644); err != nil {
		t.Fatal(err)
	}

	notes, err := m.Notes(context.Background(), "v0.1.42")
	if err != nil {
		t.Fatal(err)
	}
	if notes.Version != "0.1.42" || notes.Markdown != "## Vela\n\nNew player." ||
		notes.NotesURL != "https://github.com/braedonsaunders/vela/releases/tag/v0.1.42" ||
		notes.Published.Format(time.RFC3339) != "2026-11-01T12:00:00Z" {
		t.Fatalf("notes = %+v", notes)
	}
	// Second call serves the cache.
	if _, err := m.Notes(context.Background(), "0.1.42"); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("fetch hits = %d, want 1 (cached)", hits.Load())
	}
	if _, err := m.Notes(context.Background(), "9.9.9"); !errors.Is(err, ErrNotesNotFound) {
		t.Fatalf("unknown version err = %v", err)
	}
}
