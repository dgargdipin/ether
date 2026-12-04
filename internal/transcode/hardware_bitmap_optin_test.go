package transcode

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestHardwareBitmapOverlay is deliberately opt-in: it executes a real GPU
// graph and is unsuitable for ordinary CI. Set ETHER_GPU_SUBTITLE_TEST to
// vaapi, qsv, or amf; ETHER_FFMPEG may point at the bundled binary.
func TestHardwareBitmapOverlay(t *testing.T) {
	backend := strings.ToLower(strings.TrimSpace(os.Getenv("ETHER_GPU_SUBTITLE_TEST")))
	if backend == "" {
		t.Skip("set ETHER_GPU_SUBTITLE_TEST=vaapi|qsv|amf")
	}
	ffmpeg := strings.TrimSpace(os.Getenv("ETHER_FFMPEG"))
	if ffmpeg == "" {
		var err error
		ffmpeg, err = exec.LookPath("ffmpeg")
		if err != nil {
			t.Skip("ffmpeg not installed")
		}
	}
	var init, mainUpload, subUpload, overlay string
	switch backend {
	case AccelVAAPI:
		device := strings.TrimSpace(os.Getenv("ETHER_VAAPI_DEVICE"))
		if device == "" {
			device = DefaultVAAPIDevice
		}
		init = "vaapi=va:" + device
		mainUpload, subUpload = "hwupload=derive_device=vaapi", "hwupload=derive_device=vaapi"
		overlay = "overlay_vaapi=eof_action=pass:repeatlast=0"
	case AccelQSV:
		init = "qsv=qs"
		mainUpload, subUpload = "hwupload=derive_device=qsv:extra_hw_frames=64", "hwupload=derive_device=qsv:extra_hw_frames=64"
		overlay = "overlay_qsv=eof_action=pass:repeatlast=0"
	case AccelAMF:
		init = "d3d11va=dx"
		mainUpload, subUpload = "hwupload=derive_device=d3d11va:extra_hw_frames=16", "hwupload=derive_device=d3d11va:extra_hw_frames=16"
		overlay = "overlay_d3d11=eof_action=pass:repeatlast=0"
	default:
		t.Fatalf("unsupported ETHER_GPU_SUBTITLE_TEST %q", backend)
	}
	graph := "[0:v]format=nv12," + mainUpload + "[base];" +
		"[1:v]format=bgra," + subUpload + "[sub];" +
		"[base][sub]" + overlay + ",hwdownload,format=nv12[vout]"
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-init_hw_device", init,
		"-f", "lavfi", "-i", "color=c=gray:size=320x240:rate=24:duration=1",
		"-f", "lavfi", "-i", "color=c=red@0.5:size=160x120:rate=24:duration=0.5,format=rgba",
		"-filter_complex", graph, "-map", "[vout]", "-f", "framemd5", "-"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s bitmap overlay failed: %v: %s", backend, err, stderr.String())
	}
	frames := 0
	checksums := map[string]bool{}
	for _, line := range strings.Split(out.String(), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) > 0 {
			frames++
			checksums[strings.TrimSpace(parts[len(parts)-1])] = true
		}
	}
	if frames < 20 || len(checksums) < 2 {
		t.Fatalf("%s overlay emitted frames=%d checksums=%d", backend, frames, len(checksums))
	}
}
