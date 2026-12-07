package plex

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Sanitized client profile supplied by the Samsung DU7100 reporter.
const samsungReportedProfile = "add-transcode-target(type=videoProfile&context=all&protocol=dash&container=mp4&videoCodec=h264,hevc&audioCodec=aac)+add-limitation(scope=videoAudioCodec&scopeName=h264&scopeType=videoCodec&context=all&protocol=dash&type=match&name=video.orientation&list=0)+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.level&value=51)+add-limitation(scope=videoTranscodeTarget&scopeName=h264&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.width&value=4096)+add-limitation(scope=videoTranscodeTarget&scopeName=h264&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.height&value=2160)+add-limitation(scope=videoTranscodeTarget&scopeName=h264&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.bitDepth&value=8)+add-limitation(scope=videoTranscodeTarget&scopeName=h264&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.frameRate&value=60)+add-limitation(scope=videoTranscodeTarget&scopeName=h264&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.bitrate&value=60000)+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.width&value=4096)+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.height&value=2160)+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.bitDepth&value=10)+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.frameRate&value=60)+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&protocol=dash&type=upperBound&name=video.bitrate&value=80000)+add-limitation(scope=videoTranscodeTarget&scopeName=hevc&scopeType=videoCodec&context=all&type=match&name=video.colorTrc&protocol=dash&list=bt709|bt470m|bt470bg|smpte170m|smpte240m|bt2020-10|smpte2084&isRequired=false)+add-limitation(scope=videoCodec&scopeName=hevc&type=notMatch&name=video.DOVIProfile&value=5)+add-transcode-target-settings(type=videoProfile&context=all&protocol=dash&IncludeMapInEmptyVTT=true)"

type samsungRealDecider struct{ *fakeTranscoder }

func (d *samsungRealDecider) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	return transcode.Decide(info, caps, opts, transcode.Policy{})
}

func TestSamsungReportedDASHAudioTarget(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.playback.info = core.MediaInfo{Container: "mkv", Duration: 1335 * time.Second, BitrateKbps: 5147, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8, Profile: "High", Level: 40},
		{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, BitrateKbps: 640},
	}}
	f.srv.setTranscoder(&samsungRealDecider{f.trans})
	pr := &Request{User: &ownerUser, ClientID: "samsung-fixture", Product: "Plex for Samsung", Platform: "Tizen", PlatformVersion: "9", Version: "5.94.1", Device: "24_KSUE_UB_T09", Model: "UE50DU7100KXXU", ProfileExtra: samsungReportedProfile}
	p := playRequest{key: fightClub.Key, caps: pr.ClientCaps(0), sessionID: "samsung-fixture", protocol: core.ProtocolDASH, audioSel: -1, subSel: -1, opts: core.DecideOptions{DirectPlay: false, DirectStream: true, AudioStream: -1, SubtitleStream: -1}}
	_, _, d, err := f.srv.prepare(context.Background(), pr, &p)
	if err != nil {
		t.Fatal(err)
	}
	if !d.VideoCopy || d.AudioCopy || d.AudioCodec != "aac" {
		t.Fatalf("Samsung advertises AAC DASH target; want copied H264 with encoded AAC, got %+v", d)
	}
}

func TestStreamingAudioTargetScope(t *testing.T) {
	cases := []struct {
		name, extra, protocol string
		want                  string
	}{
		{"reported", samsungReportedProfile, "dash", "aac"},
		{"other protocol", samsungReportedProfile, "hls", ""},
		{"direct play is separate", "add-direct-play-profile(type=videoProfile&protocol=dash&audioCodec=eac3)", "dash", ""},
		{"download is separate", "add-transcode-target(type=videoProfile&context=static&protocol=dash&audioCodec=ac3)", "dash", ""},
		{"protocol scope", "add-transcode-target(type=videoProfile&context=streaming&protocol=hls&audioCodec=eac3)+add-transcode-target(type=videoProfile&context=all&protocol=dash&audioCodec=aac)", "dash", "aac"},
		{"explicit surround", "add-transcode-target(type=videoProfile&context=all&protocol=dash&audioCodec=aac,eac3)", "dash", "aac,eac3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := strings.Join(streamingAudioTarget(c.extra, c.protocol), ","); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

func TestStreamingAudioTargetDoesNotRestrictDirectPlay(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Height: 1080}, {Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000}}}
	caps := (&Request{Product: "Plex for Samsung", Platform: "Tizen"}).ClientCaps(0)
	caps.TranscodeAudioCodecs = []string{"aac"}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
	d := transcode.Decide(info, caps, opts, transcode.Policy{})
	if d.Kind != core.DecisionDirectPlay || !d.AudioCopy || d.AudioCodec != "eac3" {
		t.Fatalf("direct play changed: %+v", d)
	}
	opts.DirectPlay = false
	d = transcode.Decide(info, caps, opts, transcode.Policy{})
	if !d.VideoCopy || d.AudioCopy || d.AudioCodec != "aac" {
		t.Fatalf("remux missed explicit target: %+v", d)
	}
	caps.TranscodeAudioCodecs = []string{"aac", "eac3"}
	d = transcode.Decide(info, caps, opts, transcode.Policy{})
	if !d.AudioCopy || d.AudioCodec != "eac3" {
		t.Fatalf("explicit surround changed: %+v", d)
	}
}

func TestDASHAACChannelLimitAppliesToEncoding(t *testing.T) {
	info := core.MediaInfo{Container: "mp4", Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Height: 1080},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 6},
	}}
	pr := &Request{Product: "Plex for Samsung", Platform: "Tizen", ProfileExtra: samsungReportedProfile}
	caps := pr.ClientCaps(0)
	caps.TranscodeAudioCodecs = []string{"aac"}
	applyDASHAACChannelLimit(pr, &caps)
	opts := core.DecideOptions{Protocol: core.ProtocolDASH, DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
	if d := transcode.Decide(info, caps, opts, transcode.Policy{}); d.Kind != core.DecisionDirectPlay || !d.AudioCopy {
		t.Fatalf("surround AAC direct play changed: %+v", d)
	}
	opts.DirectPlay = false
	if d := transcode.Decide(info, caps, opts, transcode.Policy{}); !d.AudioCopy {
		t.Fatalf("surround AAC stream copy changed: %+v", d)
	}
	info.Streams[1].Codec = "eac3"
	if d := transcode.Decide(info, caps, opts, transcode.Policy{}); d.AudioCopy || d.AudioCodec != "aac" || d.AudioChannels != 2 {
		t.Fatalf("missing stereo AAC default: %+v", d)
	}
	pr.ProfileExtra += "+add-limitation(scope=videoAudioCodec&scopeName=aac&context=streaming&protocol=dash&type=upperBound&name=audio.channels&value=6)"
	applyDASHAACChannelLimit(pr, &caps)
	if d := transcode.Decide(info, caps, opts, transcode.Policy{}); d.AudioCopy || d.AudioCodec != "aac" || d.AudioChannels != 6 {
		t.Fatalf("declared AAC channel count was ignored: %+v", d)
	}
}

// Actual muxing, served through the authenticated Plex routes, not a mocked
// playlist: verify the MPD, initialization and first media segment agree.
func TestSamsungDASHMediaEndToEnd(t *testing.T) {
	for _, dp := range []string{"0", "1"} {
		for _, copyAudio := range []bool{false, true} {
			t.Run(fmt.Sprintf("directPlay=%s/copyAudio=%t", dp, copyAudio), func(t *testing.T) { testSamsungDASHMediaEndToEnd(t, dp, copyAudio) })
		}
	}
}

func testSamsungDASHMediaEndToEnd(t *testing.T, directPlay string, copyAudio bool) {
	if testing.Short() {
		t.Skip("real FFmpeg fixture")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	cmd := mediaproc.CommandContext(ctx, 2*time.Minute, ff, "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-f", "lavfi", "-i", "color=c=blue:s=1920x1080:r=24", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=5.1", "-t", "8", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-g", "24", "-c:a", "eac3", "-b:a", "640k", filepath.Join(dir, "source.mkv"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	source := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer source.Close()
	mgr, err := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, HWAccel: "none", ABRLadder: true, ABRLadderUnderCopy: true, TempDir: filepath.Join(dir, "mux")}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithSegmentTimeout(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	info, err := mgr.Probe(ctx, source.URL+"/source.mkv")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture()
	defer f.srv.Close()
	f.playback.info = *info
	f.srv.setPlayback(&samsungSourcePlayback{fakePlayback: f.playback, url: source.URL + "/source.mkv"})
	f.srv.setTranscoder(mgr)
	rec := diagnostics.New(diagnostics.Deps{Now: func() time.Time { return fixedNow }})
	f.srv.setSupport(rec)
	profile := samsungReportedProfile
	wantAudio, wantCodecs := "aac", "mp4a.40.2"
	if copyAudio {
		profile = strings.Replace(profile, "audioCodec=aac)", "audioCodec=aac,eac3)", 1)
		wantAudio, wantCodecs = "eac3", "ec-3"
	}
	hdr := []string{"X-Plex-Product", "Plex for Samsung", "X-Plex-Platform", "Tizen", "X-Plex-Client-Identifier", "samsung-fixture", "X-Plex-Client-Profile-Extra", profile, "X-Plex-Version", "5.94.1"}
	q := "path=%2Flibrary%2Fmetadata%2F1000000000000550&protocol=dash&directPlay=" + directPlay + "&directStream=1&session=samsung-real"
	f.get(t, "/identity", hdr...)
	capture, err := rec.Start("owner", diagnostics.StartIn{DeviceID: rec.Devices()[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	decision := f.get(t, "/video/:/transcode/universal/decision?"+q, hdr...)
	if decision.Code != 200 {
		t.Fatalf("decision HTTP%d: %s", decision.Code, decision.Body.String())
	}
	entry, ok := f.srv.transcodes.get("samsung-real")
	if !ok || !entry.decision.VideoCopy || (directPlay == "0" && (entry.decision.AudioCopy != copyAudio || entry.decision.AudioCodec != wantAudio)) {
		t.Fatalf("wrong decision: %+v", entry)
	}
	manifest := f.get(t, "/video/:/transcode/universal/start.mpd?"+q, hdr...)
	if manifest.Code != 200 || !strings.Contains(manifest.Body.String(), wantCodecs) {
		t.Fatalf("bad MPD HTTP%d: %s", manifest.Code, manifest.Body.String())
	}
	body := manifest.Body.String()
	if strings.Count(body, "<AdaptationSet ") != 2 || strings.Count(body, "<Representation ") != 2 ||
		!strings.Contains(body, `<Representation id="0" mimeType="video/mp4"`) ||
		!strings.Contains(body, `<Representation id="1" mimeType="audio/mp4"`) ||
		strings.Contains(body, "contentType=") || strings.Count(body, `timescale="1" duration="5"`) != 2 ||
		!strings.Contains(body, `maxSegmentDuration="PT10S"`) || !strings.Contains(body, `minBufferTime="PT10S"`) {
		t.Fatalf("want PMS-shaped single-video DASH despite ABR enabled: %s", body)
	}
	facts := summarizeDASHResponse(manifest.Body.Bytes())
	if facts == nil {
		t.Fatal("missing manifest projection")
	}
	for _, fact := range facts.Manifest {
		t.Log(fact)
	}
	// The E-AC-3 encoder may pad the generated fixture by a few milliseconds.
	seconds := fmt.Sprintf("%d", info.Duration/time.Second)
	if ms := info.Duration.Milliseconds() % 1000; ms != 0 {
		seconds += fmt.Sprintf(".%03d", ms)
	}
	wantDuration := "MPD.mediaPresentationDuration=PT0H0M" + seconds + "S"
	for _, want := range []string{"MPD.profiles=urn:mpeg:dash:profile:isoff-live:2011", "MPD.type=static", wantDuration, "SegmentTemplate.timescale=1", "SegmentTemplate.startNumber=0", "Representation.mimeType=video/mp4", "Representation.mimeType=audio/mp4", "Representation.codecs=" + wantCodecs, "AudioChannelConfiguration.schemeIdUri=" + map[bool]string{true: "tag:dolby.com,2014:dash:audio_channel_configuration:2011", false: "urn:mpeg:dash:23003:3:audio_channel_configuration:2011"}[copyAudio], "AudioChannelConfiguration.value=" + map[bool]string{true: "F801", false: "2"}[copyAudio], "xml.escapedAmpersand=true"} {
		if !strings.Contains(strings.Join(facts.Manifest, "\n"), want) {
			t.Errorf("missing manifest fact %s", want)
		}
	}
	for _, fact := range facts.Manifest {
		if strings.HasPrefix(fact, "SegmentTemplate.media=") && fact != "SegmentTemplate.media=relative;representation=true;number=true;time=false;header=false;streamGrant=true;readGrant=true" {
			t.Errorf("bad media URL: %s", fact)
		}
		if strings.HasPrefix(fact, "SegmentTemplate.initialization=") && fact != "SegmentTemplate.initialization=relative;representation=true;number=false;time=false;header=true;streamGrant=true;readGrant=true" {
			t.Errorf("bad init URL: %s", fact)
		}
	}
	for rep, want := range []string{"h264", wantAudio} {
		base := fmt.Sprintf("/video/:/transcode/universal/session/samsung-real/%d/", rep)
		init := f.get(t, base+"header", hdr...)
		seg := f.get(t, base+"0.m4s", hdr...)
		if init.Code != 200 || seg.Code != 200 || init.Body.Len() == 0 || seg.Body.Len() == 0 {
			t.Fatalf("rep%d init=%d/%d bytes segment=%d/%d bytes", rep, init.Code, init.Body.Len(), seg.Code, seg.Body.Len())
		}
		if rep == 0 {
			// Compare both avcC and the embedded SPS, including constraint flags.
			idx := bytes.Index(init.Body.Bytes(), []byte("avcC"))
			if idx < 0 || idx+16 > init.Body.Len() {
				t.Fatal("missing AVC decoder configuration")
			}
			c := init.Body.Bytes()[idx+4:]
			spsLen := int(binary.BigEndian.Uint16(c[6:8]))
			if c[5]&31 == 0 || spsLen < 4 || 8+spsLen > len(c) || !bytes.Equal(c[1:4], c[9:12]) {
				t.Fatal("avcC profile/constraints/level differ from SPS")
			}
			codec := fmt.Sprintf("avc1.%02x%02x%02x", c[9], c[10], c[11])
			if !strings.Contains(body, `codecs="`+codec+`"`) {
				t.Fatalf("MPD must advertise actual SPS codec %s: %s", codec, body)
			}
		}
		name := filepath.Join(dir, fmt.Sprintf("rep%d.mp4", rep))
		if err := os.WriteFile(name, append(init.Body.Bytes(), seg.Body.Bytes()...), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := mediaproc.CommandContext(ctx, 2*time.Minute, fp, "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", name).CombinedOutput()
		if err != nil || strings.Trim(strings.TrimSpace(string(out)), ",") != want {
			t.Fatalf("rep%d codec want%s got%s err%v", rep, want, out, err)
		}
		out, err = mediaproc.CommandContext(ctx, 2*time.Minute, ff, "-v", "error", "-nostdin", "-threads", "1", "-i", name, "-f", "null", "-").CombinedOutput()
		if err != nil {
			t.Fatalf("rep%d decode: %v %s", rep, err, out)
		}
		t.Logf("representation %d: %s, init %d bytes, media %d bytes; decoded successfully", rep, want, init.Body.Len(), seg.Body.Len())
	}
	rows := supportZIPEvents(t, rec, capture.ID)
	manifestRecorded, targetRecorded := false, false
	for _, row := range rows {
		encoded, _ := json.Marshal(row)
		for _, token := range []string{entry.streamToken, f.srv.readCaps.token("samsung-real")} {
			if token != "" && strings.Contains(string(encoded), token) {
				t.Fatal("support manifest leaked a media credential")
			}
		}
		if response, ok := row["response"].(map[string]any); ok && response["manifest"] != nil {
			manifestRecorded = true
		}
		if row["kind"] == "client.capabilities" {
			client := row["client"].(map[string]any)
			if client["transcodeAudioCodecs"] != nil {
				targetRecorded = true
			}
		}
	}
	if !manifestRecorded || !targetRecorded {
		t.Fatalf("support capture missing manifest=%t target=%t", manifestRecorded, targetRecorded)
	}
}

type samsungSourcePlayback struct {
	*fakePlayback
	url string
}

func (p *samsungSourcePlayback) InputURL(string) string { return p.url }

func TestSessionWithInfoPreservesLateKeyframes(t *testing.T) {
	kfs := []core.KeyframePoint{{Offset: 0, Time: 0}, {Offset: 1000, Time: 2002 * time.Millisecond}}
	ps := &core.PlaySession{ID: "p1", Info: core.MediaInfo{Container: "mkv", Duration: 60 * time.Second, Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc"}}, Keyframes: kfs}}
	entryInfo := core.MediaInfo{Container: "mkv", Duration: 60 * time.Second, Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc"}}}
	got := sessionWithInfo(ps, entryInfo)
	if len(got.Info.Keyframes) != len(kfs) || got.Info.Keyframes[1].Time != 2002*time.Millisecond {
		t.Fatalf("sessionWithInfo dropped late keyframes: %+v", got.Info.Keyframes)
	}
}
