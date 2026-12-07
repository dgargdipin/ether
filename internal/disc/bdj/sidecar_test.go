package bdj

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/bdj/stream"
)

func TestReadNavigationUsesSeekEventTime(t *testing.T) {
	var frame [40]byte
	le.PutUint32(frame[:], 24)
	le.PutUint32(frame[12:], 45000*522)
	le.PutUint64(frame[16:], 90000)
	event, err := readNavigation(frame[:])
	if err != nil || !event.Seek || event.PositionSeconds != 522 || event.PTS != 90000*522 {
		t.Fatalf("readNavigation = %+v, %v", event, err)
	}
}

func TestFrameBounds(t *testing.T) {
	for _, raw := range [][]byte{
		{0, 0, 0, 0, overlayFrame},
		{0xff, 0xff, 0xff, 0xff, overlayFrame},
		{42, 0, 0, 0, navigationFrame},
		{2, 0, 0, 0, errorFrame}, // header without its promised payload
	} {
		if _, _, err := readFrame(bytes.NewReader(raw)); err == nil {
			t.Fatalf("accepted malformed frame %v", raw)
		}
	}
	var wire bytes.Buffer
	if err := writeFrame(&wire, keyCommand, []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	kind, payload, err := readFrame(&wire)
	if err != nil || kind != keyCommand || !bytes.Equal(payload, []byte{1, 2, 3}) {
		t.Fatalf("bad round trip: %d %v %v", kind, payload, err)
	}
}

func TestReadBlocks(t *testing.T) {
	data := make([]byte, 2*sectorSize)
	data[sectorSize] = 123
	var req [8]byte
	le.PutUint32(req[:], 1)
	le.PutUint32(req[4:], 1)
	b, err := readBlocks(bytes.NewReader(data), int64(len(data)), req[:])
	if err != nil || len(b) != sectorSize || b[0] != 123 {
		t.Fatal("incorrect sector read", err)
	}
	le.PutUint32(req[:], 2)
	if b, err = readBlocks(bytes.NewReader(data), int64(len(data)), req[:]); b != nil || err != nil {
		t.Fatal("out-of-range block request was not handled")
	}
	le.PutUint32(req[4:], maxBlocks+1)
	if _, err = readBlocks(bytes.NewReader(data), int64(len(data)), req[:]); err == nil {
		t.Fatal("accepted excessive request")
	}
}

type fixtureFeed struct {
	colors chan [4]byte
	text   chan struct{}
	exits  chan string
	touch  chan stream.TouchUpdate
	menu   chan stream.MediaEvent
}

func (f fixtureFeed) PushOverlay(_ context.Context, ev stream.OverlayUpdate) error {
	if ev.Cmd != stream.OverlayDraw {
		return nil
	}
	for i := 0; i < len(ev.Pixels); i += 4 {
		if ev.Pixels[i] == 255 && ev.Pixels[i+1] == 255 &&
			ev.Pixels[i+2] == 255 && ev.Pixels[i+3] == 255 {
			select {
			case f.text <- struct{}{}:
			default:
			}
			break
		}
	}
	if ev.Rect.X == 0 && ev.Rect.Y == 0 {
		var color [4]byte
		copy(color[:], ev.Pixels)
		select {
		case f.colors <- color:
		default:
		}
	}
	return nil
}
func (f fixtureFeed) PushTouch(_ context.Context, update stream.TouchUpdate) error {
	if update.Strategy != "" {
		f.touch <- update
	}
	return nil
}

func (f fixtureFeed) PushMediaEvent(_ context.Context, ev stream.MediaEvent) error {
	switch ev.Kind {
	case stream.MediaEventExited:
		f.exits <- ev.Error
	case stream.MediaEventMenuControls, stream.MediaEventMenuInput:
		f.menu <- ev
	}
	return nil
}

type fixtureImage string

func (f fixtureImage) Open(context.Context, string) (disc.File, error) {
	return nil, os.ErrNotExist
}
func (f fixtureImage) OpenImage(context.Context) (disc.File, error) {
	return os.Open(string(f))
}

type fixtureFolder string

func (f fixtureFolder) Open(_ context.Context, name string) (disc.File, error) {
	file, err := os.DirFS(string(f)).Open(name)
	if err != nil {
		return nil, err
	}
	return file.(*os.File), nil
}

func (f fixtureFolder) OpenImage(context.Context) (disc.File, error) {
	return nil, fs.ErrNotExist
}

func TestBundledSidecar(t *testing.T) {
	bundle := os.Getenv("ETHER_BDJ_TEST_BUNDLE")
	folder := os.Getenv("ETHER_BDJ_TEST_DISC")
	if bundle == "" || folder == "" {
		t.Skip("set ETHER_BDJ_TEST_BUNDLE and ETHER_BDJ_TEST_DISC to run the Xlet integration")
	}
	if _, err := os.Stat(filepath.Join(folder, "BDMV")); err != nil {
		t.Fatal(err)
	}
	t.Run("folder", func(t *testing.T) { exerciseSidecar(t, bundle, folder, nil) })
	t.Run("virtual folder", func(t *testing.T) { exerciseSidecar(t, bundle, "", fixtureFolder(folder)) })
	if iso := os.Getenv("ETHER_BDJ_TEST_ISO"); iso != "" {
		t.Run("block bridge", func(t *testing.T) { exerciseSidecar(t, bundle, "", fixtureImage(iso)) })
	}
}

func exerciseSidecar(t *testing.T, bundle, folder string, source disc.Source) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	feed := fixtureFeed{
		colors: make(chan [4]byte, 16), text: make(chan struct{}, 1), exits: make(chan string, 1),
		touch: make(chan stream.TouchUpdate, 4), menu: make(chan stream.MediaEvent, 16),
	}
	s := &Sidecar{config: Config{
		Bundle:    bundle,
		LocalPath: func(context.Context, disc.Disc) (string, error) { return folder, nil },
		Stderr:    os.Stderr,
	}}
	defer s.Close()
	start := time.Now()
	if err := s.Start(ctx, disc.Disc{Context: ctx, Format: disc.BDJ, Source: source,
		Request: disc.DiscSessionRequest{Start: "topMenu", Pointer: true}}, feed); err != nil {
		t.Fatal(err)
	}
	t.Logf("title start in %v", time.Since(start))
	waitColor := func(want [4]byte) {
		t.Helper()
		deadline := time.NewTimer(6 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case color := <-feed.colors:
				if color == want {
					return
				}
				t.Logf("received BGRA %v", color)
			case failure := <-feed.exits:
				t.Fatal(failure)
			case <-deadline.C:
				t.Fatalf("no overlay with BGRA %v", want)
			}
		}
	}
	waitColor([4]byte{255, 0, 0, 255})
	t.Logf("first painted pixels in %v", time.Since(start))
	select {
	case <-feed.text:
	case failure := <-feed.exits:
		t.Fatal(failure)
	case <-time.After(3 * time.Second):
		t.Fatal("bundled font rendered no white text")
	}
	// Stay alive through the supervisor's first heartbeat.
	select {
	case <-time.After(5500 * time.Millisecond):
	case failure := <-feed.exits:
		t.Fatal(failure)
	}
	if err := s.SendKey(ctx, stream.KeyEvent{Key: "up"}); err != nil {
		t.Fatal(err)
	}
	waitColor([4]byte{0, 255, 0, 255})
	waitMenuEvent := func(matches func(stream.MediaEvent) bool) {
		t.Helper()
		for {
			select {
			case ev := <-feed.menu:
				if matches(ev) {
					return
				}
			case failure := <-feed.exits:
				t.Fatal(failure)
			case <-ctx.Done():
				t.Fatal("missing native BD-J menu event")
			}
		}
	}
	waitMenuEvent(func(ev stream.MediaEvent) bool {
		return ev.Kind == stream.MediaEventMenuControls && ev.TopMenu && ev.TopMenuMasked &&
			ev.PopupAvailable && !ev.PopupMasked
	})
	if err := s.SendKey(ctx, stream.KeyEvent{Key: "topMenu"}); err != nil {
		t.Fatal(err)
	}
	waitMenuEvent(func(ev stream.MediaEvent) bool {
		return ev.Kind == stream.MediaEventMenuInput && ev.MenuKey == "topMenu" && ev.MenuResult == stream.MenuInputMasked
	})
	if err := s.SendKey(ctx, stream.KeyEvent{Key: "popupMenu"}); err != nil {
		t.Fatal(err)
	}
	waitColor([4]byte{0, 200, 255, 255})
	if err := s.SendPointer(ctx, stream.PointerEvent{X: 50, Y: 50, Kind: stream.PointerPress}); err != nil {
		t.Fatal(err)
	}
	waitColor([4]byte{0, 0, 255, 255})
	if _, err := os.Stat(filepath.Join(bundle, "touch-state-v1")); err == nil {
		waitTouch := func(want disc.DiscTapStrategy) stream.TouchUpdate {
			t.Helper()
			select {
			case update := <-feed.touch:
				if update.Strategy != want {
					t.Fatalf("tap strategy = %q, want %q", update.Strategy, want)
				}
				return update
			case failure := <-feed.exits:
				t.Fatal(failure)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			return stream.TouchUpdate{}
		}
		update := waitTouch(disc.TapPointer)
		want := disc.Rect{X: 100, Y: 30, Width: 160, Height: 40}
		if len(update.Targets) != 1 || update.Targets[0] != want {
			t.Fatalf("touch targets = %v, want [%+v]", update.Targets, want)
		}
		if err := s.SendPointer(ctx, stream.PointerEvent{X: 180, Y: 50, Kind: stream.PointerPress}); err != nil {
			t.Fatal(err)
		}
		waitTouch(disc.TapFocusComponent)
		waitColor([4]byte{0, 255, 255, 255})
		if err := s.SendPointer(ctx, stream.PointerEvent{X: 800, Y: 800, Kind: stream.PointerPress}); err != nil {
			t.Fatal(err)
		}
		waitTouch(disc.TapUnsupported)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s.proc.peakRSS == 0 {
		t.Fatal("missing native RSS measurement")
	}
	t.Logf("peak RSS %.1f MiB", float64(s.proc.peakRSS)/(1024*1024))
}

func TestReadTouchRejectsMalformedPayload(t *testing.T) {
	for _, payload := range [][]byte{
		nil,
		{0, 1},
		{5},
		{1, 0, 0, 0, 0, 0, 0, 1, 0},       // Zero-width target.
		{1, 0x80, 0x07, 0, 0, 1, 0, 1, 0}, // Target starts outside the plane.
		make([]byte, maxTouchPayload+8),
	} {
		if _, err := readTouch(payload); err == nil {
			t.Errorf("accepted malformed touch payload %v", payload)
		}
	}
}
