package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

type namedSource struct {
	core.MediaSource
	name string
}

func (s namedSource) Name() string { return s.name }

// The second episode of a combined file starts one segment in, also when the
// file is one of a season pack. Of a pack only the file says what is in it.
func TestSegmentStart(t *testing.T) {
	const pack, combined = "Boundary.Bay.S01.1080p.WEB-DL.H.264-TOP", "Boundary.Bay.S01E03E04.1080p.WEB-DL.H.264-TOP"
	for _, tt := range []struct {
		name, release, file string
		episode, target     int
		want                time.Duration
	}{
		{"second of a combined release", combined, combined + ".mkv", 4, 0, 25 * time.Minute},
		{"first of a combined release", combined, combined + ".mkv", 3, 0, 0},
		{"the file says nothing", combined, "a81f.mkv", 4, 0, 25 * time.Minute},
		{"second of a combined file in a pack", pack, combined + ".mkv", 4, 0, 25 * time.Minute},
		{"by the release's own number", pack, combined + ".mkv", 9, 4, 25 * time.Minute},
		{"first of a combined file in a pack", pack, combined + ".mkv", 3, 0, 0},
		{"a single file in a pack", pack, "Boundary.Bay.S01E04.mkv", 4, 0, 0},
		{"a pack's file says nothing", pack, "a81f.mkv", 4, 0, 0},
		{"a pack that lists its episodes", "Boundary.Bay.S01.COMPLETE.E01-E10.1080p.WEB-DL.H.264-TOP", "a81f.mkv", 4, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			title := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: tt.episode, Runtime: 25 * time.Minute}
			r := core.Release{Name: tt.release, Info: releaseparse.Parse(tt.release)}
			if tt.target > 0 {
				r.Target = &core.ReleaseTarget{Season: 1, Episode: tt.target}
			}
			if r.Info.FullSeason != (tt.release != combined) {
				t.Fatalf("a pack: %v", r.Info.FullSeason)
			}
			if got := segmentStart(title, r, namedSource{name: tt.file}, 50*time.Minute); got != tt.want {
				t.Errorf("starts at %s, want %s", got, tt.want)
			}
		})
	}
}
