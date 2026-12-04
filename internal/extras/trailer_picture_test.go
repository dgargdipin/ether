package extras

import (
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestTrailerActivePictureFixtures(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	for _, fixture := range []struct {
		name, filter string
		rotate       bool
		want         *frontend.ActivePicture
	}{
		{"letterboxed", "scale=320:134,pad=320:180:0:22,drawbox=color=black:t=fill:enable='lt(t,3)'", false, &frontend.ActivePicture{Y: 22.0 / 180, Width: 1, Height: 134.0 / 180}},
		{"pillarboxed", "scale=240:180,pad=320:180:40:0", false, &frontend.ActivePicture{X: 0.125, Width: 0.75, Height: 1}},
		{"full", "", false, nil},
		{"thin", "scale=316:176,pad=320:180:2:2", false, nil},
		{"rotated-anamorphic", "scale=240:180,pad=320:180:40:0,setsar=4/3", true, &frontend.ActivePicture{Y: 0.125, Width: 1, Height: 0.75}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			opts := Options{CacheDir: t.TempDir(), Config: func() config.Extras { return config.Extras{Enabled: true} }}
			s := New(opts)
			defer s.Close()
			clip := Extra{ParentKey: core.MovieKey(1), Source: SourceCommand, Site: "YouTube", SiteKey: "aaaaaaaaaaa", Subtype: "trailer"}
			path := filepath.Join(opts.CacheDir, s.trailerGeneration(clip)+".mp4")
			output := path
			if fixture.rotate {
				output = filepath.Join(t.TempDir(), "unrotated.mp4")
			}
			args := []string{"-v", "error", "-f", "lavfi", "-i", "color=gray:s=320x180:r=24:d=8"}
			if fixture.filter != "" {
				args = append(args, "-vf", fixture.filter)
			}
			encode := exec.CommandContext(t.Context(), ffmpeg, append(args, "-c:v", "mpeg4", output)...)
			if out, err := encode.CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v\n%s", err, out)
			}
			if fixture.rotate {
				rotate := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-display_rotation", "90", "-i", output, "-c", "copy", path)
				if out, err := rotate.CombinedOutput(); err != nil {
					t.Fatalf("rotation: %v\n%s", err, out)
				}
			}
			cached, err := s.CacheTrailer(t.Context(), clip)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.TrailerActivePicture(cached, ffmpeg, ffprobe); got != nil {
				t.Fatalf("first response unexpectedly waited for crop: %+v", got)
			}
			s.cacheFlightsWG.Wait()
			if got := s.TrailerActivePicture(cached, ffmpeg, ffprobe); !reflect.DeepEqual(got, fixture.want) {
				t.Fatalf("measured crop = %+v, want %+v", got, fixture.want)
			}

			// The existing MP4 and its sidecar are independently reusable
			// after restart, even on a node without FFmpeg configured.
			restarted := New(opts)
			defer restarted.Close()
			hit, err := restarted.CacheTrailer(t.Context(), clip)
			if err != nil || hit.Path != cached.Path {
				t.Fatalf("restart cache hit = %+v, %v", hit, err)
			}
			restarted.TrailerActivePicture(hit, "", "")
			restarted.cacheFlightsWG.Wait()
			restarted.cacheFlightsMu.Lock()
			p := restarted.trailerPictures[hit.Path]
			restarted.cacheFlightsMu.Unlock()
			if p == nil || !reflect.DeepEqual(p.rect, fixture.want) {
				t.Fatalf("persisted result = %+v, want %+v", p, fixture.want)
			}
		})
	}
}
