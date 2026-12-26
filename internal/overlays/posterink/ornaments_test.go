package posterink

import (
	"image"
	"image/color"
	"reflect"
	"testing"

	"golang.org/x/image/font/basicfont"
)

func TestInfoSegmentsRespectsFieldAndMarkOrder(t *testing.T) {
	fields := Fields{Genre: " Drama ", Year: 2025, Score: "8.6"}
	order := []FieldPart{
		{Field: Year},
		{Field: Genre, Before: []SegmentKind{Bullet}},
		{Field: Score, Before: []SegmentKind{Pip, Star}},
	}
	want := []Segment{{Text: "2025", Field: Year}, {Kind: Bullet}, {Text: "Drama"}, {Kind: Pip}, {Kind: Star}, {Text: "8.6", Field: Score}}
	if got := InfoSegments(fields, order, false); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	want = []Segment{{Kind: Star}, {Text: "8.6", Field: Score}}
	if got := InfoSegments(Fields{Score: "8.6"}, order, true); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestInfoLineFitsAndAligns(t *testing.T) {
	dst := image.NewRGBA(image.Rect(0, 0, 80, 40))
	ink := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	box := image.Rect(20, 12, 42, 26)
	style := LineStyle{Face: basicfont.Face7x13, Ink: ink, MarkInk: ink, Align: Right, Gap: 4, BulletSize: 4}
	PaintInfoLine(dst, box, []Segment{{Text: "a long title"}, {Kind: Bullet}, {Text: "86"}}, style)
	some := false
	for y := 0; y < 40; y++ {
		for x := 0; x < 80; x++ {
			if dst.RGBAAt(x, y).A == 0 {
				continue
			}
			if !image.Pt(x, y).In(box) {
				t.Fatalf("paint at %d,%d outside %v", x, y, box)
			}
			some = true
		}
	}
	if !some {
		t.Fatal("line did not paint")
	}
}

func TestScoreBarAndSashGeometry(t *testing.T) {
	dst := image.NewRGBA(image.Rect(0, 0, 500, 750))
	red := color.NRGBA{R: 255, A: 255}
	blue := color.NRGBA{B: 255, A: 255}
	PaintScoreBar(dst, image.Rect(70, 711, 430, 720), .6, ScoreBarStyle{Radius: 4, Track: blue, Start: red, End: red})
	if dst.RGBAAt(285, 716).R != 255 || dst.RGBAAt(286, 716).B != 255 {
		t.Fatal("floating fill does not end at the expected 60% boundary")
	}
	PaintScoreBar(dst, image.Rect(0, 736, 500, 750), .86, ScoreBarStyle{Edge: true, Radius: 6, Track: blue, Start: red, End: red})
	if dst.RGBAAt(0, 736).R != 255 || dst.RGBAAt(429, 743).R < 200 ||
		dst.RGBAAt(429, 736).R != 0 || dst.RGBAAt(430, 743).R != 0 {
		t.Fatal("edge fill cap or starting edge is incorrect")
	}
	for _, right := range []bool{false, true} {
		l := LayoutSash(dst.Bounds(), SashStyle{Right: right, Reach: 162, Thickness: 60, OuterWidth: 4, InsetWidth: 4, Outer: red, Inset: blue, Body: color.NRGBA{A: 255}})
		l.Paint(dst, "")
		x := 122
		if right {
			x = 499 - x
		}
		if dst.RGBAAt(x, 0).R < 200 || dst.RGBAAt(250, 0).A != 0 {
			t.Fatalf("sash edge is incorrect (right=%t)", right)
		}
	}
}
