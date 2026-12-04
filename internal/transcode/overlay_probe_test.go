package transcode

import (
	"context"
	"testing"
)

func TestVAAPIOverlayExecutionProbeAndVulkanFallback(t *testing.T) {
	f := features{
		encoders:   map[string]bool{"h264_vaapi": true},
		hwaccels:   map[string]bool{"vaapi": true, "vulkan": true},
		filters:    map[string]bool{"scale_vaapi": true, "hwmap": true, "overlay_vaapi": true, "overlay_vulkan": true},
		overlayEOF: map[string]bool{"overlay_vaapi": true, "overlay_vulkan": true},
	}
	candidate := accelCandidate{name: AccelVAAPI, h264: "h264_vaapi"}
	fr := newFakeRunner()
	hw := detector(fr, "linux").detectVAAPI(context.Background(), DefaultVAAPIDevice, candidate, f)
	if hw.BitmapOverlay != "overlay_vaapi" {
		t.Fatalf("overlay = %q", hw.BitmapOverlay)
	}
	fr.failEncode = map[string]bool{"filter:overlay_vaapi": true}
	hw = detector(fr, "linux").detectVAAPI(context.Background(), DefaultVAAPIDevice, candidate, f)
	if hw.BitmapOverlay != "overlay_vulkan" {
		t.Fatalf("fallback overlay = %q", hw.BitmapOverlay)
	}
	fr.failEncode["filter:overlay_vulkan"] = true
	if hw := detector(fr, "linux").detectVAAPI(context.Background(), DefaultVAAPIDevice, candidate, f); hw.BitmapOverlay != "" {
		t.Fatalf("failed overlay admitted: %q", hw.BitmapOverlay)
	}
}

func TestQSVOverlayRequiresExecutionProbe(t *testing.T) {
	f := features{
		encoders:   map[string]bool{"h264_qsv": true},
		filters:    map[string]bool{"overlay_qsv": true},
		overlayEOF: map[string]bool{"overlay_qsv": true},
	}
	fr := newFakeRunner()
	if hw := detector(fr, "windows").detectQSV(context.Background(), "", f); hw.BitmapOverlay != "overlay_qsv" {
		t.Fatalf("overlay = %q", hw.BitmapOverlay)
	}
	fr.failEncode = map[string]bool{"filter:overlay_qsv": true}
	if hw := detector(fr, "windows").detectQSV(context.Background(), "", f); hw.BitmapOverlay != "" {
		t.Fatalf("failed overlay admitted: %q", hw.BitmapOverlay)
	}
	mustContain(t, qsvOverlayProbeArgs("/dev/dri/renderD129"),
		"-init_hw_device vaapi=va:/dev/dri/renderD129 -init_hw_device qsv=qs@va -filter_hw_device qs")
}
