package caps

import (
	"math"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ScreenSize is the host screen model, re-exported for frontends.
type ScreenSize = core.ScreenSize

// ParseScreenResolution accepts a display size or Plex's comma-separated
// window and display sizes. A supplied pixel ratio converts logical
// dimensions to physical pixels. Without a ratio, the units are unknown.
func ParseScreenResolution(raw, pixelRatio string) core.ScreenSize {
	ratio := 1.0
	if pixelRatio != "" {
		var err error
		ratio, err = strconv.ParseFloat(strings.TrimSpace(pixelRatio), 64)
		if err != nil || math.IsNaN(ratio) || ratio <= 0 || ratio > 16 {
			return core.ScreenSize{}
		}
	}
	var screen core.ScreenSize
	for size := range strings.SplitSeq(strings.ToLower(raw), ",") {
		w, h, ok := strings.Cut(strings.ReplaceAll(size, "×", "x"), "x")
		if !ok {
			continue
		}
		width, werr := strconv.Atoi(strings.TrimSpace(w))
		height, herr := strconv.Atoi(strings.TrimSpace(h))
		if werr != nil || herr != nil || width <= 0 || height <= 0 || width > 32768 || height > 32768 {
			continue
		}
		if width*height > screen.Width*screen.Height {
			screen = core.ScreenSize{Width: width, Height: height, Physical: pixelRatio != ""}
		}
	}
	screen.Width = int(math.Round(float64(screen.Width) * ratio))
	screen.Height = int(math.Round(float64(screen.Height) * ratio))
	return screen
}
