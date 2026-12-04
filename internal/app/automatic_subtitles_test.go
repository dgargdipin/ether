package app

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// This is the composed App/broker/playback/provider flow over checked-in local
// media and HTTP fakes. It proves live track serving, not a physical client's
// discovery or automatic selection of a newly introduced track.
func TestAutomaticSubtitleBrokerFlow(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{})
}

func TestAutomaticSubtitlePlexPlaybackStart(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{})
}

func TestAutomaticTranslationAfterLookupMiss(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{translate: true})
}

func TestAutomaticSubtitleFirstPlaybackInfo(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, protocol, automaticSubtitleFixture{firstPlaybackInfo: true})
		})
	}
	t.Run("refresh after timeout", func(t *testing.T) {
		automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{firstPlaybackInfo: true, lateSidecar: true})
	})
	t.Run("translation after playing", func(t *testing.T) {
		automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{firstPlaybackInfo: true, translate: true})
	})
}

type automaticSubtitleFixture struct {
	firstPlaybackInfo bool
	translate         bool
	lateSidecar       bool
}

type subtitlePublicationLog chan struct{}

func (l subtitlePublicationLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "automatic subtitle attached") {
		select {
		case l <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func automaticSubtitleBrokerFlow(t *testing.T, protocol core.Protocol, fixture automaticSubtitleFixture) {
	translate := fixture.translate
	body, err := os.ReadFile("../transcode/testdata/nativeprobe/h264_aac_movtext_faststart.mp4")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.Token = "test-owner"
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true, Settings: map[string]any{"discovery": false}}}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Subtitles.TranslateMissing = translate
		c.OpenSubtitles = config.OpenSubtitles{Enabled: true, APIKey: "offline-fixture", AutomaticPreferred: true}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin = 0
			c.Quality.Profiles[i].MaxSizeMBPerMin = 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	media := &operabilityMedia{tmdb: 999, relID: "automatic-fixture", body: body}
	encoder := &operabilityTranscoder{max: 1}
	// The first New in a test process migrates the shared SQLite image.
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancelStartup()
	var logOutput io.Writer = io.Discard
	var startupWait time.Duration
	published := make(subtitlePublicationLog, 1)
	releaseFile := make(chan struct{})
	unblockFile := sync.OnceFunc(func() { close(releaseFile) })
	var waitForLateSidecar func()
	if fixture.lateSidecar {
		logOutput = published
	} else {
		startupWait = 30 * time.Second
		unblockFile()
	}
	a, err := New(startupCtx, Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(logOutput, nil)), FixtureMedia: media, FixtureTranscoder: encoder, fixtureStartupSubtitleWait: startupWait, plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}, diskUsage: func() (int64, int64, error) { return 1 << 40, 1 << 39, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var searches, downloads, modelCalls atomic.Int32
	modelStarted := make(chan string, 1)
	modelRelease := make(chan struct{})
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles":
			searches.Add(1)
			language := r.URL.Query().Get("languages")
			if translate {
				_, _ = io.WriteString(w, `{"data":[]}`)
				return
			}
			fileID := 286
			if language == "de" {
				fileID++
			}
			json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{"language": language, "release": "Automatic Fixture.2000.720p.WEB-DL.H264.AAC", "files": []any{map[string]any{"file_id": fileID, "file_name": "fixture.srt"}}}}}})
		case "/download":
			downloads.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"link": provider.URL + "/file", "remaining": 99})
		case "/file":
			select {
			case <-releaseFile:
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nAutomatische ondertiteling\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	defer unblockFile()
	a.subtitles = subtitles.New(subtitles.Options{Config: cfg.Read().OpenSubtitles, CacheDir: filepath.Join(dir, "subtitles"), BaseURL: provider.URL, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err = a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "fixture-owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Automatic Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Popularity: 100, VoteCount: 10000}
	if translate {
		_, err := a.subtitles.StoreText(&title, "en", "English", "1\n00:00:00,250 --> 00:00:01,000\nHello.\n", 68)
		if err != nil {
			t.Fatal(err)
		}
		a.lang = langfeat.New(langfeat.Options{
			Dir: filepath.Join(dir, "translation"), Subtitles: a.subtitles,
			Gates: func() langfeat.Gates { return langfeat.Gates{TextReady: true} },
			Translate: func(ctx context.Context, _, prompt string) (string, error) {
				modelCalls.Add(1)
				modelStarted <- prompt
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-modelRelease:
				}
				return `["Automatische ondertiteling"]`, nil
			},
		})
		defer a.lang.Close()
	}
	if err = a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	rules := trackprefs.Default()
	rules.SubtitleMode = "always"
	rules.SubtitleLanguages = []string{"nl", "de"}
	rules.AudioLanguages = []string{"en"}
	wantSecondary := protocol != "plex" && !translate
	if !wantSecondary {
		rules.SubtitleLanguages = []string{"de", "nl"}
		remembered := core.StreamInfo{Type: "subtitle", Language: "nl", Codec: "srt"}
		if err = a.trackprefs.Remember(ctx, viewer.ID, title.Key, "subtitle", &remembered); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
		t.Fatal(err)
	}
	b := a.frontends.broker
	device := core.Device{ID: "automatic-device"}
	caps := core.ClientCaps{ClientID: device.ID, Product: "offline", Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, SubtitleCodecs: []string{"srt", "mov_text"}}
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: protocol}
	ledger := subtitles.NewAutomaticBudget(a.db)
	var session frontend.Session
	if fixture.firstPlaybackInfo {
		if fixture.lateSidecar {
			waitForLateSidecar = func() {
				unblockFile()
				select {
				case <-published:
				case <-ctx.Done():
					t.Fatal("slow sidecar was never published", ctx.Err())
				}
			}
		}
		session.ID = assertFirstPlaybackInfoSubtitle(ctx, t, b, viewer, device, caps, protocol, title.Key, &searches, &downloads, translate, waitForLateSidecar)
		if !translate {
			return
		}
		for {
			miss, _ := ledger.Status(ctx, viewer.ID, title.Key, "nl")
			if miss.Status == "no_match" {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("startup lookup did not record a miss", miss)
			case <-time.After(5 * time.Millisecond):
			}
		}
		if searches.Load() != 1 || downloads.Load() != 0 || modelCalls.Load() != 0 {
			t.Fatalf("startup searches=%d downloads=%d model calls=%d", searches.Load(), downloads.Load(), modelCalls.Load())
		}
	} else {
		plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: protocol, Item: title.Key, Caps: caps, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}}})
		if err != nil {
			t.Fatal(err)
		}
		opened, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: protocol, PlanID: plan.ID})
		if err != nil {
			t.Fatal(err)
		}
		path, err := b.StartStream(ctx, access, opened.ID, frontend.StreamRequest{Format: frontend.StreamDirect})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Range", "bytes=0-1023")
		response := httptest.NewRecorder()
		b.ServeMedia(response, request)
		if response.Code != http.StatusPartialContent && response.Code != http.StatusOK {
			t.Fatal("media", response.Code, response.Body.String())
		}
		if searches.Load() != 0 || downloads.Load() != 0 || modelCalls.Load() != 0 {
			t.Fatal("prepare/start/input consumed provider")
		}
		session = opened
	}
	if err = b.Report(ctx, access, session.ID, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if translate {
		waitForAutomaticTranslation(ctx, t, b, access, session.ID, modelStarted, &searches, &downloads)
		close(modelRelease)
	}
	for {
		primary, _ := ledger.Status(ctx, viewer.ID, title.Key, "nl")
		status, _ := ledger.Status(ctx, viewer.ID, title.Key, "de")
		if translate {
			live, liveErr := b.CurrentSubtitleSession(ctx, access, session.ID)
			if liveErr != nil {
				t.Fatal(liveErr)
			}
			source, _ := a.playback.Session(live.SourceID)
			if slices.ContainsFunc(source.Info.Streams, func(st core.StreamInfo) bool {
				return st.Title == langfeat.TranslatedSubtitleLabel && st.Language == "nl"
			}) {
				break
			}
		} else if primary.Status == "attached" && (!wantSecondary || status.Status == "attached") {
			break
		}
		for _, result := range []subtitles.AutomaticStatus{primary, status} {
			switch result.Status {
			case "error", "cancelled":
				t.Fatalf("worker status %+v", result)
			case "no_match":
				if !translate {
					t.Fatalf("worker status %+v", result)
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker did not attach", status, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	live, err := b.CurrentSubtitleSession(ctx, access, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	source, ok := a.playback.Session(live.SourceID)
	if !ok {
		t.Fatal("source absent")
	}
	index := -1
	secondary := false
	for _, st := range source.Info.Streams {
		if st.External && st.Language == "nl" {
			index = st.Index
		}
		if st.External && st.Language == "de" {
			secondary = true
		}
	}
	if index < 0 || secondary != wantSecondary {
		t.Fatalf("preferred subtitles: Dutch index %d, German attached %t (want %t)", index, secondary, wantSecondary)
	}
	if protocol == "plex" {
		// A normal Plex metadata read must expose the downloaded sidecar as selected,
		// using the same server selection state as PUT /library/parts.
		inst, mounted := a.frontends.registry.Instance("plex")
		if !mounted {
			t.Fatal("Plex frontend not mounted")
		}
		metadata := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/library/metadata/"+title.Key.String()+"?X-Plex-Token=test-owner", nil)
		req.Header.Set("X-Plex-Client-Identifier", device.ID)
		inst.Handler().ServeHTTP(metadata, req)
		var document struct {
			Streams []struct {
				Type     int    `xml:"streamType,attr"`
				Language string `xml:"languageCode,attr"`
				Selected string `xml:"selected,attr"`
				Key      string `xml:"key,attr"`
				Title    string `xml:"title,attr"`
			} `xml:"Video>Media>Part>Stream"`
		}
		if err := xml.Unmarshal(metadata.Body.Bytes(), &document); err != nil {
			t.Fatal(err)
		}
		selected := false
		for _, stream := range document.Streams {
			if stream.Type == 3 && stream.Language == "nld" && stream.Selected == "1" && stream.Key != "" && (!translate || stream.Title == langfeat.TranslatedSubtitleLabel) {
				selected = true
			}
		}
		if metadata.Code != http.StatusOK || !selected {
			t.Fatal("Plex selected sidecar", metadata.Code, metadata.Body.String())
		}
		intent, err := sessions.NewSubtitleIntents(a.db).Snapshot(ctx, viewer.ID, title.Key)
		if err != nil || intent.Manual {
			t.Fatal("automatic selection became manual", intent, err)
		}

	}
	subtitleURL, err := b.SubtitleURL(ctx, access, session.ID, index, "vtt")
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	b.ServeMedia(response, httptest.NewRequest(http.MethodGet, subtitleURL, nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Automatische ondertiteling") {
		t.Fatal("live cues", response.Code, response.Body.String())
	}
	if err = b.Report(ctx, access, session.ID, frontend.Timeline{State: "playing", Position: 2 * time.Second, Duration: time.Minute}); err != nil {
		t.Fatal(err)
	}
	wantDownloads := int32(1)
	if wantSecondary {
		wantDownloads++
	}
	wantSearches := wantDownloads
	wantModelCalls := int32(0)
	if translate {
		wantDownloads, wantModelCalls = 0, 1
	}
	if searches.Load() != wantSearches || downloads.Load() != wantDownloads || modelCalls.Load() != wantModelCalls || encoder.starts() != 0 {
		t.Fatal("counts", searches.Load(), downloads.Load(), encoder.starts())
	}
	if protocol == "plex" || fixture.firstPlaybackInfo {
		if err = b.Stop(ctx, access, session.ID); err != nil {
			t.Fatal(err)
		}
		if protocol == "plex" && translate {
			inst, _ := a.frontends.registry.Instance("plex")
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/library/metadata/"+title.Key.String()+"?X-Plex-Token=test-owner", nil)
			req.Header.Set("X-Plex-Client-Identifier", device.ID)
			inst.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), langfeat.TranslatedSubtitleLabel) {
				t.Fatalf("translated subtitle escaped its playback session: %d %s", rec.Code, rec.Body.String())
			}
		}
		return
	}
	// Extend the composed lifecycle matrix with authenticated observed selection.
	intents := sessions.NewSubtitleIntents(a.db)
	before, err := intents.Snapshot(ctx, viewer.ID, title.Key)
	if err != nil {
		t.Fatal(err)
	}
	off, invalid := -1, 9999
	report := func(a frontend.SessionAccess, index *int) error {
		return b.Report(ctx, a, session.ID, frontend.Timeline{State: "playing", Position: 3 * time.Second, Duration: time.Minute, SubtitleStreamIndex: index})
	}
	if err = report(access, nil); err != nil {
		t.Fatal(err)
	}
	initial := live.Options.SubtitleStream
	if err = report(access, &initial); err != nil {
		t.Fatal(err)
	}
	unchanged, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if unchanged != before {
		t.Fatal("routine echo marked manual", unchanged, before)
	}
	foreign := access
	foreign.Device.ID = "foreign-device"
	if err = report(foreign, &index); err == nil {
		t.Fatal("foreign selection accepted")
	}
	if err = report(access, &invalid); err == nil {
		t.Fatal("invalid selection accepted")
	}
	unchanged, _ = intents.Snapshot(ctx, viewer.ID, title.Key)
	if unchanged != before {
		t.Fatal("invalid selection wrote intent")
	}
	// A failed durable veto must leave the observation available to retry.
	if _, err = a.db.ExecContext(ctx, `CREATE TRIGGER fixture_reject_intent BEFORE INSERT ON sessions_subtitle_intent BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err = report(access, &index); err == nil {
		t.Fatal("DB failure hidden")
	}
	if _, err = a.db.ExecContext(ctx, `DROP TRIGGER fixture_reject_intent`); err != nil {
		t.Fatal(err)
	}
	retry, _ := b.CurrentSubtitleSession(ctx, access, session.ID)
	if retry.Options.SubtitleStream != live.Options.SubtitleStream || retry.ManualSubtitle {
		t.Fatal("failed observation advanced", retry)
	}
	if err = report(access, &index); err != nil {
		t.Fatal(err)
	}
	selected, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if !selected.Manual || selected.Revision <= before.Revision {
		t.Fatal("changed selection missing durable veto", selected)
	}
	if err = report(access, &off); err != nil {
		t.Fatal(err)
	}
	observed, _ := b.CurrentSubtitleSession(ctx, access, session.ID)
	if observed.Options.SubtitleStream != -1 || !observed.ManualSubtitle {
		t.Fatal("explicit off lost", observed)
	}
	// The existing command path is already explicit manual intent. Its echo
	// must not become a second intent write. No automatic command exists yet.
	if err = b.Command(ctx, viewer, session.ID, frontend.Command{Kind: frontend.CommandSetSubtitle, StreamIndex: index}); err != nil {
		t.Fatal(err)
	}
	commanded, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if err = report(access, &index); err != nil {
		t.Fatal(err)
	}
	echoed, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if echoed != commanded {
		t.Fatal("manual command echo duplicated intent", commanded, echoed)
	}
	t.Logf("manual_revision=%d source_revision=%s off=observed absent=preserved invalid=denied foreign_device=denied db_retry=preserved command_echo=no_write auto_command=NOT_IMPLEMENTED", echoed.Revision, live.SourceRevision)

	t.Logf("source=%s revision=%s stream=%d provider_searches=%d downloads=%d encoder_starts=%d cues=served selection=NOT_PROVEN", live.SourceID, live.SourceRevision, index, searches.Load(), downloads.Load(), encoder.starts())
	if err = b.Stop(ctx, access, session.ID); err != nil {
		t.Fatal(err)
	}
}

func assertFirstPlaybackInfoSubtitle(ctx context.Context, t *testing.T, b *sessions.Broker, viewer *core.Viewer, device core.Device, caps core.ClientCaps, protocol core.Protocol, item core.RatingKey, searches, downloads *atomic.Int32, wantMiss bool, awaitLateSidecar func()) string {
	t.Helper()
	mount := (mediabrowser.Jellyfin{MachineID: "test"}).Mount
	if protocol == "emby" {
		mount = (mediabrowser.Emby{MachineID: "test"}).Mount
	}
	inst, err := mount(ctx, frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*core.Viewer, error) { return viewer, nil }},
		Sessions: sessions.BindSurface(b, protocol),
		Capabilities: frontendtest.Capabilities{BuildFunc: func(context.Context, frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{Client: caps}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	path := "/Items/" + ids.RatingKeyGUID(item) + "/PlaybackInfo"
	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", `MediaBrowser Client="offline", DeviceId="`+device.ID+`", Token="test"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		return w
	}
	if w := call(`{"IsPlayback":false}`); w.Code != http.StatusOK || searches.Load() != 0 || downloads.Load() != 0 {
		t.Fatalf("informational PlaybackInfo = %d %s, searches=%d downloads=%d", w.Code, w.Body, searches.Load(), downloads.Load())
	}
	var info struct {
		PlaySessionId string
		MediaSources  []struct {
			DefaultSubtitleStreamIndex *int
			MediaStreams               []struct {
				Index                                       int
				Language, Type, DeliveryMethod, DeliveryURL string
				IsDefault, IsExternal                       bool
			}
		}
	}
	readPlayback := func() *httptest.ResponseRecorder {
		t.Helper()
		w := call(`{"IsPlayback":true}`)
		info.MediaSources = nil
		info.PlaySessionId = ""
		if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil || w.Code != http.StatusOK || len(info.MediaSources) != 1 || info.PlaySessionId == "" {
			t.Fatalf("PlaybackInfo = %d %s (%v)", w.Code, w.Body, err)
		}
		return w
	}
	w := readPlayback()
	if awaitLateSidecar != nil {
		for _, track := range info.MediaSources[0].MediaStreams {
			if track.Type == "Subtitle" && track.IsExternal && track.Language == "nl" {
				t.Fatal("PlaybackInfo returned the sidecar before the provider was released")
			}
		}
		awaitLateSidecar()
		w = readPlayback()
	}
	source := info.MediaSources[0]
	for _, track := range source.MediaStreams {
		if track.Type != "Subtitle" || !track.IsExternal || track.Language != "nl" {
			continue
		}
		if wantMiss {
			t.Fatalf("PlaybackInfo included a preferred subtitle after a lookup miss: %s", w.Body)
		}
		if !track.IsDefault || source.DefaultSubtitleStreamIndex == nil || *source.DefaultSubtitleStreamIndex != track.Index || track.DeliveryMethod != "External" || track.DeliveryURL == "" {
			t.Fatalf("preferred sidecar was not selected and deliverable: %s", w.Body)
		}
		cues := httptest.NewRecorder()
		inst.Handler().ServeHTTP(cues, httptest.NewRequest(http.MethodGet, track.DeliveryURL, nil).WithContext(ctx))
		if cues.Code != http.StatusOK || !strings.Contains(cues.Body.String(), "Automatische ondertiteling") {
			t.Fatalf("first sidecar URL = %d %s", cues.Code, cues.Body)
		}
		if searches.Load() != 1 || downloads.Load() != 1 {
			t.Fatalf("first list used %d searches and %d downloads", searches.Load(), downloads.Load())
		}
		access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: protocol}
		if err := b.Report(ctx, access, info.PlaySessionId, frontend.Timeline{State: "playing", Position: time.Second, SubtitleStreamIndex: &track.Index}); err != nil {
			t.Fatal(err)
		}
		live, err := b.CurrentSubtitleSession(ctx, access, info.PlaySessionId)
		if err != nil || live.ManualSubtitle {
			t.Fatalf("automatic default echoed as manual: %+v, %v", live, err)
		}
		return info.PlaySessionId
	}
	if !wantMiss {
		t.Fatalf("first PlaybackInfo omitted the preferred sidecar: %s", w.Body)
	}
	return info.PlaySessionId
}

func waitForAutomaticTranslation(ctx context.Context, t *testing.T, b *sessions.Broker, access frontend.SessionAccess, sessionID string, modelStarted <-chan string, searches, downloads *atomic.Int32) {
	t.Helper()
	progress := time.NewTicker(10 * time.Millisecond)
	defer progress.Stop()
	for {
		select {
		case prompt := <-modelStarted:
			if !strings.Contains(prompt, "Translate into nl.") || searches.Load() != 1 || downloads.Load() != 0 {
				t.Fatalf("model called before the preferred language lookup missed: %q", prompt)
			}
			return
		case <-progress.C:
			// If the startup response outpaced the provider miss, the broker
			// admits the translation phase on the next playing report.
			if err := b.Report(ctx, access, sessionID, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute}); err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("model did not start", ctx.Err())
		}
	}
}
