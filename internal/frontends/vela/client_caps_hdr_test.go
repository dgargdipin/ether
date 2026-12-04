package vela

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
)

// The synthetic profile's range-less HEVC entry must not turn HDR10 on: an
// Apple TV declaring "hdr":[] got PQ copies and PQ ladders. The hdr list
// decides.
func TestVelaHDRDeclarationDecidesHDR10(t *testing.T) {
	i := &instance{host: frontend.Host{Capabilities: frontendtest.Capabilities{BuildFunc: func(ctx context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
		c, err := (caps.Builder{}).Build(ctx, req.Device, req.Profile, nil, req.UserAgent)
		return frontend.CapabilityResult{Client: c}, err
	}}}}
	for _, tc := range []struct {
		hdr  []string
		want bool
	}{{[]string{}, false}, {nil, false}, {[]string{"dv"}, false}, {[]string{"hdr10"}, true}, {[]string{"hlg"}, true}} {
		c := client{Device: device{ID: "tv", Platform: "tvOS"}, HLS: true, VideoCodecs: []string{"hevc", "h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mp4"}, HDR: tc.hdr, MaxHeight: 2160}
		got, err := i.clientCapabilities(httptest.NewRequest("GET", "/vela/v0/playback", nil), &frontend.Viewer{ID: 1}, c)
		if err != nil {
			t.Fatal(err)
		}
		if got.Client.HDR10 != tc.want || !slices.Equal(got.Client.HDRFormats, tc.hdr) {
			t.Fatalf("hdr %v: HDR10=%v formats=%v, want HDR10=%v", tc.hdr, got.Client.HDR10, got.Client.HDRFormats, tc.want)
		}
	}
}
