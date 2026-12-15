package plex

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// rokuMDEExtra is Plex for Roku's profile extra on an MDE decision. A Roku
// whose display or receiver decodes Dolby audio appends ac3/eac3 transcode
// targets; one that does not appends none.
func rokuMDEExtra(dolby bool) string {
	extra := "append-transcode-target-codec(type=videoProfile&context=streaming&protocol=http&videoCodec=hevc)" +
		"+add-limitation(scope=videoCodec&scopeName=hevc&type=upperBound&name=video.bitDepth&value=10&isRequired=false)" +
		"+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.level&value=41)" +
		"+add-limitation(scope=videoAudioCodec&scopeName=mp3&type=upperBound&name=audio.channels&replace=true&value=0)"
	if dolby {
		extra += "+append-transcode-target-audio-codec(type=videoProfile&context=streaming&protocol=http&audioCodec=ac3)" +
			"+add-limitation(scope=videoAudioCodec&scopeName=ac3&type=upperBound&name=audio.channels&value=6&isRequired=false)" +
			"+append-transcode-target-audio-codec(type=videoProfile&context=streaming&protocol=http&audioCodec=eac3)" +
			"+add-limitation(scope=videoAudioCodec&scopeName=eac3&type=upperBound&name=audio.channels&value=8&isRequired=false)"
	}
	return extra
}

// rokuMDEStart runs a Roku MDE decision and its start.mkv, and returns the
// decision the encoder session started with.
func rokuMDEStart(t *testing.T, audioCodec string, dolby bool) core.Decision {
	t.Helper()
	f := newFixture()
	f.srv.setTranscoder(&realDecider{f.trans})
	t.Cleanup(func() { _ = f.srv.Close() })
	channels, layout := 6, "5.1(side)"
	if audioCodec == "mp3" {
		channels, layout = 2, "stereo"
	}
	f.playback.info = core.MediaInfo{Container: "mkv", Duration: sampleInfo.Duration, Size: sampleInfo.Size, BitrateKbps: 24000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Profile: "High", BitDepth: 8, Width: 1920, Height: 1080, FrameRate: 23.976, BitrateKbps: 22000},
		{Index: 1, Type: "audio", Codec: audioCodec, Language: "eng", Channels: channels, ChannelLayout: layout, SampleRate: 48000, Default: true},
	}}
	hdr := []string{
		"X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku", "X-Plex-Device", "Roku Express 4K+",
		"X-Plex-Model", "3940X2", "X-Plex-Version", "9.22.12.12224-75ec5824f",
		"X-Plex-Client-Identifier", "roku-mde-audio", "X-Plex-Session-Identifier", "roku-mde-audio-playback",
	}
	common := "path=/library/metadata/" + fightClub.Key.String() +
		"&mediaIndex=0&partIndex=0&protocol=http&directPlay=0&directStream=1&videoQuality=100&videoResolution=1920x1080" +
		"&session=roku-mde-audio-1&X-Plex-Client-Profile-Extra=" + url.QueryEscape(rokuMDEExtra(dolby))
	if rec := f.get(t, "/video/:/transcode/universal/decision?"+common+"&hasMDE=1", append(jsonAccept, hdr...)...); rec.Code != 200 {
		t.Fatalf("decision: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/video/:/transcode/universal/start.mkv?"+common, hdr...); rec.Code != 200 {
		t.Fatalf("start.mkv: %d %s", rec.Code, rec.Body.String())
	}
	f.trans.mu.Lock()
	h := f.trans.sessions["roku-mde-audio-1"]
	f.trans.mu.Unlock()
	if h == nil {
		t.Fatalf("start.mkv started no encoder session")
	}
	return h.req.Decision
}

// A Roku that declares no Dolby audio target must get stereo AAC. Copying
// E-AC-3/AC-3 to it, or encoding DTS to E-AC-3, plays silent.
func TestRokuMDEWithoutDolbyTargetGetsStereoAAC(t *testing.T) {
	for _, src := range []string{"dts", "eac3", "ac3", "mp3"} {
		d := rokuMDEStart(t, src, false)
		if d.AudioCopy || d.AudioCodec != "aac" || d.AudioChannels > 2 || !strings.Contains(d.Reason, "-> aac 2ch") {
			t.Errorf("%s source: audio copy=%v codec=%q channels=%d (reason %q), want aac at most 2 channels", src, d.AudioCopy, d.AudioCodec, d.AudioChannels, d.Reason)
		}
	}
}

// A Roku that declares ac3/eac3 targets keeps surround: E-AC-3 is copied and
// DTS is encoded to E-AC-3.
func TestRokuMDEWithDolbyTargetKeepsSurround(t *testing.T) {
	if d := rokuMDEStart(t, "eac3", true); !d.AudioCopy {
		t.Errorf("eac3 source: audio copy=%v codec=%q (reason %q), want eac3 copied", d.AudioCopy, d.AudioCodec, d.Reason)
	}
	if d := rokuMDEStart(t, "dts", true); d.AudioCopy || d.AudioCodec != "eac3" {
		t.Errorf("dts source: audio copy=%v codec=%q (reason %q), want encoded to eac3", d.AudioCopy, d.AudioCodec, d.Reason)
	}
}

// Roku 9.22 on OS 16 appends AV1 to the named Roku profile's HLS target; it
// does not replace the profile's baseline H.264 target. Losing that baseline
// made Ether encode an already-compatible H.264 picture in real time. Roku
// then canceled its request for segment 1 before the encoder produced it.
func TestRokuHLSMDEAppendedAV1KeepsH264VideoCopy(t *testing.T) {
	f := newFixture()
	f.srv.setTranscoder(&realDecider{f.trans})
	defer f.srv.Close()
	f.trans.rungs = []core.HLSRung{
		{ID: "base", Bandwidth: 44_000_000},
		{ID: "480p1500k", Bandwidth: 1_500_000},
		{ID: "360p800k", Bandwidth: 800_000},
	}

	streams := []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Profile: "High", Level: 41, BitDepth: 8, Width: 1920, Height: 1080, FrameRate: 23.976, BitrateKbps: 25000},
		{Index: 1, Type: "audio", Codec: "eac3", Profile: "E-AC-3+Atmos / E-AC-3", Title: "DD+ Atmos 5.1", Language: "spa", Channels: 6, ChannelLayout: "5.1(side)", SampleRate: 48000, BitrateKbps: 640, Default: true},
	}
	for i := 2; i < 5; i++ {
		streams = append(streams, core.StreamInfo{Index: i, Type: "subtitle", Codec: "hdmv_pgs_subtitle"})
	}
	f.playback.info = core.MediaInfo{Container: "mkv", Duration: sampleInfo.Duration, Size: 6_406_889_968, BitrateKbps: 5_360, Streams: streams}

	extra := "add-limitation(scope=videoCodec&scopeName=hevc&type=notMatch&name=video.DOVIProfile&value=5)" +
		"+add-limitation(scope=videoCodec&scopeName=av1&type=notMatch&name=video.DOVIProfile&value=5)" +
		"+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=streaming&protocol=hls&type=match&name=video.colorTrc&list=bt709|bt470m|bt470bg|smpte170m|smpte240m|bt2020-10|bt2020-10&isRequired=false)" +
		"+add-limitation(scope=videoTranscodeTarget&scopeName=av1&scopeType=videoCodec&context=streaming&protocol=hls&type=match&name=video.colorTrc&list=bt709|bt470m|bt470bg|smpte170m|smpte240m|bt2020-10|bt2020-10&isRequired=false)" +
		"+append-transcode-target-codec(type=videoProfile&context=streaming&protocol=hls&videoCodec=av1)" +
		"+add-limitation(scope=videoCodec&scopeName=av1&type=upperBound&name=video.bitDepth&value=10&isRequired=false)" +
		"+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.level&value=41)" +
		"+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.refFrames&value=8&replace=true)" +
		"+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.frameRate&value=30&isRequired=false)" +
		"+add-limitation(scope=videoAudioCodec&scopeName=mp3&type=upperBound&name=audio.channels&replace=true&value=0)"
	hdr := []string{
		"X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku", "X-Plex-Platform-Version", "16.x",
		"X-Plex-Device", "Streaming Stick", "X-Plex-Model", "3840X", "X-Plex-Version", "9.22.12.12224-75ec5824f-Plex",
		"X-Plex-Client-Identifier", "roku-3840x", "X-Plex-Session-Identifier", "roku-3840x-playback",
	}
	common := "path=/library/metadata/" + fightClub.Key.String() +
		"&mediaIndex=0&partIndex=0&protocol=hls&directPlay=0&directStream=1&videoQuality=100&videoResolution=1920x1080" +
		"&audioStreamID=1&subtitleStreamID=-1&session=roku-3840x-hls&X-Plex-Client-Profile-Extra=" + url.QueryEscape(extra)
	if rec := f.get(t, "/video/:/transcode/universal/decision?"+common+"&hasMDE=1", append(jsonAccept, hdr...)...); rec.Code != 200 {
		t.Fatalf("decision: %d %s", rec.Code, rec.Body.String())
	}
	partHeaders := make(map[string]string)
	for i := 0; i < len(hdr); i += 2 {
		partHeaders[hdr[i]] = hdr[i+1]
	}
	partSelect := "/library/parts/" + fightClub.Key.String() + "?subtitleStreamID=0"
	if rec := f.request(t, "PUT", partSelect, partHeaders); rec.Code != 200 {
		t.Fatalf("startup subtitle confirmation: %d %s", rec.Code, rec.Body.String())
	}
	if f.srv.selections.get(ownerUser.ID, int64(fightClub.Key)).subtitleSet {
		t.Fatal("startup confirmation persisted a manual subtitle change")
	}
	start := f.get(t, "/video/:/transcode/universal/start.m3u8?"+common, hdr...)
	if start.Code != 200 {
		t.Fatalf("start.m3u8: %d %s", start.Code, start.Body.String())
	}
	if body := start.Body.String(); !strings.Contains(body, "/base/index.m3u8") || strings.Contains(body, "480p1500k") || strings.Contains(body, "360p800k") {
		t.Fatalf("copy-capable Roku master exposed cold encoded variants:\n%s", body)
	}
	if body := start.Body.String(); !strings.Contains(body, "mp4a.40.2") || strings.Contains(body, "ec-3") {
		t.Fatalf("Roku HLS master advertised audio outside its effective target:\n%s", body)
	}
	f.trans.mu.Lock()
	h := f.trans.sessions["roku-3840x-hls"]
	f.trans.mu.Unlock()
	if h == nil {
		t.Fatal("start.m3u8 started no encoder session")
	}
	d := h.req.Decision
	if h.req.StartupSegments != 4 {
		t.Fatalf("startup segments = %d, want 4 for Roku VOD", h.req.StartupSegments)
	}
	if !h.req.Continuous {
		t.Fatal("copy-capable Roku HLS retained a cross-resolution fast-start handoff")
	}
	if !d.VideoCopy || d.VideoCodec != "h264" {
		t.Fatalf("decision = %+v (reason %q), want H.264 video copy", d, d.Reason)
	}
	if d.AudioCopy || d.AudioCodec != "aac" || d.AudioChannels > 2 {
		t.Fatalf("decision = %+v (reason %q), want Atmos E-AC-3 converted to Roku HLS AAC", d, d.Reason)
	}
}

func TestRokuHLSReleaseSelectionUsesMergedCopyTarget(t *testing.T) {
	appendAV1 := "append-transcode-target-codec(type=videoProfile&context=streaming&protocol=hls&videoCodec=av1)"
	for _, extra := range []string{
		appendAV1,
		"add-transcode-target(type=videoProfile&context=streaming&protocol=hls&container=mp4&videoCodec=h264&audioCodec=aac&replace=true)+" + appendAV1,
	} {
		p := playRequest{
			client:   requestClient{profileExtra: extra},
			protocol: "hls",
			caps:     core.ClientCaps{Platform: "Roku", VideoCodecs: []string{"h264", "hevc", "av1"}},
			opts:     core.DecideOptions{DirectStream: true, MaxHeight: 1080},
		}
		got := p.sourceSelectionCaps()
		if got.PreferredSourceHeight != 1080 || got.SupportsVideo("hevc") || !got.SupportsVideo("h264") || got.SupportsVideo("av1") {
			t.Fatalf("source selection caps for %q = %+v", extra, got)
		}
		p.opts.DirectPlay = true
		if !p.sourceSelectionCaps().SupportsVideo("hevc") || !p.sourceSelectionCaps().SupportsVideo("av1") {
			t.Fatal("HLS target restricted an original-file request")
		}
	}
}

func TestRokuSingleRungForLocalPlaybackAndRemoteCopyOrToneMap(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/start.m3u8", nil)
	entry := &transcodeEntry{caps: core.ClientCaps{Product: "Plex for Roku", Platform: "Roku"}}
	if !singleRungHLSClient(r, entry, core.Decision{VideoCopy: true}) {
		t.Fatal("Roku copy session exposed cold encoded variants")
	}
	if !singleRungHLSClient(r, entry, core.Decision{ToneMap: true}) {
		t.Fatal("Roku tone-mapped session exposed cold variants")
	}
	if !singleRungHLSClient(r, entry, core.Decision{VideoCopy: false}) {
		t.Fatal("local Roku transcode exposed cold variants")
	}
	entry.caps.Remote = true
	if singleRungHLSClient(r, entry, core.Decision{VideoCopy: false}) {
		t.Fatal("remote Roku full transcode session lost its adaptive variants")
	}
	if !singleRungHLSClient(r, entry, core.Decision{ToneMap: true}) {
		t.Fatal("remote Roku tone mapping exposed cold variants")
	}
	if !rokuCopyNeedsContinuousHLS(&Request{Product: "Plex for Roku", Platform: "Roku"}, core.Decision{VideoCopy: true}) {
		t.Fatal("Roku copy session retained its encoded fast-start handoff")
	}
	if rokuCopyNeedsContinuousHLS(&Request{Product: "Plex for Roku", Platform: "Roku"}, core.Decision{VideoCopy: false}) {
		t.Fatal("Roku video transcode unnecessarily disabled fast start")
	}
	entry.caps = core.ClientCaps{Product: "Plex for iOS", Platform: "iOS"}
	if singleRungHLSClient(r, entry, core.Decision{VideoCopy: true}) {
		t.Fatal("non-Roku copy session was changed")
	}
	if rokuCopyNeedsContinuousHLS(&Request{Product: "Plex for iOS", Platform: "iOS"}, core.Decision{VideoCopy: true}) {
		t.Fatal("non-Roku copy session lost fast start")
	}
}

func TestAndroidMDEKeepsRegistryAudioCapabilities(t *testing.T) {
	pr := &Request{Platform: "Android", Product: "Plex for Android (TV)", Device: "SHIELD Android TV"}
	p := &playRequest{mde: true, protocol: core.ProtocolHLS}
	p.caps.AudioCodecs = []string{"aac", "ac3"}
	ps := &core.PlaySession{Info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}}
	if err := (&Server{}).applyDeviceProfile(pr, nil, ps, p); err != nil {
		t.Fatal(err)
	}
	if !p.caps.SupportsAudio("ac3") || len(p.caps.TranscodeAudioCodecs) != 0 {
		t.Fatalf("Android MDE audio unexpectedly narrowed: %+v", p.caps)
	}
}

func TestApplyDeviceProfileEvaluatesEstimatedAudio(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	info := core.MediaInfo{
		Container: "mkv",
		Estimated: true,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			{Index: 1, Type: "audio", Codec: "dts", Channels: 6, Language: "en"},
		},
	}
	pr := &Request{
		Product:      "Plex for iOS",
		Platform:     "iOS",
		Device:       "iPhone",
		ClientID:     "iphone-est-dts",
		User:         &ownerUser,
		ProfileExtra: "add-direct-play-profile(type=videoProfile&container=mkv&videoCodec=h264&audioCodec=aac)",
	}
	p := playRequest{
		key:      fightClub.Key,
		protocol: core.ProtocolHLS,
		audioSel: -1,
		subSel:   -1,
		caps:     core.ClientCaps{Containers: []string{"mkv"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
		opts:     core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1},
	}
	if err := f.srv.applyDeviceProfile(pr, &fightClub, &core.PlaySession{Info: info}, &p); err != nil {
		t.Fatal(err)
	}
	if p.opts.DirectPlay || p.profileResult == nil || p.profileResult.reason == "" {
		t.Fatalf("estimated DTS should fail direct-play profile check: directPlay=%v result=%+v", p.opts.DirectPlay, p.profileResult)
	}
	if p.caps.SupportsAudio("dts") {
		t.Fatalf("estimated DTS must not be added to direct-play audio codecs: %+v", p.caps.AudioCodecs)
	}
}
