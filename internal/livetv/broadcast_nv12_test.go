package livetv

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/onair"
	"github.com/braedonsaunders/ether/internal/onair/signal"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type hwAccelTranscoder struct {
	fakeTranscoder
	hw core.HWAccel
}

func (t *hwAccelTranscoder) HWAccel() core.HWAccel { return t.hw }

func TestBroadcastPixelFormatSelection(t *testing.T) {
	cases := []struct {
		name string
		hw   core.HWAccel
		want string
	}{
		{"qsv with h264", core.HWAccel{Name: transcode.AccelQSV, Encoders: []string{"h264_qsv"}}, "nv12"},
		{"vaapi with h264", core.HWAccel{Name: transcode.AccelVAAPI, Encoders: []string{"h264_vaapi"}}, "nv12"},
		{"videotoolbox with h264", core.HWAccel{Name: transcode.AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}}, "nv12"},
		{"nvenc with h264", core.HWAccel{Name: transcode.AccelNVENC, Encoders: []string{"h264_nvenc"}}, "nv12"},
		{"qsv missing h264 encoder", core.HWAccel{Name: transcode.AccelQSV, Encoders: []string{"hevc_qsv"}}, "yuv420p"},
		{"amf stays yuv420p", core.HWAccel{Name: transcode.AccelAMF, Encoders: []string{"h264_amf"}}, "yuv420p"},
		{"software none", core.HWAccel{Name: transcode.AccelNone, Encoders: []string{"libx264"}}, "yuv420p"},
		{"empty accel", core.HWAccel{}, "yuv420p"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{o: Options{Transcoder: &hwAccelTranscoder{hw: tc.hw}}}
			if got := s.broadcastPixelFormat(); got != tc.want {
				t.Fatalf("broadcastPixelFormat() = %q, want %q", got, tc.want)
			}
			if got := s.steadyShapeFor(nil).format.PixelFormat; got != tc.want {
				t.Fatalf("steadyShapeFor(nil).format.PixelFormat = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestI420ToNV12InPlace(t *testing.T) {
	const w, h = 8, 6
	ySize := w * h
	uvSize := ySize / 4
	frame := make([]byte, ySize+2*uvSize)
	for i := 0; i < ySize; i++ {
		frame[i] = byte(16 + i)
	}
	for i := 0; i < uvSize; i++ {
		frame[ySize+i] = byte(40 + i)
		frame[ySize+uvSize+i] = byte(180 + i)
	}
	wantY := append([]byte(nil), frame[:ySize]...)

	var scratch []byte
	i420ToNV12InPlace(frame, w, h, &scratch)
	if !bytes.Equal(frame[:ySize], wantY) {
		t.Fatal("Y plane was modified")
	}
	for i := 0; i < uvSize; i++ {
		gotU, gotV := frame[ySize+i*2], frame[ySize+i*2+1]
		wantU, wantV := byte(40+i), byte(180+i)
		if gotU != wantU || gotV != wantV {
			t.Fatalf("chroma[%d] = (%d,%d), want (%d,%d)", i, gotU, gotV, wantU, wantV)
		}
	}
	// Scratch buffer should be reused on subsequent calls without reallocation.
	ptr := &scratch[0]
	i420ToNV12InPlace(frame, w, h, &scratch)
	if &scratch[0] != ptr {
		t.Fatal("scratch buffer was reallocated unexpectedly")
	}
}

func TestOverlayBlendNV12MatchesI420(t *testing.T) {
	const w, h = 64, 48
	i420Fmt := transcode.RawFormat{Width: w, Height: h, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	nv12Fmt := i420Fmt
	nv12Fmt.PixelFormat = "nv12"

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 6; y < 30; y++ {
		for x := 10; x < 46; x++ {
			a := uint8(255)
			if x > 30 {
				a = 140
			}
			img.SetRGBA(x, y, color.RGBA{R: 220, G: 60, B: 180, A: a})
		}
	}
	ov := compactOverlay(img, nv12Fmt)
	if ov == nil {
		t.Fatal("compactOverlay returned nil")
	}

	ySize := w * h
	uvSize := ySize / 4
	base := make([]byte, ySize+2*uvSize)
	for i := 0; i < ySize; i++ {
		base[i] = byte(30 + (i*7)%180)
	}
	for i := 0; i < uvSize; i++ {
		base[ySize+i] = byte(50 + (i*11)%140)
		base[ySize+uvSize+i] = byte(60 + (i*13)%140)
	}

	for _, fade := range []byte{255, 128} {
		i420Frame := append([]byte(nil), base...)
		nv12Frame := append([]byte(nil), base...)
		var scratch []byte
		i420ToNV12InPlace(nv12Frame, w, h, &scratch)

		ov.blend(i420Frame, i420Fmt, fade)
		ov.blend(nv12Frame, nv12Fmt, fade)

		// Convert blended I420 reference to NV12 and verify exact byte parity.
		i420ToNV12InPlace(i420Frame, w, h, &scratch)
		if !bytes.Equal(nv12Frame, i420Frame) {
			t.Fatalf("fade=%d: NV12 overlay blend diverged from I420", fade)
		}
	}
}

func TestSignalDecoderNV12MatchesI420(t *testing.T) {
	const w, h = 64, 48
	i420Fmt := transcode.RawFormat{Width: w, Height: h, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	nv12Fmt := i420Fmt
	nv12Fmt.PixelFormat = "nv12"
	now := time.Unix(1700000000, 0)

	overlayImg := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 4; y < 20; y++ {
		for x := 4; x < 28; x++ {
			overlayImg.SetRGBA(x, y, color.RGBA{R: 250, G: 200, B: 40, A: 200})
		}
	}
	ov := compactOverlay(overlayImg, i420Fmt)

	plateImg := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			plateImg.SetRGBA(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 5), B: 190, A: 255})
		}
	}

	for _, kind := range []string{"static", "plate"} {
		t.Run(kind, func(t *testing.T) {
			makeDec := func(f transcode.RawFormat) *signalInputDecoder {
				if kind == "static" {
					return newSignalInputDecoder(signal.NewStatic(w, h, 42), ov, f, now, true, 42)
				}
				return newSignalInputDecoder(signal.NewPlate(w, h, "card", plateImg, nil, 42), ov, f, now, false, 42)
			}
			decI420 := makeDec(i420Fmt)
			defer decI420.Close()
			decNV12 := makeDec(nv12Fmt)
			defer decNV12.Close()

			var scratch []byte
			for tick := 0; tick < 3; tick++ {
				fI420, err := decI420.Next(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				fNV12, err := decNV12.Next(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				i420ToNV12InPlace(fI420.Video, w, h, &scratch)
				if !bytes.Equal(fNV12.Video, fI420.Video) {
					t.Fatalf("tick %d: NV12 signal output diverged from I420", tick)
				}
				if !bytes.Equal(fNV12.PCM, fI420.PCM) {
					t.Fatalf("tick %d: PCM diverged", tick)
				}
			}
		})
	}
}

type fakeMomentGraphics struct{}

func (g *fakeMomentGraphics) Duration(string, string) (time.Duration, bool) { return 0, false }
func (g *fakeMomentGraphics) Clip(context.Context, core.ClipRequest) (core.ClipRef, bool) {
	return core.ClipRef{}, false
}
func (g *fakeMomentGraphics) Ensure(context.Context, core.ClipRequest) {}
func (g *fakeMomentGraphics) LiveRenderAllowed(core.ClipRequest) (bool, float64, string) {
	return true, 2.0, ""
}
func (g *fakeMomentGraphics) CachedStandby(context.Context, string) (core.ClipRef, bool) {
	return core.ClipRef{}, false
}
func (g *fakeMomentGraphics) StandbyMoment(string) (string, bool) { return "", false }
func (g *fakeMomentGraphics) OpenMoment(
	ctx context.Context,
	_ core.ClipRequest,
	_, _, _, _ int,
	_ bool,
	openClip func(ctx context.Context, path string, loop bool) (onair.FrameReader, error),
) (*onair.MomentStream, string, error) {
	if openClip != nil {
		if r, err := openClip(ctx, "/tmp/fake-base.mp4", false); err == nil && r != nil {
			_ = r.Close()
		}
	}
	return nil, "probe-only", context.Canceled
}

type formatCaptureRunner struct {
	seenFormat transcode.RawFormat
}

func (r *formatCaptureRunner) StartDecoder(_ context.Context, req transcode.DecoderRequest) (transcode.Decoder, error) {
	r.seenFormat = req.Format
	return nil, context.Canceled
}

func (r *formatCaptureRunner) StartEncoder(context.Context, transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	return nil, context.Canceled
}

func TestOpenGraphicsDecoderRequestsYuv420pForOnAirBaseClip(t *testing.T) {
	g := &fakeMomentGraphics{}
	s := &Service{o: Options{Graphics: g}}
	runner := &formatCaptureRunner{}
	nv12Fmt := transcode.RawFormat{Width: 64, Height: 48, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
	_, _, _ = s.openGraphicsDecoder(t.Context(), runner, core.ClipRequest{LookID: "look1", Moment: "ident"}, nv12Fmt, false)
	if runner.seenFormat.PixelFormat != "yuv420p" {
		t.Fatalf("openClip requested PixelFormat=%q, want yuv420p (onair composites in I420)", runner.seenFormat.PixelFormat)
	}
}
