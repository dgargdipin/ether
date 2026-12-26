package transcode

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// sysfsDRM is where Linux lists DRM devices; tests point it elsewhere.
var sysfsDRM = "/sys/class/drm"

const amdVCNMajorAttribute = "ip_discovery/die/0/12/0/major"

type drmGraphicsFacts struct {
	Vendor   string
	VCNMajor int
}

func loadDRMGraphicsFacts(device string) drmGraphicsFacts {
	facts := drmGraphicsFacts{Vendor: GPUVendor(device)}
	if facts.Vendor == "amd" {
		facts.VCNMajor, _ = strconv.Atoi(drmDeviceAttribute(device, amdVCNMajorAttribute))
	}
	return facts
}

func (f features) drmGraphics(hw core.HWAccel) drmGraphicsFacts {
	if f.drm != nil {
		return *f.drm
	}
	return loadDRMGraphicsFacts(vaapiDevice(hw))
}

func (f drmGraphicsFacts) main10Unsafe() bool {
	return f.Vendor == "amd" && (f.VCNMajor <= 0 || f.VCNMajor == 3)
}

// GPUVendor names the vendor of a DRM render node ("/dev/dri/renderD128")
// from its PCI vendor id in sysfs: "intel", "amd", "nvidia", or "" when it
// is unknown or not on Linux. VA-API runs on Intel and AMD alike, so the
// backend name alone does not say whose hardware it is (#261).
func GPUVendor(device string) string {
	switch strings.ToLower(drmDeviceAttribute(device, "vendor")) {
	case "0x8086":
		return "intel"
	case "0x1002", "0x1022":
		return "amd"
	case "0x10de":
		return "nvidia"
	}
	return ""
}

func drmDeviceAttribute(device, attribute string) string {
	if device == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(device); err == nil {
		device = resolved
	}
	b, err := os.ReadFile(filepath.Join(sysfsDRM, filepath.Base(device), "device", attribute))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// AMDGPU publishes VCN under hardware IP ID 12 (also named UVD).
// Keep Main10 on the CPU on VCN 3 and when AMD sysfs lacks the version.
// A brief encode probe can pass even on a host that wedges during playback.
func amdVAAPIMain10Unsafe(device string) bool {
	return loadDRMGraphicsFacts(device).main10Unsafe()
}

// Match known VCN 3 devices only when applying a performance tuning change.
// The conservative Main10 guard also covers AMD devices of unknown generation.
func amdVCN3UHDMain10VOD(s runSpec, v *core.StreamInfo) bool {
	return !s.LiveInput && !s.ArchiveInput && s.Accel.Name == AccelVAAPI && isUHDMain10HEVC(v) &&
		s.Features.drmGraphics(s.Accel).VCNMajor == 3
}

// amdVAAPIUHDHEVC describes the source load on the Radeon VCN decoder.
// Use source dimensions even if the encoder only produces a small rendition.
func (f features) amdVAAPIUHDHEVC(hw core.HWAccel, v *core.StreamInfo) bool {
	return hw.Name == AccelVAAPI && isUHDMain10HEVC(v) && f.drmGraphics(hw).Vendor == "amd"
}

func isUHDMain10HEVC(v *core.StreamInfo) bool {
	return v != nil && NormalizeCodec(v.Codec) == "hevc" &&
		(v.Width >= 3840 || v.Height >= 2160) &&
		(v.BitDepth > 8 || strings.EqualFold(v.Profile, "main 10") ||
			strings.EqualFold(v.PixelFormat, "yuv420p10le") || strings.EqualFold(v.PixelFormat, "p010le"))
}
