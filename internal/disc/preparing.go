package disc

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"sync"
)

var preparingStills = struct {
	sync.Mutex
	items map[[2]int][]byte
}{items: make(map[[2]int][]byte)}

func preparingState(viewport Viewport, still string) DiscState {
	w, h := preparingDimensions(viewport)
	return DiscState{
		Mode: Scene, Preparing: true, ProgressHint: "opening_disc",
		Scene: &MenuScene{
			ID: "preparing", Width: w, Height: h, Aspect: aspect(w, h),
			Background: &MenuBackground{Kind: "still", URL: still},
			Layers:     []MenuLayer{}, Buttons: []MenuButton{},
		},
	}
}

func preparingDimensions(viewport Viewport) (int, int) {
	w, h := viewport.Width, viewport.Height
	// The placeholder is scaled to the viewport by the client, so half of 1080p
	// is plenty and keeps the first render of each size cheap.
	if w > 960 {
		h = max(1, h*960/w)
		w = 960
	}
	if h > 540 {
		w = max(1, w*540/h)
		h = 540
	}
	return max(1, w), max(1, h)
}

func aspect(w, h int) string {
	if w*3 == h*4 {
		return "4:3"
	}
	return "16:9"
}

func preparingStill(viewport Viewport) ([]byte, error) {
	w, h := preparingDimensions(viewport)
	key := [2]int{w, h}
	preparingStills.Lock()
	cached := preparingStills.items[key]
	preparingStills.Unlock()
	if cached != nil {
		return cached, nil
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{R: 12, G: 16, B: 24, A: 255}), image.Point{}, draw.Src)
	// Leave the placeholder empty: clients draw their own opening view on top
	// of it, and a bitmap font rendered server-side looks out of place.
	var out bytes.Buffer
	// A flat placeholder compresses well at the fastest level; the default level
	// spent hundreds of milliseconds on slow hosts inside the create request.
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&out, img); err != nil {
		return nil, err
	}
	data := out.Bytes()
	preparingStills.Lock()
	if len(preparingStills.items) >= 32 {
		for old := range preparingStills.items {
			delete(preparingStills.items, old)
			break
		}
	}
	preparingStills.items[key] = data
	preparingStills.Unlock()
	return data, nil
}
