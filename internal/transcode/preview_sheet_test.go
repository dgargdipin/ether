package transcode

import (
	"bytes"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestFindroidFarSheetRetriesMissingFrames(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	path := filepath.Join(t.TempDir(), "colors.mkv")
	out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error",
		"-f", "lavfi", "-i", "color=red:s=96x54:r=1:d=20",
		"-f", "lavfi", "-i", "color=green:s=96x54:r=1:d=1",
		"-f", "lavfi", "-i", "color=blue:s=96x54:r=1:d=1",
		"-filter_complex", "concat=n=3:v=1:a=0", "-r", "1",
		"-c:v", "mpeg4", "-g", "1", "-threads", "1", path).CombinedOutput()
	if err != nil {
		t.Fatalf("make video fixture: %v\n%s", err, out)
	}
	thumbs := NewThumbnails(ThumbOptions{FFmpeg: ffmpeg, OnDemand: true, Interval: time.Second})
	t.Cleanup(func() { _ = thumbs.Close() })
	src := core.TrickplaySource{
		ReleaseID: "colors", InputURL: path + ".unavailable",
		Info:    core.MediaInfo{Duration: 22 * time.Second},
		Request: &core.TrickplayRequest{EarlyFrame: true, Start: 20 * time.Second, Slots: 2},
	}
	thumbs.RequestTrickplay(t.Context(), src)
	thumbs.wg.Wait()
	if _, ok := thumbs.TrickplaySheetSnapshot(src.ReleaseID, src.Info.Duration, 20, 2); ok {
		t.Fatal("unreadable source published a sheet")
	}
	src.InputURL = path
	thumbs.RequestTrickplay(t.Context(), src)
	thumbs.wg.Wait()
	snap, ok := thumbs.TrickplaySheetSnapshot(src.ReleaseID, src.Info.Duration, 20, 2)
	if !ok || snap.Fallback || len(snap.Cells) != 2 {
		t.Fatal("retry did not publish both requested frames")
	}
	for index, raw := range snap.Cells {
		img, err := jpeg.Decode(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		r, g, b, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/2).RGBA()
		if index == 0 && (g <= r || g <= b) || index == 1 && (b <= r || b <= g) {
			t.Fatalf("cell %d shows the wrong timestamp: RGB %d %d %d", index, r, g, b)
		}
	}
	earlier, _ := thumbs.TrickplaySheetSnapshot(src.ReleaseID, src.Info.Duration, 0, 2)
	if earlier.Drawn {
		t.Fatal("the far request populated the opening sheet")
	}
}
