package transcode

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Collect the selected VA driver and OS hardware identity off the request path.
func capabilityDeviceIdentity(ctx context.Context, r Runner, ffmpeg string, hw core.HWAccel) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "linux":
		if hw.Name == AccelNVENC {
			out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=uuid,pci.device_id,driver_version", "--format=csv,noheader").Output()
			if err == nil {
				return hw.Name + ":" + hw.Device + ":" + strings.TrimSpace(string(out))
			}
			return ""
		}
		if hw.Name != AccelVAAPI && hw.Name != AccelQSV {
			return ""
		}
		device := vaapiDevice(hw)
		if driver := capabilityVAAPIDriver(ctx, r, ffmpeg, device); driver != "" {
			boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
			return qsvDeviceDriverFingerprint(device) + ":" + driver + ":" + strings.TrimSpace(string(boot))
		}
	case "windows":
		out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"Get-CimInstance Win32_VideoController | Sort-Object PNPDeviceID | ForEach-Object { $_.PNPDeviceID + ':' + $_.DriverVersion }").Output()
		if err == nil {
			return hw.Name + ":" + hw.Device + ":" + strings.TrimSpace(string(out))
		}
	case "darwin":
		out, err := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "hw.model", "kern.osversion").Output()
		if err == nil {
			return strings.TrimSpace(string(out))
		}
	}
	return ""
}

func capabilityVAAPIDriver(ctx context.Context, r Runner, ffmpeg, device string) string {
	var stderr bytes.Buffer
	err := r.Run(ctx, Command{Path: ffmpeg, Stderr: &stderr, Background: true,
		Args: []string{"-hide_banner", "-nostdin", "-loglevel", "verbose", "-init_hw_device", "vaapi=probe:" + device,
			"-f", "lavfi", "-i", "color=size=16x16", "-frames:v", "1", "-f", "null", "-"}})
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(stderr.String(), "\n") {
		if _, driver, ok := strings.Cut(line, "VAAPI driver: "); ok {
			return strings.TrimSpace(driver)
		}
	}
	return ""
}
