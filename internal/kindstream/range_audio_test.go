package kindstream

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func flacStartupFixture() []byte {
	data := testData(2 << 20)
	clear(data[:42])
	copy(data, "fLaC")
	data[4], data[7] = 0x80, 34
	binary.BigEndian.PutUint16(data[8:10], 4096)
	binary.BigEndian.PutUint16(data[10:12], 4096)
	const rate, channels, depth = 96000, 2, 24
	const samples = rate*30 + rate/4
	binary.BigEndian.PutUint64(data[18:26], rate<<44|(channels-1)<<41|(depth-1)<<36|samples)
	return data
}

func TestVerifiedFLACFacts(t *testing.T) {
	data := flacStartupFixture()
	size := int64(len(data))
	want := core.PlayableSource{MIME: "audio/flac", Size: size, DurationSec: 30}
	if info := verifiedFLAC(want, data[:probeHeadBytes], size); info == nil ||
		info.Duration != 30*time.Second+250*time.Millisecond || info.BitrateKbps != 555 ||
		info.Streams[0].SampleRate != 96000 || info.Streams[0].Channels != 2 || info.Streams[0].BitDepth != 24 {
		t.Fatalf("unexpected FLAC facts: %+v", info)
	}

	explicit := want
	explicit.MIME = "application/octet-stream"
	explicit.MediaFacts = &core.PlayableAudioFacts{
		Container: "flac", Codec: "flac", BitrateKbps: 555, SampleRate: 96000, BitDepth: 24, Channels: 2,
	}
	if info := verifiedFLAC(explicit, data[:probeHeadBytes], size); info == nil {
		t.Fatal("explicit container and codec should work without FLAC MIME")
	}

	for _, tt := range []struct {
		name   string
		change func(*core.PlayableSource, []byte)
	}{
		{"missing format", func(src *core.PlayableSource, _ []byte) { src.MIME = "" }},
		{"missing duration", func(src *core.PlayableSource, _ []byte) { src.DurationSec = 0 }},
		{"wrong duration", func(src *core.PlayableSource, _ []byte) { src.DurationSec = 40 }},
		{"missing size", func(src *core.PlayableSource, _ []byte) { src.Size = 0 }},
		{"wrong size", func(src *core.PlayableSource, _ []byte) { src.Size++ }},
		{"approximate size", func(src *core.PlayableSource, _ []byte) { src.SizeApproximate = true }},
		{"wrong codec", func(src *core.PlayableSource, _ []byte) { src.MediaFacts = &core.PlayableAudioFacts{Codec: "opus"} }},
		{"wrong container", func(src *core.PlayableSource, _ []byte) { src.MediaFacts = &core.PlayableAudioFacts{Container: "ogg"} }},
		{"wrong rate", func(src *core.PlayableSource, _ []byte) { src.MediaFacts = &core.PlayableAudioFacts{SampleRate: 48000} }},
		{"wrong depth", func(src *core.PlayableSource, _ []byte) { src.MediaFacts = &core.PlayableAudioFacts{BitDepth: 16} }},
		{"wrong channels", func(src *core.PlayableSource, _ []byte) { src.MediaFacts = &core.PlayableAudioFacts{Channels: 1} }},
		{"wrong bitrate", func(src *core.PlayableSource, _ []byte) { src.MediaFacts = &core.PlayableAudioFacts{BitrateKbps: 310} }},
		{"contradictory MIME", func(src *core.PlayableSource, _ []byte) {
			src.MIME = "audio/mpeg"
			src.MediaFacts = explicit.MediaFacts
		}},
		{"invalid block size", func(_ *core.PlayableSource, b []byte) { clear(b[8:10]) }},
		{"wrong magic", func(_ *core.PlayableSource, b []byte) { b[0] = 0 }},
		{"zero sample count", func(_ *core.PlayableSource, b []byte) { clear(b[22:26]); b[21] &= 0xf0 }},
		{"cue sheet", func(_ *core.PlayableSource, b []byte) { b[4] = 0; b[42] = 0x85 }},
		{"metadata chain outside prefix", func(_ *core.PlayableSource, b []byte) {
			b[4], b[42], b[44], b[45] = 0, 1, 4, 0
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src, head := want, bytes.Clone(data[:probeHeadBytes])
			tt.change(&src, head)
			if info := verifiedFLAC(src, head, size); info != nil {
				t.Fatalf("expected normal probe, got %+v", info)
			}
		})
	}
}

func TestRangeAudioStartsWindowBeforeFirstRead(t *testing.T) {
	data := flacStartupFixture()
	for _, failPrime := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed prime=%t", failPrime), func(t *testing.T) {
			started := make(chan struct{})
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				n := calls.Add(1)
				if n == 2 {
					defer close(started)
					if failPrime {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
				}
				http.ServeContent(w, req, "song.flac", time.Time{}, bytes.NewReader(data))
			}))
			t.Cleanup(server.Close)
			ctx := core.WithSourceDecision(t.Context(), core.SourceDecision{Options: core.DecideOptions{DirectPlay: true}})
			source, err := Open(ctx, core.PlayableSource{
				Pattern: PatternRange, URL: server.URL + "/song.flac", MIME: "audio/flac",
				Size: int64(len(data)), DurationSec: 30,
			}, Deps{HTTP: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = source.Close() })
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("opening window did not start before the first consumer read")
			}
			if got := VerifiedPluginAudio(source); got == nil {
				t.Fatal("verified facts lost at range open")
			}
			buf := make([]byte, 64<<10)
			if _, err := source.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, data[:len(buf)]) {
				t.Fatalf("first read failed: %v", err)
			}
			want := int32(2)
			if failPrime {
				want++
			}
			if got := calls.Load(); got != want {
				t.Fatalf("HTTP opens = %d, want %d", got, want)
			}
			off := int64(WindowedReadAheadMin + 123)
			if _, err := source.ReadAt(buf, off); err != nil || !bytes.Equal(buf, data[off:off+int64(len(buf))]) {
				t.Fatalf("seek failed: %v", err)
			}
		})
	}
}
