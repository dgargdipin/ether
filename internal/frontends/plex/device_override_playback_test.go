package plex

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestAndroidTVDeviceOverrideDecision(t *testing.T) {
	on := true
	const clientID = "xiaomi-tv"
	const device = "Xiaomi TV Box"
	extra := strings.Replace(androidDirectAndStreamProfile, "%s", "mkv", 1) +
		"+add-limitation(scope=videoAudioCodec&scopeName=truehd&type=upperBound&name=audio.channels&value=6)" +
		"+add-limitation(scope=videoCodec&scopeName=hevc&type=notMatch&name=video.DOVIProfile&value=8)"

	for _, tc := range []struct {
		name, codec, container string
		mde, override, direct  bool
		want                   core.DecisionKind
	}{
		{"MDE TrueHD 7.1", "truehd", "mkv", true, true, true, core.DecisionDirectPlay},
		{"named profile TrueHD 7.1", "truehd", "mkv", false, true, true, core.DecisionDirectPlay},
		{"EAC3 file on on-demand source", "eac3", "mkv", true, true, true, core.DecisionDirectPlay},
		{"AAC retained from built-ins", "aac", "mkv", false, true, true, core.DecisionDirectPlay},
		{"unknown source container", "truehd", "avi", false, true, true, core.DecisionRemux},
		{"client requests segmented delivery", "truehd", "mkv", true, true, false, core.DecisionRemux},
		{"unedited profile", "truehd", "mkv", false, false, true, core.DecisionRemux},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(func(d *testServerDeps) {
				base := depsConfig(d)
				setDepsConfig(d, func() config.Config {
					c := base()
					if tc.override {
						c.Clients.Overrides = []core.ClientCapabilityOverride{{
							Platform: "Android", Device: device, DolbyVision: &on, AudioCodecs: []string{"truehd", "eac3"},
						}}
					}
					return c
				})
			})
			t.Cleanup(func() { _ = f.srv.Close() })
			f.srv.setTranscoder(&realDecider{f.trans})
			f.playback.resolution = &core.Resolution{Release: core.Release{ID: "android-tv-usenet", Protocol: "usenet"}}
			channels := map[string]int{"truehd": 8, "eac3": 6, "aac": 2}[tc.codec]
			f.playback.info = core.MediaInfo{Container: tc.container, BitrateKbps: 6000, Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: "smpte2084",
					DolbyVision: true, DolbyVisionProfile: 8, DolbyVisionCompatibilityID: 1},
				{Index: 1, Type: "audio", Codec: tc.codec, Channels: channels, Default: true, Language: "eng"},
			}}
			// A remembered failure must not silently reverse an affirmative
			// owner edit. Seed both hints synchronously, with no stall timer.
			if tc.codec == "eac3" {
				// Prove the audio edit protects direct play on its own.
				v := &f.playback.info.Streams[0]
				v.DolbyVision, v.DolbyVisionProfile, v.DolbyVisionCompatibilityID = false, 0, 0
			}
			pr := &Request{ClientID: clientID, User: &ownerUser}
			f.srv.starts.Remember(surroundHintKey(pr), f.srv.now())
			f.srv.starts.Remember(frontend.StartHintKey{UserID: ownerUser.ID, ClientID: clientID, Key: fightClub.Key}, f.srv.now())

			q := url.Values{
				"path": {"/library/metadata/" + fightClub.Key.String()}, "protocol": {"hls"},
				"directPlay": {"0"}, "directStream": {"1"}, "directStreamAudio": {"1"}, "subtitles": {"none"},
				"maxAudioChannels": {"6"}, "X-Plex-Client-Profile-Name": {"Generic"}, "X-Plex-Client-Profile-Extra": {extra},
			}
			if tc.direct {
				q.Set("directPlay", "1")
			}
			if tc.mde {
				q.Set("hasMDE", "1")
			}
			if tc.codec == "aac" {
				q.Del("maxAudioChannels")
			}
			headers := append(slices.Clone(jsonAccept), "X-Plex-Product", "Plex for Android (TV)",
				"X-Plex-Platform", "Android", "X-Plex-Device", "Android TV", "X-Plex-Client-Identifier", clientID)
			for i, identity := range [][]string{{"X-Plex-Device-Name", device}, {"X-Plex-Model", device}} {
				session := []string{"by-name", "by-model"}[i]
				q.Set("session", session)
				rec := f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), append(slices.Clone(headers), identity...)...)
				entry, ok := f.srv.transcodes.get(session)
				if rec.Code != http.StatusOK || !ok {
					t.Fatalf("decision %d, stored %v: %s", rec.Code, ok, rec.Body.String())
				}
				got := entry.decision
				if tc.override && (!entry.caps.SupportsAudio("aac") || !entry.caps.SupportsAudio("ac3")) {
					t.Fatalf("audio edit discarded built-in formats: %v", entry.caps.AudioCodecs)
				}
				if tc.want == core.DecisionDirectPlay {
					mc := decodeJSON(t, rec)
					if mc["mdeDecisionCode"] != float64(1000) && mc["directPlayDecisionCode"] != float64(1000) {
						t.Fatalf("%s did not advertise direct play: %s", session, rec.Body.String())
					}
				}
				if got.Kind != tc.want || (tc.want == core.DecisionDirectPlay && (!got.AudioCopy || got.AudioCodec != tc.codec || got.StripDolbyVision)) {
					t.Fatalf("%s got %+v, want %s", session, got, tc.want)
				}
				if tc.codec == "truehd" && tc.want == core.DecisionRemux && got.AudioCopy {
					t.Fatalf("segmented output cannot carry TrueHD: %+v", got)
				}
			}
			if tc.mde && tc.direct && tc.codec == "truehd" {
				// The same source takes a different path if the client opens
				// a playlist with an AAC-only streaming target after MDE.
				q.Set("X-Plex-Client-Profile-Extra", strings.Replace(extra, "audioCodec=mp3,aac,ac3,eac3,dts,flac,vorbis", "audioCodec=aac", 1))
				rec := f.get(t, "/video/:/transcode/universal/start.m3u8?"+q.Encode(), headers...)
				f.trans.mu.Lock()
				encode, ok := f.trans.sessions[q.Get("session")]
				f.trans.mu.Unlock()
				if rec.Code != http.StatusOK || !ok {
					t.Fatalf("playlist start %d, stream %v: %s", rec.Code, ok, rec.Body.String())
				}
				if got := encode.req.Decision; got.AudioCodec != "aac" || got.AudioCopy || got.AudioStream != 1 {
					t.Fatalf("explicit HLS fallback should encode the same input track to AAC: %+v", got)
				}
			}

		})
	}
}

func TestStartRechecksDeviceOverrideAfterDecision(t *testing.T) {
	override := []core.ClientCapabilityOverride{{
		Device: "Living room", AudioCodecs: []string{"truehd"},
	}}
	f := newFixture(func(d *testServerDeps) {
		base := depsConfig(d)
		setDepsConfig(d, func() config.Config {
			c := base()
			c.Clients.Overrides = override
			return c
		})
	})
	t.Cleanup(func() { _ = f.srv.Close() })
	key := fightClub.Key
	owner := &Request{User: &ownerUser, Product: "Plex for Android (TV)", Platform: "Android", DeviceName: "Living room", ClientID: "tv"}
	parse := func(endpoint string, pr *Request) playRequest {
		r := httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/"+endpoint+"?session=tv&path=/library/metadata/"+key.String()+"&protocol=hls", nil)
		p, err := f.srv.parsePlayRequest(r.WithContext(withRequest(r.Context(), pr)))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	requested := parse("decision", owner)
	f.srv.transcodes.put(&transcodeEntry{id: "tv", userID: ownerUser.ID, clientID: owner.ClientID, key: key,
		requested: requested, caps: requested.caps, subtitle: -1, updatedAt: f.srv.now()})
	loader := &Request{User: &ownerUser, ClientID: owner.ClientID}
	start := parse("start.m3u8", loader)
	if !start.caps.OwnerPlayback.SupportsAudio("truehd") || !start.sameSettings(requested) {
		t.Fatal("start without device headers should inherit the bound device edit")
	}
	override = nil
	start = parse("start.m3u8", loader)
	if start.caps.OwnerPlayback.SupportsAudio("truehd") || start.sameSettings(requested) {
		t.Fatal("start should re-plan after the owner removes the edit")
	}
}
