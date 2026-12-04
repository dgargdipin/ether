package stream

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/disc"
)

func TestCanvasPixelFormatsAndDoubleBuffering(t *testing.T) {
	c := NewCanvas(8, 8)
	if _, _, err := c.Apply(OverlayUpdate{
		Cmd:          OverlayInit,
		Plane:        1,
		CanvasWidth:  8,
		CanvasHeight: 8,
	}); err != nil {
		t.Fatalf("OverlayInit: %v", err)
	}

	// Draw 1 pixel in BGRA (B=10, G=20, R=30, A=255) at (1, 1) without flushing.
	changed, vis, err := c.Apply(OverlayUpdate{
		Cmd:    OverlayDraw,
		Plane:  1,
		Rect:   disc.Rect{X: 1, Y: 1, Width: 1, Height: 1},
		Format: PixelFormatBGRA,
		Pixels: []byte{10, 20, 30, 255},
	})
	if err != nil {
		t.Fatalf("OverlayDraw BGRA: %v", err)
	}
	if changed || vis {
		t.Fatalf("expected no visible change before flush, got changed=%v vis=%v", changed, vis)
	}

	// Draw 1 pixel in ARGB (A=128, R=100, G=150, B=200) at (2, 1).
	if _, _, err := c.Apply(OverlayUpdate{
		Cmd:    OverlayDraw,
		Plane:  1,
		Rect:   disc.Rect{X: 2, Y: 1, Width: 1, Height: 1},
		Format: PixelFormatARGB,
		Pixels: []byte{128, 100, 150, 200},
	}); err != nil {
		t.Fatalf("OverlayDraw ARGB: %v", err)
	}

	// Draw 1 premultiplied RGBA pixel (R=50, G=100, B=0, A=128 -> straight ~100, 199, 0, 128) at (3, 1).
	if _, _, err := c.Apply(OverlayUpdate{
		Cmd:           OverlayDraw,
		Plane:         1,
		Rect:          disc.Rect{X: 3, Y: 1, Width: 1, Height: 1},
		Format:        PixelFormatRGBA,
		Premultiplied: true,
		Pixels:        []byte{50, 100, 0, 128},
	}); err != nil {
		t.Fatalf("OverlayDraw premul RGBA: %v", err)
	}

	// Before flush, snapshot should still be fully transparent.
	snap := c.Snapshot(nil, false)
	if snap.Visible {
		t.Fatalf("expected invisible before flush")
	}

	// Flush makes all three pixels visible atomically.
	changed, vis, err = c.Apply(OverlayUpdate{Cmd: OverlayFlush, Plane: 1, InputSeq: 7})
	if err != nil {
		t.Fatalf("OverlayFlush: %v", err)
	}
	if !changed || !vis {
		t.Fatalf("expected changed=true vis=true after flush, got changed=%v vis=%v", changed, vis)
	}

	snap = c.Snapshot(nil, false)
	if !snap.Visible || snap.InputSeq != 7 {
		t.Fatalf("unexpected snapshot metadata: visible=%v inputSeq=%d", snap.Visible, snap.InputSeq)
	}

	px := func(x, y int) [4]byte {
		off := (y*8 + x) * 4
		return [4]byte{snap.Pixels[off], snap.Pixels[off+1], snap.Pixels[off+2], snap.Pixels[off+3]}
	}
	if got := px(1, 1); got != [4]byte{30, 20, 10, 255} {
		t.Fatalf("BGRA pixel = %v, want [30 20 10 255]", got)
	}
	if got := px(2, 1); got != [4]byte{100, 150, 200, 128} {
		t.Fatalf("ARGB pixel = %v, want [100 150 200 128]", got)
	}
	if got := px(3, 1); got[0] < 98 || got[0] > 101 || got[1] < 198 || got[1] > 201 || got[3] != 128 {
		t.Fatalf("un-premultiplied pixel = %v, want ~[99 199 0 128]", got)
	}
	if got := px(0, 0); got != [4]byte{0, 0, 0, 0} {
		t.Fatalf("untouched pixel = %v, want [0 0 0 0]", got)
	}
}

func TestCanvasDirtyRectClippingAndMultiPlaneBlend(t *testing.T) {
	c := NewCanvas(4, 4)
	// Plane 0 (PG): opaque blue at (1,1).
	_, _, _ = c.Apply(OverlayUpdate{Cmd: OverlayInit, Plane: 0, CanvasWidth: 4, CanvasHeight: 4})
	_, _, _ = c.Apply(OverlayUpdate{
		Cmd:    OverlayDraw,
		Plane:  0,
		Rect:   disc.Rect{X: 1, Y: 1, Width: 1, Height: 1},
		Format: PixelFormatRGBA,
		Pixels: []byte{0, 0, 200, 255},
	})
	_, _, _ = c.Apply(OverlayUpdate{Cmd: OverlayFlush, Plane: 0})

	// Plane 1 (IG): 50% red overlapping (1,1), clipped across negative origin (-1,-1..3x3).
	_, _, _ = c.Apply(OverlayUpdate{Cmd: OverlayInit, Plane: 1, CanvasWidth: 4, CanvasHeight: 4})
	redPatch := make([]byte, 3*3*4)
	for i := 0; i < len(redPatch); i += 4 {
		redPatch[i], redPatch[i+1], redPatch[i+2], redPatch[i+3] = 200, 0, 0, 128
	}
	if _, _, err := c.Apply(OverlayUpdate{
		Cmd:    OverlayDraw,
		Plane:  1,
		Rect:   disc.Rect{X: -1, Y: -1, Width: 3, Height: 3},
		Format: PixelFormatRGBA,
		Pixels: redPatch,
	}); err != nil {
		t.Fatalf("clipped OverlayDraw: %v", err)
	}
	_, _, _ = c.Apply(OverlayUpdate{Cmd: OverlayFlush, Plane: 1})

	snap := c.Snapshot(nil, true)
	off := (1*4 + 1) * 4
	r, g, b, a := snap.Pixels[off], snap.Pixels[off+1], snap.Pixels[off+2], snap.Pixels[off+3]
	if r < 95 || r > 105 || g != 0 || b < 95 || b > 105 || a != 255 {
		t.Fatalf("blended pixel at (1,1) = (%d,%d,%d,%d), want ~ (100,0,100,255)", r, g, b, a)
	}

	// Closing plane 1 leaves plane 0 still visible; closing plane 0 makes canvas invisible.
	_, vis, _ := c.Apply(OverlayUpdate{Cmd: OverlayClose, Plane: 1})
	if !vis {
		t.Fatalf("expected plane 0 to keep canvas visible")
	}
	_, vis, _ = c.Apply(OverlayUpdate{Cmd: OverlayClose, Plane: 0})
	if vis {
		t.Fatalf("expected canvas invisible after both planes closed")
	}
}

func TestCanvasRejectsShortPixelBuffer(t *testing.T) {
	c := NewCanvas(16, 16)
	_, _, _ = c.Apply(OverlayUpdate{Cmd: OverlayInit, Plane: 1, CanvasWidth: 16, CanvasHeight: 16})
	if _, _, err := c.Apply(OverlayUpdate{
		Cmd:    OverlayDraw,
		Plane:  1,
		Rect:   disc.Rect{X: 0, Y: 0, Width: 4, Height: 4},
		Format: PixelFormatBGRA,
		Pixels: make([]byte, 8),
	}); err == nil {
		t.Fatalf("expected error for short pixel buffer")
	}
}
