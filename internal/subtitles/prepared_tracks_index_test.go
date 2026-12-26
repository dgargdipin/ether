package subtitles

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

// A subtitle fetched for one play is on disk, so a later play lists it after a
// restart with the provider down.
func TestFetchedPreparedSubtitleSurvivesARestart(t *testing.T) {
	for _, hash := range []string{"", "8e245d9679d31e12"} {
		for _, cached := range []bool{false, true} {
			t.Run("hash="+hash+"/cached="+map[bool]string{false: "no", true: "yes"}[cached], func(t *testing.T) {
				f := newOSFake(t)
				dir := t.TempDir()
				budget := NewAutomaticBudget(store.OpenTest(t))
				var work lifecycle.Group
				t.Cleanup(work.Close)
				p := automaticFixture()
				src := PreparedTrackSource{ReleaseID: "copy", Revision: "a", Size: 100}
				play := func(playID string) {
					t.Helper()
					s := newSvc(t, f, config.OpenSubtitles{}, dir)
					if hash != "" {
						s.RememberVideoHash(p.Title.Key, p.Release, hash, 100)
					}
					tracks := s.PrepareTracks(t.Context(), work.Start, budget, p, src, time.Now().Add(3*time.Second))
					if len(tracks) != 1 {
						t.Fatalf("tracks=%v", tracks)
					}
					r, _, err := s.OpenPreparedTrack(t.Context(), work.Start, budget, p.Viewer, p.Title.Key, playID, src, tracks[0].ExternalURL, "srt")
					if err != nil {
						t.Fatal(err)
					}
					r.Close()
					user := &core.User{SubtitleLanguages: p.Languages}
					listed, err := s.MergeReleaseSidecars(t.Context(), p.Title, user, tracks, nil, p.Release, hash, p.Preferences)
					if err != nil || len(listed) != 0 {
						t.Fatalf("the running play lists its subtitle twice: %v, %v", listed, err)
					}
				}
				play("first")
				if cached {
					// Files fetched before the index was written get it on the next play.
					if err := os.RemoveAll(filepath.Join(dir, "index")); err != nil {
						t.Fatal(err)
					}
					play("second")
				}
				searches, downloads := f.searches.Load(), f.downloads.Load()
				f.srv.Close()

				s := newSvc(t, f, config.OpenSubtitles{}, dir)
				listed, err := s.MergeReleaseSidecars(t.Context(), p.Title, &core.User{SubtitleLanguages: p.Languages}, nil, nil, p.Release, hash, p.Preferences)
				if err != nil || len(listed) != 1 || listed[0].Language != "de" || IsPreparedTrack(listed[0].ExternalURL) {
					t.Fatalf("after a restart: %v, %v", listed, err)
				}
				r, _, err := s.OpenFormat(strings.TrimPrefix(listed[0].ExternalURL, URLPrefix), "srt")
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				if body, err := io.ReadAll(r); err != nil || !strings.Contains(string(body), "-->") {
					t.Fatalf("text after a restart: %q, %v", body, err)
				}
				if f.searches.Load() != searches || f.downloads.Load() != downloads || downloads != 1 {
					t.Fatalf("searches %d to %d, downloads %d to %d", searches, f.searches.Load(), downloads, f.downloads.Load())
				}
			})
		}
	}
}
