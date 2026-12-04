package stream

import (
	"encoding/binary"
	"io"
)

// clipProbeLimit bounds how much of a clip is read to find its PMT. Blu-ray
// clips carry PAT and PMT in their first few packets; this covers far more
// than that while staying a single small read on a remote or ISO source.
const clipProbeLimit = 256 << 10

// clipHasAudio reports whether an MPEG transport stream (188-byte TS or
// 192-byte Blu-ray M2TS packets) declares an audio elementary stream in its
// first PMT, which is what FFmpeg maps as 0:a:0. known is false when no PMT
// was found within limit bytes.
func clipHasAudio(r io.Reader, limit int) (hasAudio, known bool) {
	// Read in small steps and stop at the PMT, which normally sits in the
	// first few packets, so a remote source serves one short read.
	const step = 16 << 10
	buf := make([]byte, 0, limit)
	for len(buf) < limit {
		n, err := io.ReadFull(r, buf[len(buf):min(len(buf)+step, limit)])
		buf = buf[:len(buf)+n]
		if hasAudio, known = scanTSForAudio(buf); known || err != nil {
			return hasAudio, known
		}
	}
	return false, false
}

// scanTSForAudio parses PAT and PMT from the transport stream packets in buf.
func scanTSForAudio(buf []byte) (hasAudio, known bool) {
	stride, start := 0, 0
	switch {
	case len(buf) >= 4+192+1 && buf[4] == 0x47 && buf[4+192] == 0x47:
		stride, start = 192, 4
	case len(buf) >= 188+1 && buf[0] == 0x47 && buf[188] == 0x47:
		stride, start = 188, 0
	default:
		return false, false
	}

	pmtPIDs := map[uint16]bool{}
	var section []byte
	var sectionPID uint16
	for off := start; off+188 <= len(buf); off += stride {
		pkt := buf[off : off+188]
		if pkt[0] != 0x47 {
			return false, false
		}
		pusi := pkt[1]&0x40 != 0
		pid := uint16(pkt[1]&0x1f)<<8 | uint16(pkt[2])
		afc := (pkt[3] >> 4) & 0x3
		if afc&0x1 == 0 {
			continue // no payload
		}
		payload := pkt[4:]
		if afc == 0x3 {
			if len(payload) < 1 || int(payload[0])+1 > len(payload) {
				continue
			}
			payload = payload[1+int(payload[0]):]
		}
		if pid != 0 && !pmtPIDs[pid] {
			continue
		}
		if pusi {
			if len(payload) < 1 || int(payload[0])+1 > len(payload) {
				continue
			}
			section = append(section[:0], payload[1+int(payload[0]):]...)
			sectionPID = pid
		} else if pid == sectionPID && len(section) > 0 {
			section = append(section, payload...)
		} else {
			continue
		}
		if len(section) < 3 {
			continue
		}
		total := 3 + int(binary.BigEndian.Uint16(section[1:3])&0x0fff)
		if len(section) < total {
			continue // section continues in the next packet of this PID
		}
		body := section[:total]
		section = section[:0]
		if pid == 0 {
			for _, p := range patProgramMapPIDs(body) {
				pmtPIDs[p] = true
			}
			continue
		}
		if has, ok := pmtHasAudio(body); ok {
			return has, true
		}
	}
	return false, false
}

// patProgramMapPIDs returns the PMT PIDs listed in a PAT section.
func patProgramMapPIDs(sec []byte) []uint16 {
	if len(sec) < 12 || sec[0] != 0x00 {
		return nil
	}
	var pids []uint16
	// 8-byte header, program loop, 4-byte CRC.
	for p := 8; p+4 <= len(sec)-4; p += 4 {
		program := binary.BigEndian.Uint16(sec[p : p+2])
		if program == 0 {
			continue // network PID
		}
		pids = append(pids, binary.BigEndian.Uint16(sec[p+2:p+4])&0x1fff)
	}
	return pids
}

// pmtHasAudio reports whether a PMT section lists an audio elementary stream.
func pmtHasAudio(sec []byte) (hasAudio, ok bool) {
	if len(sec) < 16 || sec[0] != 0x02 {
		return false, false
	}
	end := len(sec) - 4 // CRC
	p := 12 + int(binary.BigEndian.Uint16(sec[10:12])&0x0fff)
	for p+5 <= end {
		streamType := sec[p]
		infoLen := int(binary.BigEndian.Uint16(sec[p+3:p+5]) & 0x0fff)
		descs := sec[min(p+5, end):min(p+5+infoLen, end)]
		if isAudioStreamType(streamType, descs) {
			return true, true
		}
		p += 5 + infoLen
	}
	return false, true
}

func isAudioStreamType(st byte, descs []byte) bool {
	switch st {
	case 0x03, 0x04, // MPEG-1/2 audio
		0x0f, 0x11, // AAC ADTS, AAC LATM
		0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, // BD LPCM, AC-3, DTS, TrueHD, E-AC-3, DTS-HD
		0x87,       // ATSC E-AC-3
		0xa1, 0xa2: // BD secondary E-AC-3 / DTS-HD
		return true
	case 0x06:
		// PES private data: DVB marks audio with a codec descriptor or a
		// registration descriptor.
		for p := 0; p+2 <= len(descs); {
			tag, l := descs[p], int(descs[p+1])
			if p+2+l > len(descs) {
				break
			}
			body := descs[p+2 : p+2+l]
			switch tag {
			case 0x6a, 0x7a, 0x7b, 0x7c: // AC-3, E-AC-3, DTS, AAC
				return true
			case 0x05: // registration
				if len(body) >= 4 {
					switch string(body[:4]) {
					case "AC-3", "EAC3", "DTS1", "DTS2", "DTS3", "Opus", "mlpa":
						return true
					}
				}
			}
			p += 2 + l
		}
	}
	return false
}
