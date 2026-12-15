package transcode

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// Map at thumbnail size. The CPU scaler converts HDR YUV to nonlinear RGB
// before lut3d applies the transfer, gamut and tone curves in one lookup.
func previewPictureFilter(width int, video *core.StreamInfo, path string) (string, error) {
	scale := previewGeometry(width)
	if !keepsHDR(video) {
		return scale + ",format=yuvj420p", nil
	}
	table := previewPQLUT
	if encodedRange(video) == rangeHLG {
		table = previewHLGLUT
	}
	if err := os.WriteFile(path, table(), 0600); err != nil {
		return "", err
	}
	return scale + ",format=gbrp16le,lut3d=file=" + escapeFilterValue(filepath.ToSlash(path)) +
		",setparams=color_primaries=bt709:color_trc=iec61966-2-1:colorspace=gbr" +
		",scale=out_color_matrix=bt601,format=yuvj420p", nil
}

var (
	previewPQLUT  = sync.OnceValue(func() []byte { return makePreviewToneLUT(false) })
	previewHLGLUT = sync.OnceValue(func() []byte { return makePreviewToneLUT(true) })
)

func makePreviewToneLUT(hlg bool) []byte {
	const edge = 33
	var levels [edge]float64
	for i := range levels {
		v := float64(i) / (edge - 1)
		if hlg {
			// Inverse BT.2100 HLG OETF. Apply the display OOTF below,
			// where scene luminance is available.
			if v <= 0.5 {
				levels[i] = v * v / 3
			} else {
				levels[i] = (math.Exp((v-0.55991073)/0.17883277) + 0.28466892) / 12
			}
		} else {
			// SMPTE ST 2084 EOTF, in units of 100 nits.
			p := math.Pow(v, 1/78.84375)
			levels[i] = 100 * math.Pow(max(0, p-0.8359375)/(18.8515625-18.6875*p), 1/0.1593017578125)
		}
	}
	buf := make([]byte, 0, edge*edge*edge*27)
	buf = append(buf, "LUT_3D_SIZE 33\n"...)
	white := previewHable(10) // Reference HDR white point of 1,000 nits.
	for _, b := range levels {
		for _, g := range levels {
			for _, r := range levels {
				peak := max(r, g, b)
				gain := 0.0
				if peak > 0 {
					if hlg {
						luminance := 0.2627*r + 0.6780*g + 0.0593*b
						peak *= 10 * math.Pow(luminance, 0.2)
					}
					gain = previewHable(peak) / (max(r, g, b) * white)
				}
				// Convert linear BT.2020 to linear BT.709 before encoding
				// the sRGB transfer curve used for the JPEG previews.
				cr := 1.6605*r - 0.5876*g - 0.0728*b
				cg := -0.1246*r + 1.1329*g - 0.0083*b
				cb := -0.0182*r - 0.1006*g + 1.1187*b
				buf = appendPreviewSRGB(buf, cr*gain)
				buf = appendPreviewSRGB(append(buf, ' '), cg*gain)
				buf = appendPreviewSRGB(append(buf, ' '), cb*gain)
				buf = append(buf, '\n')
			}
		}
	}
	return buf
}

func previewHable(x float64) float64 {
	return (x*(0.15*x+0.05)+0.004)/(x*(0.15*x+0.5)+0.06) - 0.004/0.06
}

func appendPreviewSRGB(buf []byte, linear float64) []byte {
	v := min(1, max(0, linear))
	if v < 0.0031308 {
		v *= 12.92
	} else {
		v = 1.055*math.Pow(v, 1/2.4) - 0.055
	}
	return strconv.AppendFloat(buf, v, 'f', 6, 64)
}
