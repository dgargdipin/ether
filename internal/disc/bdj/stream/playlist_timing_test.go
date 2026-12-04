package stream

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"
	"time"
)

const (
	testTimescale  = 12288
	testFrameTicks = 512 // 24 fps at a 12288 Hz video timescale
)

func mp4TestBox(typ string, payload ...[]byte) []byte {
	size := 8
	for _, p := range payload {
		size += len(p)
	}
	out := make([]byte, 8, size)
	binary.BigEndian.PutUint32(out[0:4], uint32(size))
	copy(out[4:8], typ)
	for _, p := range payload {
		out = append(out, p...)
	}
	return out
}

func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

// testInit builds ftyp+moov with one video track (ID 1) at testTimescale.
func testInit() []byte {
	tkhd := append([]byte{0, 0, 0, 7}, make([]byte, 8)...) // version 0, creation/modification
	tkhd = append(tkhd, be32(1)...)                        // track_ID
	tkhd = append(tkhd, make([]byte, 64)...)
	mdhd := append([]byte{0, 0, 0, 0}, make([]byte, 8)...)
	mdhd = append(mdhd, be32(testTimescale)...)
	mdhd = append(mdhd, make([]byte, 8)...)
	hdlr := append([]byte{0, 0, 0, 0, 0, 0, 0, 0}, []byte("vide")...)
	hdlr = append(hdlr, make([]byte, 13)...)
	trak := mp4TestBox("trak", mp4TestBox("tkhd", tkhd), mp4TestBox("mdia", mp4TestBox("mdhd", mdhd), mp4TestBox("hdlr", hdlr)))
	trex := append([]byte{0, 0, 0, 0}, be32(1)...)
	trex = append(trex, be32(1)...)
	trex = append(trex, make([]byte, 12)...)
	return append(mp4TestBox("ftyp", []byte("iso5\x00\x00\x02\x00iso6mp41")),
		mp4TestBox("moov", trak, mp4TestBox("mvex", mp4TestBox("trex", trex)))...)
}

// testFragment builds a moof+mdat video fragment shaped like FFmpeg's
// frag_keyframe output: tfdt version 1 and a trun with data offset,
// first-sample flags and per-sample durations and sizes.
func testFragment(baseTicks uint64, durations ...uint32) []byte {
	tfhd := append([]byte{0, 0x02, 0, 0x08}, be32(1)...) // default-base-is-moof, default duration
	tfhd = append(tfhd, be32(testFrameTicks)...)
	tfdt := binary.BigEndian.AppendUint64([]byte{1, 0, 0, 0}, baseTicks)
	trun := append([]byte{0, 0, 0x03, 0x05}, be32(uint32(len(durations)))...)
	trun = append(trun, be32(0)...)          // data offset
	trun = append(trun, be32(0x02000000)...) // first sample: sync
	for _, d := range durations {
		trun = append(trun, be32(d)...)
		trun = append(trun, be32(4)...)
	}
	moof := mp4TestBox("moof", mp4TestBox("mfhd", make([]byte, 8)),
		mp4TestBox("traf", mp4TestBox("tfhd", tfhd), mp4TestBox("tfdt", tfdt), mp4TestBox("trun", trun)))
	return append(moof, mp4TestBox("mdat", make([]byte, 4*len(durations)))...)
}

func fragmentDuration(durations ...uint32) time.Duration {
	var ticks uint64
	for _, d := range durations {
		ticks += uint64(d)
	}
	return time.Duration(float64(ticks) / testTimescale * float64(time.Second))
}

type playlistTiming struct {
	targetDuration, holdBack, partTarget, partHoldBack string
}

// TestLiveHLSTimingFixedAcrossEncoderRestart drives the buffer through an
// encoder restart whose first fragment carries the stretched first sample
// FFmpeg writes when the new run's video starts after its audio (Zootopia 2:
// a 0.431s part against a 0.250s PART-TARGET). AVPlayer fails with -12642
// when PART-HOLD-BACK moves between reloads, so all four values must stay
// put while every part and segment stays within its target.
func TestLiveHLSTimingFixedAcrossEncoderRestart(t *testing.T) {
	buf := newLiveHLSBuffer(250*time.Millisecond, 2, 12)
	defer buf.Close()
	srv := httptest.NewServer(buf)
	defer srv.Close()

	cadence := []uint32{testFrameTicks, testFrameTicks, testFrameTicks, testFrameTicks, testFrameTicks, testFrameTicks}
	var want playlistTiming
	reloads := 0
	reload := func() string {
		t.Helper()
		resp, err := http.Get(srv.URL + "/index.m3u8")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("playlist status %d: %s", resp.StatusCode, body)
		}
		playlist := string(body)
		field := func(re string) string {
			t.Helper()
			m := regexp.MustCompile(re).FindStringSubmatch(playlist)
			if m == nil {
				t.Fatalf("playlist lacks %s:\n%s", re, playlist)
			}
			return m[1]
		}
		got := playlistTiming{
			targetDuration: field(`(?m)^#EXT-X-TARGETDURATION:(\d+)$`),
			holdBack:       field(`,HOLD-BACK=([0-9.]+)`),
			partTarget:     field(`(?m)^#EXT-X-PART-INF:PART-TARGET=([0-9.]+)$`),
			partHoldBack:   field(`PART-HOLD-BACK=([0-9.]+)`),
		}
		if reloads == 0 {
			want = got
		} else if got != want {
			t.Fatalf("reload %d changed playlist timing from %+v to %+v:\n%s", reloads, want, got, playlist)
		}
		reloads++

		num := func(s string) float64 {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		target, partTarget := num(got.targetDuration), num(got.partTarget)
		if num(got.holdBack) < 3*target {
			t.Fatalf("HOLD-BACK %s < 3 x TARGETDURATION %s", got.holdBack, got.targetDuration)
		}
		if num(got.partHoldBack) < 3*partTarget-0.0005 {
			t.Fatalf("PART-HOLD-BACK %s < 3 x PART-TARGET %s", got.partHoldBack, got.partTarget)
		}
		for _, m := range regexp.MustCompile(`(?m)^#EXT-X-PART:DURATION=([0-9.]+)`).FindAllStringSubmatch(playlist, -1) {
			if d := num(m[1]); d > partTarget+0.0005 {
				t.Fatalf("part duration %.3f exceeds PART-TARGET %.3f:\n%s", d, partTarget, playlist)
			}
		}
		for _, m := range regexp.MustCompile(`(?m)^#EXTINF:([0-9.]+),$`).FindAllStringSubmatch(playlist, -1) {
			if d := num(m[1]); math.Round(d) > target {
				t.Fatalf("segment duration %.3f exceeds TARGETDURATION %.0f:\n%s", d, target, playlist)
			}
		}
		return playlist
	}

	now := time.Now()
	buf.SetInit(testInit())
	var base uint64
	for range 12 { // three TARGETDURATIONs of media before the first playlist
		buf.PublishFragment(testFragment(base, cadence...), fragmentDuration(cadence...), now)
		base += 6 * testFrameTicks
	}
	reload()
	if want.partTarget != "0.250" || want.partHoldBack != "0.750" || want.targetDuration != "1" || want.holdBack != "3.000" {
		t.Fatalf("initial timing = %+v, want PART-TARGET 0.250, PART-HOLD-BACK 0.750, TARGETDURATION 1, HOLD-BACK 3.000", want)
	}

	// Encoder restart: a new init and a first fragment whose sample one is
	// stretched by a 0.181s start gap.
	const gap = 2222
	buf.SetInit(testInit())
	reload()
	stretched := append([]uint32{testFrameTicks + gap}, cadence[1:]...)
	if d := fragmentDuration(stretched...); d < 430*time.Millisecond {
		t.Fatalf("fixture first part %v, want the oversize 0.43s part", d)
	}
	msn, part, _ := buf.PublishFragment(testFragment(0, stretched...), fragmentDuration(stretched...), now)
	reload()
	for i := range 9 {
		buf.PublishFragment(testFragment(gap+uint64(i+1)*6*testFrameTicks, cadence...), fragmentDuration(cadence...), now)
		reload()
	}

	// The published first part presents its first frame at the real start
	// (tfdt moved forward by the gap) with the stream's normal frame cadence.
	buf.mu.Lock()
	var first hlsPart
	for _, seg := range buf.segments {
		if seg.MSN == msn {
			first = seg.Parts[part]
		}
	}
	buf.mu.Unlock()
	if first.Data == nil {
		t.Fatalf("restart part %d-%d left the window", msn, part)
	}
	if first.Duration != 250*time.Millisecond {
		t.Fatalf("restart part duration = %v, want 250ms", first.Duration)
	}
	init := testInit()
	moov, _ := findChildBox(init, "moov")
	meta := parseMoovMeta(init[moov.start+moov.hdr : moov.end])
	moof, _ := findChildBox(first.Data, "moof")
	if frames, dur := parseMoofVideo(first.Data[moof.start+moof.hdr:moof.end], meta); frames != 6 || dur != 250*time.Millisecond {
		t.Fatalf("restart fragment media = %d frames / %v, want 6 / 250ms", frames, dur)
	}
	tfdt := bytes.Index(first.Data, []byte("tfdt\x01\x00\x00\x00")) + 8
	if tfdt < 8 || binary.BigEndian.Uint64(first.Data[tfdt:tfdt+8]) != gap {
		t.Fatalf("restart fragment tfdt not moved forward by the %d tick gap", gap)
	}
	if reloads < 10 {
		t.Fatalf("only %d reloads", reloads)
	}
}
