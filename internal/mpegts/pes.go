package mpegts

import "encoding/binary"

type PES struct {
	StreamID  byte
	PTS, DTS  int64
	Payload   []byte
	Unbounded bool
}

type PESProfile struct {
	AllowUnbounded      bool
	AllowOptionalHeader bool
}

func DecodePES(b []byte, profile PESProfile) (PES, bool) {
	var v PES
	if len(b) < 14 || b[0] != 0 || b[1] != 0 || b[2] != 1 || b[6]&0xf0 != 0x80 {
		return v, false
	}
	v.StreamID = b[3]
	n := int(binary.BigEndian.Uint16(b[4:6]))
	v.Unbounded = n == 0
	if (v.Unbounded && !profile.AllowUnbounded) || (!v.Unbounded && n+6 != len(b)) {
		return v, false
	}
	end := 9 + int(b[8])
	flags := b[7] >> 6
	if end >= len(b) || flags < 2 {
		return v, false
	}
	header := b[9:end]
	var ok bool
	v.PTS, ok = Timestamp(header, flags)
	if !ok {
		return v, false
	}
	header = header[5:]
	v.DTS = v.PTS
	if flags == 3 {
		v.DTS, ok = Timestamp(header, 1)
		if !ok || v.DTS > v.PTS {
			return v, false
		}
		header = header[5:]
	}
	if profile.AllowOptionalHeader {
		if !optionalHeader(header, b[7]&0x3f) {
			return v, false
		}
	} else if b[6] != 0x80 || b[7]&0x3f != 0 || len(header) != 0 {
		return v, false
	}
	v.Payload = b[end:]
	return v, true
}

// optionalHeader accounts for every signaled field inside PES_header_data_length.
func optionalHeader(b []byte, flags byte) bool {
	used := 0
	for i, size := range [...]int{6, 3, 1, 1, 2} {
		if flags&(0x20>>i) != 0 {
			used += size
		}
	}
	if len(b) < used {
		return false
	}
	b = b[used:]
	if flags&1 != 0 {
		if len(b) == 0 {
			return false
		}
		extension := b[0]
		b = b[1:]
		if extension&0x80 != 0 {
			if len(b) < 16 {
				return false
			}
			b = b[16:]
		}
		if extension&0x40 != 0 {
			if len(b) == 0 || len(b) < 1+int(b[0]) {
				return false
			}
			b = b[1+int(b[0]):]
		}
		used = 0
		if extension&0x20 != 0 {
			used += 2
		}
		if extension&0x10 != 0 {
			used += 2
		}
		if len(b) < used {
			return false
		}
		b = b[used:]
		if extension&1 != 0 {
			if len(b) == 0 || b[0]&0x80 == 0 || len(b) < 1+int(b[0]&0x7f) {
				return false
			}
			b = b[1+int(b[0]&0x7f):]
		}
	}
	return stuffing(b)
}

func Timestamp(b []byte, prefix byte) (int64, bool) {
	if len(b) < 5 || b[0]>>4 != prefix || b[0]&1 == 0 || b[2]&1 == 0 || b[4]&1 == 0 {
		return 0, false
	}
	return int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1), true
}
