package transcode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

type recordedReservation struct {
	refuse map[int]bool
	log    *[]string
}

func (r recordedReservation) Replace(w ChannelWork) error {
	*r.log = append(*r.log, "reserve "+stepName(w.Height))
	if r.refuse[w.Height] {
		return ErrNoChannelCapacity
	}
	return nil
}

func stepName(height int) string {
	if height == 1080 {
		return "high"
	}
	return "low"
}

// Every failure of a picture change leaves the encoder on a step it holds a
// reservation for, or ends it.
func TestPictureChangeNeverRunsWithoutItsReservation(t *testing.T) {
	high := RetuneStep{BitrateKbps: 8000, Work: ChannelWork{Height: 1080, Kind: ChannelWorkOptional}}
	low := RetuneStep{BitrateKbps: 5000, Work: ChannelWork{Height: 720}}
	broken := errors.New("ffmpeg did not start")
	for _, tc := range []struct {
		name          string
		to, from      RetuneStep
		refuse, broke map[int]bool
		log           []string
		result        error
		ended         bool
	}{
		{"down", low, high, nil, nil, []string{"reserve low", "start low"}, nil, false},
		{"up refused", high, low, map[int]bool{1080: true}, nil, []string{"reserve high", "start low"}, ErrNoChannelCapacity, false},
		{"up does not start", high, low, nil, map[int]bool{1080: true}, []string{"reserve high", "start high", "reserve low", "start low"}, broken, false},
		{"down does not start and the old room is gone", low, high, map[int]bool{1080: true}, map[int]bool{720: true}, []string{"reserve low", "start low", "reserve high"}, broken, true},
		{"nothing starts", low, high, nil, map[int]bool{720: true, 1080: true}, []string{"reserve low", "start low", "reserve high", "start high"}, broken, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			r := &continuousRetune{to: tc.to, from: tc.from, done: make(chan RetuneResult, 1)}
			_, err := exchangeStep(r, 9, recordedReservation{tc.refuse, &log}, func(s RetuneStep) (int, error) {
				log = append(log, "start "+stepName(s.Work.Height))
				if tc.broke[s.Work.Height] {
					return 0, broken
				}
				return s.BitrateKbps, nil
			})
			got := <-r.done
			if !slices.Equal(log, tc.log) || !errors.Is(got.Err, tc.result) || (err != nil) != tc.ended || got.Err == nil && got.Seq != 9 {
				t.Fatalf("log=%q result=%+v err=%v", log, got, err)
			}
		})
	}
}

func TestRetuneRequestsAreAlwaysAnswered(t *testing.T) {
	e := &continuousEncoder{}
	first, second := e.Retune(RetuneStep{}, RetuneStep{}), e.Retune(RetuneStep{}, RetuneStep{})
	if got := <-first; !errors.Is(got.Err, ErrRetuneSuperseded) {
		t.Fatalf("replaced request: %+v", got)
	}
	e.retunes.end()
	if got := <-second; got.Err == nil {
		t.Fatal("a request outlived its encoder without an answer")
	}
	if got := <-e.Retune(RetuneStep{}, RetuneStep{}); got.Err == nil {
		t.Fatal("an ended encoder accepted a request")
	}
}

// A real encoder lowers its bitrate, and raises it again, without losing a
// segment, a picture or its slot, or changing size. Each run decodes alone with its own init section.
func TestContinuousRetuneRealFFmpeg(t *testing.T) {
	t.Run("finishes in time", func(t *testing.T) { retuneRealFFmpeg(t, false) })
	t.Run("too busy to finish", func(t *testing.T) {
		defer func(d time.Duration) { continuousDrain = d }(continuousDrain)
		continuousDrain = time.Nanosecond
		retuneRealFFmpeg(t, true)
	})
}

// An encoder cut off early goes on from its first missing segment. When the lower
// step has not finished one yet, the next change takes its place: both name the
// same segment, and viewers never see the lower step.
func retuneRealFFmpeg(t *testing.T, cutOff bool) {
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	format := RawFormat{Width: 640, Height: 360, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	high := RetuneStep{BitrateKbps: 1200}
	low := RetuneStep{BitrateKbps: 500, Faster: true}
	encoder, err := e.m.StartEncoder(ctx, EncoderRequest{Source: format, SegmentDuration: time.Second, DVRWindow: time.Minute, Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 360, BitrateKbps: high.BitrateKbps}})
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	enc := encoder.(*continuousEncoder)
	release, ok := enc.index.Retain()
	if !ok {
		t.Fatal("not retained")
	}
	defer release()
	frame := RawFrame{Video: make([]byte, format.Width*format.Height*3/2), PCM: make([]byte, 6400)}
	for i := range frame.Video {
		frame.Video[i] = 128
	}
	origin := time.Unix(1000, 0)
	tick := 0
	feed := func(ticks int) {
		t.Helper()
		for range ticks {
			for i := 0; i < format.Width*format.Height; i++ {
				frame.Video[i] = byte(16 + (i+tick)%200)
			}
			frame.OutputTime = origin.Add(format.FrameTime(int64(tick)))
			if err := encoder.Write(ctx, frame); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
			tick++
		}
	}
	feed(65)
	down := enc.Retune(low, high)
	feed(60)
	first := <-down
	up := enc.Retune(high, low)
	feed(60)
	second := <-up
	feed(70)
	if first.Err != nil || second.Err != nil || second.Seq < first.Seq || second.Seq == first.Seq && !cutOff {
		t.Fatalf("down=%+v up=%+v", first, second)
	}
	for last := int64(-1); last < second.Seq+1; {
		segment, err := enc.index.Wait(ctx, last)
		if err != nil {
			t.Fatalf("after %d: %v", last, err)
		}
		last = segment.Seq
	}
	segments := enc.index.Since(-1, 100)
	runs := map[uint64][]Segment{}
	var order []uint64
	for i, segment := range segments {
		if i > 0 && (segment.Seq != segments[i-1].Seq+1 || segment.Start.Sub(segments[i-1].Start.Add(segments[i-1].Duration)).Abs() > time.Microsecond) {
			t.Fatalf("a picture change broke the clock: %+v", segments)
		}
		if runs[segment.Generation] == nil {
			order = append(order, segment.Generation)
		}
		runs[segment.Generation] = append(runs[segment.Generation], segment)
	}
	starts, bandwidths := []int64{first.Seq, second.Seq}, []int{1_200_000, 500_000, 1_200_000}
	if second.Seq == first.Seq {
		starts, bandwidths = []int64{second.Seq}, []int{1_200_000, 1_200_000}
	}
	if len(order) != 1+len(starts) || runs[order[1]][0].Seq != starts[0] || runs[order[len(starts)]][0].Seq != second.Seq {
		t.Fatalf("runs: %+v, changes at %d and %d", segments, first.Seq, second.Seq)
	}
	for n, id := range order {
		f, ok := enc.index.Generation(id)
		if !ok || f.Height != 360 || f.Bandwidth != bandwidths[n] || !f.Start.Equal(runs[id][0].Start) {
			t.Fatalf("run %d: %+v", n, f)
		}
		w := httptest.NewRecorder()
		enc.index.ServeGenerationInit(w, httptest.NewRequest(http.MethodGet, "/", nil), id)
		media := w.Body.Bytes()
		tracks, err := ParseDASHInit(media)
		if err != nil {
			t.Fatal(err)
		}
		for i, segment := range runs[id] {
			body, ok := enc.store.read(enc.index.mp4(segment.Seq))
			if !ok {
				t.Fatal("missing fragment")
			}
			for _, track := range tracks {
				if start, _, ok := FMP4TrackSpan(body, track.ID, track.DefaultDuration, track.EditShift); ok && track.Kind == "video" {
					at := time.Duration(start) * time.Second / time.Duration(track.Timescale)
					nominal := f.MediaStart + segment.Start.Sub(f.Start)
					slack := 2 * time.Millisecond
					if n == 0 {
						slack = 25 * time.Millisecond // the opening run declares zero; AAC priming moves it one frame
					}
					if (at - nominal).Abs() > slack {
						t.Fatalf("run %d segment %d starts at %s, the manifest says %s", n, i, at, nominal)
					}
				}
			}
			media = append(media, body...)
		}
		path := filepath.Join(t.TempDir(), "run.mp4")
		if err := os.WriteFile(path, media, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := mediaproc.CommandContext(ctx, time.Minute, e.ffmpeg, "-v", "error", "-xerror", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil {
			t.Fatalf("run %d does not decode: %v %s", n, err, out)
		}
	}
	e.m.mu.Lock()
	slots := e.m.downloadEncodes
	e.m.mu.Unlock()
	if slots != 1 {
		t.Fatalf("one encoder held %d slots", slots)
	}
}
