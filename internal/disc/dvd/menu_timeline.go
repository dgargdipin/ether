package dvd

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/dvd/render"
)

type menuEventKind byte

const (
	showHighlight menuEventKind = iota
	updateCommands
	lockHighlight
	hideHighlight
)

type menuEvent struct {
	at       time.Duration
	kind     menuEventKind
	page     int
	pci      *render.PCI
	commands map[int]Command
}

type menuTimeline struct {
	epoch                time.Time
	events               []menuEvent
	next, page           int
	baseScene, firstPage *disc.MenuScene
	still                *disc.MenuBackground
	visual               *render.Subpicture
	firstPCI             *render.PCI
	palette              render.Palette
	display              render.DisplayType
	assets               render.AssetStore
}

func makeMenuTimeline(menu *render.RenderedMenu, palette render.Palette, display render.DisplayType,
	duration time.Duration, assets render.AssetStore) menuTimeline {
	t := menuTimeline{baseScene: menu.Scene, firstPage: menu.Scene, visual: menu.SPU,
		palette: palette, display: display, assets: assets}
	if len(menu.VOBUs) == 0 {
		return t
	}
	base := menu.VOBUs[0].PCI.VOBUStartPTM
	toTime := func(ptm uint32) time.Duration {
		return time.Duration(int32(ptm-base)) * time.Second / 90000
	}
	var current *render.Highlight
	page := 0
	var showIndex int
	var cancelled map[int]bool
	for i := range menu.VOBUs {
		pci := &menu.VOBUs[i].PCI
		h := &pci.Highlight
		at := max(0, toTime(pci.VOBUStartPTM))
		if h.Status == 0 {
			if current != nil {
				if at < t.events[showIndex].at {
					if cancelled == nil {
						cancelled = make(map[int]bool)
					}
					cancelled[page] = true
				} else {
					t.events = append(t.events, menuEvent{at: at, kind: hideHighlight, page: page})
				}
				current = nil
			}
			continue
		}
		if h.Status == 2 && current != nil {
			continue
		}
		if h.Status == 3 && current != nil {
			show := &t.events[showIndex]
			if at < show.at {
				// Install updates before SetHighlight can run an auto-action.
				if show.commands == nil {
					show.commands = make(map[int]Command)
				}
				for _, button := range h.ButtonsForDisplay(display) {
					show.commands[button.Number] = Command(button.Command)
				}
			} else {
				t.events = append(t.events, menuEvent{at: at, kind: updateCommands, page: page, pci: pci})
			}
			continue
		}
		if !h.Present() || (current != nil && reflect.DeepEqual(current, h)) {
			continue
		}
		current = h
		page++
		// Status 1 can repeat in every VOBU. The first copy supplies the
		// effective HLI start while later copies must not reset selection.
		at = max(at, toTime(h.StartPTM))
		showIndex = len(t.events)
		t.events = append(t.events, menuEvent{at: at, kind: showHighlight, page: page, pci: pci})
		if t.firstPCI == nil {
			t.firstPCI = pci
		}
		if h.ButtonEndPTM != 0 && h.ButtonEndPTM != 0xffffffff {
			lock := max(at, toTime(h.ButtonEndPTM))
			if lock <= duration {
				t.events = append(t.events, menuEvent{at: lock, kind: lockHighlight, page: page, pci: pci})
			}
		} else if h.ForcedActivate != 0 {
			t.events = append(t.events, menuEvent{at: at, kind: lockHighlight, page: page, pci: pci})
		}
		if h.EndPTM != 0 && h.EndPTM != 0xffffffff {
			end := max(at, toTime(h.EndPTM))
			if end <= duration {
				t.events = append(t.events, menuEvent{at: end, kind: hideHighlight, page: page})
			}
		}
	}
	if len(cancelled) > 0 {
		t.events = slices.DeleteFunc(t.events, func(event menuEvent) bool { return cancelled[event.page] })
	}
	sort.SliceStable(t.events, func(i, j int) bool { return t.events[i].at < t.events[j].at })
	if t.firstPCI != nil {
		blank := *menu.Scene
		blank.Buttons = []disc.MenuButton{}
		blank.Layers = []disc.MenuLayer{}
		blank.Focus = ""
		t.baseScene = &blank
	}
	return t
}

func (t *menuTimeline) deadline() time.Time {
	if t.next >= len(t.events) || t.epoch.IsZero() {
		return time.Time{}
	}
	return t.epoch.Add(t.events[t.next].at)
}

func (e *engine) advanceHighlights() (bool, error) {
	t := &e.timeline
	changed := false
	serial := e.vm.serial
	for t.next < len(t.events) {
		deadline := t.deadline()
		cellEnd := e.vm.Deadline()
		if deadline.After(e.vm.now()) || (!cellEnd.IsZero() && deadline.After(cellEnd)) {
			break
		}
		event := t.events[t.next]
		t.next++
		if event.kind != showHighlight && event.page != t.page {
			continue
		}
		switch event.kind {
		case showHighlight:
			t.page = event.page
			highlight := vmHighlight(event.pci.Highlight, t.display)
			highlight.UserOps = event.pci.UserOps
			for i := range highlight.Buttons {
				button := &highlight.Buttons[i]
				if command, ok := event.commands[button.Number]; ok {
					button.Command = command
				}
			}
			if err := e.vm.SetHighlight(highlight); err != nil {
				return changed, err
			}
			scene := t.firstPage
			if event.pci != t.firstPCI {
				var err error
				scene, err = render.BuildScene(render.SceneInput{
					ID: fmt.Sprintf("%s-%d", t.baseScene.ID, event.page), Width: t.baseScene.Width,
					Height: t.baseScene.Height, Aspect: t.baseScene.Aspect, Display: t.display,
					PCI: event.pci, SPU: t.visual, Palette: t.palette, Assets: t.assets,
					FocusButton: int(e.vm.sprm[8] >> 10), Background: t.firstPage.Background,
				})
				if err != nil {
					return changed, err
				}
			}
			e.menu = scene
			changed = true
		case updateCommands:
			for _, b := range event.pci.Highlight.ButtonsForDisplay(t.display) {
				if current := e.vm.button(b.Number); current != nil {
					current.Command = Command(b.Command)
				}
			}
		case lockHighlight:
			number := event.pci.Highlight.ForcedActivate
			if number == 63 {
				number = int(e.vm.sprm[8] >> 10)
			} else if number != 0 {
				number += event.pci.Highlight.ButtonOffset
			}
			if number != 0 {
				if err := e.vm.activate(number); err != nil {
					return changed, err
				}
			}
			copyScene := *e.menu
			copyScene.Buttons = append([]disc.MenuButton(nil), e.menu.Buttons...)
			for i := range copyScene.Buttons {
				copyScene.Buttons[i].Disabled = true
			}
			e.menu = &copyScene
			e.vm.buttonsLocked = true
			changed = true
		case hideHighlight:
			t.page = 0
			if err := e.vm.SetHighlight(Highlight{}); err != nil {
				return changed, err
			}
			scene := *t.baseScene
			scene.Background = t.firstPage.Background
			e.menu = &scene
			changed = true
		}
		if e.vm.ended || e.vm.serial != serial {
			break
		}
	}
	return changed, nil
}

func vmHighlight(h render.Highlight, display render.DisplayType) Highlight {
	result := Highlight{ForcedSelect: h.ForcedSelect, NumSelectable: h.NumSelectable}
	if result.ForcedSelect != 0 && result.ForcedSelect != 63 {
		result.ForcedSelect += h.ButtonOffset
	}
	for _, b := range h.ButtonsForDisplay(display) {
		result.Buttons = append(result.Buttons, Button{Number: b.Number, X0: b.X0, X1: b.X1, Y0: b.Y0, Y1: b.Y1,
			Up: b.Up, Down: b.Down, Left: b.Left, Right: b.Right, AutoAction: b.AutoAction(), Command: Command(b.Command)})
	}
	return result
}
