// Package mpegts provides framing checks shared by playback observers.
package mpegts

import "encoding/binary"

const PacketSize = 188

type Packet struct {
	PID       uint16
	CC, Flags byte
	Start     bool
	Payload   []byte
	PCR       uint64
	HasPCR    bool
}

// DecodePacket checks the full packet layout. allowedFlags is the caller's
// adaptation profile. Discontinuity placement is checked during continuity.
func DecodePacket(p []byte, allowedFlags byte) (Packet, bool) {
	var v Packet
	if len(p) != PacketSize || p[0] != 0x47 || p[1]&0x80 != 0 || p[3]&0xc0 != 0 {
		return v, false
	}
	v.PID = uint16(p[1]&31)<<8 | uint16(p[2])
	v.CC = p[3] & 15
	v.Start = p[1]&0x40 != 0
	afc := p[3] >> 4 & 3
	switch afc {
	case 1:
		v.Payload = p[4:]
		return v, true
	case 2, 3:
	default:
		return v, false
	}
	off := 5 + int(p[4])
	if off > PacketSize || (afc == 2 && (off != PacketSize || v.Start)) || (afc == 3 && off == PacketSize) {
		return v, false
	}
	if afc == 3 {
		v.Payload = p[off:]
	}
	if off == 5 {
		return v, true
	}
	v.Flags = p[5]
	if v.Flags&^allowedFlags != 0 {
		return v, false
	}
	rest := p[6:off]
	for _, flag := range [...]byte{0x10, 0x08} {
		if v.Flags&flag == 0 {
			continue
		}
		if len(rest) < 6 || rest[4]&0x7e != 0x7e {
			return v, false
		}
		base := uint64(binary.BigEndian.Uint32(rest))<<1 | uint64(rest[4]>>7)
		ext := uint64(rest[4]&1)<<8 | uint64(rest[5])
		if ext >= 300 {
			return v, false
		}
		if flag == 0x10 {
			v.PCR, v.HasPCR = base*300+ext, true
		}
		rest = rest[6:]
	}
	if v.Flags&0x04 != 0 {
		if len(rest) == 0 {
			return v, false
		}
		rest = rest[1:]
	}
	for _, flag := range [...]byte{0x02, 0x01} {
		if v.Flags&flag != 0 {
			if len(rest) == 0 || int(rest[0])+1 > len(rest) {
				return v, false
			}
			rest = rest[1+int(rest[0]):]
		}
	}
	return v, stuffing(rest)
}

// Continuity tracks the counter and reset state of one PID.
type Continuity struct {
	cc                         byte
	seen, awaitingFirstPayload bool
}

// Observe accepts a reset only on the first observed packet when enabled.
// An initial adaptation-only reset can carry the first payload's counter.
func (c *Continuity) Observe(p Packet, allowInitialReset bool) bool {
	payload := len(p.Payload) > 0
	reset := p.Flags&0x80 != 0
	if reset && (!allowInitialReset || c.seen) {
		return false
	}
	if c.seen && p.CC != p.NextCC(c.cc) && !(c.awaitingFirstPayload && payload && p.CC == c.cc) {
		return false
	}
	c.cc, c.seen = p.CC, true
	c.awaitingFirstPayload = !payload && (reset || c.awaitingFirstPayload)
	return true
}

func (p Packet) NextCC(previous byte) byte {
	if len(p.Payload) > 0 {
		return (previous + 1) & 15
	}
	return previous
}

func stuffing(b []byte) bool {
	for _, v := range b {
		if v != 0xff {
			return false
		}
	}
	return true
}

func CRC(b []byte) uint32 {
	c := uint32(0xffffffff)
	for _, v := range b {
		c ^= uint32(v) << 24
		for i := 0; i < 8; i++ {
			if c&0x80000000 != 0 {
				c = c<<1 ^ 0x04c11db7
			} else {
				c <<= 1
			}
		}
	}
	return c
}

// Section reads a single complete PSI section followed by stuffing.
func Section(p Packet, table byte, allowPointer bool) ([]byte, bool) {
	b := p.Payload
	if !p.Start || len(b) == 0 || (!allowPointer && b[0] != 0) {
		return nil, false
	}
	off := 1 + int(b[0])
	if off+3 > len(b) {
		return nil, false
	}
	b = b[off:]
	n := 3 + int(binary.BigEndian.Uint16(b[1:3])&0xfff)
	if n < 12 || n > len(b) || b[0] != table || b[1]&0xf0 != 0xb0 || b[5]&0xc1 != 0xc1 || b[6] != 0 || b[7] != 0 || CRC(b[:n]) != 0 || !stuffing(b[n:]) {
		return nil, false
	}
	return b[:n], true
}

func PAT(s []byte) (program, pmtPID uint16, ok bool) {
	if len(s) != 16 || s[10]&0xe0 != 0xe0 {
		return 0, 0, false
	}
	program = binary.BigEndian.Uint16(s[8:10])
	pmtPID = binary.BigEndian.Uint16(s[10:12]) & 8191
	return program, pmtPID, program != 0 && pmtPID != 0 && pmtPID != 8191
}

func PMTMatches(s []byte, program uint16) bool {
	return len(s) >= 16 && binary.BigEndian.Uint16(s[3:5]) == program
}
