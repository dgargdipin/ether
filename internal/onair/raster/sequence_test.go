package raster

import (
	"image/color"
	"testing"

	"github.com/braedonsaunders/ether/internal/onair/scene"
)

func TestSequenceStaticPlateReuse(t *testing.T) {
	d := scene.Document{V: 1, Moment: "standby", Duration: 16, Layers: []scene.Layer{{ID: "plate", Type: "rect", W: 1920, H: 1080, Fill: "#123456"}}}
	s := NewSequence(d, Bindings{}, 128, 72)
	first := s.Frame(0)
	for i := 1; i < 480; i++ {
		if s.Frame(float64(i)/30) != first {
			t.Fatal("unchanged frame allocated")
		}
	}
	if s.RasterCalls != 1 {
		t.Fatalf("raster calls=%d, want 1", s.RasterCalls)
	}
}

func TestRasterSequenceScopesLayerCacheToScene(t *testing.T) {
	d := scene.Document{V: 1, Moment: "standby", Duration: 4, Layers: []scene.Layer{
		{ID: "group", Type: "group", Behave: []scene.Behavior{{Drift: &scene.Params{}}}, Layers: []scene.Layer{
			{ID: "plate", Type: "rect", Fill: "#123456"},
		}},
	}}
	first := NewSequence(d, Bindings{}, 128, 72)
	original := first.Frame(0).RGBAAt(50, 50)

	d.Layers[0].Layers[0].Fill = "#fedcba"
	if got := first.Frame(1).RGBAAt(50, 50); got != original {
		t.Fatalf("compiled sequence picked up a caller edit: got %v, want %v", got, original)
	}
	second := NewSequence(d, Bindings{}, 128, 72)
	if got := second.Frame(1).RGBAAt(50, 50); got != (color.RGBA{R: 0xfe, G: 0xdc, B: 0xba, A: 0xff}) {
		t.Fatalf("new sequence reused the prior scene's plate: got %v", got)
	}
}
