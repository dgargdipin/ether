package raster

import (
	"image"
	"testing"

	"github.com/braedonsaunders/ether/internal/onair/scene"
)

func BenchmarkRenderReveal1080p(b *testing.B) {
	doc := scene.Document{V: 1, Moment: "ident", Duration: 4, Layers: []scene.Layer{
		{ID: "background", Type: "rect", Fill: "#172334"},
		{ID: "wipe", Type: "rect", X: 140, Y: 670, W: 1580, H: 210, Rotate: .04, Fill: "#2365a2", Reveal: &scene.Reveal{Wipe: "ltr", To: 4}},
		{ID: "group", Type: "group", X: map[string]any{"keys": []any{[]any{0.0, 180.0}, []any{4.0, 220.0}}}, Y: 700, Layers: []scene.Layer{
			{ID: "label", Type: "text", Text: "ON AIR", Size: 76, Fill: "#fff"},
			{ID: "artwork", Type: "image", Src: "art", X: 1200, W: 240, H: 135, Rotate: -.06, Opacity: .9},
		}},
		{ID: "foreground", Type: "rect", X: 140, Y: 920, W: 1580, H: 4, Fill: "#eee"},
	}}
	if err := doc.Validate(); err != nil {
		b.Fatal(err)
	}
	seq := NewSequence(doc, Bindings{Assets: map[string]image.Image{"art": benchFrame(240, 135)}}, 1920, 1080)
	seq.Frame(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq.Frame(float64(i%239+1) / 60)
	}
}
