package sessions

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/iso"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestDiscTimelinePreservesResumeBeforeThreshold(t *testing.T) {
	const duration = 5543360 * time.Millisecond
	const bookmark = 561277 * time.Millisecond
	for _, tc := range []struct {
		name     string
		authored bool
		position time.Duration
		want     time.Duration
	}{
		{"disc at zero", true, 0, bookmark},
		{"disc chapter below threshold", true, 153791 * time.Millisecond, bookmark},
		{"disc chapter above threshold", true, 6 * time.Minute, 6 * time.Minute},
		{"viewer start from beginning", false, 0, 0},
		{"ordinary early progress", false, 153791 * time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			watch := state.New(store.OpenTest(t), state.Options{})
			b, _ := newTestDiscBroker(t, core.MediaInfo{
				Duration: duration, Container: "mp4",
				Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}},
			}, false)
			b.deps.Progress = watch
			req := frontend.PlanRequest{
				Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"},
				Item: core.MovieKey(1), Caps: testDiscClientCaps(),
				Intent: frontend.PlayIntent{ViewerPlay: true, Options: core.DecideOptions{DirectPlay: true}},
			}
			if err := watch.Progress(ctx, req.Viewer.ID, req.Item, bookmark, duration, "stopped"); err != nil {
				t.Fatal(err)
			}
			var plan frontend.PlayPlan
			var err error
			if tc.authored {
				opened, openErr := b.OpenDisc(ctx, ctx, req, "topMenu")
				if openErr != nil {
					t.Fatal(openErr)
				}
				t.Cleanup(opened.Close)
				playlist := 100
				intent := req.Intent
				intent.Position = tc.position
				plan, err = opened.Plan(ctx, disc.PlaybackTarget{Playlist: &playlist, StartSeconds: tc.position.Seconds()}, intent)
			} else {
				plan, err = b.Plan(ctx, req)
			}
			if err != nil {
				t.Fatal(err)
			}
			session, err := b.Open(ctx, frontend.OpenRequest{Protocol: req.Protocol, Viewer: req.Viewer, Device: req.Device, PlanID: plan.ID})
			if err != nil {
				t.Fatal(err)
			}
			access := frontend.SessionAccess{Protocol: req.Protocol, Viewer: req.Viewer, Device: req.Device}
			if err := b.Report(ctx, access, session.ID, frontend.Timeline{Position: tc.position, State: "stopped"}); err != nil {
				t.Fatal(err)
			}
			got, err := watch.Get(ctx, req.Viewer.ID, req.Item)
			if err != nil || got.ViewOffset != tc.want || got.ViewCount != 0 {
				t.Fatalf("watch state = %+v, err = %v, want resume %s and no completed views", got, err, tc.want)
			}
		})
	}
}

type fakeDiscMediaSource struct {
	menus   iso.Menus
	media   core.DiscMedia
	payload []byte
}

func (f fakeDiscMediaSource) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || int(off) >= len(f.payload) {
		return 0, io.EOF
	}
	n := copy(p, f.payload[off:])
	if int(off)+n >= len(f.payload) {
		return n, io.EOF
	}
	return n, nil
}
func (f fakeDiscMediaSource) Size() int64 {
	if len(f.payload) > 0 {
		return int64(len(f.payload))
	}
	return 1024
}
func (f fakeDiscMediaSource) Name() string         { return "disc.iso" }
func (f fakeDiscMediaSource) ReleaseID() string    { return "disc-release" }
func (f fakeDiscMediaSource) Close() error         { return nil }
func (f fakeDiscMediaSource) DiscMenus() iso.Menus { return f.menus }
func (f fakeDiscMediaSource) OpenDisc(context.Context, context.Context) (core.DiscMedia, error) {
	return f.media, nil
}

type fakeDiscMedia struct {
	payload []byte
}

type trackedDiscMedia struct {
	fakeDiscMedia
	closes int
}

func (m *trackedDiscMedia) Close() error {
	m.closes++
	return nil
}

func TestDiscPrewarmMatchesDeviceAndCapabilities(t *testing.T) {
	req := frontend.PlanRequest{
		Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"},
		Item: core.MovieKey(1), Caps: core.ClientCaps{VideoCodecs: []string{"hevc"}},
	}
	source := fakeDiscMedia{}
	warm := &discPrewarm{request: copyRequest(req), start: "topMenu", source: frontend.DiscSource{
		Binding: disc.Binding{Source: source},
	}}
	b := &Broker{discPrewarms: map[int64]*discPrewarm{req.Viewer.ID: warm}}
	otherDevice := req
	otherDevice.Device.ID = "tablet"
	otherCaps := req
	otherCaps.Caps.VideoCodecs = []string{"h264"}
	for _, unmatched := range []frontend.PlanRequest{otherDevice, otherCaps} {
		if _, ok := b.takeDiscPrewarm(unmatched, "topMenu"); ok {
			t.Fatalf("reused preload for device %q and codecs %v", unmatched.Device.ID, unmatched.Caps.VideoCodecs)
		}
	}
	opened, ok := b.takeDiscPrewarm(req, "topMenu")
	if !ok || opened.Source == nil {
		t.Fatal("preload lost for the originating client")
	}
	opened.Close()
}

func TestDiscPrewarmClosesAfterNavigationError(t *testing.T) {
	b, playback := newTestDiscBroker(t, core.MediaInfo{
		Container: "mpegts", Duration: time.Minute,
		Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}},
	}, false)
	media := &trackedDiscMedia{}
	src := playback.openSession.Source.(fakeDiscMediaSource)
	src.media = media
	playback.openSession.Source = src
	req := frontend.PlanRequest{
		Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"},
		Item: core.MovieKey(1), Caps: testDiscClientCaps(),
	}
	reserved := &discPrewarm{request: req, start: "topMenu"}
	b.discPrewarms[req.Viewer.ID] = reserved
	b.runDiscPrewarm(reserved)
	if media.closes != 1 || b.discPrewarms[req.Viewer.ID] != nil {
		t.Fatalf("navigation error left closes=%d, reserved=%v", media.closes, b.discPrewarms[req.Viewer.ID] != nil)
	}
}

func TestHDMVDiscBindingChecksCurrentJavaEncodePolicy(t *testing.T) {
	b, _ := newTestDiscBroker(t, core.MediaInfo{
		Container: "mpegts", Duration: time.Minute,
		Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}},
	}, false)
	var encodeOff bool
	b.deps.ViewerVideoTranscodingOff = func(*core.Viewer) bool { return encodeOff }
	req := frontend.PlanRequest{
		Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"},
		Item: core.MovieKey(1), Caps: testDiscClientCaps(),
	}
	opened, err := b.OpenDisc(t.Context(), t.Context(), req, "topMenu")
	if err != nil || opened.Format != disc.HDMV || opened.AuthorizeBDJ == nil {
		t.Fatalf("OpenDisc format=%q, authorize installed=%v, err=%v", opened.Format, opened.AuthorizeBDJ != nil, err)
	}
	defer opened.Close()
	if err := opened.AuthorizeBDJ(); err != nil {
		t.Fatal(err)
	}
	encodeOff = true
	if err := opened.AuthorizeBDJ(); !errors.Is(err, frontend.ErrVideoTranscodingDisabled) {
		t.Fatalf("AuthorizeBDJ after policy changed = %v", err)
	}
}

func (fakeDiscMedia) Open(context.Context, string) (disc.File, error) { return nil, io.EOF }
func (fakeDiscMedia) OpenImage(context.Context) (disc.File, error)    { return nil, io.EOF }
func (fakeDiscMedia) Close() error                                    { return nil }
func (f fakeDiscMedia) Select(_ context.Context, _ disc.PlaybackTarget) (core.MediaSource, error) {
	return fakeDiscMediaSource{payload: f.payload}, nil
}

type fakeDiscPlayback struct {
	fakePlayback
	openSession *core.PlaySession
	info        core.MediaInfo
}

func (f *fakeDiscPlayback) PrepareSurface(_ context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, _ string, _ bool) (*core.PlaySession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ps := *f.openSession
	ps.UserID, ps.ClientID, ps.Key = user.ID, caps.ClientID, key
	f.sessions[ps.ID] = &ps
	return &ps, nil
}

func (f *fakeDiscPlayback) PrepareKind(_ context.Context, user *core.User, in core.KindInput, caps core.ClientCaps) (*core.PlaySession, error) {
	ps := &core.PlaySession{
		ID:         in.SourceID,
		UserID:     user.ID,
		ClientID:   caps.ClientID,
		Key:        in.Title.Key,
		Info:       f.info,
		Resolution: &core.Resolution{Release: core.Release{ID: in.SourceID, Protocol: core.ProtocolHTTP}},
	}
	f.mu.Lock()
	if f.sessions == nil {
		f.sessions = map[string]*core.PlaySession{}
	}
	f.sessions[ps.ID] = ps
	f.mu.Unlock()
	return ps, nil
}

func (f *fakeDiscPlayback) SessionForKind(int64, string, core.RatingKey) (*core.PlaySession, bool) {
	return nil, false
}

type discAdmissionTranscoder struct {
	profileTranscoder
	admitErr     error
	stillCalls   int
	stillData    []byte
	stillReadErr error
	lastMaxW     int
	lastMaxH     int
}

func (t *discAdmissionTranscoder) AdmitDecision(info core.MediaInfo, d core.Decision) error {
	if !d.EncodesVideo(info) {
		return nil
	}
	return t.admitErr
}

func (t *discAdmissionTranscoder) ExtractStill(ctx context.Context, inputURL string, info core.MediaInfo, _ time.Duration, maxWidth, maxHeight int) (string, []byte, error) {
	t.stillCalls++
	t.lastMaxW, t.lastMaxH = maxWidth, maxHeight
	if info.Video() == nil {
		return "", nil, errors.New("missing video info")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, inputURL, nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.stillReadErr = err
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, errors.New("unexpected loopback HTTP status")
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		return "", nil, err
	}
	return "image/jpeg", slices.Clone(t.stillData), nil
}

func testDiscClientCaps() core.ClientCaps {
	return core.ClientCaps{
		Product:       "Vela",
		Platform:      "android-tv",
		Containers:    []string{"mp4", "mkv"},
		HLSContainers: []string{"fmp4"},
		VideoCodecs:   []string{"h264", "hevc"},
		AudioCodecs:   []string{"aac", "ac3"},
		HDR10:         true,
		HDRFormats:    []string{"hdr10"},
		Profiles: &core.ClientCapabilityProfiles{
			DirectPlay: []core.ClientDirectPlayProfile{
				{MediaType: "Video", Containers: []string{"mp4", "mkv"}, VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3"}},
			},
			Transcoding: []core.ClientTranscodeProfile{
				{MediaType: "Video", Delivery: "hls", Containers: []string{"mp4"}, VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3"}},
				{MediaType: "Audio", Delivery: "http", Containers: []string{"mp4", "aac"}, AudioCodecs: []string{"aac", "ac3"}},
			},
		},
	}
}

func newTestDiscBroker(t *testing.T, info core.MediaInfo, videoOff bool) (*Broker, *fakeDiscPlayback) {
	return newTestDiscBrokerWithTranscoder(t, info, videoOff, profileTranscoder{}, nil)
}

func newTestDiscBrokerWithTranscoder(t *testing.T, info core.MediaInfo, videoOff bool, tx core.Transcoder, payload []byte) (*Broker, *fakeDiscPlayback) {
	t.Helper()
	item := core.MovieKey(1)
	discSrc := fakeDiscMediaSource{
		menus:   iso.Menus{Format: "bluray", TopMenu: disc.HDMV},
		media:   fakeDiscMedia{payload: payload},
		payload: payload,
	}
	openSession := &core.PlaySession{
		ID:         "disc-open",
		Key:        item,
		Source:     discSrc,
		Info:       info,
		Resolution: &core.Resolution{Release: core.Release{ID: "disc-release", Protocol: core.ProtocolHTTP}},
	}
	pb := &fakeDiscPlayback{
		fakePlayback: fakePlayback{
			sessions: map[string]*core.PlaySession{
				"disc-open": openSession,
			},
			limit: 8,
		},
		openSession: openSession,
		info:        info,
	}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id}, nil
	}
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Events:        NewEventBus(nil, active),
		Playback:      pb,
		Transcoder:    tx,
		Progress:      &fakeProgress{},
		Now:           time.Now,
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k, Type: core.TypeMovie}, nil
		},
		VideoTranscodingOff: func() bool { return videoOff },
	})
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })
	return b, pb
}

type staleThenDiscPlayback struct {
	*fakePlayback
	good  *core.PlaySession
	calls []string
}

func (p *staleThenDiscPlayback) PrepareSurface(_ context.Context, _ *core.User, _ core.RatingKey, _ core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	p.calls = append(p.calls, release)
	if !exact || release == "" {
		return nil, errors.New("ordinary video fallback attempted")
	}
	if release == "stale-disc" {
		return nil, errors.New("candidate open failed")
	}
	if release == "next-disc" {
		return p.good, nil
	}
	return nil, core.ErrNotFound
}

func TestOpenDiscRetriesNextDiscAfterGenericOpenFailure(t *testing.T) {
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	item := core.MovieKey(1)
	good := &core.PlaySession{
		ID: "next-disc-session", Key: item,
		Source: fakeDiscMediaSource{
			menus: iso.Menus{Format: "bluray", FirstPlay: disc.HDMV, TopMenu: disc.HDMV}, media: fakeDiscMedia{},
		},
		Resolution: &core.Resolution{Release: core.Release{ID: "next-disc"}},
	}
	playback := &staleThenDiscPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, good: good}
	var retryExclude []string
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Events:        NewEventBus(nil, active),
		Playback:      playback,
		Transcoder:    fakeBrokerTranscoder{},
		Progress:      &fakeProgress{},
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeMovie}, nil
		},
		DiscVariants: func(_ context.Context, _ *core.Viewer, _ *core.Title, _ core.ClientCaps, _ string, exclude []string) ([]core.ReleaseVariant, error) {
			retryExclude = slices.Clone(exclude)
			return []core.ReleaseVariant{
				{ID: "stale-disc", Release: core.Release{ID: "stale-disc"}, DiscFormat: "bluray"},
				{ID: "next-disc", Release: core.Release{ID: "next-disc"}, DiscFormat: "bluray"},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Close(context.Background()) })
	opened, err := broker.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
		Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "box"},
		Item: item, Caps: testDiscClientCaps(),
	}, "firstPlay")
	if err != nil || opened.Format != disc.HDMV {
		t.Fatalf("OpenDisc = %+v, %v", opened, err)
	}
	if !slices.Equal(playback.calls, []string{"stale-disc", "next-disc"}) {
		t.Fatalf("disc open calls = %v", playback.calls)
	}
	if !slices.Equal(retryExclude, []string{"stale-disc"}) {
		t.Fatalf("retry exclusions = %v", retryExclude)
	}
}

type mappedDiscPlayback struct {
	*fakePlayback
	sessions map[string]*core.PlaySession
	calls    []string
}

func (p *mappedDiscPlayback) PrepareSurface(_ context.Context, _ *core.User, _ core.RatingKey, _ core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	p.calls = append(p.calls, release)
	if !exact || release == "" {
		return nil, errors.New("ordinary video fallback attempted")
	}
	if session := p.sessions[release]; session != nil {
		return session, nil
	}
	return nil, core.ErrNotFound
}

func TestOpenDiscDoesNotUsePrewarmPolicyToRejectAutomaticPureBDJ(t *testing.T) {
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	item := core.MovieKey(1)
	playback := &mappedDiscPlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		sessions: map[string]*core.PlaySession{
			"java-bluray": {
				ID: "java-session", Key: item,
				Source: fakeDiscMediaSource{
					menus: iso.Menus{Format: "bluray", FirstPlay: disc.BDJ, TopMenu: disc.BDJ}, media: fakeDiscMedia{},
				},
				Resolution: &core.Resolution{Release: core.Release{ID: "java-bluray"}},
			},
			"dvd9": {
				ID: "dvd-session", Key: item,
				Source: fakeDiscMediaSource{
					menus: iso.Menus{Format: "dvd", FirstPlay: disc.DVD, TopMenu: disc.DVD}, media: fakeDiscMedia{},
				},
				Resolution: &core.Resolution{Release: core.Release{ID: "dvd9"}},
			},
		},
	}
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy, Events: NewEventBus(nil, active), Playback: playback,
		Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
		CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:         func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		DiscPrewarmAllowed: func(format disc.DiscFormat) bool { return format != disc.BDJ },
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeMovie}, nil
		},
		DiscVariants: func(_ context.Context, _ *core.Viewer, _ *core.Title, _ core.ClientCaps, _ string, _ []string) ([]core.ReleaseVariant, error) {
			return []core.ReleaseVariant{
				{ID: "java-bluray", Release: core.Release{ID: "java-bluray"}, DiscFormat: "bluray"},
				{ID: "dvd9", Release: core.Release{ID: "dvd9"}, DiscFormat: "dvd"},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Close(context.Background()) })
	opened, err := broker.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
		Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "box"}, Item: item, Caps: testDiscClientCaps(),
	}, "firstPlay")
	if err != nil || opened.Format != disc.BDJ {
		t.Fatalf("OpenDisc = %+v, %v", opened, err)
	}
	if !slices.Equal(playback.calls, []string{"java-bluray"}) {
		t.Fatalf("disc open calls = %v", playback.calls)
	}
}

type formatMismatchDiscPlayback struct {
	*fakePlayback
	calls    []string
	wrongDVD *core.PlaySession
	fallback *core.PlaySession
}

func (p *formatMismatchDiscPlayback) PrepareSurface(_ context.Context, _ *core.User, _ core.RatingKey, _ core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	p.calls = append(p.calls, release)
	if !exact {
		return nil, errors.New("ordinary video fallback attempted")
	}
	switch release {
	case "explicit-bluray":
		return p.wrongDVD, nil
	case "fallback-bluray":
		return p.fallback, nil
	default:
		return nil, core.ErrNotFound
	}
}

func TestOpenDiscExplicitHandleRejectsFormatMismatchWithoutFallback(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	item := core.MovieKey(1)
	wrong := &core.PlaySession{
		ID: "wrong-format", Key: item,
		Source: fakeDiscMediaSource{
			menus: iso.Menus{Format: "dvd", FirstPlay: disc.DVD, TopMenu: disc.DVD}, media: fakeDiscMedia{},
		},
		Resolution: &core.Resolution{Release: core.Release{ID: "explicit-bluray"}},
	}
	fallback := &core.PlaySession{
		ID: "fallback", Key: item,
		Source: fakeDiscMediaSource{
			menus: iso.Menus{Format: "bluray", FirstPlay: disc.HDMV, TopMenu: disc.HDMV}, media: fakeDiscMedia{},
		},
		Resolution: &core.Resolution{Release: core.Release{ID: "fallback-bluray"}},
	}
	playback := &formatMismatchDiscPlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, wrongDVD: wrong, fallback: fallback,
	}
	variants := []core.ReleaseVariant{
		{ID: "explicit-bluray", Release: core.Release{ID: "explicit-bluray"}, DiscFormat: "bluray"},
		{ID: "fallback-bluray", Release: core.Release{ID: "fallback-bluray"}, DiscFormat: "bluray"},
	}
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy, DB: db, Events: NewEventBus(nil, active), Playback: playback,
		Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
		CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeMovie}, nil
		},
		Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
			return variants, nil
		},
		DiscVariants: func(_ context.Context, _ *core.Viewer, _ *core.Title, _ core.ClientCaps, exact string, _ []string) ([]core.ReleaseVariant, error) {
			if exact == "explicit-bluray" {
				return variants[:1], nil
			}
			return variants, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Close(context.Background()) })
	handles, err := NewVersionHandles(db, broker, "vela", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.Viewer{ID: 1}
	device := core.Device{ID: "box"}
	handle, err := handles.Issue(ctx, frontend.VersionScope{Viewer: viewer, Device: device, Protocol: "vela"}, item, "explicit-bluray")
	if err != nil {
		t.Fatal(err)
	}
	_, err = broker.OpenDisc(ctx, ctx, frontend.PlanRequest{
		Protocol: "vela", Viewer: viewer, Device: device, Item: item, Version: handle,
		Intent: frontend.PlayIntent{ExactVersion: true}, Caps: testDiscClientCaps(),
	}, "firstPlay")
	if !errors.Is(err, disc.ErrUnsupported) || !strings.Contains(err.Error(), "does not match selected bluray offer") {
		t.Fatalf("explicit format mismatch error = %v", err)
	}
	if !slices.Equal(playback.calls, []string{"explicit-bluray"}) {
		t.Fatalf("explicit handle opened releases %v; fallback must not run", playback.calls)
	}
}

func TestDiscPreparationContextHasThreeMinuteHardCap(t *testing.T) {
	started := time.Now()
	ctx, cancel := discPreparationContext(t.Context())
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("disc preparation context has no deadline")
	}
	if got := deadline.Sub(started); got < discPreparationTimeout-time.Second || got > discPreparationTimeout+time.Second {
		t.Fatalf("disc preparation deadline = %s, want %s", got, discPreparationTimeout)
	}
}

func TestOpenDiscColdUsesProgressiveOfferBeforeOrdinarySnapshot(t *testing.T) {
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	item := core.MovieKey(1)
	good := &core.PlaySession{
		ID: "progressive-disc-session", Key: item,
		Source: fakeDiscMediaSource{
			menus: iso.Menus{Format: "dvd", FirstPlay: disc.DVD, TopMenu: disc.DVD}, media: fakeDiscMedia{},
		},
		Resolution: &core.Resolution{Release: core.Release{ID: "progressive-disc"}},
	}
	basePlayback := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}
	ordinaryCalls := 0
	ordinary := func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		ordinaryCalls++
		time.Sleep(80 * time.Millisecond)
		return []core.ReleaseVariant{{ID: "ranked-disc", Release: core.Release{ID: "ranked-disc"}, DiscFormat: "bluray"}}, nil
	}
	baselineStarted := time.Now()
	_, _ = ordinary(t.Context(), &core.Viewer{ID: 1}, &core.Title{Key: item}, testDiscClientCaps())
	baseline := time.Since(baselineStarted)

	// This playback accepts the progressive source used by the corrected path.
	progressivePlayback := &progressiveDiscPlayback{fakePlayback: basePlayback, good: good}
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy, Events: NewEventBus(nil, active), Playback: progressivePlayback,
		Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
		CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeMovie}, nil
		},
		Variants: ordinary,
		DiscVariants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps, string, []string) ([]core.ReleaseVariant, error) {
			time.Sleep(5 * time.Millisecond)
			return []core.ReleaseVariant{{ID: "progressive-disc", Release: core.Release{ID: "progressive-disc"}, DiscFormat: "dvd"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Close(context.Background()) })
	started := time.Now()
	opened, err := broker.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
		Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "box"}, Item: item, Caps: testDiscClientCaps(),
	}, "firstPlay")
	progressive := time.Since(started)
	if err != nil || opened.Format != disc.DVD {
		t.Fatalf("OpenDisc = %+v, %v", opened, err)
	}
	if ordinaryCalls != 1 {
		t.Fatalf("ordinary snapshot used during progressive open: calls=%d", ordinaryCalls)
	}
	if progressive >= baseline/4 {
		t.Fatalf("progressive=%v, cached-first baseline=%v", progressive, baseline)
	}
	t.Logf("cached-first baseline=%v progressive=%v", baseline, progressive)
}

type progressiveDiscPlayback struct {
	*fakePlayback
	good *core.PlaySession
}

func (p *progressiveDiscPlayback) PrepareSurface(_ context.Context, _ *core.User, _ core.RatingKey, _ core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if release == "progressive-disc" && exact {
		return p.good, nil
	}
	return nil, core.ErrNotAvailable
}

func TestOpenDiscMenuBackgroundUsesSafeH264SDRFormatAndPreservesFeatureCaps(t *testing.T) {
	uhdInfo := core.MediaInfo{
		Container:   "mpegts",
		Duration:    2 * time.Hour,
		BitrateKbps: 74910,
		Streams: []core.StreamInfo{
			{
				Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160,
				BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020",
				BitrateKbps: 70000,
			},
			{Index: 1, Type: "audio", Codec: "truehd", Channels: 8, BitrateKbps: 4500},
		},
	}
	b, _ := newTestDiscBroker(t, uhdInfo, false)
	viewer := &core.Viewer{ID: 1}
	dev := core.Device{ID: "tx1-box", Platform: "android-tv"}
	item := core.MovieKey(1)
	caps := testDiscClientCaps()
	baseIntent := frontend.PlayIntent{
		DeclaredCaps: true,
		Options: frontend.DecideOptions{
			ToneMapMaxHeight: 720,
			DirectPlay:       true,
			DirectStream:     true,
			AudioStream:      -1,
			SubtitleStream:   -1,
		},
	}

	opened, err := b.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
		Protocol: "vela", Viewer: viewer, Device: dev, Item: item, Caps: caps, Intent: baseIntent,
	}, "topMenu")
	if err != nil {
		t.Fatalf("OpenDisc: %v", err)
	}
	t.Cleanup(opened.Close)

	pl := 100
	menuIntent := baseIntent
	menuIntent.Position = 126 * time.Second
	menuIntent.ViewerPlay = false
	menuIntent.Queued = true
	menuIntent.DeclaredCaps = false

	// 1. 720p viewport menu background -> 720p H.264 SDR transcode (never raw 75 Mbps 4K HEVC HDR10 copy).
	menuPlan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, StartSeconds: 126, Menu: true}, menuIntent)
	if err != nil {
		t.Fatalf("menu plan (720p viewport): %v", err)
	}
	d := menuPlan.Decision
	if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "h264" || !d.ToneMap || d.MaxHeight != 720 || d.BitrateKbps > discMenuMaxBitrateKbps {
		t.Fatalf("720p menu decision = %+v, want transcode h264 SDR 720p <=%d kbps", d, discMenuMaxBitrateKbps)
	}
	if menuPlan.OriginalOverClientCap != nil {
		t.Fatalf("menu plan should not attach OriginalOverClientCap: %+v", menuPlan.OriginalOverClientCap)
	}

	// 2. 4K viewport menu background -> capped at 1080p H.264 SDR.
	menu4KIntent := menuIntent
	menu4KIntent.Options.ToneMapMaxHeight = 2160
	menu4KPlan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, StartSeconds: 126, Menu: true}, menu4KIntent)
	if err != nil {
		t.Fatalf("menu plan (4K viewport): %v", err)
	}
	d = menu4KPlan.Decision
	if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "h264" || !d.ToneMap || d.MaxHeight != 1080 {
		t.Fatalf("4K-viewport menu decision = %+v, want transcode h264 SDR 1080p", d)
	}

	// 3. Authored feature playback on the same disc keeps full negotiated 4K HEVC HDR10 caps.
	featureIntent := baseIntent
	featureIntent.ViewerPlay = true
	featurePlan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, StartSeconds: 0, Menu: false}, featureIntent)
	if err != nil {
		t.Fatalf("feature plan: %v", err)
	}
	fd := featurePlan.Decision
	if fd.Kind != core.DecisionRemux || !fd.VideoCopy || fd.VideoCodec != "hevc" || fd.ToneMap || fd.MaxHeight != 2160 {
		t.Fatalf("feature decision = %+v, want 4K HEVC HDR10 remux", fd)
	}

	// 4. Original caller caps/profiles were never mutated by menu constraints.
	if !caps.HDR10 || !slices.Contains(caps.VideoCodecs, "hevc") || !slices.Contains(caps.Profiles.Transcoding[0].VideoCodecs, "hevc") {
		t.Fatalf("caller caps mutated by menu plan: %+v", caps)
	}
}

func TestOpenDiscMenuRemuxesNative1080pH264SDRAndRespectsVideoOff(t *testing.T) {
	t.Run("native 1080p h264 sdr menu remuxes without re-encoding", func(t *testing.T) {
		hdInfo := core.MediaInfo{
			Container:   "mpegts",
			Duration:    time.Minute,
			BitrateKbps: 12000,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, Profile: "high", Level: 41, BitrateKbps: 11500},
				{Index: 1, Type: "audio", Codec: "ac3", Channels: 2, BitrateKbps: 384},
			},
		}
		b, _ := newTestDiscBroker(t, hdInfo, false)
		opened, err := b.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
			Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv-1080", Platform: "android-tv"},
			Item: core.MovieKey(1), Caps: testDiscClientCaps(),
			Intent: frontend.PlayIntent{Options: frontend.DecideOptions{ToneMapMaxHeight: 1080, DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}},
		}, "topMenu")
		if err != nil {
			t.Fatalf("OpenDisc: %v", err)
		}
		t.Cleanup(opened.Close)

		pl := 10
		plan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, Menu: true}, frontend.PlayIntent{
			Queued:  true,
			Options: frontend.DecideOptions{ToneMapMaxHeight: 1080, DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1},
		})
		if err != nil {
			t.Fatalf("menu plan: %v", err)
		}
		if plan.Decision.Kind != core.DecisionRemux || !plan.Decision.VideoCopy || plan.Decision.VideoCodec != "h264" || plan.Decision.ToneMap || plan.Decision.MaxHeight != 1080 {
			t.Fatalf("1080p H.264 SDR menu decision = %+v, want remux copy", plan.Decision)
		}
	})

	t.Run("high-bitrate 1080p h264 sdr menu transcodes below menu cap", func(t *testing.T) {
		heavyHDInfo := core.MediaInfo{
			Container:   "mpegts",
			Duration:    time.Minute,
			BitrateKbps: 35000,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, Profile: "high", Level: 41, BitrateKbps: 34000},
				{Index: 1, Type: "audio", Codec: "ac3", Channels: 2, BitrateKbps: 384},
			},
		}
		b, _ := newTestDiscBroker(t, heavyHDInfo, false)
		opened, err := b.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
			Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv-1080", Platform: "android-tv"},
			Item: core.MovieKey(1), Caps: testDiscClientCaps(),
			Intent: frontend.PlayIntent{Options: frontend.DecideOptions{ToneMapMaxHeight: 1080, DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}},
		}, "topMenu")
		if err != nil {
			t.Fatalf("OpenDisc: %v", err)
		}
		t.Cleanup(opened.Close)

		pl := 10
		plan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, Menu: true}, frontend.PlayIntent{
			Queued:  true,
			Options: frontend.DecideOptions{ToneMapMaxHeight: 1080, DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1},
		})
		if err != nil {
			t.Fatalf("menu plan: %v", err)
		}
		if plan.Decision.Kind != core.DecisionTranscode || plan.Decision.VideoCopy || plan.Decision.BitrateKbps > discMenuMaxBitrateKbps {
			t.Fatalf("high-bitrate menu decision = %+v, want transcode <=%d kbps", plan.Decision, discMenuMaxBitrateKbps)
		}
	})

	t.Run("video transcoding off keeps client remux instead of failing menu", func(t *testing.T) {
		uhdInfo := core.MediaInfo{
			Container:   "mpegts",
			Duration:    time.Minute,
			BitrateKbps: 74910,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", BitrateKbps: 70000},
				{Index: 1, Type: "audio", Codec: "ac3", Channels: 2, BitrateKbps: 384},
			},
		}
		b, _ := newTestDiscBroker(t, uhdInfo, true)
		opened, err := b.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
			Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv-4k", Platform: "android-tv"},
			Item: core.MovieKey(1), Caps: testDiscClientCaps(),
			Intent: frontend.PlayIntent{Options: frontend.DecideOptions{ToneMapMaxHeight: 1080, DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}},
		}, "topMenu")
		if err != nil {
			t.Fatalf("OpenDisc: %v", err)
		}
		t.Cleanup(opened.Close)

		pl := 100
		plan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, Menu: true}, frontend.PlayIntent{
			Queued:  true,
			Options: frontend.DecideOptions{ToneMapMaxHeight: 1080, DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1},
		})
		if err != nil {
			t.Fatalf("menu plan with video transcoding off failed: %v", err)
		}
		if plan.Decision.Kind != core.DecisionRemux || !plan.Decision.VideoCopy || plan.Decision.VideoCodec != "hevc" {
			t.Fatalf("video-off menu decision = %+v, want HEVC remux copy", plan.Decision)
		}
	})
}

func TestOpenDiscAdmitRejectionStillCacheAndAudioOnly(t *testing.T) {
	uhdInfo := core.MediaInfo{
		Container:   "mpegts",
		Duration:    2 * time.Hour,
		BitrateKbps: 74910,
		Streams: []core.StreamInfo{
			{
				Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160,
				BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020",
				BitrateKbps: 70000,
			},
			{Index: 1, Type: "audio", Codec: "truehd", Channels: 8, BitrateKbps: 4500},
		},
	}
	tx := &discAdmissionTranscoder{
		admitErr:  &transcode.GraphError{Message: "tone-map unavailable"},
		stillData: []byte("\xff\xd8cached-menu-still\xff\xd9"),
	}
	b, _ := newTestDiscBrokerWithTranscoder(t, uhdInfo, false, tx, []byte("m2ts-menu-payload"))
	viewer := &core.Viewer{ID: 1}
	dev := core.Device{ID: "tx1-box", Platform: "android-tv"}
	item := core.MovieKey(1)
	sdr720Caps := testDiscClientCaps()
	sdr720Caps.HDR10 = false
	sdr720Caps.HDRFormats = nil
	sdr720Caps.VideoCodecs = []string{"h264"}
	sdr720Caps.MaxHeight = 720
	baseIntent := frontend.PlayIntent{
		DeclaredCaps: true,
		Options: frontend.DecideOptions{
			MaxWidth:         1280,
			MaxHeight:        720,
			ToneMapMaxHeight: 720,
			DirectPlay:       true,
			DirectStream:     true,
			AudioStream:      -1,
			SubtitleStream:   -1,
		},
	}
	openReq := frontend.PlanRequest{
		Protocol: "vela", Viewer: viewer, Device: dev, Item: item, Caps: sdr720Caps, Intent: baseIntent,
	}

	opened, err := b.OpenDisc(t.Context(), t.Context(), openReq, "topMenu")
	if err != nil {
		t.Fatalf("OpenDisc: %v", err)
	}
	t.Cleanup(opened.Close)

	pl := 100
	menuTarget := disc.PlaybackTarget{Playlist: &pl, StartSeconds: 126.208, Menu: true}
	menuIntent := baseIntent
	menuIntent.Position = 126208 * time.Millisecond
	menuIntent.Queued = true
	menuIntent.DeclaredCaps = false

	// 1. Unadmittable menu video transcode fails with NoCompatiblePathError (not a doomed video plan).
	_, err = opened.Plan(t.Context(), menuTarget, menuIntent)
	var noPath *frontend.NoCompatiblePathError
	if !errors.As(err, &noPath) {
		t.Fatalf("unadmitted menu Plan err = %v, want *frontend.NoCompatiblePathError", err)
	}

	// 2. MenuStill extracts once using the probed info and caches across calls and sessions.
	ct1, data1, err := opened.MenuStill(t.Context(), menuTarget)
	if err != nil || ct1 != "image/jpeg" || string(data1) != "\xff\xd8cached-menu-still\xff\xd9" {
		t.Fatalf("MenuStill #1 = (%q, %q, %v)", ct1, string(data1), err)
	}
	if tx.stillCalls != 1 || tx.lastMaxW != 1280 || tx.lastMaxH != 720 {
		t.Fatalf("stillCalls=%d bounds=%dx%d, want 1 and 1280x720", tx.stillCalls, tx.lastMaxW, tx.lastMaxH)
	}

	// Second call on a newly opened disc session hits the broker-wide cache.
	opened2, err := b.OpenDisc(t.Context(), t.Context(), openReq, "topMenu")
	if err != nil {
		t.Fatalf("OpenDisc #2: %v", err)
	}
	t.Cleanup(opened2.Close)
	ct2, data2, err := opened2.MenuStill(t.Context(), menuTarget)
	if err != nil || ct2 != "image/jpeg" || string(data2) != string(data1) {
		t.Fatalf("MenuStill #2 = (%q, %q, %v)", ct2, string(data2), err)
	}
	if tx.stillCalls != 1 {
		t.Fatalf("expected cache hit across sessions, got stillCalls=%d", tx.stillCalls)
	}

	// 3. AudioOnly menu target strips video and succeeds via HTTP audio even while video transcode is rejected.
	audioTarget := menuTarget
	audioTarget.AudioOnly = true
	audioPlan, err := opened.Plan(t.Context(), audioTarget, menuIntent)
	if err != nil {
		t.Fatalf("AudioOnly menu Plan: %v", err)
	}
	if audioPlan.Media.Video() != nil || !audioPlan.Media.HasPlayableMedia() || !audioPlan.HTTP {
		t.Fatalf("AudioOnly plan = %+v (media=%+v), want audio-only HTTP plan", audioPlan.Decision, audioPlan.Media)
	}

	// 4. Authored feature playback on the same 720p SDR client rejects with NoCompatiblePathError (or ErrStreamLimit on contention).
	featureIntent := baseIntent
	featureIntent.ViewerPlay = true
	if _, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, StartSeconds: 0, Menu: false}, featureIntent); !errors.As(err, &noPath) {
		t.Fatalf("unadmitted feature Plan err = %v, want *frontend.NoCompatiblePathError", err)
	}
	tx.admitErr = core.ErrStreamLimit
	if _, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, StartSeconds: 0, Menu: false}, featureIntent); !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("contended feature Plan err = %v, want core.ErrStreamLimit", err)
	}
}

func TestOpenDiscAuthoredPlaybackHonorsClientLimitsAndNeverLiftsCaps(t *testing.T) {
	t.Run("720p SDR 60Mbps client transcodes 4K HEVC HDR10 authored clips to 720p H264 SDR", func(t *testing.T) {
		cases := []struct {
			name string
			info core.MediaInfo
		}{
			{
				name: "short 8s authored clip",
				info: core.MediaInfo{
					Container:   "mpegts",
					Duration:    8 * time.Second,
					BitrateKbps: 4571,
					Streams: []core.StreamInfo{
						{
							Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160,
							BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020",
							BitrateKbps: 4200,
						},
						{Index: 1, Type: "audio", Codec: "pcm_bluray", Channels: 2, BitrateKbps: 1536},
					},
				},
			},
			{
				name: "77Mbps 4K HEVC HDR10 feature",
				info: core.MediaInfo{
					Container:   "mpegts",
					Duration:    2 * time.Hour,
					BitrateKbps: 77022,
					Streams: []core.StreamInfo{
						{
							Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160,
							BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020",
							BitrateKbps: 70000,
						},
						{Index: 1, Type: "audio", Codec: "pcm_bluray", Channels: 6, BitrateKbps: 4608},
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, _ := newTestDiscBroker(t, tc.info, false)
				caps := testDiscClientCaps()
				caps.HDR10 = false
				caps.HDRFormats = nil
				caps.MaxHeight = 720
				caps.MaxBitrateKbps = 60000
				caps.ExplicitMaxHeight = true
				caps.MaxHeightSource = "disc viewport"

				intent := frontend.PlayIntent{
					DeclaredCaps: true,
					ViewerPlay:   true,
					Options: frontend.DecideOptions{
						MaxWidth:         1280,
						MaxHeight:        720,
						MaxBitrateKbps:   60000,
						ToneMapMaxHeight: 720,
						DirectPlay:       true,
						DirectStream:     true,
						AudioStream:      -1,
						SubtitleStream:   -1,
					},
				}
				opened, err := b.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
					Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tx1-box", Platform: "androidtv"},
					Item: core.MovieKey(1), Caps: caps, Intent: intent,
				}, "topMenu")
				if err != nil {
					t.Fatalf("OpenDisc: %v", err)
				}
				t.Cleanup(opened.Close)

				pl := 200
				plan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, Menu: false}, intent)
				if err != nil {
					t.Fatalf("authored Plan: %v", err)
				}
				d := plan.Decision
				if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "h264" || !d.ToneMap || d.MaxHeight != 720 || d.BitrateKbps > 60000 {
					t.Fatalf("authored decision = %+v, want transcode h264 SDR 720p <=60000 kbps", d)
				}
			})
		}
	})

	t.Run("60Mbps client never lifts bitrate cap into 77Mbps 4K HEVC copy", func(t *testing.T) {
		uhd77 := core.MediaInfo{
			Container:   "mpegts",
			Duration:    2 * time.Hour,
			BitrateKbps: 77022,
			Streams: []core.StreamInfo{
				{
					Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160,
					BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020",
					BitrateKbps: 76000,
				},
				{Index: 1, Type: "audio", Codec: "ac3", Channels: 6, BitrateKbps: 640},
			},
		}
		caps := testDiscClientCaps()
		caps.MaxHeight = 2160
		caps.MaxBitrateKbps = 60000
		intent := frontend.PlayIntent{
			DeclaredCaps: true,
			ViewerPlay:   true,
			Options: frontend.DecideOptions{
				MaxWidth:         3840,
				MaxHeight:        2160,
				MaxBitrateKbps:   60000,
				ToneMapMaxHeight: 1080,
				DirectPlay:       true,
				DirectStream:     true,
				AudioStream:      -1,
				SubtitleStream:   -1,
			},
		}
		pl := 200

		t.Run("admitted transcode stays within 60Mbps cap", func(t *testing.T) {
			b, _ := newTestDiscBroker(t, uhd77, false)
			opened, err := b.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
				Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "box-60m", Platform: "androidtv"},
				Item: core.MovieKey(1), Caps: caps, Intent: intent,
			}, "topMenu")
			if err != nil {
				t.Fatalf("OpenDisc: %v", err)
			}
			t.Cleanup(opened.Close)

			plan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, Menu: false}, intent)
			if err != nil {
				t.Fatalf("authored Plan: %v", err)
			}
			d := plan.Decision
			if d.Kind != core.DecisionTranscode || d.VideoCopy || d.BitrateKbps > 60000 {
				t.Fatalf("decision = %+v, want transcode <=60000 kbps (never 77Mbps copy)", d)
			}
		})

		t.Run("admit rejection returns NoCompatiblePathError instead of lifting to 77Mbps copy", func(t *testing.T) {
			tx := &discAdmissionTranscoder{admitErr: &transcode.GraphError{Message: "over capacity"}}
			b, _ := newTestDiscBrokerWithTranscoder(t, uhd77, false, tx, []byte("m2ts"))
			opened, err := b.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
				Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "box-60m", Platform: "androidtv"},
				Item: core.MovieKey(1), Caps: caps, Intent: intent,
			}, "topMenu")
			if err != nil {
				t.Fatalf("OpenDisc: %v", err)
			}
			t.Cleanup(opened.Close)

			plan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, Menu: false}, intent)
			var noPath *frontend.NoCompatiblePathError
			if !errors.As(err, &noPath) {
				t.Fatalf("Plan err = %v (decision=%+v), want *frontend.NoCompatiblePathError", err, plan.Decision)
			}
		})

		t.Run("video transcoding off returns NoCompatiblePathError instead of lifting to 77Mbps copy", func(t *testing.T) {
			b, _ := newTestDiscBroker(t, uhd77, true)
			opened, err := b.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
				Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "box-60m", Platform: "androidtv"},
				Item: core.MovieKey(1), Caps: caps, Intent: intent,
			}, "topMenu")
			if err != nil {
				t.Fatalf("OpenDisc: %v", err)
			}
			t.Cleanup(opened.Close)

			plan, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &pl, Menu: false}, intent)
			var noPath *frontend.NoCompatiblePathError
			if !errors.As(err, &noPath) {
				t.Fatalf("Plan err = %v (decision=%+v), want *frontend.NoCompatiblePathError", err, plan.Decision)
			}
		})
	})
}

// treeDiscMedia is a folder-backed disc with a real directory tree, so the
// BD-J image census runs against listings and archive directories.
type treeDiscMedia struct {
	fakeDiscMedia
	fsys fstest.MapFS
}

func (m treeDiscMedia) Open(_ context.Context, name string) (disc.File, error) {
	f, err := m.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	return f.(disc.File), nil
}

func (m treeDiscMedia) ReadDir(_ context.Context, name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(m.fsys, name)
}

func testJar(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range names {
		if _, err := w.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestOpenDiscSkipsBDJMenuWithoutImageResources(t *testing.T) {
	stripped := func() fstest.MapFS {
		return fstest.MapFS{
			"BDMV/JAR/00000.jar":                 {Data: testJar(t, "com/studio/Xlet.class")},
			"BDMV/JAR/03001/projectsettings.xml": {Data: []byte("<settings/>")},
		}
	}
	withImage := stripped()
	withImage["BDMV/JAR/03001/play.png"] = &fstest.MapFile{Data: []byte("png")}
	for _, tc := range []struct {
		name    string
		tree    fstest.MapFS
		offers  []string
		format  disc.DiscFormat
		calls   []string
		missing bool
	}{
		{name: "falls back to the next disc", tree: stripped(), offers: []string{"java-bluray", "dvd9"}, format: disc.DVD, calls: []string{"java-bluray", "dvd9"}},
		{name: "only disc reports missing resources", tree: stripped(), offers: []string{"java-bluray"}, calls: []string{"java-bluray"}, missing: true},
		{name: "images keep the BD-J menu", tree: withImage, offers: []string{"java-bluray", "dvd9"}, format: disc.BDJ, calls: []string{"java-bluray"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
			item := core.MovieKey(1)
			playback := &mappedDiscPlayback{
				fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
				sessions: map[string]*core.PlaySession{
					"java-bluray": {
						ID: "java-session", Key: item,
						Source: fakeDiscMediaSource{
							menus: iso.Menus{Format: "bluray", FirstPlay: disc.BDJ, TopMenu: disc.BDJ}, media: treeDiscMedia{fsys: tc.tree},
						},
						Resolution: &core.Resolution{Release: core.Release{ID: "java-bluray"}},
					},
					"dvd9": {
						ID: "dvd-session", Key: item,
						Source: fakeDiscMediaSource{
							menus: iso.Menus{Format: "dvd", FirstPlay: disc.DVD, TopMenu: disc.DVD}, media: fakeDiscMedia{},
						},
						Resolution: &core.Resolution{Release: core.Release{ID: "dvd9"}},
					},
				},
			}
			formats := map[string]string{"java-bluray": "bluray", "dvd9": "dvd"}
			broker, err := NewBroker(BrokerDeps{
				SurfacePolicy: testSessionPolicy, Events: NewEventBus(nil, active), Playback: playback,
				Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
				CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 },
				OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
				DiscCacheDir: t.TempDir(),
				Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: key, Type: core.TypeMovie}, nil
				},
				DiscVariants: func(_ context.Context, _ *core.Viewer, _ *core.Title, _ core.ClientCaps, _ string, _ []string) ([]core.ReleaseVariant, error) {
					var offers []core.ReleaseVariant
					for _, id := range tc.offers {
						offers = append(offers, core.ReleaseVariant{ID: id, Release: core.Release{ID: id}, DiscFormat: formats[id]})
					}
					return offers, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { broker.Close(context.Background()) })
			opened, err := broker.OpenDisc(t.Context(), t.Context(), frontend.PlanRequest{
				Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "box"}, Item: item, Caps: testDiscClientCaps(),
			}, "firstPlay")
			if tc.missing {
				if !errors.Is(err, disc.ErrMenuResourcesMissing) {
					t.Fatalf("OpenDisc error = %v, want menu resources missing", err)
				}
			} else if err != nil || opened.Format != tc.format {
				t.Fatalf("OpenDisc = %+v, %v; want %s", opened, err, tc.format)
			}
			if !slices.Equal(playback.calls, tc.calls) {
				t.Fatalf("disc open calls = %v, want %v", playback.calls, tc.calls)
			}
			if opened.Close != nil {
				opened.Close()
			}
		})
	}
}
