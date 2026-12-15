package images

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"
)

type keyRecorder struct{ keys map[string]int }

func (k *keyRecorder) Variant(ctx context.Context, data []byte, contentType, key string, render func(context.Context) ([]byte, string, error)) ([]byte, string, error) {
	k.keys[key]++
	return render(ctx)
}

func TestSmoothRasterPreservesDetailAndUsesSeparateVariant(t *testing.T) {
	checker := image.NewGray(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			checker.SetGray(x, y, color.Gray{Y: uint8((x+y)%2) * 255})
		}
	}
	var src bytes.Buffer
	if err := png.Encode(&src, checker); err != nil {
		t.Fatal(err)
	}
	rec := &keyRecorder{keys: map[string]int{}}
	transform := RasterTransform{Width: 8, Height: 8, Fit: true}
	for _, smooth := range []bool{false, true} {
		transform.Smooth = smooth
		data, _, err := RasterVariant(context.Background(), rec, src.Bytes(), "image/png", transform)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if got := img.Bounds().Size(); got != image.Pt(8, 8) {
			t.Fatalf("smooth=%v: size = %v, want 8×8", smooth, got)
		}
		pixel := color.GrayModel.Convert(img.At(4, 4)).(color.Gray).Y
		if (!smooth && pixel != 0) || (smooth && (pixel < 110 || pixel > 145)) {
			t.Fatalf("smooth=%v: unexpected center pixel %d", smooth, pixel)
		}
	}
	if len(rec.keys) != 2 {
		t.Fatalf("different sampling modes shared a variant: %v", rec.keys)
	}
}

// Fit boxes larger than the source render the same picture and must share
// one cached variant instead of one per requested size.
func TestRasterFitKeyClampsToRenderedSize(t *testing.T) {
	var src bytes.Buffer
	if err := png.Encode(&src, image.NewRGBA(image.Rect(0, 0, 200, 100))); err != nil {
		t.Fatal(err)
	}
	rec := &keyRecorder{keys: map[string]int{}}
	for _, w := range []int{300, 301, 999, 5000} {
		if _, _, err := RasterVariant(context.Background(), rec, src.Bytes(), "image/png", RasterTransform{Width: w, Height: 100, Fit: true, Format: "webp"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.keys) != 1 {
		t.Fatalf("variant keys = %v, want one shared key", rec.keys)
	}
	if _, _, err := RasterVariant(context.Background(), rec, src.Bytes(), "image/png", RasterTransform{Width: 100, Height: 100, Fit: true, Format: "webp"}); err != nil {
		t.Fatal(err)
	}
	if len(rec.keys) != 2 {
		t.Fatalf("a smaller box must get its own variant: %v", rec.keys)
	}
}
