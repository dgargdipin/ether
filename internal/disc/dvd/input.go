package dvd

import "strings"

// User operation bits shared by PGC and NAV restrictions.
const (
	uopStop      uint32 = 1 << 3
	uopGoUp      uint32 = 1 << 4
	uopPrevious  uint32 = 1 << 6
	uopNext      uint32 = 1 << 7
	uopTitleMenu uint32 = 1 << 10
	uopResume    uint32 = 1 << 16
	uopButtons   uint32 = 1 << 17
	uopStillOff  uint32 = 1 << 18
)

func (v *VM) prohibited(op uint32) bool {
	mask := v.navUserOps
	if v.current != nil {
		mask |= v.current.UserOps
	}
	return op&mask != 0
}

// Button is the active NAV PCI button's navigation data. Bounds are inclusive
// and in disc coordinates. Command is the authored eight-byte VM instruction.
type Button struct {
	Number                int
	X0, Y0, X1, Y1        int
	Up, Down, Left, Right int
	AutoAction            bool
	Command               Command
}

type Highlight struct {
	Buttons                      []Button
	ForcedSelect, ForcedActivate int
	NumSelectable                int
	UserOps                      uint32
}

// SetHighlight applies a NAV highlight change. Repeated PCI packets that carry
// unchanged highlight information should be coalesced by the caller.
func (v *VM) SetHighlight(h Highlight) error {
	if v.ended {
		return nil
	}
	v.buttons = append(v.buttons[:0], h.Buttons...)
	v.numSelectable = h.NumSelectable
	v.buttonsLocked = false
	v.navUserOps = h.UserOps
	if len(v.buttons) == 0 {
		return nil
	}
	current := int(v.sprm[8] >> 10)
	selected := h.ForcedSelect
	if selected == 0 || selected == 63 {
		selected = current
	}
	if v.button(selected) == nil {
		selected = v.buttons[0].Number
	}
	v.sprm[8] = uint16(selected) << 10
	target := h.ForcedActivate
	if target == 63 {
		target = selected
	}
	if v.button(target) != nil {
		return v.activate(target)
	}
	return nil
}

func (v *VM) button(number int) *Button {
	for i := range v.buttons {
		if v.buttons[i].Number == number {
			return &v.buttons[i]
		}
	}
	return nil
}

func (v *VM) Select(number int) error {
	if v.ended || v.buttonsLocked || v.prohibited(uopButtons) {
		return nil
	}
	b := v.button(number)
	if b == nil || int(v.sprm[8]>>10) == number {
		return nil
	}
	v.sprm[8] = uint16(number) << 10
	if b.AutoAction {
		return v.Activate(number)
	}
	return nil
}

func (v *VM) Activate(number int) error {
	if v.ended || v.buttonsLocked || v.prohibited(uopButtons) {
		return nil
	}
	return v.activate(number)
}

func (v *VM) activate(number int) error {
	if number == 0 {
		number = int(v.sprm[8] >> 10)
	}
	b := v.button(number)
	if b == nil {
		return nil
	}
	v.sprm[8] = uint16(number) << 10
	budget := maxInstructions
	action, err := v.execute([]Command{b.Command}, &budget)
	if err != nil {
		return err
	}
	return v.run(action)
}

func (v *VM) Pointer(x, y int, press bool) error {
	for _, b := range v.buttons {
		if x >= b.X0 && x <= b.X1 && y >= b.Y0 && y <= b.Y1 {
			if press {
				return v.Activate(b.Number)
			}
			return v.Select(b.Number)
		}
	}
	return nil
}

func (v *VM) Key(key string) error {
	if !v.started || v.ended {
		return nil
	}
	n := int(v.sprm[8] >> 10)
	b := v.button(n)
	switch key {
	case "up", "down", "left", "right":
		if b == nil {
			return nil
		}
		switch key {
		case "up":
			return v.Select(b.Up)
		case "down":
			return v.Select(b.Down)
		case "left":
			return v.Select(b.Left)
		default:
			return v.Select(b.Right)
		}
	case "ok":
		if b != nil {
			return v.Activate(n)
		}
		if v.waitingStill && !v.prohibited(uopStillOff) {
			return v.endCell()
		}
	case "play":
		if v.waitingStill && !v.prohibited(uopStillOff) {
			return v.endCell()
		}
	case "back":
		if v.domain != TitleDomain && v.resume != nil && !v.prohibited(uopResume) {
			return v.run(transition{op: resume})
		}
		if v.current != nil && v.current.GoUp != 0 && !v.prohibited(uopGoUp) {
			return v.run(transition{op: goUpPGC})
		}
	case "topMenu":
		return v.OpenMenu(TitleMenu)
	case "popupMenu":
		return v.OpenMenu(RootMenu)
	case "next", "previous":
		if v.domain != TitleDomain {
			return nil
		}
		target := int(v.sprm[7]) + 1
		if key == "previous" {
			if v.prohibited(uopPrevious) {
				return nil
			}
			target = max(1, target-2)
		} else if v.prohibited(uopNext) {
			return nil
		}
		if v.part(int(v.sprm[5]), target).PGC != 0 {
			return v.run(transition{op: linkPart, a: target})
		}
	case "stop":
		if !v.prohibited(uopStop) {
			v.Stop()
		}
	default:
		if len(key) == 6 && strings.HasPrefix(key, "digit") && key[5] >= '1' && key[5] <= '9' {
			n := int(key[5] - '0')
			if n <= v.numSelectable && n <= len(v.buttons) {
				return v.Select(v.buttons[n-1].Number)
			}
		}
	}
	return nil
}
