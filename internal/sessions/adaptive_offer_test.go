package sessions

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// The decision-only adaptive check gives the reason an adaptive HLS start
// from the original would hand the encoder, and starts nothing itself.
func TestAdaptiveHLSUnavailableMatchesStart(t *testing.T) {
	hdr := capUHD
	hdr.Streams = []core.StreamInfo{
		{Type: "video", Index: 0, Codec: "hevc", Width: 3840, Height: 2160, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", DolbyVision: true, DolbyVisionProfile: 8},
		{Type: "audio", Index: 1, Codec: "aac", Channels: 2, BitrateKbps: 192},
	}
	av1 := capHDMP4
	av1.Container = "mkv"
	av1.Streams = []core.StreamInfo{
		{Type: "video", Index: 0, Codec: "av1", Width: 1920, Height: 1080},
		{Type: "audio", Index: 1, Codec: "aac", Channels: 2, BitrateKbps: 192},
	}
	for _, tc := range []struct {
		name     string
		info     core.MediaInfo
		videoOff bool
		noTx     bool
		platform string
		hevc     bool
		want     string
		wantErr  error
	}{
		{name: "sdr", info: capHDMP4},
		{name: "uhd", info: capUHD},
		{name: "hdr", info: hdr, hevc: true, want: "dynamic_range_unavailable"},
		{name: "hdr_without_hevc_encoder", info: hdr, want: "encoder_hevc_unavailable"},
		{name: "video_transcoding_off", info: capUHD, videoOff: true, want: "transcoding_disabled"},
		{name: "transcoding_refused", info: capUHD, noTx: true, want: "transcoding_disabled"},
		{name: "local_android_tv", info: capUHD, platform: "androidtv", want: "local_video_copy"},
		// HLS cannot copy AV1 here: only the re-decision for HLS finds the encoded ladder.
		{name: "av1_original", info: av1, want: ""},
		// AV1 cannot copy into HLS and video transcoding is disabled: the check reports
		// ErrNotAvailable so rechecks withdraw a stale offer instead of treating it as transient.
		{name: "av1_video_transcoding_off", info: av1, videoOff: true, wantErr: core.ErrNotAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b, tx := capBrokerWithMedia(t, tc.info, 0, tc.videoOff)
			req := capRequest(0, 0, 0)
			if tc.noTx {
				no := false
				req.Intent.AllowTranscoding = &no
			}
			if tc.info.Video().DolbyVision {
				req.Caps.HDR10, req.Caps.DolbyVision, req.Caps.HDRFormats = true, true, []string{"hdr10", "dv"}
			}
			tx.support.HEVC = tc.hevc
			req.Intent.OriginalPlayback.VideoDecoders = append(req.Intent.OriginalPlayback.VideoDecoders, "av1")
			if tc.platform != "" {
				req.Caps.Platform, req.Device.Platform = tc.platform, tc.platform
			}
			plan, err := b.Plan(ctx, req)
			if err != nil || plan.Decision.Reason != "original_runtime" {
				t.Fatalf("original not selected: %+v %v", plan.Decision, err)
			}
			open := frontend.OpenRequest{Protocol: "vela", PlanID: plan.ID, Viewer: req.Viewer, Device: req.Device}
			session, err := b.Open(ctx, open)
			if err != nil {
				t.Fatal(err)
			}
			access := frontend.SessionAccess{Viewer: req.Viewer, Device: req.Device, Protocol: "vela"}
			if _, err := b.StartStream(ctx, access, session.ID, frontend.StreamRequest{Format: frontend.StreamDirect, Continuous: true}); err != nil {
				t.Fatal(err)
			}
			// Front ends reach the broker through their surface binding.
			bound, ok := BindSurface(b, "vela").(interface {
				AdaptiveHLSUnavailable(context.Context, frontend.SessionAccess, string) (string, error)
			})
			if !ok {
				t.Fatal("the surface binding hides the check")
			}
			other := access
			other.Protocol = "jellyfin"
			if _, err := bound.AdaptiveHLSUnavailable(ctx, other, session.ID); err == nil {
				t.Fatal("the check answered another surface")
			}
			reason, checkErr := bound.AdaptiveHLSUnavailable(ctx, access, session.ID)
			if tx.starts != 0 {
				t.Fatalf("the check started %d encoder(s)", tx.starts)
			}
			_, startErr := b.StartStream(ctx, access, session.ID, frontend.StreamRequest{Format: frontend.StreamHLS, LazyStart: true, Continuous: true, AdaptiveHLS: true, PrepareOnly: true})
			if (checkErr != nil) != (startErr != nil) || startErr == nil && (tx.starts != 1 || reason != tx.last.AdaptiveUnavailable) {
				t.Fatalf("check (%q, %v) differs from the start (%q, %v)", reason, checkErr, tx.last.AdaptiveUnavailable, startErr)
			}
			if tc.wantErr != nil {
				if !errors.Is(checkErr, tc.wantErr) {
					t.Fatalf("error %v, want %v", checkErr, tc.wantErr)
				}
				return
			}
			if checkErr != nil || reason != tc.want {
				t.Fatalf("reason %q (%v), want %q", reason, checkErr, tc.want)
			}
		})
	}
}
