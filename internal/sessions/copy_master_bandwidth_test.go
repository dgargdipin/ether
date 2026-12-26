package sessions

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type copyLadderSession struct {
	fakeMediaSession
	base int
}

func (s *copyLadderSession) Rungs() []core.HLSRung {
	return []core.HLSRung{{ID: "base", VideoCopy: true, Bandwidth: s.base}}
}
func (s *copyLadderSession) ServeRungPlaylist(http.ResponseWriter, *http.Request, string)     {}
func (s *copyLadderSession) ServeRungSegment(http.ResponseWriter, *http.Request, string, int) {}

// A UHD Blu-ray remux (no keyframe index, PCM re-encoded to AAC) segments at
// up to ~97 Mbps against an 82.6 Mbps decision average. The single-variant
// master advertises the copy's peak, never the average AVPlayer rejects
// segments against (-12318).
func TestVelaCopyMasterAdvertisesCopyPeak(t *testing.T) {
	info := core.MediaInfo{
		Container: "mpegts", Duration: 8308 * time.Second, Size: 87989323776, BitrateKbps: 84727,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"},
			{Index: 2, Type: "audio", Codec: "pcm_bluray", Channels: 2, BitrateKbps: 2304, Default: true},
		},
	}
	dec := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCodec: "aac", AudioStream: 2, BitrateKbps: 82615, Container: "fmp4"}
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{"play-1": {ID: "play-1", Info: info}}}
	b := &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Playback: pb}, bindings: NewBindingTable[frontend.PlayIntent]()}
	b.bindings.Put(&Binding[frontend.PlayIntent]{ID: "sess1", Decision: dec})
	sess := &brokerSession{playID: "play-1", public: frontend.Session{ID: "sess1", Protocol: "vela"}}

	for _, tc := range []struct {
		hs   core.HLSSession
		want int
	}{
		{&fakeMediaSession{}, transcode.HLSCopyPeakKbps(info, 0) * 1000},
		{&copyLadderSession{base: 124274000}, 124274000},
	} {
		rec := httptest.NewRecorder()
		b.serveMaster(rec, httptest.NewRequest(http.MethodGet, "/sessions/media/sess1/grant1/master.m3u8", nil), sess, tc.hs)
		if want := fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d,", tc.want); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) || tc.want <= 97_000_000 {
			t.Fatalf("%T master = (%d) %q, want %s", tc.hs, rec.Code, rec.Body.String(), want)
		}
	}
}

type sdrFallbackSession struct {
	copyLadderSession
	adaptive []core.HLSRung
	fallback core.HLSRung
}

func (s *sdrFallbackSession) AdaptiveRungs() []core.HLSRung { return s.adaptive }
func (s *sdrFallbackSession) SDRFallbackRung() (core.HLSRung, bool) {
	return s.fallback, s.fallback.ID != ""
}

func TestVelaHDRMasterSDRFallbackFollowsClientCapabilities(t *testing.T) {
	info := core.MediaInfo{Container: "mpegts", Duration: time.Hour, BitrateKbps: 60000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", CodecString: "hvc1.2.4.H153.B0"},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
	}}
	sdr := core.HLSRung{ID: "1080p8000k-h264-sdr", Bandwidth: 9830000, AverageBandwidth: 8192000, Width: 1920, Height: 1080, Codecs: "avc1.640028,mp4a.40.2", FrameRate: 24, DynamicRange: "sdr"}
	sdrLine := `#EXT-X-STREAM-INF:BANDWIDTH=9830000,AVERAGE-BANDWIDTH=8192000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2",FRAME-RATE=24.000,VIDEO-RANGE=SDR` + "\n1080p8000k-h264-sdr/index.m3u8\n"
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{"play-1": {ID: "play-1", Info: info}}}
	b := &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Playback: pb}, bindings: NewBindingTable[frontend.PlayIntent]()}
	b.bindings.Put(&Binding[frontend.PlayIntent]{ID: "sess1", Decision: core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, Container: "fmp4"}})
	master := func(adaptive bool, caps core.ClientCaps, query string, hs core.HLSSession) string {
		sess := &brokerSession{playID: "play-1", adaptiveHLS: adaptive, caps: caps, public: frontend.Session{ID: "sess1", Protocol: "vela"}}
		rec := httptest.NewRecorder()
		b.serveMaster(rec, httptest.NewRequest(http.MethodGet, "/sessions/media/sess1/grant1/master.m3u8"+query, nil), sess, hs)
		if rec.Code != http.StatusOK {
			t.Fatalf("master = %d %q", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	// HDR copy, single variant: the PQ copy first, the SDR encode after it.
	got := master(false, core.ClientCaps{}, "", &sdrFallbackSession{copyLadderSession: copyLadderSession{base: 90000000}, fallback: sdr})
	want := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=90000000,RESOLUTION=3840x2160,FRAME-RATE=24.000,CODECS=\"hvc1.2.4.H153.B0,mp4a.40.2\",VIDEO-RANGE=PQ\nbase/index.m3u8\n" + sdrLine
	if got != want {
		t.Fatalf("HDR copy master:\n%s\nwant:\n%s", got, want)
	}

	// Adaptive HDR10 burn-in keeps both the opening and steady master in PQ.
	b.bindings.Put(&Binding[frontend.PlayIntent]{ID: "sess1", Decision: core.Decision{
		Kind: core.DecisionTranscode, Container: "fmp4", VideoCodec: "hevc", BurnSubtitles: true, SubtitleStream: 2,
	}})
	pq := []core.HLSRung{
		{ID: "base", Bandwidth: 29030000, AverageBandwidth: 24192000, Width: 3840, Height: 2160, Codecs: "hvc1.2.4.L153.B0,mp4a.40.2", FrameRate: 24, DynamicRange: "hdr10"},
		{ID: "720p6000k-hevc-hdr10", Bandwidth: 7430000, AverageBandwidth: 6192000, Width: 1280, Height: 720, Codecs: "hvc1.2.4.L93.B0,mp4a.40.2", FrameRate: 24, DynamicRange: "hdr10"},
	}
	caps := core.ClientCaps{HDR10: true, HDRFormats: []string{"hdr10"}}
	hs := &sdrFallbackSession{adaptive: pq, fallback: sdr}
	got = master(true, caps, "", hs)
	want = "#EXTM3U\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=29030000,AVERAGE-BANDWIDTH=24192000,RESOLUTION=3840x2160,CODECS=\"hvc1.2.4.L153.B0,mp4a.40.2\",FRAME-RATE=24.000,VIDEO-RANGE=PQ\nbase/index.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=7430000,AVERAGE-BANDWIDTH=6192000,RESOLUTION=1280x720,CODECS=\"hvc1.2.4.L93.B0,mp4a.40.2\",FRAME-RATE=24.000,VIDEO-RANGE=PQ\n720p6000k-hevc-hdr10/index.m3u8\n"
	if got != want {
		t.Fatalf("HDR adaptive master:\n%s\nwant:\n%s", got, want)
	}

	if got := master(true, caps, "?start=opening", hs); strings.Contains(got, "VIDEO-RANGE=SDR") || strings.Count(got, "VIDEO-RANGE=PQ") != 2 {
		t.Fatalf("HDR adaptive opening master = %q", got)
	}

	// An HDR10 capability declaration also comes from Apple TVs running
	// in SDR with Match Dynamic Range off. Keep the PQ opening available
	// and follow the PQ set with the existing tone-mapped alternative.
	info.Video().DolbyVision = true
	info.Video().DolbyVisionProfile = 7
	info.Video().DolbyVisionCompatibilityID = 6
	pb.sessions["play-1"].Info = info
	opening := core.HLSRung{
		ID: "720p2400k-hevc-hdr10", Bandwidth: 3072000, AverageBandwidth: 2560000,
		Width: 1280, Height: 720, FrameRate: 24000.0 / 1001,
		DynamicRange: "hdr10", Codec: "hevc", Codecs: "hvc1.2.4.L93.90,mp4a.40.2",
	}
	pq[0].Codec = "hevc"
	hs.adaptive = []core.HLSRung{pq[0], opening}
	got = master(true, caps, "?start=opening", hs)
	openingLine := "#EXT-X-STREAM-INF:BANDWIDTH=3072000,AVERAGE-BANDWIDTH=2560000,RESOLUTION=1280x720,CODECS=\"hvc1.2.4.L93.90,mp4a.40.2\",FRAME-RATE=23.976,VIDEO-RANGE=PQ\n720p2400k-hevc-hdr10/index.m3u8\n"
	if !strings.HasPrefix(got, "#EXTM3U\n"+openingLine) || !strings.HasSuffix(got, sdrLine) ||
		strings.Contains(got, "dvh1") || strings.Contains(got, "SUPPLEMENTAL-CODECS") {
		t.Fatalf("profile 7 HDR10 opening master = %q", got)
	}
}

// The SDR alternative is a tone-mapped 1080p encode, offered to AVPlayer
// platforms only, and only for HDR output.
func TestSDRFallbackVariantSelection(t *testing.T) {
	info := core.MediaInfo{Container: "mpegts", Duration: time.Hour, BitrateKbps: 60000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc"},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
	}}
	b := &Broker{deps: BrokerDeps{Transcoder: &toneMapQualityTranscoder{hevc: true}}}
	caps := core.ClientCaps{Platform: "tvos", VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac"}, HDR10: true, HDRFormats: []string{"hdr10", "hdr10+"}}
	dec := core.Decision{Kind: core.DecisionRemux, Container: "fmp4", VideoCopy: true, VideoCodec: "hevc", AudioStream: 1, AudioCodec: "aac"}
	session := func(platform string, c core.ClientCaps) *brokerSession {
		c.Platform = platform
		return &brokerSession{public: frontend.Session{Protocol: "vela"}, caps: c, opts: core.DecideOptions{MaxHeight: 2160}}
	}
	q, ok := b.sdrFallbackVariant(info, dec, session("tvos", caps), 0, false)
	if !ok || q.Rung.ID != "1080p8000k-h264-sdr" || !q.Decision.ToneMap || q.Decision.VideoCodec != "h264" || q.Decision.VideoCopy {
		t.Fatalf("tvOS HDR copy fallback = %+v, %v", q, ok)
	}
	if _, ok := b.sdrFallbackVariant(info, dec, session("android", caps), 0, false); ok {
		t.Fatal("non-AVPlayer client got an SDR fallback")
	}
	sdrInfo := info
	sdrInfo.Streams = []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160}, info.Streams[1]}
	if _, ok := b.sdrFallbackVariant(sdrInfo, dec, session("tvos", caps), 0, false); ok {
		t.Fatal("SDR source got an SDR fallback")
	}
	if q, ok := b.sdrFallbackVariant(info, dec, session("tvos", caps), 4000, false); !ok || q.Rung.Bandwidth > 4000000 || q.Rung.DynamicRange != "sdr" {
		t.Fatalf("fallback under a 4 Mbps policy cap = %+v, %v", q.Rung, ok)
	}
	// A host whose measured tone-map speed rejects 2160->1080 (the lab's
	// VAAPI route) falls back to the best admitted height, not below it.
	b.deps.Transcoder = &toneMapQualityTranscoder{hevc: true, admit: func(_ core.MediaInfo, d core.Decision) error {
		if d.ToneMap && d.MaxHeight > 720 {
			return core.ErrStreamLimit
		}
		return nil
	}}
	if q, ok := b.sdrFallbackVariant(info, dec, session("tvos", caps), 0, false); !ok || q.Rung.ID != "720p6000k-h264-sdr" {
		t.Fatalf("fallback on a 720p tone-map host = %+v, %v", q.Rung, ok)
	}
}
