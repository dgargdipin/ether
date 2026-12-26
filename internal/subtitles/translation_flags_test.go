package subtitles

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// OpenSubtitles reports ai_translated and machine_translated separately.
// Both reach the candidate, and either one counts as machine made.
func TestOpenSubtitlesTranslationFlags(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attrs := func(id int, ai, machine bool) map[string]any {
			return map[string]any{"attributes": map[string]any{
				"language": "pl", "release": "Movie.2024.1080p", "download_count": 10,
				"ai_translated": ai, "machine_translated": machine,
				"files": []any{map[string]any{"file_id": id, "file_name": "f.srt"}},
			}}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []any{attrs(1, false, false), attrs(2, true, false), attrs(3, false, true)}})
	}))
	defer srv.Close()
	svc := New(Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: srv.URL})
	cands, err := svc.Search(t.Context(), forcedTitle(77), "pl", "")
	if err != nil || len(cands) != 3 {
		t.Fatalf("search: %+v %v", cands, err)
	}
	byID := map[int64]Candidate{}
	for _, c := range cands {
		byID[c.FileID] = c
	}
	if c := byID[1]; c.AITranslated || c.MachineTranslated || c.Machine() {
		t.Fatalf("human translation flagged: %+v", c)
	}
	if c := byID[2]; !c.AITranslated || c.MachineTranslated || !c.Machine() {
		t.Fatalf("ai_translated: %+v", c)
	}
	if c := byID[3]; c.AITranslated || !c.MachineTranslated || !c.Machine() {
		t.Fatalf("machine_translated: %+v", c)
	}
}

// SubDL marks AI translations with ai_translated.
func TestSubDLAITranslatedFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"status": true, "subtitles": []any{
			map[string]any{"release_name": "Movie.2024.1080p", "name": "a.zip", "url": "/subtitle/1-1.zip", "language": "PL"},
			map[string]any{"release_name": "Movie.2024.1080p", "name": "b.zip", "url": "/subtitle/1-2.zip", "language": "PL", "ai_translated": true},
		}})
	}))
	defer srv.Close()
	svc := New(Options{SubDL: config.SubDL{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), SubDLURL: srv.URL, SubDLDownloadURL: srv.URL})
	cands, err := svc.searchSubDL(t.Context(), forcedTitle(78), "pl", "")
	if err != nil || len(cands) != 2 {
		t.Fatalf("search: %+v %v", cands, err)
	}
	if cands[0].Machine() || !cands[1].AITranslated || !cands[1].Machine() {
		t.Fatalf("ai_translated not carried: %+v", cands)
	}
}

// The existing machine-translation rules cover the new flag: Rank lowers it
// and the automatic picker skips it, as it already did for ai_translated.
func TestMachineTranslatedFollowsAIRules(t *testing.T) {
	cands := []Candidate{
		{FileID: 1, DownloadCount: 100000, MachineTranslated: true},
		{FileID: 2, DownloadCount: 100, UploaderRank: "Trusted"},
	}
	Rank(cands, "")
	if cands[0].FileID != 2 {
		t.Fatalf("rank: %+v", cands)
	}
	c, _ := automaticCandidate("", "en", Preferences{}, []Candidate{{FileID: 1, Language: "en", MachineTranslated: true, HashMatch: true}})
	if c != nil {
		t.Fatalf("automatic picked a machine translation: %+v", c)
	}
}
