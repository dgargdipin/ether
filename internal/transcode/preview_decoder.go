package transcode

import (
	"runtime"

	"github.com/braedonsaunders/ether/internal/core"
)

// A preview uses the playback decoder device but composes its JPEG in
// system memory. Keep global device setup separate from per-input options:
// a copied-clip batch may open the same initialized device more than once.
type previewDecoder struct {
	init     []string
	input    []string
	download string
	scale    string // VAAPI scaler for an indexed UHD Main 10 frame
}

func (d previewDecoder) filter(picture string) string {
	if d.scale != "" {
		return d.scale + ",hwdownload,format=p010le," + picture
	}
	if d.download == "" {
		return picture
	}
	return d.download + "," + picture
}

func (t *Thumbnails) previewDecoder(video *core.StreamInfo) previewDecoder {
	if t.hardware == nil {
		return previewDecoder{}
	}
	return t.hardware(video)
}

// PreviewHardware reuses the selected playback device and any decode route
// already proven for the source profile. Sparse previews do not start an
// additional hardware probe. A failed decode is retried in software.
func (m *Manager) PreviewHardware(video *core.StreamInfo) previewDecoder {
	m.mu.Lock()
	mode := normalizeHWAccelMode(m.cfg.HWAccel)
	m.mu.Unlock()
	if mode == AccelNone {
		return previewDecoder{}
	}
	state := m.hardware()
	// Preview workers can open several inputs and do not reserve playback
	// decoder capacity. Keep UHD Main10 preview decode off the Radeon VCN.
	if state.feat.amdVAAPIUHDHEVC(state.hw, video) {
		return previewDecoder{}
	}
	route := ""
	if video != nil {
		if cache, ok := state.feat.decode.(*decodeProbeCache); ok {
			route = cache.route(state.hw, video)
		}
	}
	return previewDecoderFor(state.hw, state.feat, route, video, runtime.GOOS)
}

func previewDecoderFor(hw core.HWAccel, feat features, route string, video *core.StreamInfo, hostOS string) previewDecoder {
	if route == "" {
		switch hw.Name {
		case AccelNVENC:
			route = "cuda"
		case AccelAMF:
			route = "d3d11va"
		case AccelQSV:
			switch {
			case hostOS == "windows" && feat.hwaccels["d3d11va"]:
				route = "d3d11va"
			case feat.hwaccels["qsv"] && feat.hasFilter("hwdownload"):
				route = "qsv"
			case feat.hwaccels["vaapi"]:
				route = "vaapi"
			}
		case AccelVideoToolbox, AccelVAAPI:
			route = hw.Name
		}
	}
	if !feat.hwaccels[route] {
		return previewDecoder{}
	}
	d := previewDecoder{input: []string{"-hwaccel", route}}
	switch route {
	case "vaapi":
		d.input = append(d.input, "-hwaccel_device", vaapiDevice(hw))
		if video != nil && video.Width == 3840 && video.Height == 2160 && video.PixelFormat == "yuv420p10le" &&
			!hw.NoGPUScale && feat.hasFilter("scale_vaapi") && feat.hasFilter("hwdownload") {
			// P010 stays in HDR on the device. Download half-size planes
			// for the existing area downsample and SDR tone map.
			d.scale = vaapiScale(1920, 1080, "p010le")
		}
	case "d3d11va":
		if hw.Name == AccelQSV {
			d.init = []string{"-init_hw_device", intelD3D11Device}
			d.input = append(d.input, "-hwaccel_device", "dx")
		}
	case "qsv":
		if !feat.hasFilter("hwdownload") {
			return previewDecoder{}
		}
		d.input = append(d.input, "-hwaccel_output_format", "qsv")
		if hw.Device != "" && hostOS == "linux" {
			d.init = []string{"-init_hw_device", "qsv=preview:hw,child_device_type=vaapi,child_device=" + hw.Device}
			d.input = append(d.input, "-hwaccel_device", "preview")
		}
		pixel := "nv12"
		if video != nil && (video.BitDepth > 8 || video.PixelFormat == "yuv420p10le" || video.PixelFormat == "p010le") {
			pixel = "p010le"
		}
		d.download = "hwdownload,format=" + pixel
	case "cuda", AccelVideoToolbox, "dxva2":
		// These routes deliver system-memory frames unless a hardware
		// output surface is explicitly requested.
	default:
		return previewDecoder{}
	}
	return d
}
