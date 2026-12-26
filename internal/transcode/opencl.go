package transcode

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
)

const openCLDevice = "opencl=ocl"

var openCLProbes sync.Map // FFmpeg path and version to *openCLProbe

// The FFmpeg inventory describes the build. Device creation also requires a
// working OpenCL runtime on this host. Keep the verdict in memory so restarting
// Ether can pick up a driver change.
type openCLProbe struct {
	check       func() bool
	once        sync.Once
	ready       atomic.Bool
	unavailable atomic.Bool
}

func newOpenCLProbe(d hwDetector) *openCLProbe {
	return newOpenCLProbeFor(context.Background(), d)
}

func newOpenCLProbeFor(ctx context.Context, d hwDetector) *openCLProbe {
	d.background = true
	return &openCLProbe{check: func() bool {
		return d.testRun(ctx, []string{
			"-hide_banner", "-nostdin", "-loglevel", "error",
			"-init_hw_device", openCLDevice,
			"-f", "lavfi", "-i", "nullsrc=s=16x16", "-frames:v", "1", "-f", "null", "-",
		}) == nil
	}}
}

func (f features) listsOpenCLToneMap() bool {
	return !f.softwareToneMapOnly && f.hwaccels["opencl"] && f.hasFilter("tonemap_opencl") && f.openCL != nil && !f.openCL.unavailable.Load()
}

func (f features) canOpenCLToneMap() bool {
	if !f.listsOpenCLToneMap() {
		return false
	}
	p := f.openCL
	p.once.Do(func() {
		if !p.check() {
			p.unavailable.Store(true)
		}
		p.ready.Store(true)
	})
	return !p.unavailable.Load()
}

// Classify failures using the arguments that actually ran. A source error
// from an ordinary software graph must still reach input recovery.
type hardwareInitCheck struct {
	device         bool
	openCL         bool
	vaapiDirectMap bool
}

func hardwareInitCheckFor(args []string) hardwareInitCheck {
	graph := filterGraph(args)
	return hardwareInitCheck{
		device: contains(args, "-init_hw_device") || contains(args, "-vaapi_device") ||
			contains(args, "-qsv_device") || hasHardwareDecode(args),
		openCL:         strings.Contains(graph, "tonemap_opencl="),
		vaapiDirectMap: strings.Contains(graph, vaapiVulkanImport),
	}
}

func (c hardwareInitCheck) vaapiMapFailed(stderr string) bool {
	if !c.vaapiDirectMap || c.failed(stderr) {
		return false
	}
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "failed to map frame") ||
		strings.Contains(lower, "failed to map hwframe") ||
		strings.Contains(lower, "failed to derive device") ||
		strings.Contains(lower, "failed to create derived frames context")
}

func (c hardwareInitCheck) failed(stderr string) bool {
	lower := strings.ToLower(stderr)
	if c.openCL && (noOpenCLPlatforms(lower) || strings.Contains(lower, "opencl @") ||
		strings.Contains(lower, "opencl device") || strings.Contains(lower, "opencl platform")) {
		return true
	}
	if c.device {
		for _, marker := range []string{
			"for option 'init_hw_device'", "for option '-init_hw_device'",
			"device creation failed", "device setup failed", "device lost", "device removed",
			"mfx_err_device_failed", "cuda_error_device_unavailable", "dxgi_error_device", "vk_error_device_lost",
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	return false
}

func noOpenCLPlatforms(lower string) bool {
	return strings.Contains(lower, "failed to get number of opencl platforms") ||
		strings.Contains(lower, "cl_platform_not_found")
}

func (f features) rejectOpenCLIfNoPlatforms(stderr string) {
	if f.openCL != nil && noOpenCLPlatforms(strings.ToLower(stderr)) {
		f.openCL.unavailable.Store(true)
	}
}
