package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const noOpenCLDeviceStderr = "[OpenCL] Failed to get number of OpenCL platforms: -1001. Device creation failed: -19. Failed to set value 'opencl=ocl' for option 'init_hw_device'"

func TestOpenCLBitmapToneMapDeviceFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		probeFails bool
		wantStarts int
	}{
		{name: "listed but unavailable", probeFails: true, wantStarts: 1},
		{name: "device disappears after probe", wantStarts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.hwaccels += "opencl\n"
			fr.filters += " .. tonemap_opencl V->V OpenCL tone mapping\n .. format V->V Pixel format\n .. hwupload V->V Upload\n .. hwdownload V->V Download\n"
			// Keep QSV as the only available hardware encoder.
			fr.failEncode = map[string]bool{"h264_videotoolbox": true}
			var probes atomic.Int32
			fr.runFunc = func(_ context.Context, cmd Command) error {
				if argValue(cmd.Args, "-init_hw_device") != openCLDevice {
					return errUnhandled
				}
				probes.Add(1)
				if tc.probeFails {
					_, _ = io.WriteString(cmd.Stderr, noOpenCLDeviceStderr)
					return errors.New("exit status 1")
				}
				return nil
			}
			fr.failStart = func(args []string) (string, bool) {
				return noOpenCLDeviceStderr, argValue(args, "-init_hw_device") == openCLDevice
			}
			failures := make(chan error, 1)
			m := newTestManager(t, fr, config.Transcode{HWAccel: AccelQSV},
				WithInputFailureHandler(func(_, _ string, _ time.Duration, err error) {
					select {
					case failures <- err:
					default:
					}
				}))
			st := m.hardware()
			if st.hw.Name != AccelQSV || !st.feat.listsOpenCLToneMap() {
				t.Fatalf("fixture did not detect QSV with OpenCL listed: %s", st.hw.Name)
			}
			if got := probes.Load(); got != 0 {
				t.Fatalf("OpenCL probes at startup = %d, want 0", got)
			}

			req := transcodeRequest(t, "opencl-bitmap")
			req.Info = mustParse(t, "mkv_hevc_hdr10.json")
			for i := range req.Info.Streams {
				if req.Info.Streams[i].Index == 4 {
					req.Info.Streams[i].Codec = "hdmv_pgs_subtitle"
				}
			}
			req.Decision = core.Decision{
				Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264",
				MaxHeight: 720, AudioStream: 1, AudioCopy: true, SubtitleStream: 4, BurnSubtitles: true, ToneMap: true,
			}
			s := startSession(t, m, req)
			if r := get(t, s, 0); r.Code != http.StatusOK {
				t.Fatalf("segment 0: %d %s", r.Code, r.Body.String())
			}
			if got := probes.Load(); got != 1 {
				t.Errorf("OpenCL probes = %d, want 1", got)
			}
			if got := fr.startCount(); got != tc.wantStarts {
				t.Fatalf("encoder starts = %d, want %d", got, tc.wantStarts)
			}
			last := fr.lastStart()
			mustContain(t, last, "zscale=t=linear", "overlay=eof_action=pass", req.InputURL)
			mustNotContain(t, last, "tonemap_opencl", openCLDevice, "libplacebo=")
			if !tc.probeFails {
				fr.mu.Lock()
				first := fr.starts[0]
				fr.mu.Unlock()
				mustContain(t, first, openCLDevice, "tonemap_opencl=", req.InputURL)
			}
			s.mu.Lock()
			failed := s.inputFailed || len(s.failedInputs) > 0 || s.totalFailures != 0
			s.mu.Unlock()
			if failed {
				t.Fatal("host device error counted as a source failure")
			}
			select {
			case err := <-failures:
				t.Fatalf("device failure reached release recovery: %v", err)
			default:
			}
		})
	}
}
