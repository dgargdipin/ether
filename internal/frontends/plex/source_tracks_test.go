package plex

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

type preparedPlexSubtitles struct {
	testSubtitleCatalog
	selectByDefault bool
	materializedURL string
}

func (c preparedPlexSubtitles) ProjectSourceTracks(_ context.Context, req frontend.SourceTrackRequest) frontend.MediaInfo {
	if req.ReleaseID != "debrid-459" || req.Media.Estimated || req.Media.StreamListIncomplete {
		return req.Media
	}
	info := core.CloneMediaInfo(req.Media)
	suffix := ".play"
	if req.RequestedAt.IsZero() {
		suffix = ".detail"
	}
	track := core.StreamInfo{Type: "subtitle", Codec: "srt", Language: "nl", External: true,
		ExternalURL: core.PreparedSubtitleWireKey(core.PreparedSubtitleURLPrefix + "fixture" + suffix),
		Default:     c.selectByDefault && !req.SuppressAutomaticSelection, PreparedSubtitleCacheURL: c.materializedURL}
	if c.materializedURL != "" {
		info.Streams = slices.DeleteFunc(info.Streams, func(st core.StreamInfo) bool {
			return st.ExternalURL == c.materializedURL
		})
	}
	info.Streams = append(info.Streams, core.MergeSidecars(info.Streams, []core.StreamInfo{track})...)
	return info
}

func TestFirstPlayQueueAndDecisionOfferProviderSubtitle(t *testing.T) {
	for _, automaticallySelect := range []bool{true, false} {
		t.Run(map[bool]string{true: "selected", false: "listed only"}[automaticallySelect], func(t *testing.T) {
			info := core.MediaInfo{Container: "mkv", Duration: 120 * time.Minute, BitrateKbps: 9000, Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: "en", Default: true},
				{Index: 2, Type: "audio", Codec: "aac", Channels: 2, Language: "fr"},
				{Index: 3, Type: "subtitle", Codec: "subrip", Language: "en", Default: true},
			}}
			f, _, prefs := newIssue459Fixture(t, info, "nl")
			rules := trackprefs.Default()
			rules.SubtitleMode = "always"
			rules.SubtitleLanguages = []string{"nl"}
			rules.AudioLanguages = []string{"fr"}
			if err := prefs.PutRules(t.Context(), ownerUser.ID, rules); err != nil {
				t.Fatal(err)
			}
			f.srv.setSubtitles(preparedPlexSubtitles{testSubtitleCatalog: testSubtitleCatalog{src: newFakeSubtitles()}, selectByDefault: automaticallySelect})
			f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{
				fightClub.Key: {{ID: core.KindAutoVersionID, Auto: true, Release: f.playback.resolution.Release, Info: info}},
			}})
			headers := []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android",
				"X-Plex-Client-Identifier", "first-tracks", "X-Plex-Session-Identifier", "play-first-tracks", "X-Plex-Client-Profile-Extra", androidMKVProfile}
			path := "/library/metadata/" + fightClub.Key.String()
			uri := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
			queue := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+uri, headerMap(headers...))
			detail := f.get(t, path, headers...)
			decision := f.get(t, "/video/:/transcode/universal/decision?path="+path+"&directPlay=1&directStream=1&hasMDE=1&subtitles=none&session=first-tracks", headers...)
			afterDecision := f.get(t, path, headers...)
			var wireID string
			for _, response := range []struct {
				name, body string
				status     int
			}{
				{"queue", queue.Body.String(), queue.Code},
				{"detail", detail.Body.String(), detail.Code},
				{"decision", decision.Body.String(), decision.Code},
				{"after decision", afterDecision.Body.String(), afterDecision.Code},
			} {
				if response.status != http.StatusOK {
					t.Fatalf("%s status=%d: %s", response.name, response.status, response.body)
				}
				var dutch []string
				for _, tag := range subtitleTags(response.body) {
					if streamAttr(tag, "languageCode") == "nld" || streamAttr(tag, "languageCode") == "dut" {
						dutch = append(dutch, tag)
					}
				}
				if len(dutch) != 1 || !strings.Contains(dutch[0], `key="/library/streams/`) || strings.Contains(dutch[0], `selected="1"`) != automaticallySelect {
					t.Fatalf("%s provider track: %q; tracks: %v", response.name, dutch, subtitleTags(response.body))
				}
				id := streamAttr(dutch[0], "id")
				if wireID == "" {
					wireID = id
				}
				if id == "" || id != wireID || streamAttr(dutch[0], "key") != "/library/streams/"+wireID {
					t.Fatalf("%s changed the provider stream id: got %q, want %q", response.name, id, wireID)
				}
				if automaticallySelect && selectedTag(subtitleTags(response.body)) != dutch[0] {
					t.Fatalf("%s selected another subtitle", response.name)
				}
				var selectedAudio []string
				for _, tag := range streamTagRe.FindAllString(response.body, -1) {
					if streamAttr(tag, "streamType") == "2" && streamAttr(tag, "selected") == "1" {
						selectedAudio = append(selectedAudio, streamAttr(tag, "languageCode"))
					}
				}
				if len(selectedAudio) != 1 || selectedAudio[0] != "fra" {
					t.Fatalf("%s selected audio: %v, want one French stream", response.name, selectedAudio)
				}
			}
			if strings.Contains(decision.Body.String(), `decision="burn"`) {
				t.Fatal("provider subtitle changed the video delivery")
			}
		})
	}
}

func TestPreparedPlexTrackKeepsMaterializedSubtitleSelection(t *testing.T) {
	const cached = "ether-subtitle:dutch-cache"
	media := core.MediaInfo{Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264"},
		{Index: 1, Type: "subtitle", Language: "fr", Codec: "srt", External: true, ExternalURL: "ether-subtitle:french"},
		{Index: 2, Type: "subtitle", Language: "nl", Codec: "srt", External: true, ExternalURL: cached},
		{Index: 3, Type: "subtitle", Language: "de", Codec: "srt", External: true, ExternalURL: "ether-subtitle:german"},
	}}
	for _, tc := range []struct {
		name, mode string
		automatic  bool
	}{{"automatic", "sidecar", true}, {"listed only", "sidecar", false}, {"burn", "burn", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, subs := newSubtitleFixture(t)
			f.srv.setSubtitles(preparedPlexSubtitles{testSubtitleCatalog: testSubtitleCatalog{src: subs},
				selectByDefault: tc.automatic, materializedURL: cached})
			pr := &Request{User: &ownerUser, ClientID: "test-client"}
			info, sel := f.srv.projectPreparedPlexTracks(t.Context(), pr, &fightClub, media,
				core.Release{ID: "debrid-459"}, "", "", time.Now(), time.Now(),
				selection{subtitleSet: true, subtitle: 2}, false, tc.mode)
			if !sel.subtitleSet || sel.subtitle < 0 || sel.subtitle >= len(info.Streams) ||
				info.Streams[sel.subtitle].Language != "nl" || !core.IsPreparedSourceTrack(info.Streams[sel.subtitle].ExternalURL) {
				t.Fatalf("selection %+v did not follow the materialized Dutch track: %v", sel, info.Streams)
			}
		})
	}
}

type countingPreparedPlexSubtitles struct {
	testSubtitleCatalog
	reads int
}

func (c *countingPreparedPlexSubtitles) OpenPreparedSubtitle(_ context.Context, access frontend.SessionAccess, playID, id, format string) (io.ReadCloser, string, error) {
	c.reads++
	if access.Viewer == nil || access.Viewer.ID != ownerUser.ID || access.Device.ID != "client-1" || access.Item != fightClub.Key ||
		playID != "prepared-play" || id != core.PreparedSubtitleURLPrefix+"head-fixture" || format != "srt" {
		return nil, "", core.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(sampleSRT)), format, nil
}

func TestPreparedSubtitleUniversalHeadDoesNotFetch(t *testing.T) {
	for _, path := range []string{"/video/:/transcode/universal/subtitles", "/subtitles/:/transcode/universal/start"} {
		t.Run(path, func(t *testing.T) {
			f, subs := newSubtitleFixture(t)
			reader := &countingPreparedPlexSubtitles{testSubtitleCatalog: testSubtitleCatalog{src: subs}}
			f.srv.setSubtitles(reader)
			f.srv.transcodes.put(&transcodeEntry{
				id: "prepared-head", playID: "prepared-play", userID: ownerUser.ID, clientID: "client-1",
				key: fightClub.Key, subtitle: 0, updatedAt: f.srv.now(),
				info: frontend.MediaInfo{Streams: []frontend.StreamInfo{{
					Type: "subtitle", Codec: "srt", Language: "nl", External: true, ExternalURL: core.PreparedSubtitleURLPrefix + "head-fixture",
				}}},
			})
			target := path + "?session=prepared-head&format=srt"
			head := f.request(t, http.MethodHead, target, nil)
			if head.Code != http.StatusOK || head.Body.Len() != 0 || reader.reads != 0 {
				t.Fatalf("HEAD status=%d body=%q reads=%d", head.Code, head.Body.String(), reader.reads)
			}
			get := f.get(t, target)
			if get.Code != http.StatusOK || get.Body.String() != sampleSRT || reader.reads != 1 {
				t.Fatalf("GET status=%d body=%q reads=%d", get.Code, get.Body.String(), reader.reads)
			}
		})
	}
}
