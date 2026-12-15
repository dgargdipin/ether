package transcode

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

func TestRawVideoHeaderAndWriteV(t *testing.T) {
	base := RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	i420Header := rawVideoHeader(base)
	if !bytes.Contains(i420Header, []byte("I420")) {
		t.Fatalf("yuv420p Matroska header missing I420 FourCC")
	}
	if bytes.Contains(i420Header, []byte("NV12")) {
		t.Fatalf("yuv420p Matroska header unexpectedly contains NV12 FourCC")
	}

	nv12 := base
	nv12.PixelFormat = "nv12"
	nv12Header := rawVideoHeader(nv12)
	if !bytes.Contains(nv12Header, []byte("NV12")) {
		t.Fatalf("nv12 Matroska header missing NV12 FourCC")
	}
	if bytes.Contains(nv12Header, []byte("I420")) {
		t.Fatalf("nv12 Matroska header unexpectedly contains I420 FourCC")
	}

	// Verify validateRaw accepts both yuv420p and nv12 and rejects others.
	if err := validateRaw(base); err != nil {
		t.Fatalf("validateRaw(yuv420p): %v", err)
	}
	if err := validateRaw(nv12); err != nil {
		t.Fatalf("validateRaw(nv12): %v", err)
	}
	bad := base
	bad.PixelFormat = "rgb24"
	if err := validateRaw(bad); err == nil {
		t.Fatal("validateRaw(rgb24) should fail")
	}

	// Verify writev over a real loopback TCP socket matches bytes.Buffer output.
	pic := make([]byte, nv12.Width*nv12.Height*3/2)
	for i := range pic {
		pic[i] = byte(i*31 + 7)
	}
	picCopy := append([]byte(nil), pic...)

	var buf bytes.Buffer
	var wBuf rawVideoWriter
	if err := wBuf.write(&buf, pic, 42, nv12); err != nil {
		t.Fatalf("buffer write: %v", err)
	}
	if !bytes.Equal(pic, picCopy) {
		t.Fatal("rawVideoWriter.write mutated picture buffer")
	}

	sock, err := newRawSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer sock.close()

	addr := strings.TrimPrefix(sock.url(), "tcp://")
	gotCh := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		conn, dErr := net.Dial("tcp4", addr)
		if dErr != nil {
			errCh <- dErr
			return
		}
		defer conn.Close()
		data, rErr := io.ReadAll(conn)
		if rErr != nil {
			errCh <- rErr
			return
		}
		gotCh <- data
	}()

	srv, err := sock.accept()
	if err != nil {
		t.Fatal(err)
	}
	var wSock rawVideoWriter
	if err := wSock.write(srv, pic, 42, nv12); err != nil {
		t.Fatalf("tcp writev: %v", err)
	}
	_ = srv.Close()

	select {
	case rErr := <-errCh:
		t.Fatal(rErr)
	case got := <-gotCh:
		if !bytes.Equal(got, buf.Bytes()) {
			t.Fatalf("tcp writev mismatch: got %d bytes, want %d bytes", len(got), buf.Len())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out reading writev frame")
	}
}

func TestContinuousNV12DecoderAndEncoderArgs(t *testing.T) {
	feat := features{
		hwaccels:      map[string]bool{"qsv": true, "vaapi": true, "cuda": true, "videotoolbox": true},
		filters:       map[string]bool{"hwdownload": true, "vpp_qsv": true, "scale_vaapi": true, "pad_vaapi": true, "scale_cuda": true, "pad_cuda": true, "scale_vt": true},
		scaleVTFormat: true,
	}
	nv12Fmt := RawFormat{Width: 1920, Height: 1080, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
	i420Fmt := nv12Fmt
	i420Fmt.PixelFormat = "yuv420p"

	u, err := url.Parse("http://127.0.0.1:8080/relay/stream")
	if err != nil {
		t.Fatal(err)
	}

	// Decoder emits -pix_fmt nv12 when format is nv12, and -pix_fmt yuv420p otherwise.
	qsvHW := core.HWAccel{Name: AccelQSV, Device: DefaultVAAPIDevice, Encoders: []string{"h264_qsv"}}
	mQSV := (&Manager{}).setTestState(hardwareState{hw: qsvHW, feat: feat})
	req := DecoderRequest{Live: true, InputURL: u.String(), InputFormat: "mpegts", Format: nv12Fmt, InputVideo: &core.StreamInfo{Codec: "h264", Width: 1920, Height: 1080}}
	graph := liveHardwareGraph(qsvHW, feat, req, AccelQSV)
	decArgs := strings.Join(mQSV.continuousDecoderArgs(req, u, graph, "tcp://127.0.0.1:19001", "tcp://127.0.0.1:19002"), " ")
	if !strings.Contains(decArgs, "hwdownload,format=nv12") || !strings.Contains(decArgs, "-pix_fmt nv12 -c:v rawvideo") {
		t.Fatalf("NV12 live QSV decoder args wrong: %s", decArgs)
	}
	if strings.Contains(decArgs, "yuv420p") {
		t.Fatalf("NV12 live QSV decoder args must not convert to yuv420p: %s", decArgs)
	}

	// Encoder args across all backends with NV12 and I420, unscaled and scaled.
	s0, err := newRawSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer s0.close()
	s1, err := newRawSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer s1.close()
	socks := []*rawSocket{s0, s1}

	cases := []struct {
		name      string
		accel     core.HWAccel
		source    RawFormat
		maxHeight int
		wantVF    []string
		forbidVF  []string
		wantPix   string // empty means no -pix_fmt flag
	}{
		{
			name:     "qsv nv12 unscaled skips format=nv12",
			accel:    core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}},
			source:   nv12Fmt,
			wantVF:   []string{"setsar=1,fps=30/1"},
			forbidVF: []string{"format=nv12", "format=yuv420p", "scale="},
			wantPix:  "nv12",
		},
		{
			name:      "qsv nv12 scaled keeps format=nv12",
			accel:     core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}},
			source:    nv12Fmt,
			maxHeight: 720,
			wantVF:    []string{"scale=1280:720,setsar=1,format=nv12,fps=30/1"},
			wantPix:   "nv12",
		},
		{
			name:    "qsv yuv420p unscaled converts to nv12",
			accel:   core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}},
			source:  i420Fmt,
			wantVF:  []string{"setsar=1,format=nv12,fps=30/1"},
			wantPix: "nv12",
		},
		{
			name:     "videotoolbox nv12 unscaled skips format=nv12",
			accel:    core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}},
			source:   nv12Fmt,
			wantVF:   []string{"setsar=1,fps=30/1"},
			forbidVF: []string{"format=nv12", "format=yuv420p"},
			wantPix:  "nv12",
		},
		{
			name:     "nvenc nv12 unscaled skips format=nv12",
			accel:    core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}},
			source:   nv12Fmt,
			wantVF:   []string{"setsar=1,fps=30/1"},
			forbidVF: []string{"format=nv12", "format=yuv420p"},
			wantPix:  "nv12",
		},
		{
			name:     "vaapi nv12 unscaled skips format=nv12 before hwupload",
			accel:    core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}},
			source:   nv12Fmt,
			wantVF:   []string{"setsar=1,fps=30/1,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709,hwupload"},
			forbidVF: []string{"format=nv12", "format=yuv420p"},
			wantPix:  "",
		},
		{
			name:      "vaapi nv12 scaled keeps format=nv12 before hwupload",
			accel:     core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}},
			source:    nv12Fmt,
			maxHeight: 720,
			wantVF:    []string{"scale=1280:720", "format=nv12,hwupload"},
			wantPix:   "",
		},
		{
			name:    "cpu fallback on nv12 source converts to yuv420p",
			accel:   core.HWAccel{Name: AccelNone},
			source:  nv12Fmt,
			wantVF:  []string{"setsar=1,format=yuv420p,fps=30/1"},
			wantPix: "yuv420p",
		},
		{
			name:    "amf keeps yuv420p",
			accel:   core.HWAccel{Name: AccelAMF, Encoders: []string{"h264_amf"}},
			source:  i420Fmt,
			wantVF:  []string{"setsar=1,format=yuv420p,fps=30/1"},
			wantPix: "yuv420p",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := (&Manager{}).setTestState(hardwareState{hw: tc.accel, feat: feat})
			args := m.continuousEncodeArgsAt(EncoderRequest{
				Source:          tc.source,
				Decision:        core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: tc.maxHeight, BitrateKbps: 6000},
				SegmentDuration: 2 * time.Second,
				LiveSource:      true,
			}, socks, "http://127.0.0.1:9999/seg", 0, 0, tc.accel)
			vfIdx := slices.Index(args, "-vf")
			if vfIdx < 0 || vfIdx+1 >= len(args) {
				t.Fatalf("missing -vf in %v", args)
			}
			vf := args[vfIdx+1]
			for _, w := range tc.wantVF {
				if !strings.Contains(vf, w) {
					t.Errorf("vf missing %q: %s", w, vf)
				}
			}
			for _, bad := range tc.forbidVF {
				if strings.Contains(vf, bad) {
					t.Errorf("vf must not contain %q: %s", bad, vf)
				}
			}
			pixIdx := slices.Index(args, "-pix_fmt")
			if tc.wantPix == "" {
				if pixIdx >= 0 {
					t.Errorf("expected no -pix_fmt, got %v", args[pixIdx:pixIdx+2])
				}
			} else {
				if pixIdx < 0 || pixIdx+1 >= len(args) || args[pixIdx+1] != tc.wantPix {
					t.Errorf("expected -pix_fmt %s, got args=%v", tc.wantPix, args)
				}
			}
		})
	}
}

func TestContinuousShowinfoSkippedFromStderrRing(t *testing.T) {
	fr := &stderrEmittingRunner{
		fakeRunner: newFakeRunner(),
		lines: func() []string {
			out := []string{"real decoder warning before showinfo"}
			for i := 0; i < 40; i++ {
				out = append(out, "[Parsed_showinfo_4 @ 0x1] n:   0 pts:      0 pts_time:0.033333 fmt:nv12 s:1920x1080")
				out = append(out, "[Parsed_ashowinfo_0 @ 0x2] n:0 pts:0 pts_time:0.000000")
			}
			return out
		}(),
	}
	m := newTestManager(t, fr.fakeRunner, config.Transcode{}, WithoutHWDetection(), WithRunner(fr))
	var observedShowinfo, observedAshowinfo int
	p, err := m.startContinuous(t.Context(), []string{"-i", "http://127.0.0.1/live.ts"}, "", false, nil, nil, nil, func(line string) {
		if strings.Contains(line, "Parsed_showinfo") {
			observedShowinfo++
		}
		if strings.Contains(line, "Parsed_ashowinfo") {
			observedAshowinfo++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-p.done
	if observedShowinfo != 40 || observedAshowinfo != 40 {
		t.Fatalf("observers missed showinfo lines: video=%d audio=%d", observedShowinfo, observedAshowinfo)
	}
	gotStderr := p.stderr.String()
	if !strings.Contains(gotStderr, "real decoder warning before showinfo") {
		t.Fatalf("real stderr line was evicted or missing: %q", gotStderr)
	}
	if strings.Contains(gotStderr, "Parsed_showinfo") || strings.Contains(gotStderr, "Parsed_ashowinfo") {
		t.Fatalf("showinfo lines should not enter stderr tail buffer: %q", gotStderr)
	}
}

type stderrEmittingRunner struct {
	*fakeRunner
	lines []string
}

func (r *stderrEmittingRunner) Start(cmd Command) (Process, error) {
	p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	go func() {
		if cmd.Stderr != nil {
			for _, line := range r.lines {
				_, _ = io.WriteString(cmd.Stderr, line+"\n")
			}
		}
		close(p.done)
	}()
	return p, nil
}

func TestContinuousNV12RealFFmpegRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("real ffmpeg NV12 roundtrip")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	dir := t.TempDir()
	input := filepath.Join(dir, "input.ts")
	// Solid blue frame so U and V chroma values are distinct (U high, V low),
	// proving NV12 FourCC and plane ordering survive decode -> encode -> decode.
	if out, e := mediaproc.CommandContext(ctx, 30*time.Second, ff,
		"-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=blue:size=320x180:rate=30",
		"-f", "lavfi", "-i", "sine=f=440:r=48000",
		"-t", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30",
		"-c:a", "aac", "-ac", "2",
		"-f", "mpegts", input,
	).CombinedOutput(); e != nil {
		t.Fatalf("fixture: %v %s", e, out)
	}

	runMode := func(t *testing.T, name string, m *Manager) {
		t.Helper()
		nv12Fmt := RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
		dec, err := m.StartDecoder(ctx, DecoderRequest{
			SessionID: "nv12-dec-" + name,
			InputURL:  input,
			Format:    nv12Fmt,
			Live:      true,
			PoolVideo: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer dec.Close()

		enc, err := m.StartEncoder(ctx, EncoderRequest{
			SessionID:       "nv12-enc-" + name,
			Source:          nv12Fmt,
			Decision:        core.Decision{VideoCodec: "h264", AudioCodec: "aac", BitrateKbps: 1500, Container: "mpegts"},
			SegmentDuration: time.Second,
			LiveSource:      true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer enc.Close()

		ptsCount := 0
		for i := 0; i < 45; i++ {
			frame, fErr := dec.Next(ctx)
			if fErr != nil {
				t.Fatalf("dec.Next(%d): %v", i, fErr)
			}
			if frame.SourcePTSValid {
				ptsCount++
			}
			if i == 0 {
				uvOff := nv12Fmt.Width * nv12Fmt.Height
				uSample := frame.Video[uvOff]
				vSample := frame.Video[uvOff+1]
				if uSample < 200 || vSample > 130 {
					frame.ReleaseVideo()
					t.Fatalf("expected NV12 interleaved blue chroma (U>=200, V<=130), got U=%d V=%d", uSample, vSample)
				}
			}
			if wErr := enc.Write(ctx, frame); wErr != nil {
				frame.ReleaseVideo()
				t.Fatalf("enc.Write(%d): %v", i, wErr)
			}
			frame.ReleaseVideo()
		}
		if ptsCount == 0 {
			t.Fatal("expected SourcePTSValid frames from showinfo observer")
		}

		seg, err := enc.Segments().Wait(ctx, -1)
		if err != nil {
			t.Fatalf("wait for first encoded segment: %v", err)
		}
		if seg.Seq != 0 || seg.Duration <= 0 {
			t.Fatalf("unexpected segment: %+v", seg)
		}

		// Fetch segment 0, decode 1 frame back to raw nv12, and confirm blue survived intact.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/0.ts", nil)
		enc.Segments().ServeTS(rec, req, seg.Seq)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("ServeTS status=%d len=%d", rec.Code, rec.Body.Len())
		}
		segPath := filepath.Join(dir, "out-"+name+".ts")
		if err := os.WriteFile(segPath, rec.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		rawOut, err := mediaproc.CommandContext(ctx, 15*time.Second, ff,
			"-v", "error", "-i", segPath, "-frames:v", "1", "-pix_fmt", "nv12", "-f", "rawvideo", "pipe:1",
		).Output()
		if err != nil {
			t.Fatalf("decode output segment: %v", err)
		}
		wantLen := nv12Fmt.Width * nv12Fmt.Height * 3 / 2
		if len(rawOut) < wantLen {
			t.Fatalf("decoded raw frame too short: got %d, want %d", len(rawOut), wantLen)
		}
		uvOff := nv12Fmt.Width * nv12Fmt.Height
		outY := rawOut[uvOff/2]
		outU := rawOut[uvOff+nv12Fmt.Width/2]
		outV := rawOut[uvOff+nv12Fmt.Width/2+1]
		if outY > 70 || outU < 200 || outV > 130 {
			t.Fatalf("encoded segment color corrupted (expected blue Y<=70 U>=200 V<=130): Y=%d U=%d V=%d", outY, outU, outV)
		}
	}

	t.Run("cpu_fallback", func(t *testing.T) {
		m, err := New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: filepath.Join(dir, "cpu"), HWAccel: "none"}, slog.New(slog.NewTextHandler(io.Discard, nil)), WithoutHWDetection())
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		runMode(t, "cpu", m)
	})

	t.Run("hardware_auto", func(t *testing.T) {
		m, err := New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: filepath.Join(dir, "hw"), HWAccel: "auto"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		hw := m.HWAccel()
		if hw.Name == "" || hw.Name == AccelNone {
			t.Skip("no hardware accelerator available on this host")
		}
		t.Logf("exercising NV12 bridge on hardware accel=%s encoders=%v", hw.Name, hw.Encoders)
		runMode(t, hw.Name, m)
	})
}
