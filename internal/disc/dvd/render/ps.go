package render

import (
	"encoding/binary"
	"io"
)

// SPUPacket is one complete subpicture unit extracted from a VOB.
type SPUPacket struct {
	Stream int    // subpicture stream number 0-31
	PTS    uint64 // 90 kHz presentation timestamp of the first PES packet
	Data   []byte // complete SPU (starts with the 2-byte size)
	Offset int64  // byte offset of the first PES packet within the source
}

// pesPacket is one parsed PES packet inside a pack.
type pesPacket struct {
	streamID byte
	pts      uint64
	hasPTS   bool
	payload  []byte
}

// parsePack decodes the PES packets inside one 2048-byte MPEG-PS pack.
func parsePack(sector []byte, out []pesPacket) []pesPacket {
	if len(sector) < 14 || sector[0] != 0 || sector[1] != 0 || sector[2] != 1 || sector[3] != 0xba {
		return out
	}
	off := 14 + int(sector[13]&0x07)
	for off+6 <= len(sector) {
		if sector[off] != 0 || sector[off+1] != 0 || sector[off+2] != 1 {
			break
		}
		id := sector[off+3]
		length := int(binary.BigEndian.Uint16(sector[off+4:]))
		if id == 0xbb || id == 0xbe || id == 0xbf { // system header, padding, NAV
			if length == 0 || off+6+length > len(sector) {
				break
			}
			off += 6 + length
			continue
		}
		end := len(sector)
		if length > 0 {
			end = off + 6 + length
			if end > len(sector) {
				end = len(sector)
			}
		}
		p := off + 6
		pkt := pesPacket{streamID: id}
		if p+3 <= end && sector[p]&0xc0 == 0x80 { // MPEG-2 PES header
			flags := sector[p+1]
			hdrLen := int(sector[p+2])
			if flags&0x80 != 0 && p+8 <= end {
				pkt.hasPTS = true
				pkt.pts = decodePTS(sector[p+3:])
			}
			p += 3 + hdrLen
		}
		if p < end {
			pkt.payload = sector[p:end]
			out = append(out, pkt)
		}
		if length == 0 {
			break
		}
		off += 6 + length
	}
	return out
}

func decodePTS(b []byte) uint64 {
	return uint64(b[0]>>1&0x07)<<30 | uint64(b[1])<<22 | uint64(b[2]>>1&0x7f)<<15 |
		uint64(b[3])<<7 | uint64(b[4]>>1&0x7f)
}

// ExtractSubpictures scans the byte range [start, end) of a VOB and returns
// every complete subpicture unit for the given stream (0-31), or for all
// streams when stream is negative. Incomplete trailing units are dropped.
func ExtractSubpictures(r io.ReaderAt, start, end int64, stream int) ([]SPUPacket, error) {
	var out []SPUPacket
	type assembly struct {
		buf    []byte
		pts    uint64
		offset int64
	}
	pending := map[int]*assembly{}
	flush := func(s int, a *assembly) {
		if a == nil || len(a.buf) < 2 {
			return
		}
		size := int(binary.BigEndian.Uint16(a.buf))
		if size < 4 || len(a.buf) < size {
			return
		}
		data := make([]byte, size)
		copy(data, a.buf[:size])
		out = append(out, SPUPacket{Stream: s, PTS: a.pts, Data: data, Offset: a.offset})
	}
	sector := make([]byte, 2048)
	var pkts []pesPacket
	for off := start; off+2048 <= end; off += 2048 {
		if _, err := r.ReadAt(sector, off); err != nil {
			return out, err
		}
		pkts = parsePack(sector, pkts[:0])
		for _, pkt := range pkts {
			if pkt.streamID != 0xbd || len(pkt.payload) < 1 {
				continue
			}
			sub := pkt.payload[0]
			if sub < 0x20 || sub > 0x3f {
				continue
			}
			s := int(sub - 0x20)
			if stream >= 0 && s != stream {
				continue
			}
			a := pending[s]
			if pkt.hasPTS { // a PTS marks the first PES packet of a new SPU
				flush(s, a)
				a = &assembly{pts: pkt.pts, offset: off}
				pending[s] = a
			}
			if a == nil {
				continue
			}
			a.buf = append(a.buf, pkt.payload[1:]...)
			if len(a.buf) >= 2 && len(a.buf) >= int(binary.BigEndian.Uint16(a.buf)) {
				flush(s, a)
				pending[s] = nil
			}
		}
	}
	for s, a := range pending {
		flush(s, a)
	}
	return out, nil
}

// ScanVOBUsInRange is ScanVOBUs limited to a byte range (one menu cell).
func ScanVOBUsInRange(r io.ReaderAt, start, end int64) ([]VOBU, error) {
	var vobus []VOBU
	sector := make([]byte, 2048)
	for off := start; off+2048 <= end; {
		if _, err := r.ReadAt(sector, off); err != nil {
			return vobus, err
		}
		nav, err := ParseNAVPack(sector)
		if err != nil {
			off += 2048
			continue
		}
		vobus = append(vobus, VOBU{Offset: off, LBN: nav.DSI.LBN, PCI: nav.PCI, DSI: nav.DSI})
		step := int64(nav.DSI.VOBUEndAddr+1) * 2048
		if step <= 0 || off+step > end {
			step = 2048
		}
		off += step
	}
	return vobus, nil
}
