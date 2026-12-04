package dvd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/dvd/render"
)

// NewEngine opens one DVD-Video navigation session.
func NewEngine() disc.Engine { return &engine{} }

var _ disc.Engine = (*engine)(nil)
var _ disc.Advancer = (*engine)(nil)

type engine struct {
	session   disc.Disc
	vm        *VM
	wake      *time.Timer
	published uint64
	focus     int
	holding   bool
	menu      *disc.MenuScene
	timeline  menuTimeline
	menuCells map[menuCell]bool
}

func (e *engine) Start(ctx context.Context, session disc.Disc) (disc.DiscState, error) {
	e.session = session
	if session.Source == nil || session.Asset == nil || session.Playback == nil {
		return disc.DiscState{}, fmt.Errorf("dvd: incomplete disc session source or services")
	}
	d, err := LoadFiles(ctx, func(ctx context.Context, name string) (io.ReadCloser, error) {
		file, err := session.Source.Open(ctx, name)
		if err != nil {
			return nil, err
		}
		return file, nil
	})
	if err != nil {
		return disc.DiscState{}, err
	}
	e.vm = NewVM(d, Options{Language: session.Request.Language})
	e.menuCells = make(map[menuCell]bool)
	if err := e.vm.start(session.Request.Start == "topMenu", e.probeMenu(ctx)); err != nil {
		return disc.DiscState{}, err
	}
	return e.project(ctx)
}

func (e *engine) Input(ctx context.Context, input disc.DiscInput) (disc.DiscState, error) {
	if e.vm == nil {
		return disc.DiscState{}, fmt.Errorf("dvd: session is closed")
	}
	var err error
	switch input.Action {
	case "select", "activate":
		n, convErr := strconv.Atoi(strings.TrimPrefix(input.Button, "button-"))
		if convErr != nil || n < 1 || n > 63 {
			return disc.DiscState{}, fmt.Errorf("dvd: invalid button %q", input.Button)
		}
		if input.Action == "select" {
			err = e.vm.Select(n)
		} else {
			err = e.vm.Activate(n)
		}
	case "key":
		if input.PositionSeconds != nil {
			e.setPosition(*input.PositionSeconds)
		}
		if input.Key == "topMenu" {
			err = e.vm.openTopMenu(e.probeMenu(ctx))
		} else {
			err = e.vm.Key(string(input.Key))
		}
	case "pointer":
		if input.X != nil && input.Y != nil && e.menu != nil {
			x, y := *input.X, *input.Y
			if x >= 0 && x <= 1 && y >= 0 && y <= 1 {
				w, h := e.menu.Width, e.menu.Height
				err = e.vm.Pointer(min(w-1, int(x*float64(w))), min(h-1, int(y*float64(h))), input.Kind == "press")
			}
		}
	case "playback":
		if input.PositionSeconds != nil {
			e.setPosition(*input.PositionSeconds)
		}
		switch input.Event {
		case "ended":
			err = e.vm.PlaybackEnded()
		case "stopped":
			e.vm.Stop()
		}
	}
	if err != nil {
		return disc.DiscState{}, err
	}
	return e.project(ctx)
}

func (e *engine) setPosition(seconds float64) {
	if math.IsNaN(seconds) || seconds < 0 || seconds > float64(math.MaxInt64/int64(time.Second)) {
		return
	}
	e.vm.SetPlaybackOffset(time.Duration(seconds * float64(time.Second)))
}

func (e *engine) Advance(ctx context.Context) (disc.DiscState, error) {
	if e.vm == nil {
		return disc.DiscState{}, nil
	}
	changed, err := e.advanceHighlights()
	if err != nil {
		return disc.DiscState{}, err
	}
	if e.vm.serial != e.published || e.vm.ended {
		return e.project(ctx)
	}
	if err := e.vm.Advance(); err != nil {
		return disc.DiscState{}, err
	}
	if changed && e.menu != nil && e.vm.serial == e.published && !e.vm.ended {
		e.schedule()
		return e.publishMenu(e.vm.State()), nil
	}
	return e.project(ctx)
}

func (e *engine) Close() error {
	if e.wake != nil {
		e.wake.Stop()
		e.wake = nil
	}
	e.menu, e.vm, e.menuCells = nil, nil, nil
	e.timeline = menuTimeline{}
	return nil
}

func (e *engine) schedule() {
	if e.wake != nil {
		e.wake.Stop()
		e.wake = nil
	}
	deadline := e.vm.Deadline()
	if nav := e.timeline.deadline(); e.menu != nil && !nav.IsZero() && (deadline.IsZero() || nav.Before(deadline)) {
		deadline = nav
	}
	if !deadline.IsZero() && e.session.Notify != nil {
		e.wake = time.AfterFunc(max(time.Until(deadline), 0), e.session.Notify)
	}
}

func playbackTarget(p Presentation, menu bool) disc.PlaybackTarget {
	return disc.PlaybackTarget{
		DVD: &disc.DVDTarget{Title: p.Title, Chapter: p.Chapter, VTS: p.VTS, PGC: p.PGC,
			FirstSector: p.Sectors.FirstSector, LastSector: p.Sectors.LastSector, Menu: menu},
		StartSeconds: p.Offset.Seconds(),
	}
}

func (e *engine) project(ctx context.Context) (disc.DiscState, error) {
	defer e.schedule()
	// A forced NAV action may synchronously enter another menu. Bound those
	// transitions separately from authored IFO command-list execution.
	for range 64 {
		if err := ctx.Err(); err != nil {
			return disc.DiscState{}, err
		}
		p := e.vm.State()
		if p.Ended {
			e.menu = nil
			e.timeline = menuTimeline{}
			return disc.DiscState{Mode: disc.Ended, Reason: "stopped"}, nil
		}
		if p.Serial == e.published {
			if e.menu == nil || (p.Button == e.focus && p.WaitingStill == e.holding) {
				return disc.DiscState{}, nil
			}
			return e.publishMenu(p), nil
		}
		if p.Domain == TitleDomain {
			menu, _ := e.vm.findTopMenu(e.probeMenu(ctx))
			plan, err := e.session.Playback(ctx, playbackTarget(p, false))
			if err != nil {
				return disc.DiscState{}, err
			}
			e.published, e.menu = p.Serial, nil
			e.timeline = menuTimeline{}
			return disc.DiscState{Mode: disc.Play, Plan: plan,
				Menus: &disc.DiscMenus{Top: menu != nil, Popup: p.RootMenu},
				Title: &disc.DiscTitle{Number: p.Title, Chapters: p.Chapters}}, nil
		}
		timeline, err := e.renderMenu(ctx, p)
		if err != nil {
			return disc.DiscState{}, err
		}
		e.timeline = timeline
		e.menu = timeline.baseScene
		// Start the authored video clock after building and admitting its
		// background, so I/O time does not shorten on-screen menu time.
		e.timeline.epoch = e.vm.now().Add(-p.Offset)
		e.vm.deadline = e.timeline.epoch.Add(p.Duration)
		if _, err := e.advanceHighlights(); err != nil {
			return disc.DiscState{}, err
		}
		current := e.vm.State()
		if current.Ended || current.Serial != p.Serial {
			continue
		}
		e.published = p.Serial
		return e.publishMenu(current), nil
	}
	return disc.DiscState{}, ErrLoop
}

func (e *engine) publishMenu(p Presentation) disc.DiscState {
	scene := *e.menu
	if e.vm.prohibited(uopButtons) {
		scene.Buttons = append([]disc.MenuButton{}, scene.Buttons...)
		for i := range scene.Buttons {
			scene.Buttons[i].Disabled = true
		}
	}
	scene.Focus = ""
	for _, b := range scene.Buttons {
		if b.Number == p.Button {
			scene.Focus = b.ID
			break
		}
	}
	if p.WaitingStill && e.timeline.still != nil {
		scene.Background = e.timeline.still
	}
	e.focus, e.holding = p.Button, p.WaitingStill
	return disc.DiscState{Mode: disc.Scene, Scene: &scene}
}

const maxMenuBytes = 64 << 20

func (e *engine) openMenuCell(ctx context.Context, p Presentation) (disc.File, *rangeReader, error) {
	name := "VIDEO_TS.VOB"
	if p.Domain == VTSM {
		name = fmt.Sprintf("VTS_%02d_0.VOB", p.VTS)
	}
	start, end := int64(p.Sectors.FirstSector)*SectorSize, (int64(p.Sectors.LastSector)+1)*SectorSize
	if end <= start || end-start > maxMenuBytes {
		return nil, nil, fmt.Errorf("dvd: unsupported menu cell byte range [%d,%d)", start, end)
	}
	file, err := e.session.Source.Open(ctx, "VIDEO_TS/"+name)
	if isMissing(err) {
		file, err = e.session.Source.Open(ctx, name)
	}
	if err != nil {
		return nil, nil, err
	}
	meta, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if end > meta.Size() {
		file.Close()
		return nil, nil, fmt.Errorf("dvd: menu cell extends beyond %s", name)
	}
	return file, &rangeReader{ctx: ctx, src: file, start: start, end: end}, nil
}

type menuCell struct {
	vts         int // VMGM and FirstPlay share VIDEO_TS.VOB.
	first, last uint32
}

func (e *engine) probeMenu(ctx context.Context) menuProbe {
	return func(p Presentation) (bool, error) {
		key := menuCell{p.VTS, p.Sectors.FirstSector, p.Sectors.LastSector}
		if hasButtons, ok := e.menuCells[key]; ok {
			return hasButtons, nil
		}
		file, source, err := e.openMenuCell(ctx, p)
		if err != nil {
			return false, err
		}
		defer file.Close()

		display := menuDisplay(p)
		var sector [SectorSize]byte
		for off := source.start; off < source.end; {
			if _, err := source.ReadAt(sector[:], off); err != nil {
				return false, err
			}
			step := int64(SectorSize)
			if nav, err := render.ParseNAVPack(sector[:]); err == nil {
				if h := nav.PCI.Highlight; h.Present() && len(h.ButtonsForDisplay(display)) > 0 {
					e.menuCells[key] = true
					return true, nil
				}
				size := (int64(nav.DSI.VOBUEndAddr) + 1) * SectorSize
				if off+size <= source.end {
					step = size
				}
			}
			off += step
		}
		e.menuCells[key] = false
		return false, nil
	}
}

func menuDisplay(p Presentation) render.DisplayType {
	if p.Video.Aspect() == "16:9" {
		return render.DisplayWide
	}
	return render.Display43Only
}

func (e *engine) renderMenu(ctx context.Context, p Presentation) (menuTimeline, error) {
	file, source, err := e.openMenuCell(ctx, p)
	if err != nil {
		return menuTimeline{}, err
	}
	defer file.Close()
	start, end := source.start, source.end
	var raw [64]byte
	for i, yuv := range p.Palette {
		binary.BigEndian.PutUint32(raw[i*4:], yuv)
	}
	palette, _ := render.ParsePalette(raw[:])
	display := menuDisplay(p)
	// The disc-authored menu is a separate VOB. Its background replaces the
	// title; playback resumes only if the VM later executes RSM.
	menu, err := render.RenderMenuCell(render.MenuCellInput{
		Source: source, Start: start, End: end, SubpictureStream: -1, Palette: palette,
		Width: 720, Height: p.Video.Height(), Aspect: p.Video.Aspect(), Display: display,
		ID:          fmt.Sprintf("dvd-%d-%d-%d-%d", p.Domain, p.VTS, p.PGC, p.Cell),
		FocusButton: p.Button, Assets: e.session.Asset,
	})
	if err != nil {
		return menuTimeline{}, err
	}
	timeline := makeMenuTimeline(menu, palette, display, p.Duration, e.session.Asset)

	var stillURL string
	if p.Still != 0 || menu.Background.Still {
		home, _ := os.UserHomeDir()
		scratch := filepath.Join(home, ".scratch", "tmp")
		if st, err := os.Stat(scratch); err != nil || !st.IsDir() {
			scratch = ""
		}
		// Use the last VOBU's frame as the poster for the hold. A brief
		// still cell can use it from the outset, avoiding a video plan.
		posterStart := max(start, menu.VOBUs[len(menu.VOBUs)-1].Offset)
		still, err := render.ExtractStillPNG(ctx, source, posterStart, end, scratch)
		if err == nil {
			stillURL, err = e.session.Asset("image/png", still)
			if err != nil {
				return menuTimeline{}, err
			}
			timeline.still = render.StillBackground(stillURL)
			if p.Duration <= time.Second {
				menu.Scene.Background = timeline.still
				timeline.baseScene.Background = timeline.still
				return timeline, nil
			}
		}
		if ctx.Err() != nil {
			return menuTimeline{}, ctx.Err()
		}
	}
	target := playbackTarget(p, true)
	plan, err := e.session.Playback(ctx, target)
	if err != nil {
		if errors.Is(err, disc.ErrBackgroundUnavailable) {
			if stillURL == "" {
				if e.session.MenuStill != nil {
					if contentType, data, stillErr := e.session.MenuStill(ctx, target); stillErr == nil && len(data) > 0 {
						stillURL, _ = e.session.Asset(contentType, data)
					}
				}
				if stillURL == "" && ctx.Err() == nil {
					home, _ := os.UserHomeDir()
					scratch := filepath.Join(home, ".scratch", "tmp")
					if st, statErr := os.Stat(scratch); statErr != nil || !st.IsDir() {
						scratch = ""
					}
					if still, stillErr := render.ExtractStillPNG(ctx, source, start, end, scratch); stillErr == nil {
						stillURL, _ = e.session.Asset("image/png", still)
					}
				}
			}
			if stillURL != "" {
				menu.Scene.Background = render.StillBackground(stillURL)
				audioTarget := target
				audioTarget.AudioOnly = true
				if audioPlan, audioErr := e.session.Playback(ctx, audioTarget); audioErr == nil {
					if u := disc.PrimaryPlanURL(audioPlan); u != "" {
						menu.Scene.Audio = &disc.MenuAudio{URL: u, Loop: p.Still == 0}
					}
				}
				timeline.baseScene.Background = menu.Scene.Background
				timeline.baseScene.Audio = menu.Scene.Audio
				return timeline, nil
			}
		}
		return menuTimeline{}, err
	}
	menu.Scene.Background = render.VideoBackground(plan, false, stillURL)
	timeline.baseScene.Background = menu.Scene.Background
	return timeline, nil
}

// rangeReader coalesces menu-sector reads for remote-backed VOB members. It
// retains one bounded window and leaves the absolute VOB offsets intact.
type rangeReader struct {
	ctx        context.Context
	src        io.ReaderAt
	start, end int64
	offset     int64
	window     []byte
}

func (r *rangeReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if off < r.start || off >= r.end {
		return 0, io.EOF
	}
	total := 0
	for len(p) > 0 && off < r.end {
		if off < r.offset || off >= r.offset+int64(len(r.window)) {
			const windowSize = 128 << 10
			size := int(min(r.end-off, windowSize))
			if cap(r.window) < size {
				r.window = make([]byte, size)
			} else {
				r.window = r.window[:size]
			}
			n, err := r.src.ReadAt(r.window, off)
			r.offset, r.window = off, r.window[:n]
			if n == 0 {
				if err == nil {
					err = io.ErrNoProgress
				}
				return total, err
			}
			if err != nil && err != io.EOF {
				return total, err
			}
		}
		n := copy(p, r.window[off-r.offset:])
		p, off, total = p[n:], off+int64(n), total+n
	}
	if len(p) > 0 {
		return total, io.EOF
	}
	return total, nil
}
