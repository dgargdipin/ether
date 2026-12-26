package subtitles

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	automaticEnglishFile = 11
	automaticPolishFile  = 22
	automaticLinkSecret  = "link-secret"
)

// automaticDownload plays a title for a viewer who reads English and Polish.
// OpenSubtitles has a plain English file; polish answers for the Polish one.
type automaticDownload struct {
	links    atomic.Int64
	attached map[string]string // language -> stored SubRip
	log      strings.Builder
	budget   *AutomaticBudget
	err      error
}

func runAutomaticDownload(t *testing.T, fps float64, polish http.HandlerFunc) *automaticDownload {
	t.Helper()
	out := &automaticDownload{attached: map[string]string{}, budget: NewAutomaticBudget(store.OpenTest(t))}
	p := automaticFixture()
	p.Languages = []string{"en", "pl"}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/subtitles", func(w http.ResponseWriter, r *http.Request) {
		lang, id := r.URL.Query().Get("languages"), automaticEnglishFile
		if lang == "pl" {
			id = automaticPolishFile
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{
			"language": lang, "release": p.Release, "fps": fps,
			"files": []any{map[string]any{"file_id": id, "file_name": "subtitle.srt"}},
		}}}})
	})
	mux.HandleFunc("/download", func(w http.ResponseWriter, r *http.Request) {
		out.links.Add(1)
		var body struct {
			FileID int `json:"file_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		link := srv.URL + "/file/en"
		if body.FileID == automaticPolishFile {
			link = srv.URL + "/file/" + automaticLinkSecret
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"link": link, "remaining": 5})
	})
	mux.HandleFunc("/file/en", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n")
	})
	mux.HandleFunc("/file/"+automaticLinkSecret, polish)
	svc := New(Options{
		Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: srv.URL,
		Logger: slog.New(slog.NewTextHandler(&out.log, nil)),
	})
	out.err = svc.RunAutomatic(t.Context(), out.budget, AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error {
			r, _, err := svc.OpenFormat(st.ExternalURL, "srt")
			if err != nil {
				return err
			}
			defer r.Close()
			raw, err := io.ReadAll(r)
			out.attached[st.Language] = string(raw)
			return err
		},
	})
	return out
}

func TestAutomaticLogsWhyADownloadFailed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		polish http.HandlerFunc
		want   string
		paused bool
	}{
		{"MicroDVD without a rate", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{25}{50}Raz\n") }, "no subtitle cues found", false},
		{"web page", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>Sorry</html>") }, "no subtitle cues found", false},
		{"rate limit", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, "429 Too Many Requests", true},
		{"refused", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, "403 Forbidden", false},
		{"dropped connection", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "EOF", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runAutomaticDownload(t, 0, tc.polish)
			if got.err == nil || got.attached["en"] == "" || got.attached["pl"] != "" {
				t.Fatalf("attached %q, err %v", got.attached, got.err)
			}
			var warning string
			for line := range strings.Lines(got.log.String()) {
				if strings.Contains(line, "level=WARN") {
					warning += line
				}
			}
			for _, want := range []string{"language=pl", "provider=opensubtitles", "file=22", tc.want} {
				if !strings.Contains(warning, want) {
					t.Errorf("warning %q lacks %q", warning, want)
				}
			}
			if strings.Contains(got.log.String(), automaticLinkSecret) {
				t.Errorf("the log holds the download link:\n%s", got.log.String())
			}
			status, err := got.budget.Status(t.Context(), 1, episode.Key, "pl")
			if err != nil || status.Status != "error" || !status.Spent || got.links.Load() != 2 {
				t.Errorf("status %+v, links %d, err %v", status, got.links.Load(), err)
			}
			paused, err := got.budget.openSubtitlesPaused(t.Context(), time.Now())
			if err != nil || paused != tc.paused {
				t.Errorf("paused = %v, %v", paused, err)
			}
		})
	}
}
