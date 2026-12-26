package transcode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestGPUVendorFromSysfs(t *testing.T) {
	root := t.TempDir()
	for node, id := range map[string]string{"renderD128": "0x8086\n", "renderD129": "0x1002\n", "renderD130": "0x1af4\n"} {
		dir := filepath.Join(root, node, "device")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(id), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	saved := sysfsDRM
	sysfsDRM = root
	t.Cleanup(func() { sysfsDRM = saved })
	for device, want := range map[string]string{
		"/dev/dri/renderD128": "intel",
		"/dev/dri/renderD129": "amd",
		"/dev/dri/renderD130": "",
		"/dev/dri/renderD131": "",
		"":                    "",
	} {
		if got := GPUVendor(device); got != want {
			t.Errorf("%q: vendor %q, want %q", device, got, want)
		}
	}
}

func TestIsUHDMain10HEVC(t *testing.T) {
	tests := []struct {
		name string
		v    *core.StreamInfo
		want bool
	}{
		{
			name: "nil stream",
			v:    nil,
			want: false,
		},
		{
			name: "UHD 10-bit HEVC via BitDepth",
			v:    &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
			want: true,
		},
		{
			name: "UHD Main 10 HEVC via Profile",
			v:    &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, Profile: "Main 10"},
			want: true,
		},
		{
			name: "UHD Main 10 HEVC via lowercase Profile",
			v:    &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, Profile: "main 10"},
			want: true,
		},
		{
			name: "UHD Main 10 HEVC via yuv420p10le PixelFormat",
			v:    &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, PixelFormat: "yuv420p10le"},
			want: true,
		},
		{
			name: "UHD Main 10 HEVC via p010le PixelFormat",
			v:    &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, PixelFormat: "P010LE"},
			want: true,
		},
		{
			name: "UHD cropped widescreen width >= 3840",
			v:    &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10},
			want: true,
		},
		{
			name: "UHD height >= 2160",
			v:    &core.StreamInfo{Codec: "hevc", Width: 2160, Height: 2160, BitDepth: 10},
			want: true,
		},
		{
			name: "h265 alias normalized to hevc",
			v:    &core.StreamInfo{Codec: "h265", Width: 3840, Height: 2160, BitDepth: 10},
			want: true,
		},
		{
			name: "1080p Main 10 HEVC is not UHD",
			v:    &core.StreamInfo{Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10, Profile: "Main 10", PixelFormat: "yuv420p10le"},
			want: false,
		},
		{
			name: "8-bit UHD HEVC is not Main 10",
			v:    &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 8, Profile: "Main", PixelFormat: "yuv420p"},
			want: false,
		},
		{
			name: "UHD 10-bit H264 is not HEVC",
			v:    &core.StreamInfo{Codec: "h264", Width: 3840, Height: 2160, BitDepth: 10, Profile: "High 10", PixelFormat: "yuv420p10le"},
			want: false,
		},
		{
			name: "UHD 10-bit AV1 is not HEVC",
			v:    &core.StreamInfo{Codec: "av1", Width: 3840, Height: 2160, BitDepth: 10, PixelFormat: "yuv420p10le"},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUHDMain10HEVC(tc.v); got != tc.want {
				t.Errorf("isUHDMain10HEVC(%+v) = %t, want %t", tc.v, got, tc.want)
			}
		})
	}
}

func TestAMDVAAPIMain10Unsafe(t *testing.T) {
	root := t.TempDir()
	writeDevice := func(node, vendor, vcnMajor string) {
		dir := filepath.Join(root, node, "device")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if vendor != "" {
			if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(vendor+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if vcnMajor != "" {
			vcnDir := filepath.Join(dir, "ip_discovery", "die", "0", "12", "0")
			if err := os.MkdirAll(vcnDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(vcnDir, "major"), []byte(vcnMajor+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	writeDevice("renderD128", "0x1002", "3")
	writeDevice("renderD129", "0x1022", "")
	writeDevice("renderD130", "0x1002", "0")
	writeDevice("renderD131", "0x1002", "4")
	writeDevice("renderD132", "0x1002", "2")
	writeDevice("renderD133", "0x8086", "3")
	writeDevice("renderD134", "0x10de", "")

	saved := sysfsDRM
	sysfsDRM = root
	t.Cleanup(func() { sysfsDRM = saved })

	tests := []struct {
		name   string
		device string
		want   bool
	}{
		{"AMD VCN 3", "/dev/dri/renderD128", true},
		{"AMD missing VCN major", "/dev/dri/renderD129", true},
		{"AMD zero VCN major", "/dev/dri/renderD130", true},
		{"AMD VCN 4 safe", "/dev/dri/renderD131", false},
		{"AMD VCN 2 safe", "/dev/dri/renderD132", false},
		{"Intel not AMD", "/dev/dri/renderD133", false},
		{"NVIDIA not AMD", "/dev/dri/renderD134", false},
		{"missing sysfs device", "/dev/dri/renderD135", false},
		{"empty device", "", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := amdVAAPIMain10Unsafe(tc.device); got != tc.want {
				t.Errorf("amdVAAPIMain10Unsafe(%q) = %t, want %t", tc.device, got, tc.want)
			}
		})
	}
}
