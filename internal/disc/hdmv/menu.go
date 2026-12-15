package hdmv

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/hdmv/ig"
)

type menuButton struct {
	id         uint16
	number     uint16
	auto       bool
	neighbours [4]uint16
	commands   []Command
}

type buttonGroup struct {
	initial uint16
	buttons []menuButton
}

type menuPage struct {
	id          uint8
	focus, auto uint16
	groups      []buttonGroup
	mask        ig.UOMask
}

type menuComposition struct {
	popup                     bool
	pages                     []menuPage
	timeout, selectionTimeout time.Duration
	render                    func(page uint8, focus uint16, visible []uint16) (*disc.MenuScene, error)
}

type menuState struct {
	composition                            *menuComposition
	page                                   *menuPage
	valid                                  []uint16 // each overlap group contributes at most one button
	visible                                bool
	autoPending                            bool
	compositionDeadline, selectionDeadline time.Time
}

func (m *menuState) setPage(page uint8) bool {
	for i := range m.composition.pages {
		p := &m.composition.pages[i]
		if p.id != page {
			continue
		}
		m.page = p
		m.valid = make([]uint16, len(p.groups))
		for n, group := range p.groups {
			m.valid[n] = group.initial
		}
		return true
	}
	return false
}

func (m *menuState) button(id uint16) *menuButton {
	if id == noButton || m.page == nil {
		return nil
	}
	for i, active := range m.valid {
		if active == id {
			for j := range m.page.groups[i].buttons {
				b := &m.page.groups[i].buttons[j]
				if b.id == id {
					return b
				}
			}
		}
	}
	return nil
}

func (m *menuState) defaultFocus(current uint16) uint16 {
	if m.button(m.page.focus) != nil {
		return m.page.focus
	}
	if m.button(current) != nil {
		return current
	}
	for _, id := range m.valid {
		if m.button(id) != nil {
			return id
		}
	}
	return noButton
}

func (m *menuState) enable(id uint16, enabled bool) {
	if id == noButton {
		return
	}
	for i, group := range m.page.groups {
		for _, b := range group.buttons {
			if b.id != id {
				continue
			}
			if enabled {
				m.valid[i] = id
			} else if m.valid[i] == id {
				m.valid[i] = noButton
			}
			return
		}
	}
}

func (e *Engine) updateGraphics() {
	for _, change := range e.vm.graphics {
		if e.menu == nil || e.menu.page == nil {
			break
		}
		switch change.option {
		case 3:
			if change.src&0x80000000 != 0 {
				if e.menu.setPage(uint8(change.src)) && change.dst&0x80000000 == 0 {
					focus := e.menu.defaultFocus(uint16(e.vm.PSR[PSRButton]))
					e.vm.PSR[PSRButton] = uint32(focus)
				}
			}
			e.queueAutoAction()
		case 4, 5:
			e.menu.enable(uint16(change.dst), change.option == 4)
		case 7:
			if e.menu.composition.popup {
				e.menu.visible = false
			}
		case 8, 9:
			e.setStill(change.option == 8)
		}
	}
	e.vm.graphics = e.vm.graphics[:0]
	if e.menu != nil && e.menu.page != nil {
		e.vm.PSR[PSRPage] = uint32(e.menu.page.id)
		if focus := uint16(e.vm.PSR[PSRButton]); e.menu.button(focus) == nil {
			e.vm.PSR[PSRButton] = uint32(e.menu.defaultFocus(focus))
			e.queueAutoAction()
		}
	}
}

func (e *Engine) openMenu() {
	if e.menu == nil {
		return
	}
	m := e.menu
	m.visible = true
	if m.page == nil && len(m.composition.pages) > 0 {
		page := uint8(e.vm.PSR[PSRPage])
		if !m.setPage(page) {
			m.setPage(m.composition.pages[0].id)
		}
		e.updateGraphics()
	}
	e.queueAutoAction()
	if m.composition.selectionTimeout > 0 {
		m.selectionDeadline = time.Now().Add(m.composition.selectionTimeout)
	}
	if m.composition.timeout > 0 {
		m.compositionDeadline = time.Now().Add(m.composition.timeout)
	}
}

func (e *Engine) runButton(ctx context.Context, b *menuButton, activate bool) error {
	if b == nil {
		return nil
	}
	selected := e.vm.PSR[PSRButton]
	e.vm.PSR[PSRButton] = uint32(b.id)
	if activate || (uint32(b.id) != selected && b.auto) {
		e.menu.selectionDeadline = time.Time{}
		e.menu.autoPending = false
		return e.vm.ExecuteButton(ctx, b.commands, e.position())
	}
	return nil
}

func (e *Engine) menuInput(ctx context.Context, input disc.DiscInput) (bool, error) {
	m := e.menu
	if m == nil || !m.visible || m.page == nil {
		return false, nil
	}
	var b *menuButton
	activate := false
	focus := m.button(uint16(e.vm.PSR[PSRButton]))
	switch input.Action {
	case "select", "activate":
		op := ig.UOSelectButton
		if input.Action == "activate" {
			op = ig.UOSelectAndActivate
			if focus != nil && input.Button == ig.ButtonIDString(focus.id) {
				op = ig.UOActivateButton
			}
		}
		if e.prohibits(op) {
			return false, nil
		}
		n, err := ig.ParseButtonIDString(input.Button)
		if err != nil {
			return false, nil
		}
		b, activate = m.button(n), input.Action == "activate"
	case "key":
		switch input.Key {
		case "ok":
			if !e.prohibits(ig.UOActivateButton) {
				b, activate = focus, true
			}
		case "up", "down", "left", "right":
			if focus == nil {
				break
			}
			direction := map[disc.DiscKey]int{"up": 0, "down": 1, "left": 2, "right": 3}[input.Key]
			if !e.prohibits(ig.UOMoveUpSelectedButton + direction) {
				b = m.button(focus.neighbours[direction])
			}
		default:
			key := string(input.Key)
			if !e.prohibits(ig.UOSelectButton) && len(key) == 6 && key[:5] == "digit" && key[5] >= '0' && key[5] <= '9' {
				for _, id := range m.valid {
					candidate := m.button(id)
					if candidate != nil && candidate.number == uint16(key[5]-'0') {
						b = candidate
						break
					}
				}
			}
		}
	case "pointer":
		op := ig.UOSelectButton
		if input.Kind == "press" {
			op = ig.UOSelectAndActivate
		}
		if e.prohibits(op) {
			return false, nil
		}
		if e.scene == nil || input.X == nil || input.Y == nil {
			return false, nil
		}
		x := min(*input.X*float64(e.scene.Width), float64(e.scene.Width-1))
		y := min(*input.Y*float64(e.scene.Height), float64(e.scene.Height-1))
		for i := len(e.scene.Buttons) - 1; i >= 0; i-- {
			button := e.scene.Buttons[i]
			r := button.Rect
			if x >= float64(r.X) && x < float64(r.X+r.Width) &&
				y >= float64(r.Y) && y < float64(r.Y+r.Height) {
				n, err := ig.ParseButtonIDString(button.ID)
				if err == nil {
					b, activate = m.button(n), input.Kind == "press"
				}
				break
			}
		}
	}
	return b != nil, e.runButton(ctx, b, activate)
}

func (e *Engine) prohibits(op int) bool {
	if e.plan != nil && ig.UOMask(e.timeline.playlist.UOMasks[e.item]).Prohibits(op) {
		return true
	}
	return e.menu != nil && e.menu.visible && e.menu.page != nil && e.menu.page.mask.Prohibits(op)
}

func (e *Engine) canTopMenu() bool {
	return e.vm.CanTopMenu() && !e.prohibits(ig.UOMenuCall)
}

func (e *Engine) queueAutoAction() {
	if e.menu == nil || !e.menu.visible {
		return
	}
	button := e.menu.button(uint16(e.vm.PSR[PSRButton]))
	e.menu.autoPending = button != nil && button.auto
}
