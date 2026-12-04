package dvd

import (
	"fmt"
	"time"
)

// Navigation opcodes below 0x20 are the DVD LinkSub numbers.
type operation byte

const (
	next                  = operation(0)
	topCell     operation = 1
	nextCell    operation = 2
	prevCell    operation = 3
	topProgram  operation = 5
	nextProgram operation = 6
	prevProgram operation = 7
	topPGC      operation = 9
	nextPGC     operation = 10
	prevPGC     operation = 11
	goUpPGC     operation = 12
	tailPGC     operation = 13
	resume      operation = 16
)

const (
	linkPGC operation = 0x20 + iota
	linkPart
	linkProgram
	linkCell
	exit
	jumpTitle
	jumpLocalTitle
	jumpPart
	jumpSystem
	callSystem
	enterPGC
	finishPGC
	finishCell
	showCell
)

type transition struct {
	op      operation
	a, b, c int
	button  int
}

const maxInstructions = 16384

// execute runs one authored command list. A navigation instruction ends the
// list immediately; GoTo and Break operate only on the current list.
func (v *VM) execute(commands []Command, budget *int) (transition, error) {
	for pc := 0; pc < len(commands); {
		(*budget)--
		if *budget < 0 {
			return transition{}, ErrLoop
		}
		cmd := commands[pc]
		tr, line, err := v.instruction(cmd)
		if err != nil {
			return transition{}, fmt.Errorf("dvd VM line %d (%x): %w", pc+1, cmd, err)
		}
		if tr.op != next {
			return tr, nil
		}
		if tr.button != 0 {
			v.sprm[8] = uint16(tr.button) << 10
		}
		switch {
		case line < 0:
			return transition{}, nil
		case line == 0:
			pc++
		case line > len(commands):
			return transition{}, fmt.Errorf("dvd VM GoTo line %d outside command list", line)
		default:
			pc = line - 1
		}
	}
	return transition{}, nil
}

// instruction follows the seven DVD-Video command layouts documented at
// https://dvd.sourceforge.net/dvdinfo/vmi.html. Byte indices are in disc order.
func (v *VM) instruction(c Command) (transition, int, error) {
	group, set, op := c[0]>>5, c[0]&15, c[1]&15
	immediate, cmpImmediate := c[0]&16 != 0, c[1]&128 != 0
	cmp := c[1] >> 4 & 7
	word := func(i int) uint16 { return be.Uint16(c[i:]) }
	operand := func(i int, literal bool) uint16 {
		if literal {
			return word(i)
		}
		return v.register(c[i+1])
	}
	test := func(reg byte, right uint16) bool { return compare(cmp, v.register(reg), right) }
	updated := func(dst, src byte, data uint16) error { return v.set(set, dst, src, data) }
	checkOrdinary := func(condition bool, jump bool) (transition, int, error) {
		if !condition {
			return transition{}, 0, nil
		}
		var tr transition
		var err error
		if jump {
			tr, err = decodeJump(c)
		} else {
			tr, err = decodeLink(c)
		}
		return tr, 0, err
	}
	switch group {
	case 0:
		if !test(c[3], operand(4, cmpImmediate)) {
			break
		}
		switch op {
		case 0:
		case 1:
			return transition{}, int(c[7]), nil
		case 2:
			return transition{}, -1, nil
		case 3:
			v.sprm[13] = uint16(c[6] & 15)
			return transition{}, int(c[7]), nil
		default:
			return transition{}, 0, fmt.Errorf("invalid special opcode %d", op)
		}
	case 1:
		if immediate {
			return checkOrdinary(test(c[6], v.register(c[7])), true)
		}
		return checkOrdinary(test(c[3], operand(4, cmpImmediate)), false)
	case 2:
		if !test(c[6], v.register(c[7])) {
			break
		}
		if err := v.setSystem(c, immediate); err != nil {
			return transition{}, 0, err
		}
		return checkOrdinary(true, false)
	case 3:
		if !test(c[2], operand(6, cmpImmediate)) {
			break
		}
		if err := updated(c[3]&15, c[5], operand(4, immediate)); err != nil {
			return transition{}, 0, err
		}
		return checkOrdinary(true, false)
	case 4:
		if err := updated(op, c[3], operand(2, immediate)); err != nil {
			return transition{}, 0, err
		}
		if test(op, operand(4, cmpImmediate)) {
			tr, err := decodeLinkSub(c)
			return tr, 0, err
		}
	case 5, 6:
		// The immediate SET takes bytes 2-3. With a register SET,
		// byte 3 instead supplies the comparison's left register.
		source, left, right := c[2], c[3], operand(4, cmpImmediate)
		if immediate {
			left, right = c[4], v.register(c[5])
		}
		value := v.register(source)
		if immediate {
			value = word(2)
		}
		matches := test(left, right)
		if matches {
			if err := updated(op, source, value); err != nil {
				return transition{}, 0, err
			}
		}
		if matches || group == 6 {
			tr, err := decodeLinkSub(c)
			return tr, 0, err
		}
	default:
		return transition{}, 0, fmt.Errorf("reserved instruction group %d", group)
	}
	return transition{}, 0, nil
}

func compare(op byte, a, b uint16) bool {
	switch op {
	case 0:
		return true
	case 1:
		return a&b != 0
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
	}
	return false
}

func decodeLinkSub(c Command) (transition, error) {
	op := operation(c[7] & 31)
	switch op {
	case next, topCell, nextCell, prevCell, topProgram, nextProgram, prevProgram, topPGC, nextPGC, prevPGC, goUpPGC, tailPGC, resume:
		return transition{op: op, button: int(c[6] >> 2)}, nil
	}
	return transition{}, fmt.Errorf("invalid LinkSub %d", op)
}

func decodeLink(c Command) (transition, error) {
	last := int(be.Uint16(c[6:]))
	button := int(c[6] >> 2)
	switch c[1] & 15 {
	case 0:
		return transition{}, nil
	case 1:
		return decodeLinkSub(c)
	case 4:
		return transition{op: linkPGC, a: last & 0x7fff}, nil
	case 5:
		return transition{op: linkPart, a: last & 0x3ff, button: button}, nil
	case 6:
		return transition{op: linkProgram, a: last & 127, button: button}, nil
	case 7:
		return transition{op: linkCell, a: last & 255, button: button}, nil
	}
	return transition{}, fmt.Errorf("invalid Link opcode %d", c[1]&15)
}

func decodeJump(c Command) (transition, error) {
	title := int(c[5] & 127)
	switch c[1] & 15 {
	case 0:
		return transition{}, nil
	case 1:
		return transition{op: exit}, nil
	case 2:
		return transition{op: jumpTitle, a: title}, nil
	case 3:
		return transition{op: jumpLocalTitle, a: title}, nil
	case 5:
		return transition{op: jumpPart, a: title, b: int(be.Uint16(c[2:]) & 0x3ff)}, nil
	case 6, 8:
		op := jumpSystem
		if c[1]&15 == 8 {
			op = callSystem
		}
		sub := int(c[5] >> 6)
		tr := transition{op: op, a: sub}
		switch sub {
		case 0:
		case 1, 2:
			tr.b = int(c[5] & 15)
		case 3:
			tr.b = int(be.Uint16(c[2:]) & 0x7fff)
		}
		tr.c = int(c[4])
		if op == jumpSystem && sub == 2 {
			tr.button = int(c[3])
		} // local title, consumed by system jump
		return tr, nil
	}
	return transition{}, fmt.Errorf("invalid Jump opcode %d", c[1]&15)
}

type gprm struct {
	value   uint16
	counter bool
	since   time.Time
}

func (v *VM) register(reg byte) uint16 {
	switch {
	case reg < 16:
		g := v.gprm[reg]
		if g.counter {
			seconds := max(v.now().Sub(g.since), 0) / time.Second
			return uint16(uint64(g.value) + uint64(seconds))
		}
		return g.value
	case reg == 0x89:
		if v.timer.IsZero() {
			return 0
		}
		return uint16((max(v.timer.Sub(v.now()), 0) + time.Second - 1) / time.Second)
	case reg >= 0x80 && reg <= 0x97:
		return v.sprm[reg-0x80]
	}
	return 0
}

func (v *VM) writeGPRM(reg byte, value uint16) {
	g := &v.gprm[reg]
	g.value, g.since = value, v.now()
}

func (v *VM) set(op, dst, src byte, right uint16) error {
	left := v.register(dst)
	var value uint16
	switch op {
	case 0:
		return nil
	case 1:
		value = right
	case 2:
		if src >= 16 {
			return fmt.Errorf("invalid swap register %d", src)
		}
		v.writeGPRM(src, left)
		value = right
	case 3:
		value = uint16(min(uint32(left)+uint32(right), 0xffff))
	case 4:
		value = left - min(left, right)
	case 5:
		value = uint16(min(uint32(left)*uint32(right), 0xffff))
	case 6, 7:
		value = 0xffff
		if right != 0 {
			if op == 6 {
				value = left / right
			} else {
				value = left % right
			}
		}
	case 8:
		value = 1 + uint16(v.rng.IntN(max(1, int(right))))
	case 9:
		value = left & right
	case 10:
		value = left | right
	case 11:
		value = left ^ right
	default:
		return fmt.Errorf("invalid Set opcode %d", op)
	}
	v.writeGPRM(dst, value)
	return nil
}

func (v *VM) setSystem(c Command, immediate bool) error {
	operand := func(i int) uint16 {
		if immediate {
			return be.Uint16(c[i:])
		}
		return v.register(c[i+1])
	}
	switch c[0] & 15 {
	case 0:
	case 1: // SetSTN
		for reg := 1; reg <= 3; reg++ {
			b := c[reg+2]
			if b&128 == 0 {
				continue
			}
			value := uint16(b & 127)
			if !immediate {
				value = v.register(b & 15)
			}
			v.sprm[reg] = value
		}
	case 2: // SetNVTMR
		n := operand(2)
		v.sprm[10] = be.Uint16(c[4:]) & 0x7fff
		v.timer = time.Time{}
		if n != 0 {
			v.timer = v.now().Add(time.Duration(n) * time.Second)
		}
	case 3: // SetGPRMMD
		reg, value := c[5]&15, operand(2)
		v.gprm[reg].counter = c[5]&128 != 0
		v.writeGPRM(reg, value)
	case 4:
		v.sprm[11] = operand(4) // SetAMXMD
	case 6:
		v.sprm[8] = operand(4) // SetHL_BTNN
	default:
		return fmt.Errorf("invalid SetSystem opcode %d", c[0]&15)
	}
	return nil
}
