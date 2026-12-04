package hdmv

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

const (
	FirstPlayTitle = 0xffff
	TopMenuTitle   = 0

	psrIG       = 0
	psrAudio    = 1
	psrPG       = 2
	psrAngle    = 3
	psrTitle    = 4
	psrChapter  = 5
	psrPlaylist = 6
	psrItem     = 7
	psrTime     = 8
	psrTimer    = 9
	PSRButton   = 10
	PSRPage     = 11
	psrStyle    = 12
	psrSecond   = 14

	noButton = 0xffff
)

var savedRegisters = [...]int{psrTitle, psrChapter, psrPlaylist, psrItem, psrTime, PSRButton, PSRPage, psrStyle}

type StartKind uint8

const (
	PlaylistStart StartKind = iota
	PlayItemStart
	MarkStart
	ResumeStart
)

// Playback is a VM selection. Resume starts at a playlist-relative time in
// 45 kHz ticks. Item and mark numbers are zero-based authored indices.
type Playback struct {
	Playlist uint32
	Kind     StartKind
	Index    uint32
	Ticks    int64
}

type cursor struct {
	object uint32
	pc     int
}

type continuation struct {
	cursor
	play *Playback
}

type graphicsChange struct {
	option   uint8
	dst, src uint32
}

// VM runs one session. Its caller serializes access and supplies player status
// as playback progresses.
type VM struct {
	GPR [4096]uint32
	PSR [128]uint32

	index    *Index
	objects  []MovieObject
	current  continuation
	saved    *continuation
	ended    bool
	sequence uint64

	deadline    time.Time
	timerObject uint32
	graphics    []graphicsChange
}

func NewVM(index *Index, objects []MovieObject) *VM {
	v := &VM{index: index, objects: objects, ended: true}
	v.PSR[psrIG], v.PSR[psrAudio], v.PSR[psrPG], v.PSR[psrAngle] = 1, 0xff, 0x0fff0fff, 1
	v.PSR[psrTitle], v.PSR[psrChapter], v.PSR[PSRButton] = 0xffff, 0xffff, noButton
	v.PSR[psrStyle], v.PSR[13], v.PSR[psrSecond] = 0xff, 0xff, 0xffff
	v.PSR[16], v.PSR[17], v.PSR[18], v.PSR[19] = 0xffffff, 0xffffff, 0xffffff, 0xffff
	v.PSR[20], v.PSR[30], v.PSR[31] = 1, 0x1ffff, 0x0200
	v.resetBackup()
	return v
}

func (v *VM) resetBackup() {
	v.PSR[36], v.PSR[37], v.PSR[38], v.PSR[39], v.PSR[40] = 0xffff, 0xffff, 0, 0, 0
	v.PSR[42], v.PSR[43], v.PSR[44] = noButton, 0, 0xff
}

func (v *VM) Start(ctx context.Context, title uint32) error {
	v.saved = nil
	v.resetBackup()
	if err := v.enterTitle(title); err != nil {
		return err
	}
	return v.run(ctx, nil, false)
}

func (v *VM) Playback() (Playback, bool) {
	if v.current.play == nil || v.ended {
		return Playback{}, false
	}
	return *v.current.play, true
}

func (v *VM) PlaybackFinished(ctx context.Context) error {
	if v.current.play == nil {
		return nil
	}
	v.clearPlayback()
	return v.run(ctx, nil, false)
}

func (v *VM) CanTopMenu() bool {
	return v.index.TopMenu.Type == ObjectHDMV && v.index.TopMenu.Present() &&
		v.PSR[psrTitle] != TopMenuTitle && !v.ended && !v.objects[v.current.object].MenuCallMasked
}

func (v *VM) TopMenu(ctx context.Context, ticks int64) error {
	if !v.CanTopMenu() {
		return nil
	}
	if v.objects[v.current.object].ResumeIntention {
		v.updateResumePosition(ticks)
		v.suspend()
	} else {
		v.saved = nil
		v.resetBackup()
	}
	if err := v.enterTitle(TopMenuTitle); err != nil {
		return err
	}
	return v.run(ctx, nil, false)
}

func (v *VM) ExecuteButton(ctx context.Context, commands []Command, ticks int64) error {
	if v.current.play == nil {
		return nil
	}
	v.updateResumePosition(ticks)
	return v.run(ctx, commands, true)
}

func (v *VM) updateResumePosition(ticks int64) {
	if v.current.play != nil {
		selection := *v.current.play
		selection.Ticks = ticks
		v.current.play = &selection
	}
}

// Advance updates the navigation timer and runs its target when due.
func (v *VM) Advance(ctx context.Context, now time.Time) error {
	if v.deadline.IsZero() {
		return nil
	}
	if remaining := v.deadline.Sub(now); remaining > 0 {
		v.PSR[psrTimer] = uint32((remaining + time.Second - 1) / time.Second)
		return nil
	}
	v.deadline = time.Time{}
	v.PSR[psrTimer] = 0
	if err := v.enterObject(v.timerObject); err != nil {
		return err
	}
	return v.run(ctx, nil, false)
}

func (v *VM) clearPlayback() {
	v.current.play = nil
	v.sequence++
}

func (v *VM) enterTitle(title uint32) error {
	var object IndexObject
	switch {
	case title == TopMenuTitle:
		object = v.index.TopMenu
	case title == FirstPlayTitle:
		object = v.index.FirstPlay
	case title <= uint32(len(v.index.Titles)):
		object = v.index.Titles[title-1]
	}
	if object.Type == ObjectBDJ {
		return &disc.BDJTransferError{Title: uint16(title), Object: object.BDJO}
	}
	if !object.Present() {
		return fmt.Errorf("hdmv: title %d is unavailable", title)
	}
	if err := v.enterObject(uint32(object.ObjectID)); err != nil {
		return err
	}
	v.PSR[psrTitle] = title
	return nil
}

func (v *VM) enterObject(object uint32) error {
	if object >= uint32(len(v.objects)) {
		return fmt.Errorf("hdmv: movie object %d is out of range", object)
	}
	v.clearPlayback()
	v.current.cursor = cursor{object: object}
	v.PSR[PSRButton], v.PSR[PSRPage] = noButton, 0
	v.ended = false
	return nil
}

func (v *VM) suspend() {
	saved := v.current
	v.saved = &saved
	for _, reg := range savedRegisters {
		v.PSR[32+reg] = v.PSR[reg]
	}
}

func (v *VM) resume() {
	if v.saved == nil {
		return
	}
	v.current = *v.saved
	v.saved = nil
	for _, reg := range savedRegisters {
		v.PSR[reg] = v.PSR[32+reg]
	}
	v.resetBackup()
	if v.current.play != nil {
		selection := *v.current.play
		selection.Kind = ResumeStart
		v.current.play = &selection
	}
	v.sequence++
}

func (v *VM) run(ctx context.Context, button []Command, interactive bool) error {
	buttonPC := 0
	for range 100_000 {
		if err := ctx.Err(); err != nil {
			return err
		}
		program, pc := button, &buttonPC
		if !interactive {
			if v.ended || v.current.play != nil {
				return nil
			}
			program, pc = v.objects[v.current.object].Commands, &v.current.pc
		}
		if *pc >= len(program) {
			if !interactive {
				v.ended = true
			}
			return nil
		}
		c := program[*pc]
		(*pc)++
		dst, src := v.operands(c)
		switch c.Group {
		case 0:
			switch c.Subgroup {
			case 0:
				switch c.Option {
				case 1: // GOTO
					if dst >= uint32(len(program)) {
						return fmt.Errorf("hdmv: GOTO target %d out of range", dst)
					}
					*pc = int(dst)
				case 2: // BREAK
					*pc = len(program)
				}
			case 1:
				var err error
				switch c.Option {
				case 0:
					err = v.enterObject(dst)
				case 1:
					v.saved = nil
					v.resetBackup()
					err = v.enterTitle(dst)
				case 2:
					v.suspend()
					err = v.enterObject(dst)
				case 3:
					v.suspend()
					err = v.enterTitle(dst)
				case 4:
					if v.saved == nil {
						continue
					}
					v.resume()
				default:
					continue
				}
				if err != nil {
					return err
				}
				interactive = false
			case 2:
				switch {
				case c.Option <= 2 && !interactive:
					v.current.play = &Playback{Playlist: dst, Kind: StartKind(c.Option), Index: src}
					v.sequence++
				case c.Option == 3 && interactive:
					v.clearPlayback()
					interactive = false
				case (c.Option == 4 || c.Option == 5) && interactive:
					v.current.play = &Playback{Playlist: v.current.play.Playlist, Kind: StartKind(c.Option - 3), Index: dst}
					v.sequence++
				}
			}
		case 1:
			if !compare(c.Option, dst, src) {
				(*pc)++
			}
		case 2:
			switch c.Subgroup {
			case 0:
				v.set(c, dst, src)
			case 1:
				v.setSystem(c.Option, dst, src, interactive)
				if interactive && c.Option == 3 {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("hdmv: navigation instruction budget exceeded")
}

func compare(option uint8, a, b uint32) bool {
	switch option {
	case 1:
		return a&^b == 0
	case 2:
		return a == b
	case 3:
		return a != b
	case 4:
		return a >= b
	case 5:
		return a > b
	case 6:
		return a <= b
	case 7:
		return a < b
	default:
		return true
	}
}

func (v *VM) operands(c Command) (dst, src uint32) {
	if c.OperandCount > 0 {
		dst = v.operand(c, c.Dst, c.ImmediateDst)
	}
	if c.OperandCount > 1 {
		src = v.operand(c, c.Src, c.ImmediateSrc)
	}
	return
}

func (v *VM) operand(c Command, value uint32, immediate bool) uint32 {
	if immediate {
		return value
	}
	if c.Group == 2 && c.Subgroup == 1 {
		switch c.Option {
		case 1, 6:
			return value&0xf000f000 | (v.GPR[value>>16&0xfff]&0xfff)<<16 | v.GPR[value&0xfff]&0xfff
		case 3:
			return value&0xc0000000 | v.GPR[value&0xfff]&0x3fffffff
		}
	}
	switch {
	case value < uint32(len(v.GPR)):
		return v.GPR[value]
	case value&^0x7f == 0x80000000:
		return v.PSR[value&0x7f]
	default:
		return 0
	}
}

func (v *VM) set(c Command, a, b uint32) {
	if c.OperandCount != 2 || c.ImmediateDst || c.Dst >= uint32(len(v.GPR)) {
		return
	}
	switch c.Option {
	case 1:
		a = b
	case 2:
		if c.ImmediateSrc || c.Src >= uint32(len(v.GPR)) {
			return
		}
		a, v.GPR[c.Src] = b, a
	case 3:
		a = uint32(min(uint64(a)+uint64(b), math.MaxUint32))
	case 4:
		a -= min(a, b)
	case 5:
		a = uint32(min(uint64(a)*uint64(b), math.MaxUint32))
	case 6:
		if b == 0 {
			a = math.MaxUint32
		} else {
			a /= b
		}
	case 7:
		if b == 0 {
			a = math.MaxUint32
		} else {
			a %= b
		}
	case 8:
		a = rand.Uint32N(max(b, 1)) + 1
	case 9:
		a &= b
	case 10:
		a |= b
	case 11:
		a ^= b
	case 12:
		a |= 1 << b
	case 13:
		a &^= 1 << b
	case 14:
		a <<= b
	case 15:
		a >>= b
	}
	v.GPR[c.Dst] = a
}
