package transcode

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// The Plex Boost Dialog switch becomes dialogue boost, night mode or both
// (trackprefs). Every source layout and codec must still play with each
// effect: these run Ether's own ffmpeg commands on generated clips.

type audioEffectClip struct {
	name   string
	layout string   // aevalsrc channel layout
	codec  []string // audio codec args
	ext    string
	extra  []string // more output args, e.g. a second audio track
	// prep adjusts the probed source, e.g. a probe that misreports the
	// channel count, and picks the played audio stream (-1 the default).
	prep func(info *core.MediaInfo) int
}

func audioEffectClips() []audioEffectClip {
	var clips []audioEffectClip
	// PCM in MOV keeps every layout in its channel layout box.
	for _, l := range []string{"mono", "stereo", "2.1", "3.0", "4.0", "quad", "5.0", "5.1", "5.1(side)", "6.0", "6.0(front)", "hexagonal",
		"6.1", "6.1(front)", "7.0", "7.0(front)", "7.1", "7.1(wide)", "octagonal"} {
		clips = append(clips, audioEffectClip{name: "layout " + l, layout: l, codec: []string{"pcm_s16le"}, ext: "mov"})
	}
	for _, c := range []struct {
		name  string
		codec []string
	}{
		{"aac", []string{"aac"}}, {"ac3", []string{"ac3"}}, {"eac3", []string{"eac3"}},
		{"dts", []string{"dca", "-strict", "-2"}}, {"truehd", []string{"truehd", "-strict", "-2"}},
		{"flac", []string{"flac"}}, {"pcm", []string{"pcm_s24le"}}, {"opus", []string{"libopus", "-mapping_family", "255"}},
	} {
		for _, l := range []string{"stereo", "5.1", "7.1"} {
			clips = append(clips, audioEffectClip{name: c.name + " " + l, layout: l, codec: c.codec, ext: "mkv"})
		}
	}
	clips = append(clips,
		// Matroska stores no PCM layout: probe reports "unknown".
		audioEffectClip{name: "unknown layout 6ch", layout: "5.1", codec: []string{"pcm_s16le"}, ext: "mkv"},
		audioEffectClip{name: "unknown layout 2ch", layout: "stereo", codec: []string{"pcm_s16le"}, ext: "mkv"},
		audioEffectClip{name: "unknown layout 8ch", layout: "7.1", codec: []string{"pcm_s16le"}, ext: "mkv"},
		// The probe's channel count chooses the effect's filters. A wrong
		// or missing count must not break the stream.
		audioEffectClip{name: "probe says 6 for stereo", layout: "stereo", codec: []string{"aac"}, ext: "mkv",
			prep: func(info *core.MediaInfo) int {
				setAudio(info, func(a *core.StreamInfo) { a.Channels, a.ChannelLayout = 6, "5.1" })
				return -1
			}},
		audioEffectClip{name: "probe says 2 for 5.1", layout: "5.1", codec: []string{"aac"}, ext: "mkv",
			prep: func(info *core.MediaInfo) int {
				setAudio(info, func(a *core.StreamInfo) { a.Channels, a.ChannelLayout = 2, "stereo" })
				return -1
			}},
		audioEffectClip{name: "probe says 1 for 7.1", layout: "7.1", codec: []string{"pcm_s16le"}, ext: "mov",
			prep: func(info *core.MediaInfo) int {
				setAudio(info, func(a *core.StreamInfo) { a.Channels, a.ChannelLayout = 1, "mono" })
				return -1
			}},
		audioEffectClip{name: "no layout or count", layout: "5.1", codec: []string{"eac3"}, ext: "mkv",
			prep: func(info *core.MediaInfo) int {
				setAudio(info, func(a *core.StreamInfo) { a.Channels, a.ChannelLayout = 0, "" })
				return -1
			}},
		// Audio that starts two seconds after the video.
		audioEffectClip{name: "late audio", layout: "5.1", codec: []string{"aac"}, ext: "mkv"},
		// A stereo default and a 5.1 second track; the second plays.
		audioEffectClip{name: "second track", layout: "stereo", codec: []string{"aac"}, ext: "mkv",
			extra: []string{"-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:a:1", "eac3", "-disposition:a:0", "default", "-disposition:a:1", "0"},
			prep: func(info *core.MediaInfo) int {
				for _, s := range info.Streams {
					if s.Type == "audio" && !s.Default {
						return s.Index
					}
				}
				return -1
			}},
		audioEffectClip{name: "no audio", ext: "mkv"},
	)
	return clips
}

func setAudio(info *core.MediaInfo, f func(*core.StreamInfo)) {
	for i := range info.Streams {
		if info.Streams[i].Type == "audio" {
			f(&info.Streams[i])
		}
	}
}

func (c audioEffectClip) generate(t *testing.T, e *realEnv, file string) {
	t.Helper()
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24"}
	if c.layout != "" {
		if c.name == "late audio" {
			args = append(args, "-itsoffset", "2")
		}
		args = append(args, "-f", "lavfi", "-i", "aevalsrc=exprs=0.3*sin(440*2*PI*t):c="+c.layout+":s=48000")
	}
	if c.name == "second track" {
		args = append(args, "-f", "lavfi", "-i", "aevalsrc=exprs=0.3*sin(330*2*PI*t):c=5.1:s=48000")
	}
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-g", "24")
	if c.layout == "" {
		args = append(args, "-an")
	} else {
		args = append(args, append([]string{"-c:a"}, c.codec...)...)
	}
	args = append(args, c.extra...)
	if c.ext == "mov" {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, "-t", "10", filepath.Join(e.dir, file))
	// ffmpeg's experimental DTS encoder, used only to make the fixture,
	// occasionally crashes under parallel load. Ether never encodes DTS.
	for range 2 {
		if err := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffmpeg, args...).Run(); err == nil {
			return
		}
	}
	e.runGen(t, file, args)
}

func TestIntegrationPlexBoostDialogEveryAudioLayout(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	for i, clip := range audioEffectClips() {
		t.Run(clip.name, func(t *testing.T) {
			t.Parallel()
			checkAudioEffectClip(t, e, i, clip)
		})
	}
}

func checkAudioEffectClip(t *testing.T, e *realEnv, i int, clip audioEffectClip) {
	ctx := context.Background()
	file := fmt.Sprintf("fx%d.%s", i, clip.ext)
	clip.generate(t, e, file)
	probed, err := e.m.Probe(ctx, e.url(file))
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	info := *probed
	info.Streams = slices.Clone(info.Streams)
	stream := -1
	if clip.prep != nil {
		stream = clip.prep(&info)
	}
	a := pickAudio(info, stream)
	for _, mapping := range []string{"dialogue", "night", "both"} {
		on := true
		channels := 0
		if a != nil {
			channels = a.Channels
		}
		filters := trackprefs.Rules{PlexBoostDialog: mapping}.AudioFiltersForPlayback(channels, trackprefs.AudioProcessing{PlexBoostDialog: &on})
		for _, run := range []struct {
			name  string
			caps  core.ClientCaps
			dash  bool
			start time.Duration
		}{
			{name: "hls", caps: appleTV},
			{name: "hls resume", caps: appleTV, start: 4 * time.Second},
			{name: "dash", caps: plexWeb, dash: true},
		} {
			t.Run(mapping+"/"+run.name, func(t *testing.T) {
				o := allow()
				o.AudioStream = stream
				o.AudioFilters = filters
				d := e.m.Decide(info, run.caps, o)
				if a == nil {
					if len(d.AudioFilters) != 0 || d.AppliedAudioEffects() != 0 {
						t.Fatalf("no audio, yet effects %v", d.AudioFilters)
					}
				} else if d.AudioCopy || !slices.Equal(d.AudioFilters, filters) || d.AppliedAudioEffects() != wantedAudioEffects(mapping) {
					t.Fatalf("decision does not apply %s: copy=%v filters=%v effects=%b", mapping, d.AudioCopy, d.AudioFilters, d.AppliedAudioEffects())
				}
				id := strings.NewReplacer(" ", "-", "(", "", ")", "", "/", "-").Replace(fmt.Sprintf("fx%d-%s-%s", i, mapping, run.name))
				req := core.HLSRequest{SessionID: id, InputURL: e.url(file), Info: info, Decision: d, StartOffset: run.start}
				if run.dash {
					req.Protocol = core.ProtocolDASH
				}
				hs, err := e.m.StartHLS(ctx, req)
				if err != nil {
					t.Fatalf("start: %v", err)
				}
				defer e.m.Stop(id)
				s := hs.(*Session)
				var media []byte
				var name string
				switch {
				case run.dash && a != nil:
					media = append(dashFetch(t, s, 1, InitSegment), dashFetch(t, s, 1, 0)...)
					name = id + ".mp4"
				case run.dash:
					media = append(dashFetch(t, s, 0, InitSegment), dashFetch(t, s, 0, 0)...)
					name = id + ".mp4"
				default:
					media = effectSegment(t, s, int(run.start/(4*time.Second)))
					name = id + ".ts"
				}
				streams := e.probeFile(t, e.writeTemp(t, name, media))
				got := -1
				for _, ps := range streams {
					if ps.CodecType == "audio" {
						got = ps.Channels
					}
				}
				want := -1
				if a != nil {
					want = decisionAudioChannels(d, a)
				}
				if got != want {
					t.Fatalf("output audio channels %d, want %d (decision %s)", got, want, d.Reason)
				}
				if a != nil {
					t.Logf("%s %dch %q -> %s %dch, filters %v", a.Codec, a.Channels, a.ChannelLayout, d.AudioCodec, got, d.AudioFilters)
				}
			})
		}
	}
}

func wantedAudioEffects(mapping string) core.AudioEffects {
	switch mapping {
	case "night":
		return core.AudioNightMode
	case "both":
		return core.AudioDialogueBoost | core.AudioNightMode
	}
	return core.AudioDialogueBoost
}

// effectSegment fetches HLS segment n and reports ffmpeg's error output
// when it is not produced.
func effectSegment(t *testing.T, s *Session, n int) []byte {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeSegment(rec, mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), n), n)
	if rec.Code != http.StatusOK {
		t.Fatalf("segment %d: HTTP %d; ffmpeg: %s", n, rec.Code, sessionStderr(s))
	}
	body := rec.Body.Bytes()
	if unit := segmentPadding(s.container); unit != nil {
		for len(body) >= len(unit) && string(body[:len(unit)]) == string(unit) {
			body = body[len(unit):]
		}
	}
	return body
}

func dashFetch(t *testing.T, s *Session, rep, n int) []byte {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if n == InitSegment {
		s.ServeInit(rec, req, rep)
	} else {
		s.ServeMedia(rec, req, rep, n)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("DASH rep %d segment %d: HTTP %d; ffmpeg: %s", rep, n, rec.Code, sessionStderr(s))
	}
	return rec.Body.Bytes()
}

func sessionStderr(s *Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		return ""
	}
	return s.cur.stderr.String()
}

// A copied track cannot carry an effect. The command keeps the copy
// without a filter, and the decision reports no effect applied.
func TestCopiedAudioDropsRequestedEffects(t *testing.T) {
	info := mustParse(t, "mp4_h264_aac.json")
	d := Decide(info, appleTV, allow(), Policy{})
	if !d.AudioCopy {
		t.Fatalf("fixture no longer copies audio: %+v", d)
	}
	d.AudioFilters = []string{"speechnorm=l=1", "acompressor=threshold=0.125:ratio=4:attack=20:release=250:makeup=2"}
	args := buildArgs(baseSpec(info, d))
	if slices.Contains(args, "-af") || argValue(args, "-c:a") != "copy" || d.AppliedAudioEffects() != 0 {
		t.Fatalf("copied audio with effects: effects=%b args=%v", d.AppliedAudioEffects(), args)
	}
}
