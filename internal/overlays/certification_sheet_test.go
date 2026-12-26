package overlays

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

// TestCertificationReviewSheet exports the marks as painted by the compositor
// when the central reviewer sets ETHER_CERTIFICATION_REVIEW_PNG.
func TestCertificationReviewSheet(t *testing.T) {
	path := os.Getenv("ETHER_CERTIFICATION_REVIEW_PNG")
	if path == "" {
		t.Skip("certification review PNG not requested")
	}

	keys := make([]string, 0, len(certifications))
	for key := range certifications {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	const columns, cellWidth, cellHeight = 8, 176, 104
	rows := (len(keys) + columns - 1) / columns
	sheet := image.NewRGBA(image.Rect(0, 0, columns*cellWidth, rows*cellHeight))
	draw.Draw(sheet, sheet.Bounds(), image.NewUniform(color.NRGBA{R: 17, G: 22, B: 32, A: 255}), image.Point{}, draw.Src)
	label := font.Drawer{Dst: sheet, Src: image.White, Face: basicfont.Face7x13}
	for i, key := range keys {
		img := loadCertificationBadge(context.Background(), key)
		if img == nil {
			t.Errorf("certification %s could not be painted", key)
			continue
		}
		x, y := i%columns*cellWidth, i/columns*cellHeight
		paintCertification(sheet, img, image.Rect(x+10, y+10, x+cellWidth-10, y+73))
		label.Dot = fixed.P(x+(cellWidth-label.MeasureString(key).Ceil())/2, y+93)
		label.DrawString(key)
	}
	if t.Failed() {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(out, sheet); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}
