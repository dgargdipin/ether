package kindstream

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

func TestLosslessLeadGrace(t *testing.T) {
	flac := core.PlayableSource{ID: "a", MIME: "audio/flac"}
	flacByName := core.PlayableSource{ID: "b", MIME: "application/octet-stream", Label: "01 Track.FLAC"}
	mp3 := core.PlayableSource{ID: "c", MIME: "audio/mpeg"}
	if g := sourceGraceFor(flac, mp3); g != LosslessLeadGrace {
		t.Fatalf("flac lead vs mp3 = %s, want %s", g, LosslessLeadGrace)
	}
	if g := sourceGraceFor(flacByName, mp3); g != LosslessLeadGrace {
		t.Fatalf("flac by name vs mp3 = %s", g)
	}
	if g := sourceGraceFor(mp3, flac); g != 0 {
		t.Fatalf("lossy lead keeps the default grace, got %s", g)
	}
	if g := sourceGraceFor(flac, flacByName); g != 0 {
		t.Fatalf("lossless over lossless keeps the default grace, got %s", g)
	}
	if g := sourceGraceFor(flac, core.PlayableSource{MIME: "video/mp4", Label: "track.mp3"}); g != 0 {
		t.Fatalf("video keeps the default grace, got %s", g)
	}
	if LosslessLeadGrace <= resolver.RankedSourceGrace || LosslessLeadGrace > 10*time.Second {
		t.Fatalf("LosslessLeadGrace = %s", LosslessLeadGrace)
	}
}
