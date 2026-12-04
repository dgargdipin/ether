package hdmv

import "time"

func (v *VM) setSystem(option uint8, dst, src uint32, interactive bool) {
	switch option {
	case 1: // SET_STREAM
		if dst&0x80000000 != 0 {
			v.PSR[psrAudio] = dst >> 16 & 0xfff
		}
		if src&0x80000000 != 0 {
			v.PSR[psrIG] = src >> 16 & 0xff
		}
		if src&0x8000 != 0 {
			v.PSR[psrAngle] = src & 0xff
		}
		if dst&0x8000 != 0 {
			v.PSR[psrPG] = v.PSR[psrPG]&^0xfff | dst&0xfff
		}
		v.PSR[psrPG] = v.PSR[psrPG]&^0x80000000 | (dst&0x4000)<<17
	case 2: // SET_NV_TIMER
		object, timeout := dst&0xffff, src&0xffff
		switch {
		case timeout == 0:
			v.deadline = time.Time{}
			v.PSR[psrTimer] = 0
		case timeout <= 300 && object < uint32(len(v.objects)):
			v.deadline = time.Now().Add(time.Duration(timeout) * time.Second)
			v.timerObject = object
			v.PSR[psrTimer] = timeout
		}
	case 3: // BUTTON_PAGE
		if src&0x80000000 != 0 {
			v.PSR[PSRPage] = src & 0xff
		}
		if dst&0x80000000 != 0 {
			v.PSR[PSRButton] = dst & 0xffff
		}
		if interactive {
			v.graphics = append(v.graphics, graphicsChange{option, dst, src})
		}
	case 4, 5, 7, 8, 9: // ENABLE/DISABLE_BUTTON, POPUP_OFF, STILL_ON/OFF
		if interactive {
			v.graphics = append(v.graphics, graphicsChange{option, dst, src})
		}
	case 6: // SET_SEC_STREAM
		status := v.PSR[psrSecond]
		if dst&0x80000000 != 0 {
			status = status&^0xff00 | (dst&0xff)<<8
		}
		if dst&0x00800000 != 0 {
			status = status&^0x0f000000 | (dst&0x000f0000)<<8
		}
		if src&0x80000000 != 0 {
			status = status&^0xff | src>>16&0xff
		}
		v.PSR[psrSecond] = status&^0xc0000000 | (dst&0x40000000)<<1 | src&0x40000000
		if src&0x8000 != 0 {
			v.PSR[psrPG] = v.PSR[psrPG]&^0x0fff0000 | (src&0xfff)<<16
		}
		v.PSR[psrPG] = v.PSR[psrPG]&^0xc0000000 | (src&0x6000)<<17
	}
}
