package extras

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestStableSampleCrop(t *testing.T) {
	frame := func(top, bottom int) string {
		return fmt.Sprintf("[Parsed_cropdetect_1 @ 0x123] x1:0 x2:1919 y1:%d y2:%d\n"+
			"[Parsed_showinfo_2 @ 0x123] n: 0 s:1920x1080\n", top, bottom)
	}
	black := "[Parsed_blackframe_0 @ 0x123] frame:0 pblack:100\n" + frame(0, 1079)
	for _, tt := range []struct {
		name, log string
		want      pixelCrop
		stable    bool
	}{
		{"jitter and black", strings.Repeat(black, 4) + frame(136, 941) + frame(138, 944) + frame(140, 942),
			pixelCrop{1920, 1080, 0, 136, 1920, 809}, true},
		{"foreground outside majority", strings.Repeat(frame(138, 941), 3) + frame(0, 1079),
			pixelCrop{1920, 1080, 0, 0, 1920, 1080}, true},
		{"different aspect ratios", frame(138, 941) + frame(68, 1011) + frame(0, 1079),
			pixelCrop{1920, 1080, 0, 0, 1920, 1080}, false},
		{"all black", strings.Repeat(black, 5), pixelCrop{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, stable, valid := stableSampleCrop([]byte(tt.log))
			if !valid || stable != tt.stable || got != tt.want {
				t.Fatalf("bounds = %+v, stable = %v, valid = %v; want %+v, stable = %v",
					got, stable, valid, tt.want, tt.stable)
			}
		})
	}
}

func TestTrailerCropConsensus(t *testing.T) {
	votes := []pixelCrop{
		{1920, 1080, 0, 136, 1920, 808},
		{1920, 1080, 0, 138, 1920, 804},
		{1920, 1080, 0, 140, 1920, 800},
		{1920, 1080, 0, 0, 1920, 1080},
	}
	if !hasCropConsensus(votes, 3) || hasCropConsensus(votes[1:], 3) {
		t.Fatal("expected three nearby samples to agree and a full frame to vote separately")
	}
}

func TestTrailerPictureRetriesAfterFailure(t *testing.T) {
	now := testNow
	s := New(Options{Now: func() time.Time { return now }})
	defer s.Close()
	c := CachedTrailer{Path: filepath.Join(t.TempDir(), "trailer.mp4")}
	if err := os.WriteFile(c.Path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	missingTool := filepath.Join(t.TempDir(), "missing")
	s.TrailerActivePicture(c, missingTool, missingTool)
	s.cacheFlightsWG.Wait()
	if _, err := os.Stat(c.Path + trailerPictureSuffix); !os.IsNotExist(err) {
		t.Fatalf("failed probe created a sidecar or could not be checked: %v", err)
	}
	if err := os.WriteFile(c.Path+trailerPictureSuffix, []byte(`{"x":0,"y":0.125,"width":1,"height":0.75}`), 0600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(trailerPictureRetry)
	s.TrailerActivePicture(c, "", "")
	s.cacheFlightsWG.Wait()
	want := &frontend.ActivePicture{Y: 0.125, Width: 1, Height: 0.75}
	if got := s.TrailerActivePicture(c, "", ""); !reflect.DeepEqual(got, want) {
		t.Fatalf("retry returned %+v, want %+v", got, want)
	}
}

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
		{"full", "", false, &frontend.ActivePicture{Width: 1, Height: 1}},
		{"thin", "scale=316:176,pad=320:180:2:2", false, &frontend.ActivePicture{Width: 1, Height: 1}},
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
			if err := os.WriteFile(path+".active-picture-v1.json", []byte("null\n"), 0600); err != nil {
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
