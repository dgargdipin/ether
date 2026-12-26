package transcode

import (
	"context"
	"errors"
)

// OnAirEncoderOptions shares the confirmed encoder and rate-control builder with
// playback. Inputs are software RGBA frames; VAAPI requires an explicit upload.
func (m *Manager) OnAirEncoderOptions(w, h int) (input, video []string) {
	st := m.hardware()
	enc, hw := videoEncoder("h264", st.hw, st.feat)
	if !hw {
		return nil, nil
	}
	return m.onAirOptionsFor(st, enc, w, h)
}
func (m *Manager) onAirOptionsFor(st *hardwareState, enc string, w, h int) ([]string, []string) {
	s := runSpec{Accel: st.hw, Features: st.feat}
	s.Decision.VideoCodec = "h264"
	s.Rate.TargetKbps = 4000
	args := planEncodeArgs(s, picturePlan{w: w, h: h}, enc, "h264", enc == "h264_vaapi")
	var input []string
	if enc == "h264_qsv" && st.hw.Device != "" {
		input = []string{"-qsv_device", st.hw.Device}
	}
	if enc == "h264_vaapi" {
		input = []string{"-vaapi_device", st.hw.Device}
		args = append(args, "-vf", "format=nv12,hwupload")
	}
	return input, args
}

// ReserveOnAirEncoder holds the same device budget as playback while a
// background master render owns FFmpeg. A nil release requests software. brief
// says that the render is over in a moment, so that a 4K channel waits for it.
func (m *Manager) ReserveOnAirEncoder(ctx context.Context, w, h int, input, video []string, brief bool) (func(error), error) {
	r, ok := m.runner.(hardwareRunner)
	if !ok {
		return nil, nil
	}
	cmd := Command{Args: append(append([]string(nil), input...), video...), hardwareLoad: hardwareLoad{width: w, height: h}, hardwareDevice: m.hardware().hw.Device, hardwareBrief: brief}
	res, err := r.gate.acquire(ctx, cmd, m.log)
	if errors.Is(err, errHardwareCapacity) && m.hasHardwareFallbackCPU() {
		m.log.Info("Rendering the channel clip on the CPU while the graphics processor is busy")
		return nil, nil
	}
	if err != nil || res == nil {
		return nil, err
	}
	return func(err error) {
		if err != nil && ctx.Err() != context.Canceled {
			res.coolDown()
		}
		res.release()
	}, nil
}
