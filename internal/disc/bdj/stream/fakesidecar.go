package stream

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

// FakeSidecarConfig configures the generated ARGB BD-J fake sidecar used for
// testing and pre-DM6 integration.
type FakeSidecarConfig struct {
	Width           int           // canvas width (default 1280)
	Height          int           // canvas height (default 720)
	MenuPlaylist    int           // optional looping menu playlist (-1 = none)
	MainPlaylist    int           // main feature playlist number (default 800)
	MainDurationSec float64       // main feature duration in seconds (default 7200)
	MainChapters    int           // chapter count (default 12)
	RenderDelay     time.Duration // optional simulated Xlet paint latency
}

// FakeSidecar implements Sidecar using generated ARGB (PixelFormatBGRA) frames
// and dirty-rect updates, simulating a realistic BD-J menu Xlet lifecycle
// (top menu -> dirty-rect focus/pointer updates -> main feature handoff ->
// popup menu return -> resume -> playback end -> stop).
type FakeSidecar struct {
	cfg FakeSidecarConfig

	mu             sync.Mutex
	feed           Feed
	closed         bool
	inPlay         bool
	popupOpen      bool
	focus          int // 0=Play, 1=Chapters, 2=Extras
	buttons        [3]disc.Rect
	cursorRect     disc.Rect
	hasCursor      bool
	seq            uint64
	keysReceived   []KeyEvent
	ptrsReceived   []PointerEvent
	playEventsRecv []PlaybackEvent
}

var _ Sidecar = (*FakeSidecar)(nil)

// NewFakeSidecar creates a FakeSidecar with sensible defaults.
func NewFakeSidecar(cfg FakeSidecarConfig) *FakeSidecar {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		cfg.Width, cfg.Height = 1280, 720
	}
	if cfg.MainPlaylist == 0 {
		cfg.MainPlaylist = 800
	}
	if cfg.MainDurationSec <= 0 {
		cfg.MainDurationSec = 7200
	}
	if cfg.MainChapters <= 0 {
		cfg.MainChapters = 12
	}
	bw := cfg.Width / 4
	bh := cfg.Height / 10
	bx := cfg.Width / 12
	gap := bh / 3
	by0 := cfg.Height / 3

	fs := &FakeSidecar{
		cfg: cfg,
		buttons: [3]disc.Rect{
			{X: bx, Y: by0, Width: bw, Height: bh},
			{X: bx, Y: by0 + (bh + gap), Width: bw, Height: bh},
			{X: bx, Y: by0 + 2*(bh+gap), Width: bw, Height: bh},
		},
	}
	return fs
}

// RecordedInputs returns copies of all key, pointer, and playback events
// delivered to the fake sidecar.
func (f *FakeSidecar) RecordedInputs() ([]KeyEvent, []PointerEvent, []PlaybackEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]KeyEvent(nil), f.keysReceived...),
		append([]PointerEvent(nil), f.ptrsReceived...),
		append([]PlaybackEvent(nil), f.playEventsRecv...)
}

// Focus returns the currently selected button index (0..2).
func (f *FakeSidecar) Focus() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.focus
}

func (f *FakeSidecar) Start(ctx context.Context, _ disc.Disc, feed Feed) error {
	f.mu.Lock()
	f.feed = feed
	f.mu.Unlock()

	if f.cfg.MenuPlaylist >= 0 {
		_ = feed.PushMediaEvent(ctx, MediaEvent{
			Kind:            MediaEventPlaylist,
			Playlist:        f.cfg.MenuPlaylist,
			DurationSeconds: 15,
			MenuActive:      true,
			TopMenu:         true,
		})
	}
	_ = feed.PushMediaEvent(ctx, MediaEvent{
		Kind:       MediaEventMenu,
		MenuActive: true,
		TopMenu:    true,
	})
	return f.paintTopMenu(ctx, 0)
}

func (f *FakeSidecar) SendKey(ctx context.Context, ev KeyEvent) error {
	if f.cfg.RenderDelay > 0 {
		select {
		case <-time.After(f.cfg.RenderDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.keysReceived = append(f.keysReceived, ev)
	inPlay := f.inPlay
	popupOpen := f.popupOpen
	oldFocus := f.focus
	feed := f.feed
	f.mu.Unlock()

	if feed == nil {
		return nil
	}

	switch ev.Key {
	case "up":
		if !inPlay || popupOpen {
			newFocus := (oldFocus + len(f.buttons) - 1) % len(f.buttons)
			return f.moveFocus(ctx, oldFocus, newFocus, ev.Seq)
		}
	case "down":
		if !inPlay || popupOpen {
			newFocus := (oldFocus + 1) % len(f.buttons)
			return f.moveFocus(ctx, oldFocus, newFocus, ev.Seq)
		}
	case "ok":
		if !inPlay && oldFocus == 0 {
			return f.startMainFeature(ctx, ev.Seq)
		}
		if popupOpen {
			return f.closePopup(ctx, ev.Seq)
		}
	case "popupMenu":
		if inPlay && !popupOpen {
			return f.openPopup(ctx, ev.Seq)
		}
		if popupOpen {
			return f.closePopup(ctx, ev.Seq)
		}
	case "topMenu":
		return f.returnToTopMenu(ctx, ev.Seq)
	case "back":
		if popupOpen {
			return f.closePopup(ctx, ev.Seq)
		}
	case "stop":
		return feed.PushMediaEvent(ctx, MediaEvent{
			Kind:       MediaEventExited,
			OccurredAt: time.Now(),
		})
	}
	return nil
}

func (f *FakeSidecar) SendPointer(ctx context.Context, ev PointerEvent) error {
	if f.cfg.RenderDelay > 0 {
		select {
		case <-time.After(f.cfg.RenderDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.ptrsReceived = append(f.ptrsReceived, ev)
	oldFocus := f.focus
	prevCursor := f.cursorRect
	hadCursor := f.hasCursor
	inPlay := f.inPlay
	popupOpen := f.popupOpen
	feed := f.feed

	hit := -1
	for i, r := range f.buttons {
		if ev.X >= r.X && ev.X < r.X+r.Width && ev.Y >= r.Y && ev.Y < r.Y+r.Height {
			hit = i
			break
		}
	}
	cursor := disc.Rect{X: max(ev.X-6, 0), Y: max(ev.Y-6, 0), Width: 12, Height: 12}
	f.cursorRect = cursor
	f.hasCursor = true
	if hit >= 0 {
		f.focus = hit
	}
	f.seq++
	seq := f.seq
	f.mu.Unlock()

	if feed == nil || (inPlay && !popupOpen) {
		return nil
	}

	if ev.Kind == PointerPress && hit == 0 && !inPlay {
		return f.startMainFeature(ctx, ev.Seq)
	}

	// Dirty-rect update: clear previous cursor, repaint any changed buttons, draw new cursor.
	if hadCursor {
		_ = feed.PushOverlay(ctx, OverlayUpdate{
			Cmd:      OverlayClear,
			Plane:    1,
			Rect:     prevCursor,
			InputSeq: ev.Seq,
		})
	}
	if hit >= 0 && hit != oldFocus {
		_ = f.drawButton(ctx, oldFocus, false, ev.Seq)
		_ = f.drawButton(ctx, hit, true, ev.Seq)
	}
	_ = feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:      OverlayDraw,
		Plane:    1,
		Rect:     cursor,
		Format:   PixelFormatBGRA,
		Pixels:   solidBGRA(cursor.Width, cursor.Height, 255, 255, 255, 255),
		InputSeq: ev.Seq,
	})
	return feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:        OverlayFlush,
		Plane:      1,
		Seq:        seq,
		InputSeq:   ev.Seq,
		ProducedAt: time.Now(),
	})
}

func (f *FakeSidecar) NotifyPlayback(ctx context.Context, ev PlaybackEvent) error {
	f.mu.Lock()
	f.playEventsRecv = append(f.playEventsRecv, ev)
	feed := f.feed
	f.mu.Unlock()

	if feed == nil {
		return nil
	}
	switch ev.Event {
	case "ended":
		return f.returnToTopMenu(ctx, 0)
	case "stopped":
		return feed.PushMediaEvent(ctx, MediaEvent{
			Kind:       MediaEventExited,
			OccurredAt: time.Now(),
		})
	}
	return nil
}

func (f *FakeSidecar) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *FakeSidecar) paintTopMenu(ctx context.Context, inputSeq uint64) error {
	f.mu.Lock()
	feed := f.feed
	focus := f.focus
	f.inPlay = false
	f.popupOpen = false
	f.hasCursor = false
	f.seq++
	seq := f.seq
	f.mu.Unlock()

	if err := feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:          OverlayInit,
		Plane:        1,
		CanvasWidth:  f.cfg.Width,
		CanvasHeight: f.cfg.Height,
		InputSeq:     inputSeq,
	}); err != nil {
		return err
	}

	// Semi-transparent side panel so background playlist video shows through.
	panel := disc.Rect{
		X:      f.cfg.Width / 20,
		Y:      f.cfg.Height / 6,
		Width:  f.cfg.Width / 3,
		Height: f.cfg.Height * 2 / 3,
	}
	if err := feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:      OverlayDraw,
		Plane:    1,
		Rect:     panel,
		Format:   PixelFormatBGRA,
		Pixels:   solidBGRA(panel.Width, panel.Height, 18, 28, 52, 200),
		InputSeq: inputSeq,
	}); err != nil {
		return err
	}

	for i := range f.buttons {
		if err := f.drawButton(ctx, i, i == focus, inputSeq); err != nil {
			return err
		}
	}

	return feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:        OverlayFlush,
		Plane:      1,
		Seq:        seq,
		InputSeq:   inputSeq,
		ProducedAt: time.Now(),
	})
}

func (f *FakeSidecar) moveFocus(ctx context.Context, oldFocus, newFocus int, inputSeq uint64) error {
	f.mu.Lock()
	f.focus = newFocus
	feed := f.feed
	f.seq++
	seq := f.seq
	f.mu.Unlock()

	if err := f.drawButton(ctx, oldFocus, false, inputSeq); err != nil {
		return err
	}
	if err := f.drawButton(ctx, newFocus, true, inputSeq); err != nil {
		return err
	}
	return feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:        OverlayFlush,
		Plane:      1,
		Seq:        seq,
		InputSeq:   inputSeq,
		ProducedAt: time.Now(),
	})
}

func (f *FakeSidecar) drawButton(ctx context.Context, idx int, selected bool, inputSeq uint64) error {
	r := f.buttons[idx]
	var red, grn, blu, alpha byte
	if selected {
		red, grn, blu, alpha = 250, 204, 21, 255 // bright gold highlight
	} else {
		red, grn, blu, alpha = 71, 85, 105, 235 // slate button
	}
	return f.feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:      OverlayDraw,
		Plane:    1,
		Rect:     r,
		Format:   PixelFormatBGRA,
		Pixels:   solidBGRA(r.Width, r.Height, red, grn, blu, alpha),
		InputSeq: inputSeq,
	})
}

func (f *FakeSidecar) startMainFeature(ctx context.Context, inputSeq uint64) error {
	f.mu.Lock()
	f.inPlay = true
	f.popupOpen = false
	feed := f.feed
	f.seq++
	seq := f.seq
	f.mu.Unlock()

	if err := feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:        OverlayClose,
		Plane:      1,
		Seq:        seq,
		InputSeq:   inputSeq,
		ProducedAt: time.Now(),
	}); err != nil {
		return err
	}
	_ = feed.PushMediaEvent(ctx, MediaEvent{
		Kind:           MediaEventPopup,
		PopupAvailable: true,
	})
	_ = feed.PushMediaEvent(ctx, MediaEvent{
		Kind:       MediaEventMenu,
		MenuActive: false,
		TopMenu:    true,
	})
	return feed.PushMediaEvent(ctx, MediaEvent{
		Kind:            MediaEventPlaylist,
		Playlist:        f.cfg.MainPlaylist,
		Title:           1,
		Chapters:        f.cfg.MainChapters,
		TitleName:       "Main Feature",
		DurationSeconds: f.cfg.MainDurationSec,
		MainFeature:     true,
		TopMenu:         true,
		PopupAvailable:  true,
		OccurredAt:      time.Now(),
	})
}

func (f *FakeSidecar) openPopup(ctx context.Context, inputSeq uint64) error {
	f.mu.Lock()
	f.popupOpen = true
	feed := f.feed
	f.seq++
	seq := f.seq
	f.mu.Unlock()

	if err := feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:          OverlayInit,
		Plane:        1,
		CanvasWidth:  f.cfg.Width,
		CanvasHeight: f.cfg.Height,
		InputSeq:     inputSeq,
	}); err != nil {
		return err
	}
	bar := disc.Rect{
		X:      f.cfg.Width / 8,
		Y:      f.cfg.Height * 3 / 4,
		Width:  f.cfg.Width * 3 / 4,
		Height: f.cfg.Height / 6,
	}
	if err := feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:      OverlayDraw,
		Plane:    1,
		Rect:     bar,
		Format:   PixelFormatBGRA,
		Pixels:   solidBGRA(bar.Width, bar.Height, 15, 23, 42, 220),
		InputSeq: inputSeq,
	}); err != nil {
		return err
	}
	return feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:        OverlayFlush,
		Plane:      1,
		Seq:        seq,
		InputSeq:   inputSeq,
		ProducedAt: time.Now(),
	})
}

func (f *FakeSidecar) closePopup(ctx context.Context, inputSeq uint64) error {
	f.mu.Lock()
	f.popupOpen = false
	feed := f.feed
	f.seq++
	seq := f.seq
	f.mu.Unlock()

	return feed.PushOverlay(ctx, OverlayUpdate{
		Cmd:        OverlayClose,
		Plane:      1,
		Seq:        seq,
		InputSeq:   inputSeq,
		ProducedAt: time.Now(),
	})
}

func (f *FakeSidecar) returnToTopMenu(ctx context.Context, inputSeq uint64) error {
	_ = f.feed.PushMediaEvent(ctx, MediaEvent{
		Kind:       MediaEventMenu,
		MenuActive: true,
		TopMenu:    true,
	})
	return f.paintTopMenu(ctx, inputSeq)
}

func solidBGRA(w, h int, r, g, b, a byte) []byte {
	buf := make([]byte, w*h*4)
	for i := 0; i < len(buf); i += 4 {
		buf[i] = b
		buf[i+1] = g
		buf[i+2] = r
		buf[i+3] = a
	}
	return buf
}
