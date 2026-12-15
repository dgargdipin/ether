package splicecheck

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
)

func joinedAudio(ctx context.Context, segs []Segment, o Options, dir string) ([]float32, int, error) {
	f, err := os.CreateTemp(dir, "pcm-joined-*")
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	for i, s := range segs {
		if i == 0 && s.InitPath != "" {
			b, e := os.ReadFile(s.InitPath)
			if e != nil {
				return nil, 0, e
			}
			if _, e = f.Write(b); e != nil {
				return nil, 0, e
			}
		}
		b, e := os.ReadFile(s.Path)
		if e != nil {
			return nil, 0, e
		}
		if _, e = f.Write(b); e != nil {
			return nil, 0, e
		}
	}
	if err = f.Close(); err != nil {
		return nil, 0, err
	}
	b, err := invoke(ctx, o.FFprobe, "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=sample_rate", "-of", "json", f.Name())
	if err != nil {
		return nil, 0, err
	}
	var probe struct {
		Streams []struct {
			Rate string `json:"sample_rate"`
		}
	}
	if err = json.Unmarshal(b, &probe); err != nil || len(probe.Streams) == 0 {
		return nil, 0, fmt.Errorf("PCM sample rate unavailable")
	}
	rate, err := number(probe.Streams[0].Rate)
	if err != nil {
		return nil, 0, err
	}
	// Use the same explicit stereo projection for both streams. No async
	// resampling, timestamp rebasing, lag fitting or silence insertion is allowed.
	b, err = invoke(ctx, o.FFmpeg, "-v", "error", "-xerror", "-i", f.Name(), "-map", "0:a:0", "-ac", "2", "-f", "f32le", "pipe:1")
	if err != nil {
		return nil, 0, err
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
		if math.IsNaN(float64(out[i])) || math.IsInf(float64(out[i]), 0) {
			return nil, 0, fmt.Errorf("non-finite decoded PCM sample")
		}
	}
	return out, int(rate), nil
}
func checkPCM(ctx context.Context, segs, refs []Segment, obs, reference []observation, o Options, dir string, r *Report) error {
	candidate, rate, err := joinedAudio(ctx, segs, o, dir)
	if err != nil {
		return err
	}
	ref, refRate, err := joinedAudio(ctx, refs, o, dir)
	if err != nil {
		return err
	}
	if rate != refRate || rate <= 0 || len(obs) != len(reference) {
		return fmt.Errorf("PCM reference clock mismatch")
	}
	r.AudioClockVsReference = compareAudioClock(segs, obs, reference, 0.5/float64(rate))
	verdict := Result{false, "no audio handoff measured"}
	for _, s := range segs {
		if s.Generation == 0 {
			r.PCMContinuous = Result{false, "audio handoff cannot be measured with unknown generations"}
			return nil
		}
	}
	fail := func(s string) { verdict = Result{false, s} }
	origin := reference[0].audioClock[0].pts
	for i := 1; i < len(segs); i++ {
		if segs[i].Generation == segs[i-1].Generation {
			continue
		}
		if len(r.PCMBoundaries) == 0 {
			verdict = Result{true, "zero missing/overlapping samples; SNR >=30dB; no boundary click"}
		}
		a := obs[i].audioClock[0].pts
		prev := obs[i-1].audioClock
		delta := int(math.Round((a - prev[len(prev)-1].end) * float64(rate)))
		m := PCMMeasurement{Index: segs[i].Index, MissingSamples: max(0, delta), OverlappingSamples: max(0, -delta)}
		if delta != 0 {
			fail(fmt.Sprintf("boundary %d missing %d overlapping %d samples", m.Index, m.MissingSamples, m.OverlappingSamples))
		}
		center := int(math.Round((a - origin) * float64(rate)))
		lo, hi := center-rate/10, center+rate/10
		if lo < 1 || hi*2 > len(candidate) || hi*2 > len(ref) {
			return fmt.Errorf("PCM boundary window unavailable at %d", m.Index)
		}
		var signal, noise float64
		for n := lo; n < hi; n++ {
			for ch := 0; ch < 2; ch++ {
				j := n*2 + ch
				x, y := float64(candidate[j]), float64(ref[j])
				signal += y * y
				noise += (x - y) * (x - y)
				m.ReferenceMaxStep = math.Max(m.ReferenceMaxStep, math.Abs(y-float64(ref[j-2])))
			}
		}
		m.SNRDB = 120
		if noise > 0 {
			m.SNRDB = 10 * math.Log10(math.Max(signal, 1e-30)/noise)
		}
		for ch := 0; ch < 2; ch++ {
			j := center*2 + ch
			m.BoundaryStep = math.Max(m.BoundaryStep, math.Abs(float64(candidate[j]-candidate[j-2])))
		}
		if m.SNRDB < 30 || m.BoundaryStep > m.ReferenceMaxStep {
			fail(fmt.Sprintf("boundary %d SNR %.3fdB step %.9f reference max %.9f", m.Index, m.SNRDB, m.BoundaryStep, m.ReferenceMaxStep))
		}
		r.PCMBoundaries = append(r.PCMBoundaries, m)
	}
	r.PCMContinuous = verdict
	return nil
}
