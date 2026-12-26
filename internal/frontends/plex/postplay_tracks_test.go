package plex

import (
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// warmReleasePlayback serves completed warm-up probes with the release each
// describes, as the playback manager does once a detail open, a Play tap or
// the next-episode warm-up has probed the file Auto will play.
type warmReleasePlayback struct {
	core.Playback
	warm map[core.RatingKey]warmReleaseProbe
}

type warmReleaseProbe struct {
	info    core.MediaInfo
	release string
}

func (p *warmReleasePlayback) WarmProbeInfo(_ *core.User, _ core.ClientCaps, key core.RatingKey) (core.MediaInfo, bool) {
	w, ok := p.warm[key]
	return w.info, ok
}

func (p *warmReleasePlayback) WarmProbeRelease(_ *core.User, _ core.ClientCaps, key core.RatingKey) (core.MediaInfo, string, bool) {
	w, ok := p.warm[key]
	return w.info, w.release, ok
}

var postPlayProbe = core.MediaInfo{Container: "mkv", Duration: bbE2.Runtime, Streams: []core.StreamInfo{
	{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, FrameRate: 23.976},
	{Index: 1, Type: "audio", Codec: "eac3", Language: "en", Channels: 6, Default: true},
	{Index: 2, Type: "subtitle", Codec: "subrip", Language: "en"},
}}

func trackFacts(t *testing.T, item map[string]any) (video, audioLang string, subs int) {
	t.Helper()
	_, part := firstRawMediaAndPart(t, item)
	tracks, _ := part["Stream"].([]any)
	for _, raw := range tracks {
		st := raw.(map[string]any)
		switch st["streamType"] {
		case float64(1):
			video, _ = st["codec"].(string)
		case float64(2):
			if audioLang == "" {
				audioLang, _ = st["languageCode"].(string)
			}
		case float64(3):
			subs++
		}
	}
	return
}

// Once a warm-up has probed the file Auto plays, every metadata response for
// that title lists its streams: the pre-play detail fetch and the next item
// of the play queue a Plex app advances to after post-play. Before, Auto
// kept the estimate of the cached lead whenever the warm-up had opened a
// different release, so the app saw no video and an "Unknown" audio track,
// no subtitles, and asked for a transcode.
func TestNextEpisodeMetadataUsesWarmProbe(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listed  core.Release
		release string
	}{
		{"auto lists warm release", core.Release{ID: "rel-a", Name: "Boundary.Bay.S01E02.1080p"}, "rel-a"},
		{"auto lists other release", core.Release{ID: "rel-b", Name: "Boundary.Bay.S01E02.720p"}, "rel-a"},
		{"auto placeholder", core.Release{ID: core.VersionSelectorPrefix + "auto"}, "rel-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			estimate := core.MediaInfo{Estimated: true, Duration: bbE2.Runtime, Container: "mkv"}
			f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{
				bbE1.Key: {{ID: core.KindAutoVersionID, Auto: true, Release: core.Release{ID: "rel-e1"}, Info: estimate}},
				bbE2.Key: {{ID: core.KindAutoVersionID, Auto: true, Release: tc.listed, Info: estimate}},
			}})
			f.srv.setPlayback(&warmReleasePlayback{Playback: f.playback, warm: map[core.RatingKey]warmReleaseProbe{bbE2.Key: {info: postPlayProbe, release: tc.release}}})
			headers := append([]string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Device", "SHIELD Android TV"}, jsonAccept...)
			// Pre-play: the next episode's own metadata.
			rec := f.get(t, "/library/metadata/"+bbE2.Key.String()+"?includeStreams=1&checkFiles=1", headers...)
			if rec.Code != http.StatusOK {
				t.Fatal(rec.Body.String())
			}
			if video, lang, subs := trackFacts(t, decodeSectionItemsRaw(t, rec.Body.Bytes())[bbE2.Key.String()]); video != "h264" || lang != "eng" || subs != 1 {
				t.Fatalf("pre-play metadata: video=%q audio=%q subtitles=%d, want the probed h264/eng/1", video, lang, subs)
			}
			// Post-play: the next row of the queue the app started on episode 1.
			rec = f.request(t, http.MethodPost, "/playQueues?type=video&continuous=1&own=1&uri="+urlEsc("server://0123456789abcdef0123456789abcdef01234567/com.plexapp.plugins.library/library/metadata/"+bbE1.Key.String()), map[string]string{"Accept": "application/json", "X-Plex-Product": "Plex for Android (TV)", "X-Plex-Platform": "Android", "X-Plex-Device": "SHIELD Android TV"})
			rows := decodeSectionItemsRaw(t, rec.Body.Bytes())
			if rows[bbE2.Key.String()] == nil {
				t.Fatalf("queue has no next episode: %s", rec.Body.String())
			}
			if video, lang, subs := trackFacts(t, rows[bbE2.Key.String()]); video != "h264" || lang != "eng" || subs != 1 {
				t.Fatalf("next queue item: video=%q audio=%q subtitles=%d, want the probed h264/eng/1", video, lang, subs)
			}
		})
	}
}
