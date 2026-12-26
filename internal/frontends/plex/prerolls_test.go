package plex

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type fakePrerolls struct {
	mu      sync.Mutex
	clip    *core.PrerollClip
	thumb   string
	reqs    []core.PrerollRequest
	started []core.PrerollPlay
	actives int
}

func (f *fakePrerolls) Active(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actives++
	return f.clip != nil
}

func (f *fakePrerolls) Pick(_ context.Context, req core.PrerollRequest) (core.PrerollClip, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	if f.clip == nil || req.Resume {
		return core.PrerollClip{}, false
	}
	return *f.clip, true
}

func (f *fakePrerolls) Clip(_ context.Context, key core.RatingKey) (core.PrerollClip, bool) {
	if f.clip == nil || key != f.clip.Key {
		return core.PrerollClip{}, false
	}
	return *f.clip, true
}

func (f *fakePrerolls) Thumb(context.Context, core.RatingKey) (string, bool) {
	return f.thumb, f.thumb != ""
}

func (f *fakePrerolls) Started(_ context.Context, play core.PrerollPlay) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, play)
}

// With no pre-roll configured, play queues must be byte-identical to a
// server without the feature (owner bar).
func TestPrerollAbsentLeavesPlayQueuesByteIdentical(t *testing.T) {
	uri := "server://0123456789abcdef0123456789abcdef01234567/com.plexapp.plugins.library/library/metadata/" + fightClub.Key.String()
	targets := []string{
		"/playQueues?type=video&extrasPrefixCount=1&uri=" + urlEsc(uri) + "&key=" + urlEsc("/library/metadata/"+fightClub.Key.String()),
		"/playQueues?type=video&uri=" + urlEsc(uri),
		"/playQueues?type=video&continuous=1&uri=" + urlEsc("server://0123456789abcdef0123456789abcdef01234567/com.plexapp.plugins.library/library/metadata/"+bbE1.Key.String()),
	}
	run := func(p core.Prerolls) [][]byte {
		f, _, _ := extrasFixture(t)
		f.srv.setPrerolls(p)
		// Artwork colours fill in the background on first sight; they are
		// unrelated to pre-rolls, so keep them out of the comparison.
		f.srv.setUltra(nil)
		var out [][]byte
		for _, target := range targets {
			for _, accept := range []string{"application/json", "application/xml"} {
				rec := f.request(t, http.MethodPost, target, map[string]string{"Accept": accept})
				out = append(out, rec.Body.Bytes())
			}
		}
		return out
	}
	without := run(nil)
	none := &fakePrerolls{}
	with := run(none)
	for i := range without {
		if !bytes.Equal(without[i], with[i]) {
			j := 0
			for j < len(without[i]) && j < len(with[i]) && without[i][j] == with[i][j] {
				j++
			}
			t.Fatalf("response %d differs at %d: %q vs %q", i, j, without[i][max(0, j-80):min(len(without[i]), j+80)], with[i][max(0, j-80):min(len(with[i]), j+80)])
		}
	}
	if none.actives == 0 || len(none.reqs) != 0 {
		t.Fatalf("with no pre-roll: %d activity checks, %d selections", none.actives, len(none.reqs))
	}
}

func TestPrerollPlayQueueAndDirectPlay(t *testing.T) {
	dir := t.TempDir()
	clipPath := filepath.Join(dir, "1.mp4")
	payload := bytes.Repeat([]byte("preroll!"), 512)
	if err := os.WriteFile(clipPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	clip := core.PrerollClip{Key: core.PrerollKey(1), Name: "Halloween sting", Path: clipPath, Duration: 9500 * time.Millisecond,
		Width: 1920, Height: 1080, BitrateKbps: 6000, Size: int64(len(payload)), Order: core.PrerollBeforeTrailers, UpdatedAt: time.Unix(1700000000, 0)}
	f, _, wp := extrasFixture(t)
	pre := &fakePrerolls{clip: &clip}
	f.srv.setPrerolls(pre)
	uri := "server://0123456789abcdef0123456789abcdef01234567/com.plexapp.plugins.library/library/metadata/" + fightClub.Key.String()
	queue := func(target string) []string {
		t.Helper()
		mc := decodeJSON(t, f.request(t, http.MethodPost, target, map[string]string{"Accept": "application/json"}))
		var keys []string
		for _, it := range mc["Metadata"].([]any) {
			keys = append(keys, it.(map[string]any)["ratingKey"].(string))
		}
		if mc["playQueueSelectedMetadataItemID"] != keys[0] {
			t.Fatalf("playback must start at the first prefix item: %v", mc["playQueueSelectedMetadataItemID"])
		}
		return keys
	}
	// Before the Cinema Trailer, then the feature.
	keys := queue("/playQueues?type=video&extrasPrefixCount=1&uri=" + urlEsc(uri) + "&key=" + urlEsc("/library/metadata/"+fightClub.Key.String()))
	if want := []string{clip.Key.String(), alienTrailer.Key.String(), fightClub.Key.String()}; !equalStrings(keys, want) {
		t.Fatalf("queue %v, want %v", keys, want)
	}
	// After the trailer when the rule says so.
	clip.Order = core.PrerollAfterTrailers
	keys = queue("/playQueues?type=video&extrasPrefixCount=1&uri=" + urlEsc(uri) + "&key=" + urlEsc("/library/metadata/"+fightClub.Key.String()))
	if want := []string{alienTrailer.Key.String(), clip.Key.String(), fightClub.Key.String()}; !equalStrings(keys, want) {
		t.Fatalf("queue %v, want %v", keys, want)
	}
	// No extrasPrefixCount: the pre-roll still plays on a fresh play.
	keys = queue("/playQueues?type=video&uri=" + urlEsc(uri))
	if want := []string{clip.Key.String(), fightClub.Key.String()}; !equalStrings(keys, want) {
		t.Fatalf("queue %v, want %v", keys, want)
	}
	if req := pre.reqs[len(pre.reqs)-1]; req.Resume || req.Feature == nil || req.Feature.Key != fightClub.Key || req.Viewer == nil || req.Device == "" {
		t.Fatalf("selection request %+v", req)
	}
	// A saved resume point without extrasPrefixCount is a resume: no pre-roll.
	f.state.set(ownerUser.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: time.Minute})
	mc := decodeJSON(t, f.request(t, http.MethodPost, "/playQueues?type=video&uri="+urlEsc(uri), map[string]string{"Accept": "application/json"}))
	if mc["playQueueTotalCount"].(float64) != 1 {
		t.Fatalf("resume got a pre-roll: %v", mc)
	}
	f.state.set(ownerUser.ID, core.WatchStatus{Key: fightClub.Key})

	// The queued pre-roll is a direct-play MP4 clip with its own thumb.
	clip.Order = core.PrerollBeforeTrailers
	mc = decodeJSON(t, f.request(t, http.MethodPost, "/playQueues?type=video&uri="+urlEsc(uri), map[string]string{"Accept": "application/json"}))
	item := mc["Metadata"].([]any)[0].(map[string]any)
	if item["type"] != "clip" || item["title"] != "Halloween sting" || item["thumb"] == "" {
		t.Fatalf("pre-roll item %v", item)
	}
	media := item["Media"].([]any)[0].(map[string]any)
	if media["container"] != "mp4" || media["videoCodec"] != "h264" || media["audioCodec"] != "aac" {
		t.Fatalf("pre-roll media %v", media)
	}
	part := media["Part"].([]any)[0].(map[string]any)["key"].(string)
	before := wp.count()
	rec := f.request(t, http.MethodGet, part, map[string]string{"Range": "bytes=0-99"})
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 100 {
		t.Fatalf("pre-roll part: %d %d", rec.Code, rec.Body.Len())
	}
	_ = f.request(t, http.MethodGet, part, map[string]string{"Range": "bytes=100-"})
	pre.mu.Lock()
	started := append([]core.PrerollPlay(nil), pre.started...)
	pre.mu.Unlock()
	if len(started) == 0 || started[0].Key != clip.Key || started[0].Feature != fightClub.Key || started[0].FeatureTitle != fightClub.Title {
		t.Fatalf("pre-roll start %+v", started)
	}
	if wp.count() < before {
		t.Fatalf("feature prewarm regressed")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Plex apps refuse a queue item whose Media/Part carry no analysis ("the
// server hasn't analyzed it yet", #1691). A queued pre-roll is described like
// an analyzed PMS file: the stored description of the converted clip's Media,
// Part and Streams, before a movie and before an episode, and on its own
// metadata request. A clip not yet described, and a hosted trailer, carry
// streams too. Nothing on these paths probes a file.
func TestPrerollQueueItemIsAnalyzed(t *testing.T) {
	dir := t.TempDir()
	clipPath := filepath.Join(dir, "1.mp4")
	payload := bytes.Repeat([]byte("preroll!"), 512)
	if err := os.WriteFile(clipPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	optimized, offsets := true, false
	probed := &core.MediaInfo{
		Container: "mp4", Duration: 9520 * time.Millisecond, Size: int64(len(payload)), BitrateKbps: 6143,
		OptimizedForStreaming: &optimized, Has64bitOffsets: &offsets,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Profile: "High", Level: 41, Width: 1920, Height: 1080, FrameRate: 23.976,
				BitDepth: 8, PixelFormat: "yuv420p", BitrateKbps: 5940, Default: true},
			{Index: 1, Type: "audio", Codec: "aac", Profile: "LC", Channels: 2, ChannelLayout: "stereo", SampleRate: 48000,
				BitrateKbps: 192, Default: true},
		},
	}
	clip := core.PrerollClip{Key: core.PrerollKey(1), Name: "Halloween sting", Path: clipPath, Duration: 9500 * time.Millisecond,
		Width: 1920, Height: 1080, BitrateKbps: 6000, Size: int64(len(payload)), Order: core.PrerollBeforeTrailers,
		UpdatedAt: time.Unix(1700000000, 0), Info: probed}
	f, ex, _ := extrasFixture(t)
	f.srv.setPrerolls(&fakePrerolls{clip: &clip})
	const server = "server://0123456789abcdef0123456789abcdef01234567/com.plexapp.plugins.library/library/metadata/"

	// PMS's analyzed Media and Part attributes for a local MP4.
	wantMedia := map[string]any{
		"duration": float64(9520), "bitrate": float64(6143), "width": float64(1920), "height": float64(1080),
		"aspectRatio": 1.78, "audioChannels": float64(2), "audioCodec": "aac", "videoCodec": "h264",
		"videoResolution": "1080", "container": "mp4", "videoFrameRate": "24p", "videoProfile": "high",
		"audioProfile": "lc", "optimizedForStreaming": float64(1), "has64bitOffsets": false,
	}
	wantPart := map[string]any{
		"duration": float64(9520), "size": float64(len(payload)), "container": "mp4", "videoProfile": "high",
		"audioProfile": "lc", "optimizedForStreaming": true, "has64bitOffsets": false,
	}
	wantVideo := map[string]any{
		"streamType": float64(1), "codec": "h264", "index": float64(0), "width": float64(1920), "height": float64(1080),
		"frameRate": 23.976, "level": float64(41), "profile": "high", "bitDepth": float64(8), "bitrate": float64(5940),
		"chromaSubsampling": "4:2:0", "default": true,
	}
	wantAudio := map[string]any{
		"streamType": float64(2), "codec": "aac", "index": float64(1), "channels": float64(2), "samplingRate": float64(48000),
		"bitrate": float64(192), "audioChannelLayout": "stereo", "profile": "lc", "selected": true, "default": true,
	}
	check := func(label string, item map[string]any, checked bool) {
		t.Helper()
		if item["ratingKey"] != clip.Key.String() || item["type"] != "clip" {
			t.Fatalf("%s: first item is not the pre-roll: %v", label, item)
		}
		media := item["Media"].([]any)[0].(map[string]any)
		for k, v := range wantMedia {
			if media[k] != v {
				t.Errorf("%s: Media %s = %v, want %v", label, k, media[k], v)
			}
		}
		if media["id"] == nil || media["id"] == float64(0) {
			t.Errorf("%s: Media id %v", label, media["id"])
		}
		part := media["Part"].([]any)[0].(map[string]any)
		for k, v := range wantPart {
			if part[k] != v {
				t.Errorf("%s: Part %s = %v, want %v", label, k, part[k], v)
			}
		}
		for _, k := range []string{"id", "key", "file"} {
			if part[k] == nil || part[k] == "" || part[k] == float64(0) {
				t.Errorf("%s: Part %s missing: %v", label, k, part)
			}
		}
		if checked && (part["exists"] != true || part["accessible"] != true) {
			t.Errorf("%s: checked Part must exist and be accessible: %v", label, part)
		}
		streams, _ := part["Stream"].([]any)
		if len(streams) != 2 {
			t.Fatalf("%s: Part streams %v", label, part["Stream"])
		}
		for i, want := range []map[string]any{wantVideo, wantAudio} {
			st := streams[i].(map[string]any)
			for k, v := range want {
				if st[k] != v {
					t.Errorf("%s: Stream %d %s = %v, want %v", label, i, k, st[k], v)
				}
			}
			if st["id"] == nil || st["id"] == float64(0) || st["displayTitle"] == nil || st["displayTitle"] == "" {
				t.Errorf("%s: Stream %d identity %v", label, i, st)
			}
		}
	}
	for _, tc := range []struct{ label, target string }{
		{"movie queue", "/playQueues?type=video&uri=" + urlEsc(server+fightClub.Key.String())},
		{"movie cinema queue", "/playQueues?type=video&extrasPrefixCount=1&uri=" + urlEsc(server+fightClub.Key.String()) +
			"&key=" + urlEsc("/library/metadata/"+fightClub.Key.String())},
		{"episode queue", "/playQueues?type=video&uri=" + urlEsc(server+bbE1.Key.String())},
	} {
		mc := decodeJSON(t, f.request(t, http.MethodPost, tc.target, map[string]string{"Accept": "application/json"}))
		check(tc.label, mc["Metadata"].([]any)[0].(map[string]any), false)
		// XML clients read the same Stream elements under the Part.
		xml := f.request(t, http.MethodPost, tc.target, map[string]string{"Accept": "application/xml"}).Body.String()
		start := strings.Index(xml, `ratingKey="`+clip.Key.String()+`"`)
		end := strings.Index(xml[max(start, 0):], "</Video>")
		if start < 0 || end < 0 || strings.Count(xml[start:start+end], "<Stream ") != 2 {
			t.Fatalf("%s: XML pre-roll item without streams: %s", tc.label, xml)
		}
	}
	mc := decodeJSON(t, f.request(t, http.MethodGet, "/library/metadata/"+clip.Key.String()+"?checkFiles=1", map[string]string{"Accept": "application/json"}))
	check("metadata", mc["Metadata"].([]any)[0].(map[string]any), true)

	// A clip converted before descriptions were stored, and not yet
	// described by the online backfill, is described from what conversion
	// guarantees (prerolls.convertArgs) and the facts stored at publication.
	clip.Info = nil
	notDescribed := map[string]map[string]any{
		"Media": {
			"duration": float64(9500), "bitrate": float64(6000), "width": float64(1920), "height": float64(1080),
			"audioChannels": float64(2), "audioCodec": "aac", "videoCodec": "h264", "container": "mp4",
			"videoProfile": "high", "audioProfile": "lc", "optimizedForStreaming": float64(1),
		},
		"video": {
			"streamType": float64(1), "codec": "h264", "index": float64(0), "width": float64(1920), "height": float64(1080),
			"level": float64(41), "profile": "high", "bitDepth": float64(8), "chromaSubsampling": "4:2:0", "default": true,
		},
		"audio": {
			"streamType": float64(2), "codec": "aac", "index": float64(1), "channels": float64(2), "samplingRate": float64(48000),
			"audioChannelLayout": "stereo", "profile": "lc", "selected": true, "default": true,
		},
	}
	for _, target := range []string{
		"/playQueues?type=video&uri=" + urlEsc(server+fightClub.Key.String()),
		"/playQueues?type=video&uri=" + urlEsc(server+bbE1.Key.String()),
	} {
		mc = decodeJSON(t, f.request(t, http.MethodPost, target, map[string]string{"Accept": "application/json"}))
		item := mc["Metadata"].([]any)[0].(map[string]any)
		if item["ratingKey"] != clip.Key.String() {
			t.Fatalf("not described: first item is not the pre-roll: %v", item)
		}
		media := item["Media"].([]any)[0].(map[string]any)
		for k, v := range notDescribed["Media"] {
			if media[k] != v {
				t.Errorf("not described: Media %s = %v, want %v", k, media[k], v)
			}
		}
		part := media["Part"].([]any)[0].(map[string]any)
		streams, _ := part["Stream"].([]any)
		if len(streams) != 2 {
			t.Fatalf("not described: Part streams %v", part)
		}
		for i, kind := range []string{"video", "audio"} {
			st := streams[i].(map[string]any)
			for k, v := range notDescribed[kind] {
				if st[k] != v {
					t.Errorf("not described: %s %s = %v, want %v", kind, k, st[k], v)
				}
			}
			// The frame rate and the bitrates follow the source; they are
			// not stated until the converted file is described.
			for _, k := range []string{"frameRate", "bitrate"} {
				if st[k] != nil {
					t.Errorf("not described: %s %s = %v, conversion does not fix it", kind, k, st[k])
				}
			}
			if st["id"] == nil || st["id"] == float64(0) {
				t.Errorf("not described: %s identity %v", kind, st)
			}
		}
	}

	// Hosted trailers are described the same way, with only what their
	// source reported: TMDB reports the picture height and the language;
	// Plex Discover also reports the codecs.
	discoverTrailer := frontend.ExtraClip{
		Key: core.ExtraKey(109), ParentKey: fightClub.Key, ParentTitle: fightClub.Title,
		Title: "Fjord Harbor Final Trailer", Subtype: "trailer", ExtraType: 1, DiscoverKey: "5d776b59ad5437001f79c6f8/abc",
		Language: "en", Official: true, Size: 1080, Duration: 150 * time.Second, Source: frontend.ExtraSourcePlexDiscover,
		Container: "mp4", VideoCodec: "h264", AudioCodec: "aac", BitrateKbps: 4500,
	}
	ex.byParent[fightClub.Key] = append(ex.byParent[fightClub.Key], discoverTrailer)
	ex.byKey[discoverTrailer.Key] = discoverTrailer
	checkTrailer := func(label string, item map[string]any, height int, videoCodec, audioCodec any) {
		t.Helper()
		media := item["Media"].([]any)[0].(map[string]any)
		part := media["Part"].([]any)[0].(map[string]any)
		streams, _ := part["Stream"].([]any)
		if len(streams) != 2 {
			t.Fatalf("%s: trailer Part streams %v", label, part)
		}
		video, audio := streams[0].(map[string]any), streams[1].(map[string]any)
		if video["streamType"] != float64(1) || video["index"] != float64(0) || video["height"] != float64(height) || video["codec"] != videoCodec {
			t.Errorf("%s: trailer video stream %v", label, video)
		}
		if audio["streamType"] != float64(2) || audio["index"] != float64(1) || audio["languageCode"] != "eng" || audio["codec"] != audioCodec {
			t.Errorf("%s: trailer audio stream %v", label, audio)
		}
		// Neither source reports the picture width, the frame rate or the
		// audio layout; they are not invented.
		for _, k := range []string{"width", "frameRate", "bitrate"} {
			if video[k] != nil {
				t.Errorf("%s: trailer video %s = %v, the source did not report it", label, k, video[k])
			}
		}
		for _, k := range []string{"channels", "samplingRate", "audioChannelLayout", "bitrate"} {
			if audio[k] != nil {
				t.Errorf("%s: trailer audio %s = %v, the source did not report it", label, k, audio[k])
			}
		}
		for _, st := range []map[string]any{video, audio} {
			if st["id"] == nil || st["id"] == float64(0) || st["displayTitle"] == nil || st["displayTitle"] == "" {
				t.Errorf("%s: trailer stream identity %v", label, st)
			}
		}
	}
	findItem := func(mc map[string]any, key core.RatingKey) map[string]any {
		t.Helper()
		for _, it := range mc["Metadata"].([]any) {
			if item := it.(map[string]any); item["ratingKey"] == key.String() {
				return item
			}
		}
		t.Fatalf("no item %s in %v", key, mc["Metadata"])
		return nil
	}
	for _, tc := range []struct {
		extra                  frontend.ExtraClip
		videoCodec, audioCodec any
	}{
		{fightClubTrailer, nil, nil},
		{discoverTrailer, "h264", "aac"},
	} {
		mc = decodeJSON(t, f.request(t, http.MethodGet, "/library/metadata/"+tc.extra.Key.String(), map[string]string{"Accept": "application/json"}))
		checkTrailer(tc.extra.Source+" trailer metadata", findItem(mc, tc.extra.Key), tc.extra.Size, tc.videoCodec, tc.audioCodec)
	}
	if media := findItem(mc, discoverTrailer.Key)["Media"].([]any)[0].(map[string]any); media["bitrate"] != float64(4500) || media["videoCodec"] != "h264" {
		t.Errorf("Discover trailer Media %v", media)
	}
	// The Cinema Trailer queued before the feature carries its streams.
	mc = decodeJSON(t, f.request(t, http.MethodPost, "/playQueues?type=video&extrasPrefixCount=1&uri="+urlEsc(server+fightClub.Key.String())+
		"&key="+urlEsc("/library/metadata/"+fightClub.Key.String()), map[string]string{"Accept": "application/json"}))
	checkTrailer("cinema queue", findItem(mc, alienTrailer.Key), alienTrailer.Size, nil, nil)

	// Guardrail: describing a queued clip reads stored facts only. Building
	// these play queues and metadata never probed a file.
	if n := f.trans.probeCount(); n != 0 {
		t.Fatalf("building play queues probed media %d times", n)
	}
}
