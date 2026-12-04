package ig

import "errors"

var errShort = errors.New("ig: unexpected end of data")

// bitReader reads MSB-first fields, as Blu-ray PG/IG segments use.
type bitReader struct {
	b   []byte
	pos int // bit position
	err error
}

func newBitReader(b []byte) *bitReader { return &bitReader{b: b} }

func (r *bitReader) bits(n int) uint32 {
	if r.err != nil {
		return 0
	}
	if n == 0 {
		return 0
	}
	if r.pos+n > len(r.b)*8 {
		r.err = errShort
		return 0
	}
	var v uint32
	for i := 0; i < n; i++ {
		bytePos := (r.pos + i) / 8
		bitPos := 7 - (r.pos+i)%8
		v = v<<1 | uint32(r.b[bytePos]>>bitPos&1)
	}
	r.pos += n
	return v
}

func (r *bitReader) bits64(n int) uint64 {
	if n <= 32 {
		return uint64(r.bits(n))
	}
	hi := r.bits(n - 32)
	lo := r.bits(32)
	return uint64(hi)<<32 | uint64(lo)
}

func (r *bitReader) u8() uint8   { return uint8(r.bits(8)) }
func (r *bitReader) u16() uint16 { return uint16(r.bits(16)) }
func (r *bitReader) flag() bool  { return r.bits(1) != 0 }
func (r *bitReader) skip(n int)  { r.bits(n) }

func (r *bitReader) bytePos() int { return r.pos / 8 }
func (r *bitReader) remaining() int {
	if r.pos%8 != 0 {
		return len(r.b) - r.pos/8 - 1
	}
	return len(r.b) - r.pos/8
}
func (r *bitReader) eof() bool { return r.pos >= len(r.b)*8 }

func (r *bitReader) bytes(dst []byte) {
	for i := range dst {
		dst[i] = r.u8()
	}
}
