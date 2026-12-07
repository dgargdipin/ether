package stream

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

// memFile implements disc.File backed by an in-memory byte slice.
type memFile struct {
	name string
	r    *bytes.Reader
}

func (f *memFile) Stat() (fs.FileInfo, error) { return memFileInfo{f.name, f.r.Size()}, nil }
func (f *memFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *memFile) ReadAt(p []byte, off int64) (int, error) {
	return f.r.ReadAt(p, off)
}
func (f *memFile) Seek(off int64, whence int) (int64, error) { return f.r.Seek(off, whence) }
func (f *memFile) Close() error                              { return nil }

type memFileInfo struct {
	name string
	size int64
}

func (i memFileInfo) Name() string       { return i.name }
func (i memFileInfo) Size() int64        { return i.size }
func (i memFileInfo) Mode() fs.FileMode  { return 0o444 }
func (i memFileInfo) ModTime() time.Time { return time.Time{} }
func (i memFileInfo) IsDir() bool        { return false }
func (i memFileInfo) Sys() any           { return nil }

// memSource implements disc.Source entirely in memory (no local files).
type memSource struct {
	files map[string][]byte
}

func (s *memSource) Open(_ context.Context, path string) (disc.File, error) {
	if data, ok := s.files[path]; ok {
		return &memFile{name: path, r: bytes.NewReader(data)}, nil
	}
	return nil, fs.ErrNotExist
}

func (s *memSource) OpenImage(_ context.Context) (disc.File, error) {
	return nil, fs.ErrNotExist
}

// buildTestMPLS generates a spec-compliant Blu-ray MPLS binary with the given
// PlayItems (clipName, durationSeconds at 45 kHz).
func buildTestMPLS(items []struct {
	clip string
	secs float64
}) []byte {
	var playItems bytes.Buffer
	for _, it := range items {
		var body [20]byte
		copy(body[0:5], it.clip)
		copy(body[5:9], "M2TS")
		inTime := uint32(45000) // 1.0s
		outTime := inTime + uint32(it.secs*45000)
		binary.BigEndian.PutUint32(body[12:16], inTime)
		binary.BigEndian.PutUint32(body[16:20], outTime)
		var lenBuf [2]byte
		binary.BigEndian.PutUint16(lenBuf[:], uint16(len(body)))
		playItems.Write(lenBuf[:])
		playItems.Write(body[:])
	}

	var plHeader [10]byte
	// PlayList length excludes the 4-byte length field itself.
	binary.BigEndian.PutUint32(plHeader[0:4], uint32(6+playItems.Len()))
	binary.BigEndian.PutUint16(plHeader[6:8], uint16(len(items)))

	var out bytes.Buffer
	out.WriteString("MPLS0200")
	var offsets [12]byte
	binary.BigEndian.PutUint32(offsets[0:4], 20) // PlayList offset
	out.Write(offsets[:])
	out.Write(plHeader[:])
	out.Write(playItems.Bytes())
	return out.Bytes()
}

func TestProbePlaylistFromMemorySource(t *testing.T) {
	mpls := buildTestMPLS([]struct {
		clip string
		secs float64
	}{
		{clip: "00001", secs: 12.5},
		{clip: "00002", secs: 7.5},
	})
	src := &memSource{
		files: map[string][]byte{
			"BDMV/PLAYLIST/00001.MPLS": mpls,
		},
	}

	info, err := ProbePlaylist(context.Background(), src, 1)
	if err != nil {
		t.Fatalf("ProbePlaylist: %v", err)
	}
	if info.Number != 1 || info.Version != "0200" {
		t.Fatalf("unexpected header: %+v", info)
	}
	if len(info.ClipNames) != 2 || info.ClipNames[0] != "00001" || info.ClipNames[1] != "00002" {
		t.Fatalf("unexpected clips: %+v", info.ClipNames)
	}
	if info.DurationSeconds < 19.9 || info.DurationSeconds > 20.1 {
		t.Fatalf("duration = %v, want 20.0", info.DurationSeconds)
	}
}

func TestRepeatedPlaylistStaysInMenuStream(t *testing.T) {
	items := []struct {
		clip string
		secs float64
	}{{clip: "00121", secs: 80}, {clip: "00121", secs: 80}}
	source := &memSource{files: map[string][]byte{"BDMV/PLAYLIST/00001.MPLS": buildTestMPLS(items)}}
	s, err := NewSession(disc.Disc{Context: t.Context(), Source: source, Playback: func(context.Context, disc.PlaybackTarget) (disc.PlaybackPlan, error) {
		t.Fatal("a repeated menu clip must not open a title plan")
		return nil, nil
	}}, nil, WithEncoderDisabled(true), WithPlaySwitchDebounce(0))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PushMediaEvent(t.Context(), MediaEvent{Kind: MediaEventPlaylist, Playlist: 1}); err != nil {
		t.Fatal(err)
	}
	state, err := s.Advance(t.Context())
	// The playlist opens navigation, so Advance may publish the stream state;
	// it must never hand off to a title.
	if err != nil || state.Mode == disc.Play || s.State().Mode != disc.Stream || !s.State().NavigationReady {
		t.Fatalf("Advance = %q, %v, current mode %q", state.Mode, err, s.State().Mode)
	}
}

func TestNegotiateStreamSize(t *testing.T) {
	cases := []struct {
		vp       disc.Viewport
		wantW, h int
	}{
		{disc.Viewport{Width: 0, Height: 0}, 1280, 720},
		{disc.Viewport{Width: 3840, Height: 2160}, 1920, 1080},
		{disc.Viewport{Width: 1280, Height: 720}, 1280, 720},
		{disc.Viewport{Width: 800, Height: 600}, 800, 450},
		{disc.Viewport{Width: 200, Height: 100}, 320, 180},
		{disc.Viewport{Width: 1366, Height: 1024}, 1366, 768}, // iPad landscape
		{disc.Viewport{Width: 1024, Height: 1366}, 1024, 576}, // iPad portrait
		{disc.Viewport{Width: 844, Height: 390}, 692, 390},    // phone landscape
		{disc.Viewport{Width: 390, Height: 844}, 390, 218},    // phone portrait
	}
	for _, tc := range cases {
		w, h := negotiateStreamSize(tc.vp)
		if w != tc.wantW || h != tc.h {
			t.Errorf("negotiateStreamSize(%+v) = %dx%d, want %dx%d", tc.vp, w, h, tc.wantW, tc.h)
		}
		if w%2 != 0 || h%2 != 0 {
			t.Errorf("non-even dimensions %dx%d", w, h)
		}
	}
}

func TestLiveHLSBufferBlockingReloadAndDiscontinuity(t *testing.T) {
	buf := newLiveHLSBuffer(500*time.Millisecond, 2, 4)
	defer buf.Close()

	srv := httptest.NewServer(buf)
	defer srv.Close()

	// Publish init-1 + part 0 of MSN 1.
	buf.SetInit([]byte("ftyp-init-1"))
	buf.PublishFragment([]byte("part-1-0"), 500*time.Millisecond, time.Now())

	// Start an LL-HLS blocking playlist reload waiting for MSN 1, part 1.
	type reloadRes struct {
		body string
		err  error
	}
	reloadCh := make(chan reloadRes, 1)
	go func() {
		resp, err := http.Get(srv.URL + "/index.m3u8?_HLS_msn=1&_HLS_part=1")
		if err != nil {
			reloadCh <- reloadRes{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		reloadCh <- reloadRes{body: string(b), err: err}
	}()

	// Also start a preload-hint fetch for part-000001-1.m4s.
	preloadCh := make(chan []byte, 1)
	go func() {
		resp, err := http.Get(srv.URL + "/part-000001-1.m4s")
		if err != nil {
			preloadCh <- nil
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		preloadCh <- b
	}()

	time.Sleep(30 * time.Millisecond)
	buf.PublishFragment([]byte("part-1-1"), 500*time.Millisecond, time.Now())
	buf.PublishFragment([]byte("part-2-0"), 500*time.Millisecond, time.Now())
	buf.PublishFragment([]byte("part-2-1"), 500*time.Millisecond, time.Now())
	buf.PublishFragment([]byte("part-3-0"), 500*time.Millisecond, time.Now())
	buf.PublishFragment([]byte("part-3-1"), 500*time.Millisecond, time.Now())

	select {
	case res := <-reloadCh:
		if res.err != nil {
			t.Fatalf("blocking reload failed: %v", res.err)
		}
		for _, want := range []string{
			"#EXTM3U",
			"#EXT-X-VERSION:7",
			"#EXT-X-MAP:URI=\"init-1.mp4\"",
			"part-000002-0.m4s",
			"part-000003-1.m4s",
			"seg-000001.m4s",
			"#EXT-X-PRELOAD-HINT:TYPE=PART,URI=\"part-000004-0.m4s\"",
		} {
			if !strings.Contains(res.body, want) {
				t.Fatalf("playlist missing %q:\n%s", want, res.body)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("blocking reload timed out")
	}

	select {
	case got := <-preloadCh:
		if string(got) != "part-1-1" {
			t.Fatalf("preload part = %q, want part-1-1", string(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("preload fetch timed out")
	}

	// Verify full segment seg-000001.m4s is concatenation of both parts.
	resp, err := http.Get(srv.URL + "/seg-000001.m4s")
	if err != nil {
		t.Fatalf("GET seg-000001.m4s: %v", err)
	}
	segBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(segBytes) != "part-1-0part-1-1" {
		t.Fatalf("seg-000001.m4s = %q, want part-1-0part-1-1", string(segBytes))
	}

	// Switch init (simulating encoder restart on playlist change) -> discontinuity.
	buf.SetInit([]byte("ftyp-init-2"))
	buf.PublishFragment([]byte("part-4-0"), 500*time.Millisecond, time.Now())
	buf.PublishFragment([]byte("part-4-1"), 500*time.Millisecond, time.Now())

	resp, err = http.Get(srv.URL + "/index.m3u8")
	if err != nil {
		t.Fatalf("GET index.m3u8 after discontinuity: %v", err)
	}
	pl, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(pl), "#EXT-X-DISCONTINUITY") || !strings.Contains(string(pl), `URI="init-2.mp4"`) {
		t.Fatalf("expected discontinuity + init-2.mp4 in playlist:\n%s", string(pl))
	}
}

func TestInputWaitsForAuthoredNavigation(t *testing.T) {
	ctx := t.Context()
	sidecar := NewFakeSidecar(FakeSidecarConfig{})
	s, err := NewSession(disc.Disc{Context: ctx}, sidecar, WithEncoderDisabled(true))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.PushOverlay(ctx, OverlayUpdate{Cmd: OverlayFlush, Plane: 1}); err != nil {
		t.Fatal(err)
	}
	for _, event := range []MediaEvent{
		{Kind: MediaEventTitle, Title: 1},
		{Kind: MediaEventPlaylist, Playlist: -1}, // PLAYLIST_STOP
		{Kind: MediaEventTime, PTS: 90000},
	} {
		if err := s.PushMediaEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	input := disc.DiscInput{Action: "key", Key: "down"}
	var notReady disc.NavigationNotReady
	if _, err := s.HandleInput(ctx, input); !errors.As(err, &notReady) {
		t.Fatalf("early input error = %v, want NavigationNotReady", err)
	}
	if keys, _, _ := sidecar.RecordedInputs(); len(keys) != 0 || s.State().NavigationReady {
		t.Fatalf("early input reached sidecar or opened gate: keys = %+v", keys)
	}

	if err := s.PushMediaEvent(ctx, MediaEvent{Kind: MediaEventPlaylist, Playlist: 0}); err != nil {
		t.Fatal(err)
	}
	state, err := s.Advance(ctx)
	if err != nil || !state.NavigationReady {
		t.Fatalf("authored playlist did not publish readiness: %+v, %v", state, err)
	}
	if _, err := s.HandleInput(ctx, input); err != nil {
		t.Fatal(err)
	}
	if keys, _, _ := sidecar.RecordedInputs(); len(keys) != 1 || keys[0].Key != input.Key {
		t.Fatalf("applied keys = %+v, want one %q", keys, input.Key)
	}
}

func TestInputWaitsForPlaylistOrGraphicsMenuSettle(t *testing.T) {
	for _, trigger := range []string{"playlist", "graphics-settle"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				var logs bytes.Buffer
				sidecar := NewFakeSidecar(FakeSidecarConfig{})
				s, err := NewSession(disc.Disc{Context: ctx, Logger: slog.New(slog.NewTextHandler(&logs, nil))}, sidecar, WithEncoderDisabled(true))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()

				paint := func(plane uint8) {
					t.Helper()
					for _, update := range []OverlayUpdate{
						{Cmd: OverlayInit, Plane: plane, CanvasWidth: 1, CanvasHeight: 1},
						{Cmd: OverlayDraw, Plane: plane, Rect: disc.Rect{Width: 1, Height: 1},
							Stride: 4, Format: PixelFormatBGRA, Pixels: []byte{255, 255, 255, 255}},
						{Cmd: OverlayFlush, Plane: plane},
					} {
						if err := s.PushOverlay(ctx, update); err != nil {
							t.Fatal(err)
						}
					}
				}
				activateMenu := func() {
					t.Helper()
					if err := s.PushMediaEvent(ctx, MediaEvent{Kind: MediaEventMenu, MenuActive: true}); err != nil {
						t.Fatal(err)
					}
				}
				input := disc.DiscInput{Action: "key", Key: "down"}
				assertBlocked := func(signal string) {
					t.Helper()
					var notReady disc.NavigationNotReady
					if _, err := s.HandleInput(ctx, input); !errors.As(err, &notReady) {
						t.Fatalf("input after %s = %v, want NavigationNotReady", signal, err)
					}
					if keys, _, _ := sidecar.RecordedInputs(); len(keys) != 0 || s.State().NavigationReady {
						t.Fatalf("%s opened navigation or relayed input: keys = %+v", signal, keys)
					}
				}

				if trigger == "playlist" {
					paint(1)
					time.Sleep(graphicsNavigationSettle)
					synctest.Wait()
					assertBlocked("visible plane-1 flush alone")
					activateMenu()
					assertBlocked("menu became active before playlist")
					if err := s.PushMediaEvent(ctx, MediaEvent{Kind: MediaEventPlaylist, Playlist: 1, MenuActive: true}); err != nil {
						t.Fatal(err)
					}
				} else {
					activateMenu()
					paint(0)
					time.Sleep(graphicsNavigationSettle)
					synctest.Wait()
					assertBlocked("menu active with only plane 0 visible")
					paint(1)
					assertBlocked("visible interactive menu before settle")
				}

				time.Sleep(graphicsNavigationSettle)
				synctest.Wait()
				state, err := s.Advance(ctx)
				if err != nil || !state.NavigationReady {
					t.Fatalf("%s did not publish readiness: %+v, %v", trigger, state, err)
				}
				if log := logs.String(); !strings.Contains(log, "trigger="+trigger) || strings.Count(log, "BD-J navigation gate resolved") != 1 {
					t.Fatalf("expected one navigation gate resolution from %s, logs: %s", trigger, log)
				}
				if _, err := s.HandleInput(ctx, input); err != nil {
					t.Fatal(err)
				}
				if keys, _, _ := sidecar.RecordedInputs(); len(keys) != 1 || keys[0].Key != input.Key {
					t.Fatalf("relayed keys = %+v, want one %q", keys, input.Key)
				}
			})
		})
	}
}

func TestHandoffUsesAuthoredSeekInsteadOfHostClock(t *testing.T) {
	var target disc.PlaybackTarget
	s, err := NewSession(disc.Disc{Context: t.Context(), Playback: func(_ context.Context, next disc.PlaybackTarget) (disc.PlaybackPlan, error) {
		target = next
		return disc.PlaybackPlan{"positionSeconds": next.StartSeconds}, nil
	}}, nil, WithEncoderDisabled(true), WithPlaySwitchDebounce(0))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, event := range []MediaEvent{
		{Kind: MediaEventStill, StillSeconds: -1},
		{Kind: MediaEventPlaylist, Playlist: 0, DurationSeconds: 5543},
		{Kind: MediaEventTime, Playlist: 0, PositionSeconds: 521.979778, Seek: true},
		{Kind: MediaEventTime, Playlist: 0, PositionSeconds: 1},
		{Kind: MediaEventTime, Playlist: 29, PositionSeconds: 24, Seek: true},
	} {
		if err := s.PushMediaEvent(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	state, err := s.Advance(t.Context())
	if err != nil || state.Mode != disc.Play || target.Playlist == nil || *target.Playlist != 0 || target.StartSeconds != 521.979778 {
		t.Fatalf("Advance = %q, %v, playback target %+v", state.Mode, err, target)
	}
}

func TestTransparentFlushesKeepScheduledHandoff(t *testing.T) {
	s, err := NewSession(disc.Disc{Context: t.Context(), Playback: func(context.Context, disc.PlaybackTarget) (disc.PlaybackPlan, error) {
		return nil, nil
	}}, nil, WithEncoderDisabled(true), WithPlaySwitchDebounce(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PushMediaEvent(t.Context(), MediaEvent{Kind: MediaEventPlaylist, Playlist: 0, DurationSeconds: 5543}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	timer := s.handoffTimer
	s.mu.Unlock()
	if timer == nil {
		t.Fatal("expected a scheduled handoff")
	}
	if err := s.PushOverlay(t.Context(), OverlayUpdate{Cmd: OverlayFlush}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	sameTimer := s.handoffTimer == timer
	s.mu.Unlock()
	if !sameTimer {
		t.Fatal("transparent flush replaced the existing handoff timer")
	}
}

func TestShrek2RecordedTitleStartsWithMenuStillActive(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stop, start float64
		intro       bool
	}{
		{"chapter 3", 521.9784888888889, 521.9784888888889, false},
		{"chapter 4", 0, 669.4970666666667, false},
		{"Play Movie", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				var targets []disc.PlaybackTarget
				s, err := NewSession(disc.Disc{Context: ctx, Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
					targets = append(targets, target)
					return disc.PlaybackPlan{"sessionId": "feature", "positionSeconds": target.StartSeconds}, nil
				}}, nil, WithEncoderDisabled(true))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				push := func(ev MediaEvent) {
					t.Helper()
					if err := s.PushMediaEvent(ctx, ev); err != nil {
						t.Fatal(err)
					}
				}
				// rc.7 recorded the flush and playlist events. Model retained
				// graphics and flags explicitly, since rc.7 did not log them.
				_ = s.PushOverlay(ctx, OverlayUpdate{Cmd: OverlayInit, Plane: 1, CanvasWidth: 1, CanvasHeight: 1})
				_ = s.PushOverlay(ctx, OverlayUpdate{Cmd: OverlayDraw, Plane: 1, Rect: disc.Rect{Width: 1, Height: 1}, Format: PixelFormatRGBA, Pixels: []byte{0, 0, 0, 255}})
				push(MediaEvent{Kind: MediaEventMenu, MenuActive: true})
				push(MediaEvent{Kind: MediaEventPlaylist, Playlist: 1, MenuActive: true})
				if _, err := s.HandleInput(ctx, disc.DiscInput{Action: "key", Key: "ok"}); err != nil {
					t.Fatal(err)
				}
				_ = s.PushOverlay(ctx, OverlayUpdate{Cmd: OverlayFlush, Plane: 1})
				push(MediaEvent{Kind: MediaEventPlaylist, Playlist: -1, PositionSeconds: tc.stop})
				if tc.intro {
					push(MediaEvent{Kind: MediaEventPlaylist, Playlist: 20, DurationSeconds: 10.01})
					time.Sleep(defaultPlaySwitchDebounce)
					if state, _ := s.Advance(ctx); state.Mode == disc.Play {
						t.Fatal("short intro was handed off as the feature")
					}
				}
				push(MediaEvent{Kind: MediaEventPlaylist, Playlist: 0, DurationSeconds: 5543.329444444445, PositionSeconds: tc.start})
				push(MediaEvent{Kind: MediaEventStill, StillSeconds: -1})
				_ = s.PushOverlay(ctx, OverlayUpdate{Cmd: OverlayFlush, Plane: 1})
				time.Sleep(defaultPlaySwitchDebounce)
				synctest.Wait()
				state, err := s.Advance(ctx)
				if err != nil || state.Mode != disc.Play || state.Plan["positionSeconds"] != tc.start ||
					len(targets) != 1 || targets[0].Playlist == nil || *targets[0].Playlist != 0 {
					t.Fatalf("advance = %+v, targets = %+v, err = %v", state, targets, err)
				}
				_ = s.PushOverlay(ctx, OverlayUpdate{Cmd: OverlayFlush, Plane: 1})
				if s.State().Mode != disc.Play {
					t.Fatal("residual overlay replaced the title plan")
				}
			})
		})
	}
}

func TestStreamToPlayHandoffAndPopup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var fake *FakeSidecar
	var notifyCount atomic.Int32
	notifyCh := make(chan struct{}, 16)
	var handoffTargets []disc.PlaybackTarget
	var mu sync.Mutex

	eng := NewEngine(func() Sidecar {
		fake = NewFakeSidecar(FakeSidecarConfig{
			Width:           1280,
			Height:          720,
			MenuPlaylist:    1,
			MainPlaylist:    800,
			MainDurationSec: 7200,
			MainChapters:    14,
		})
		return fake
	},
		WithEncoderDisabled(true),
		WithPlaySwitchDebounce(40*time.Millisecond),
	)
	defer eng.Close()

	d := disc.Disc{
		Format: disc.BDJ,
		Request: disc.DiscSessionRequest{
			TitleID:  "title-bdj-1",
			Start:    "topMenu",
			Viewport: disc.Viewport{Width: 1920, Height: 1080},
			Pointer:  true,
		},
		Context: ctx,
		Notify: func() {
			notifyCount.Add(1)
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		},
		Stream: func(h http.Handler) (string, error) {
			return "/vela/v0/disc-sessions/sess-1/stream/sig/", nil
		},
		Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			mu.Lock()
			handoffTargets = append(handoffTargets, target)
			mu.Unlock()
			return disc.PlaybackPlan{
				"sessionId": "direct-play-1",
				"state":     "ready",
				"paths": []map[string]any{{
					"id":        "primary",
					"kind":      "direct",
					"transport": "file",
					"url":       "/direct/800.m2ts",
				}},
			}, nil
		},
	}

	st, err := eng.Start(ctx, d)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st.Mode != disc.Stream || st.Stream == nil {
		t.Fatalf("initial mode = %q, want stream", st.Mode)
	}
	if st.Stream.Pointer {
		t.Fatal("BD-J stream advertises pointer input")
	}
	// Verify PlaybackPlan contract fields and JSON serialization.
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal DiscState: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal DiscState: %v", err)
	}
	if wire["mode"] != "stream" {
		t.Fatalf("wire mode = %v, want stream", wire["mode"])
	}
	streamObj := wire["stream"].(map[string]any)
	planObj := streamObj["plan"].(map[string]any)
	paths := planObj["paths"].([]any)
	path0 := paths[0].(map[string]any)
	if path0["url"] != "/vela/v0/disc-sessions/sess-1/stream/sig/index.m3u8" {
		t.Fatalf("stream url = %v", path0["url"])
	}
	if path0["transport"] != "hls" || path0["mimeType"] != "application/vnd.apple.mpegurl" {
		t.Fatalf("unexpected path transport/mime: %+v", path0)
	}
	liveObj := planObj["live"].(map[string]any)
	if liveObj["mode"] != "low-delay" {
		t.Fatalf("live.mode = %v, want low-delay", liveObj["mode"])
	}

	// Test key and pointer input relay with coordinate conversion.
	if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "down"}); err != nil {
		t.Fatalf("key down: %v", err)
	}
	if fake.Focus() != 1 {
		t.Fatalf("focus after down = %d, want 1", fake.Focus())
	}
	// BD-J menus are remote-driven: the stream advertises no pointer and a
	// tap is refused instead of being acknowledged and silently ignored.
	nx, ny := 0.5, 0.25
	if _, err := eng.Input(ctx, disc.DiscInput{Action: "pointer", X: &nx, Y: &ny, Kind: "press"}); !errors.Is(err, disc.ErrInvalid) {
		t.Fatalf("pointer press err = %v, want disc.ErrInvalid", err)
	}
	if _, ptrs, _ := fake.RecordedInputs(); len(ptrs) != 0 {
		t.Fatalf("pointer reached the sidecar: %+v", ptrs)
	}

	// Move back to Play Movie button (0) and press OK -> clears overlay + starts playlist 800 -> play handoff!
	if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "up"}); err != nil {
		t.Fatalf("key up: %v", err)
	}
	if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "ok"}); err != nil {
		t.Fatalf("key ok: %v", err)
	}

	// Wait for debounced Notify and Advance into disc.Play mode.
	var playState disc.DiscState
	deadline := time.After(2 * time.Second)
	for playState.Mode == "" {
		select {
		case <-notifyCh:
			adv, err := eng.Advance(ctx)
			if err != nil {
				t.Fatalf("Advance: %v", err)
			}
			if adv.Mode != "" {
				playState = adv
			}
		case <-deadline:
			t.Fatalf("timed out waiting for stream->play handoff")
		}
	}
	if playState.Mode != disc.Play {
		t.Fatalf("handoff mode = %q, want play", playState.Mode)
	}
	if playState.Menus == nil || !playState.Menus.Top || !playState.Menus.Popup {
		t.Fatalf("expected menus {top:true, popup:true}, got %+v", playState.Menus)
	}
	if playState.Title == nil || playState.Title.Number != 1 || playState.Title.Chapters != 14 {
		t.Fatalf("unexpected title: %+v", playState.Title)
	}
	mu.Lock()
	if len(handoffTargets) != 1 || handoffTargets[0].Playlist == nil || *handoffTargets[0].Playlist != 800 {
		t.Fatalf("unexpected handoff targets: %+v", handoffTargets)
	}
	mu.Unlock()

	// Press popupMenu during play mode -> switches back to stream mode immediately!
	popupState, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "popupMenu"})
	if err != nil {
		t.Fatalf("popupMenu input: %v", err)
	}
	if popupState.Mode != disc.Stream {
		t.Fatalf("expected immediate switch back to stream on popupMenu, got %q", popupState.Mode)
	}

	// Dismiss popup with 'back' -> switches back to play mode after debounce!
	if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "back"}); err != nil {
		t.Fatalf("back input: %v", err)
	}
	var resumedState disc.DiscState
	deadline = time.After(2 * time.Second)
	for resumedState.Mode == "" {
		select {
		case <-notifyCh:
			adv, err := eng.Advance(ctx)
			if err != nil {
				t.Fatalf("Advance resume: %v", err)
			}
			if adv.Mode != "" {
				resumedState = adv
			}
		case <-deadline:
			t.Fatalf("timed out waiting for popup->play resume")
		}
	}
	if resumedState.Mode != disc.Play {
		t.Fatalf("resumed mode = %q, want play", resumedState.Mode)
	}

	// Playback ended -> fake sidecar returns to top menu (stream mode).
	pos := 7200.0
	afterEnd, err := eng.Input(ctx, disc.DiscInput{Action: "playback", Event: "ended", PositionSeconds: &pos})
	if err != nil {
		t.Fatalf("playback ended: %v", err)
	}
	if afterEnd.Mode != disc.Stream {
		t.Fatalf("mode after playback ended = %q, want stream", afterEnd.Mode)
	}

	// Stop -> ended.
	endedState, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "stop"})
	if err != nil {
		t.Fatalf("stop key: %v", err)
	}
	if endedState.Mode != disc.Ended || endedState.Reason != "runtime_exited" || endedState.Message == "" {
		t.Fatalf("expected ended/runtime_exited, got %+v", endedState)
	}
}

func TestPlayHandoffFailureStaysInStreamMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	notifyCh := make(chan struct{}, 8)
	sess, err := NewSession(disc.Disc{
		Format:  disc.BDJ,
		Context: ctx,
		Notify: func() {
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		},
		Playback: func(context.Context, disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			return nil, errors.New("broker unavailable")
		},
	}, nil, WithEncoderDisabled(true), WithPlaySwitchDebounce(10*time.Millisecond))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	_ = sess.PushMediaEvent(ctx, MediaEvent{Kind: MediaEventPlaylist, Playlist: 800, DurationSeconds: 3600, MainFeature: true})
	// The playlist selection first opens navigation (one notification), then
	// the debounced handoff fires (a second). Neither may leave stream mode.
	for range 2 {
		select {
		case <-notifyCh:
		case <-time.After(1 * time.Second):
			t.Fatalf("expected handoff notification")
		}
		adv, err := sess.Advance(ctx)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if adv.Mode == disc.Play {
			t.Fatalf("Playback error must not hand off to play mode")
		}
	}
	if sess.State().Mode != disc.Stream {
		t.Fatalf("session mode = %q, want stream", sess.State().Mode)
	}
}

func requireFFmpeg(t *testing.T) (string, string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not on PATH")
	}
	return ffmpeg, ffprobe
}

func TestEndToEndFakeSidecarFFmpegStreamAndGlassToGlassLatency(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var mountMux sync.Mutex
	var mounted http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mountMux.Lock()
		h := mounted
		mountMux.Unlock()
		if h == nil {
			http.NotFound(w, r)
			return
		}
		http.StripPrefix("/stream/sig", h).ServeHTTP(w, r)
	}))
	defer srv.Close()

	var fake *FakeSidecar
	notifyCh := make(chan struct{}, 16)
	eng := NewEngine(func() Sidecar {
		fake = NewFakeSidecar(FakeSidecarConfig{
			Width:           640,
			Height:          360,
			MenuPlaylist:    1,
			MainPlaylist:    800,
			MainDurationSec: 5400,
		})
		return fake
	},
		WithFFmpegPath(ffmpeg),
		WithFPS(24),
		WithPartDuration(250*time.Millisecond),
		WithPartsPerSegment(2),
		WithPlaySwitchDebounce(50*time.Millisecond),
	)
	defer eng.Close()

	st, err := eng.Start(ctx, disc.Disc{
		Format: disc.BDJ,
		Request: disc.DiscSessionRequest{
			TitleID:  "bdj-e2e",
			Start:    "topMenu",
			Viewport: disc.Viewport{Width: 640, Height: 360},
			Pointer:  true,
		},
		Context: ctx,
		Notify: func() {
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		},
		Stream: func(h http.Handler) (string, error) {
			mountMux.Lock()
			mounted = h
			mountMux.Unlock()
			return srv.URL + "/stream/sig/", nil
		},
		Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			return disc.PlaybackPlan{"sessionId": "direct-800", "state": "ready"}, nil
		},
	})
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	if st.Mode != disc.Stream || st.Stream == nil {
		t.Fatalf("expected stream mode, got %+v", st)
	}

	// 1. Fetch live HLS playlist over HTTP (blocks automatically until init + first part ready).
	manifestURL := st.Stream.Plan["paths"].([]map[string]any)[0]["url"].(string)
	resp, err := http.Get(manifestURL)
	if err != nil {
		t.Fatalf("GET %s: %v", manifestURL, err)
	}
	playlistBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("playlist status = %d, body = %s", resp.StatusCode, string(playlistBody))
	}
	if !strings.Contains(string(playlistBody), "#EXT-X-MAP:URI=\"init-1.mp4\"") {
		t.Fatalf("unexpected playlist:\n%s", string(playlistBody))
	}

	// 2. Measure glass-to-glass latency across 5 timed key presses.
	sess := eng.Session()
	keys := []disc.DiscKey{"down", "down", "up", "up"}
	for _, k := range keys {
		before := sess.Metrics().Samples
		if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: k}); err != nil {
			t.Fatalf("Input key %s: %v", k, err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for sess.Metrics().Samples <= before {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for encoded segment carrying key %s (metrics=%+v)", k, sess.Metrics())
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	beforeDown := sess.Metrics().Samples
	if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "down"}); err != nil {
		t.Fatalf("Input key down: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for sess.Metrics().Samples <= beforeDown {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for encoded segment carrying key down")
		}
		time.Sleep(15 * time.Millisecond)
	}

	m := sess.Metrics()
	t.Logf("Glass-to-glass latency (640x360 @ 24fps, 250ms LL-HLS parts): samples=%d last=%v (input->overlay=%v, overlay->seg=%v) p50=%v p95=%v",
		m.Samples, m.LastGlassToGlass, m.LastInputToOverlay, m.LastOverlayToSegment, m.P50GlassToGlass, m.P95GlassToGlass)
	if m.Samples < 5 {
		t.Fatalf("expected >=5 latency samples, got %d", m.Samples)
	}
	if m.P95GlassToGlass > 2*time.Second {
		t.Fatalf("glass-to-glass P95 latency too high: %v", m.P95GlassToGlass)
	}

	// 3. Fetch init-1.mp4 + seg-000001.m4s over HTTP and validate H.264 stream with ffprobe.
	initBytes := httpGetBytes(t, srv.URL+"/stream/sig/init-1.mp4")
	segBytes := httpGetBytes(t, srv.URL+"/stream/sig/seg-000001.m4s")
	combined := append(initBytes, segBytes...)

	probe := exec.CommandContext(ctx, ffprobe,
		"-hide_banner", "-loglevel", "error",
		"-count_frames",
		"-show_entries", "stream=codec_name,width,height,nb_read_frames",
		"-of", "json", "pipe:0")
	probe.Stdin = bytes.NewReader(combined)
	probeOut, err := probe.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe failed: %v\n%s", err, string(probeOut))
	}
	var parsed struct {
		Streams []struct {
			CodecName    string `json:"codec_name"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			NbReadFrames string `json:"nb_read_frames"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(probeOut, &parsed); err != nil {
		t.Fatalf("parse ffprobe json: %v\n%s", err, string(probeOut))
	}
	// Overlay-only output still carries one (silent) AAC track, so its init
	// matches runs that composite a clip with audio.
	if len(parsed.Streams) != 2 || parsed.Streams[0].CodecName != "h264" || parsed.Streams[0].Width != 640 || parsed.Streams[0].Height != 360 ||
		parsed.Streams[1].CodecName != "aac" {
		t.Fatalf("unexpected probed streams: %+v", parsed.Streams)
	}

	// The last down landed on Button 1 (Chapters); verify focus, then activate Button 0 (Play Movie).
	if fake.Focus() != 1 {
		t.Fatalf("focus after down = %d, want 1", fake.Focus())
	}
	// 4. Activate Play Movie -> switch to play mode (stops encoder) -> popupMenu -> resume stream (init-2.mp4).
	for _, k := range []disc.DiscKey{"up", "ok"} {
		if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: k}); err != nil {
			t.Fatalf("Input key %s: %v", k, err)
		}
	}
	waitMode := func(want disc.Mode) {
		t.Helper()
		dl := time.After(3 * time.Second)
		for {
			if adv, err := eng.Advance(ctx); err != nil {
				t.Fatalf("Advance: %v", err)
			} else if adv.Mode == want {
				return
			}
			select {
			case <-notifyCh:
			case <-dl:
				t.Fatalf("timed out waiting for mode %q (current=%q)", want, sess.State().Mode)
			}
		}
	}
	waitMode(disc.Play)

	popupSt, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "popupMenu"})
	if err != nil {
		t.Fatalf("Input popupMenu: %v", err)
	}
	if popupSt.Mode != disc.Stream {
		t.Fatalf("expected immediate stream return on popupMenu, got %q", popupSt.Mode)
	}
	// Verify new encoder run publishes init-2.mp4 with discontinuity.
	dl := time.Now().Add(3 * time.Second)
	for {
		pl := string(httpGetBytes(t, manifestURL))
		if strings.Contains(pl, `URI="init-2.mp4"`) {
			break
		}
		if time.Now().After(dl) {
			t.Fatalf("expected init-2.mp4 after popup resume; playlist:\n%s", pl)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func TestEndToEndVideoPlusARGBOverlayCompositing(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Generate a real 2-second pure-blue MPEG-TS clip (320x180) in memory.
	genCmd := exec.CommandContext(ctx, ffmpeg,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=0x0000FF:s=320x180:r=24:d=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-f", "mpegts", "pipe:1",
	)
	m2tsBytes, err := genCmd.Output()
	if err != nil {
		t.Fatalf("generate test M2TS: %v", err)
	}

	// Package into an in-memory BDMV disc.Source (no filesystem access by DM7).
	src := &memSource{
		files: map[string][]byte{
			"BDMV/PLAYLIST/00001.mpls": buildTestMPLS([]struct {
				clip string
				secs float64
			}{{clip: "00001", secs: 2.0}}),
			"BDMV/STREAM/00001.m2ts": m2tsBytes,
		},
	}

	var mountMux sync.Mutex
	var mounted http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mountMux.Lock()
		h := mounted
		mountMux.Unlock()
		http.StripPrefix("/stream", h).ServeHTTP(w, r)
	}))
	defer srv.Close()

	eng := NewEngine(func() Sidecar {
		return NewFakeSidecar(FakeSidecarConfig{
			Width:        320,
			Height:       180,
			MenuPlaylist: 1,
			MainPlaylist: 800,
		})
	},
		WithFFmpegPath(ffmpeg),
		WithFPS(24),
		WithPartDuration(250*time.Millisecond),
		WithPartsPerSegment(2),
	)
	defer eng.Close()

	_, err = eng.Start(ctx, disc.Disc{
		Format: disc.BDJ,
		Request: disc.DiscSessionRequest{
			TitleID:  "bdj-composite",
			Start:    "topMenu",
			Viewport: disc.Viewport{Width: 320, Height: 180},
		},
		Source:  src,
		Context: ctx,
		Stream: func(h http.Handler) (string, error) {
			mountMux.Lock()
			mounted = h
			mountMux.Unlock()
			return srv.URL + "/stream/", nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait until the composited video+overlay run publishes a segment (init-2.mp4
	// after the playlist video attaches, or init-1.mp4 if attached immediately).
	var initURI, segURI string
	dl := time.Now().Add(8 * time.Second)
	for time.Now().Before(dl) {
		pl := string(httpGetBytes(t, srv.URL+"/stream/index.m3u8"))
		lines := strings.Split(pl, "\n")
		var lastInit, lastSeg string
		for _, ln := range lines {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, `#EXT-X-MAP:URI="`) {
				lastInit = strings.TrimSuffix(strings.TrimPrefix(ln, `#EXT-X-MAP:URI="`), `"`)
			}
			if strings.HasPrefix(ln, "seg-") && strings.HasSuffix(ln, ".m4s") {
				lastSeg = ln
			}
		}
		// Wait for at least init-2 (after SetVideo attached playlist 00001) or seg-000002.
		if lastSeg != "" && (lastInit == "init-2.mp4" || strings.Compare(lastSeg, "seg-000002.m4s") >= 0) {
			initURI, segURI = lastInit, lastSeg
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if initURI == "" || segURI == "" {
		t.Fatalf("timed out waiting for composited segment")
	}

	// Decode 1 RGB24 frame from init + segment via FFmpeg and verify pixel colors!
	mp4Data := append(httpGetBytes(t, srv.URL+"/stream/"+initURI), httpGetBytes(t, srv.URL+"/stream/"+segURI)...)
	dec := exec.CommandContext(ctx, ffmpeg,
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-frames:v", "1",
		"-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:1",
	)
	dec.Stdin = bytes.NewReader(mp4Data)
	rgb, err := dec.Output()
	if err != nil {
		t.Fatalf("decode composited frame: %v", err)
	}
	if len(rgb) != 320*180*3 {
		t.Fatalf("decoded frame size = %d, want %d", len(rgb), 320*180*3)
	}

	sample := func(x, y int) (r, g, b byte) {
		off := (y*320 + x) * 3
		return rgb[off], rgb[off+1], rgb[off+2]
	}

	// Right side (280, 90) is outside the overlay panel -> must show BLUE M2TS playlist video!
	bgR, bgG, bgB := sample(280, 90)
	if bgB < 180 || bgR > 60 || bgG > 60 {
		t.Fatalf("background pixel (280,90) = rgb(%d,%d,%d), expected blue M2TS video", bgR, bgG, bgB)
	}

	// Selected button 0 center (x = 320/12 + 320/8 = 66, y = 180/3 + 180/20 = 69) -> must show GOLD ARGB overlay!
	btnR, btnG, btnB := sample(66, 69)
	if btnR < 180 || btnG < 150 || btnB > 80 {
		t.Fatalf("selected button pixel (66,69) = rgb(%d,%d,%d), expected gold BD-J overlay", btnR, btnG, btnB)
	}
	// Inside semi-transparent panel (20, 40): alpha=200 dark panel over blue M2TS -> blended blue ~90-120.
	panR, panG, panB := sample(20, 40)
	if panB < 70 || panB > 150 || panR > 50 {
		t.Fatalf("semi-transparent panel pixel (20,40) = rgb(%d,%d,%d), expected alpha-blended panel over blue", panR, panG, panB)
	}
	t.Logf("Composited pixel check passed: M2TS bg=(%d,%d,%d) semi-transparent panel=(%d,%d,%d) BD-J gold button=(%d,%d,%d) [%s + %s]",
		bgR, bgG, bgB, panR, panG, panB, btnR, btnG, btnB, initURI, segURI)
}

func httpGetBytes(t *testing.T, url string) []byte {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status %d: %s", url, resp.StatusCode, fmt.Sprintf("%q", string(body)))
	}
	return body
}

type pointerTestSidecar struct{ *FakeSidecar }

func (pointerTestSidecar) SupportsPointer() bool { return true }

func TestPointerPressHitsPlayInFittedPortraitPicture(t *testing.T) {
	ctx := t.Context()
	fake := NewFakeSidecar(FakeSidecarConfig{Width: 1280, Height: 720})
	eng := NewEngine(func() Sidecar { return pointerTestSidecar{fake} },
		WithEncoderDisabled(true), WithPlaySwitchDebounce(time.Millisecond))
	t.Cleanup(func() { _ = eng.Close() })
	notify := make(chan struct{}, 1)
	played := -1
	state, err := eng.Start(ctx, disc.Disc{
		Context: ctx,
		Request: disc.DiscSessionRequest{Viewport: disc.Viewport{Width: 800, Height: 1200}, Pointer: true},
		Notify: func() {
			select {
			case notify <- struct{}{}:
			default:
			}
		},
		Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			played = *target.Playlist
			return disc.PlaybackPlan{"sessionId": "play"}, nil
		},
	})
	if err != nil || state.Stream == nil || !state.Stream.Pointer || state.Stream.Width != 800 || state.Stream.Height != 450 {
		t.Fatalf("start = %+v, %v", state, err)
	}
	if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "down"}); err != nil || fake.Focus() != 1 {
		t.Fatalf("focus = %d, key error = %v", fake.Focus(), err)
	}
	// Vela subtracts the 375px letterbox before normalizing the touch.
	x, y := 120.0/800, (545.0-375)/450
	state, err = eng.Input(ctx, disc.DiscInput{Action: "pointer", Kind: "press", X: &x, Y: &y})
	if err != nil {
		t.Fatal(err)
	}
	_, pointers, _ := fake.RecordedInputs()
	if len(pointers) != 1 || pointers[0].X != 192 || pointers[0].Y != 272 || fake.Focus() != 0 {
		t.Fatalf("pointer routed to %+v, focus = %d", pointers, fake.Focus())
	}
	timeout := time.After(time.Second)
	for state.Mode != disc.Play {
		select {
		case <-timeout:
			t.Fatal("tap on Play did not hand off")
		case <-notify:
			state, err = eng.Advance(ctx)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if played != 800 {
		t.Fatalf("tap handed off playlist %d, want 800", played)
	}
}

func TestWarmBackCallsAuthoredTopMenuOnRetainedSidecar(t *testing.T) {
	ctx := t.Context()
	fake := NewFakeSidecar(FakeSidecarConfig{Width: 320, Height: 180, MenuPlaylist: 1})
	eng := NewEngine(func() Sidecar { return fake }, WithEncoderDisabled(true))
	defer eng.Close()

	state, err := eng.Start(ctx, disc.Disc{
		Format: disc.BDJ, Context: ctx,
		Request: disc.DiscSessionRequest{Start: "topMenu"},
		Stream:  func(http.Handler) (string, error) { return "/menu/", nil },
	})
	if err != nil || state.Mode != disc.Stream {
		t.Fatalf("initial state = %q, %v", state.Mode, err)
	}
	s := eng.session
	s.mu.Lock()
	s.mode = disc.Play
	s.state = disc.DiscState{Mode: disc.Play, NavigationReady: true, Menus: &disc.DiscMenus{Top: true}}
	s.topMenuAvail = true
	s.mu.Unlock()

	state, err = eng.Input(ctx, disc.DiscInput{Action: "key", Key: "back"})
	if err != nil || state.Mode != disc.Stream || state.Stream == nil || !s.canvas.Visible() {
		t.Fatalf("warm Back state = %+v, %v", state, err)
	}
	keys, _, _ := fake.RecordedInputs()
	if len(keys) != 1 || keys[0].Key != "topMenu" {
		t.Fatalf("sidecar keys = %v, want a single topMenu", keys)
	}
}

type warmMenuFake struct {
	*FakeSidecar
	topRejected, popupResponds bool
	popupDraws                 bool
	popupFeed                  Feed
	keys                       []disc.DiscKey
}

func (f *warmMenuFake) SendKey(ctx context.Context, ev KeyEvent) error {
	f.keys = append(f.keys, ev.Key)
	switch {
	case ev.Key == "topMenu" && f.topRejected:
		return f.feed.PushMediaEvent(ctx, MediaEvent{Kind: MediaEventMenuInput, MenuKey: ev.Key, MenuResult: MenuInputMasked})
	case ev.Key == "popupMenu" && f.popupDraws:
		for _, upd := range []OverlayUpdate{
			{Cmd: OverlayInit, CanvasWidth: 320, CanvasHeight: 180},
			{Cmd: OverlayDraw, Rect: disc.Rect{Y: 120, Width: 320, Height: 60}, Format: PixelFormatBGRA, Pixels: solidBGRA(320, 60, 0, 0, 255, 255)},
			{Cmd: OverlayFlush},
		} {
			if err := f.popupFeed.PushOverlay(ctx, upd); err != nil {
				return err
			}
		}
		return nil
	case ev.Key == "popupMenu" && f.popupResponds:
		// Some authored menus switch playlists before drawing any overlay.
		return f.feed.PushMediaEvent(ctx, MediaEvent{Kind: MediaEventPlaylist, Playlist: 2, DurationSeconds: 10})
	default:
		return nil
	}
}

func TestWarmMenuFallback(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		controls                   MediaEvent
		topRejected, popupResponds bool
		keys                       []disc.DiscKey
	}{
		{
			name:          "masked top skips to popup",
			controls:      MediaEvent{TopMenu: true, TopMenuMasked: true, PopupAvailable: true},
			popupResponds: true, keys: []disc.DiscKey{"popupMenu"},
		},
		{
			name:          "absent top skips to popup",
			controls:      MediaEvent{PopupAvailable: true},
			popupResponds: true, keys: []disc.DiscKey{"popupMenu"},
		},
		{
			name:        "native mask changed after last snapshot",
			controls:    MediaEvent{TopMenu: true, PopupAvailable: true},
			topRejected: true, popupResponds: true, keys: []disc.DiscKey{"topMenu", "popupMenu"},
		},
		{
			name:          "silent top falls back to popup",
			controls:      MediaEvent{TopMenu: true, PopupAvailable: true},
			popupResponds: true, keys: []disc.DiscKey{"topMenu", "popupMenu"},
		},
		{
			name:     "neither command changes navigation",
			controls: MediaEvent{TopMenu: true, PopupAvailable: true},
			keys:     []disc.DiscKey{"topMenu", "popupMenu"},
		},
		{
			name:     "both masked",
			controls: MediaEvent{TopMenu: true, TopMenuMasked: true, PopupAvailable: true, PopupMasked: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				fake := &warmMenuFake{
					FakeSidecar: NewFakeSidecar(FakeSidecarConfig{Width: 320, Height: 180, MenuPlaylist: 1}),
					topRejected: tc.topRejected, popupResponds: tc.popupResponds,
				}
				eng := NewEngine(func() Sidecar { return fake }, WithEncoderDisabled(true))
				defer eng.Close()
				if _, err := eng.Start(ctx, disc.Disc{
					Format: disc.BDJ, Context: ctx,
					Request: disc.DiscSessionRequest{Start: "topMenu"},
					Stream:  func(http.Handler) (string, error) { return "/menu/", nil },
				}); err != nil {
					t.Fatal(err)
				}
				s := eng.Session()
				s.mu.Lock()
				s.mode = disc.Play
				s.state = disc.DiscState{Mode: disc.Play, NavigationReady: true, Menus: &disc.DiscMenus{}}
				s.currentPlaylist = 0
				s.mu.Unlock()
				tc.controls.Kind = MediaEventMenuControls
				if err := s.PushMediaEvent(ctx, tc.controls); err != nil {
					t.Fatal(err)
				}

				// rc.51 Vela sends topMenu for the Back gesture.
				state, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: "topMenu"})
				if tc.popupResponds {
					if err != nil || state.Mode != disc.Stream {
						t.Fatalf("warm menu returned mode %s, error %v", state.Mode, err)
					}
				} else {
					var unavailable disc.WarmMenuUnavailable
					if !errors.As(err, &unavailable) {
						t.Fatalf("warm menu error = %v, want WarmMenuUnavailable", err)
					}
					if err := s.PushMediaEvent(ctx, MediaEvent{Kind: MediaEventMenu, MenuActive: true}); err != nil {
						t.Fatal(err)
					}
					if state := s.State(); state.Mode != disc.Play {
						t.Fatalf("late menu event changed state to %s", state.Mode)
					}
				}
				if !slices.Equal(fake.keys, tc.keys) {
					t.Fatalf("sent keys %v, want %v", fake.keys, tc.keys)
				}
			})
		})
	}
}

func TestTouchStatePublishesTargetsAndUnsupportedOutcome(t *testing.T) {
	ctx := t.Context()
	s, err := NewSession(disc.Disc{
		Format: disc.BDJ, Context: ctx, Request: disc.DiscSessionRequest{Pointer: true},
		Stream: func(http.Handler) (string, error) { return "/menu/", nil },
	}, nil, WithEncoderDisabled(true))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.PushTouch(ctx, TouchUpdate{Strategy: disc.TapUnsupported}); err != nil {
		t.Fatal(err)
	}
	state, err := s.Advance(ctx)
	if err != nil || state.Stream == nil || state.Stream.Touch == nil {
		t.Fatalf("touch was not published: %+v, %v", state, err)
	}
	touch := state.Stream.Touch
	if !touch.PointerUnsupported || touch.LastTap == nil ||
		touch.LastTap.Number != 1 || touch.LastTap.Strategy != disc.TapUnsupported {
		t.Fatalf("unsupported tap = %+v", touch)
	}

	target := disc.Rect{X: 100, Y: 30, Width: 160, Height: 40}
	if err := s.PushTouch(ctx, TouchUpdate{Targets: []disc.Rect{target}}); err != nil {
		t.Fatal(err)
	}
	touch = s.State().Stream.Touch
	if touch.PointerUnsupported || len(touch.Targets) != 1 || touch.Targets[0] != target {
		t.Fatalf("updated targets = %+v", touch)
	}
	touch.Targets[0].X = 0
	if got := s.State().Stream.Touch.Targets[0]; got != target {
		t.Fatalf("caller mutated session targets: %+v", got)
	}
}
