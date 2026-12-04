package ig

import (
	"bufio"
	"context"
	"fmt"
	"io"

	"github.com/braedonsaunders/ether/internal/disc"
)

// IsIGPID reports whether pid is in the Blu-ray IG range 0x1400-0x141F.
func IsIGPID(pid uint16) bool { return pid&0xFFE0 == 0x1400 }

// Demux reads a Blu-ray M2TS (192-byte packets) or plain TS (188) stream from
// r and returns the IG stream on the first 0x14xx PID found. Use DemuxPID
// when the STN table names a specific PID (main path or external subpath).
func Demux(r io.Reader) (*Stream, error) { return demux(r, 0, true) }

// DemuxPID demuxes exactly pid.
func DemuxPID(r io.Reader, pid uint16) (*Stream, error) { return demux(r, pid, false) }

func demux(r io.Reader, wantPID uint16, anyIG bool) (*Stream, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	pktSize, err := sniffPacketSize(br)
	if err != nil {
		return nil, err
	}
	skip := pktSize - 188 // 4-byte TP_extra_header on BDAV M2TS
	pkt := make([]byte, pktSize)
	var packets []PESPacket
	var cur *PESPacket
	chosenPID := wantPID
	flush := func() {
		if cur != nil && len(cur.Payload) > 0 {
			packets = append(packets, *cur)
		}
		cur = nil
	}
	for {
		_, err := io.ReadFull(br, pkt)
		if err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return nil, err
		}
		ts := pkt[skip:]
		if ts[0] != 0x47 {
			// Resync: scan forward for sync at next packet boundary.
			if !resync(br, pkt, pktSize) {
				break
			}
			continue
		}
		pusi := ts[1]&0x40 != 0
		pid := uint16(ts[1]&0x1F)<<8 | uint16(ts[2])
		afc := ts[3] >> 4 & 3
		if afc == 0 || afc == 2 { // no payload
			continue
		}
		off := 4
		if afc == 3 {
			off += 1 + int(ts[4])
			if off > 188 {
				continue
			}
		}
		payload := ts[off:]
		if anyIG {
			if chosenPID == 0 {
				if !IsIGPID(pid) {
					continue
				}
				chosenPID = pid
			}
			if pid != chosenPID {
				continue
			}
		} else if pid != wantPID {
			continue
		}
		if pusi {
			flush()
			pts, dts, body, ok := parsePESHeader(payload)
			if !ok {
				continue
			}
			cur = &PESPacket{PTS: pts, DTS: dts, Payload: append([]byte(nil), body...)}
		} else if cur != nil {
			cur.Payload = append(cur.Payload, payload...)
		}
	}
	flush()
	if chosenPID == 0 {
		return nil, fmt.Errorf("ig: no IG PID (0x14xx) found in transport stream")
	}
	if len(packets) == 0 {
		return nil, fmt.Errorf("ig: no PES packets on PID 0x%04x", chosenPID)
	}
	st, err := ParsePESPayloads(packets)
	if err != nil {
		return nil, err
	}
	st.PID = chosenPID
	return st, nil
}

func resync(br *bufio.Reader, pkt []byte, size int) bool {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return false
		}
		if b == 0x47 {
			rest, err := br.Peek(size - 1)
			if err != nil || len(rest) < size-1 {
				return false
			}
			// Put the sync byte back as packet start (for 188-byte TS).
			// For 192-byte M2TS this best-effort path bails out.
			if size == 188 {
				_ = br.UnreadByte()
				return true
			}
			return false
		}
		_ = pkt
	}
}

func sniffPacketSize(br *bufio.Reader) (int, error) {
	head, err := br.Peek(193)
	if err != nil && len(head) == 0 {
		return 0, fmt.Errorf("ig: empty transport stream")
	}
	if len(head) > 4 && head[4] == 0x47 {
		// Verify second packet sync when possible.
		if len(head) < 197 || head[196] == 0x47 {
			return 192, nil
		}
	}
	if len(head) > 0 && head[0] == 0x47 {
		return 188, nil
	}
	if len(head) > 4 && head[4] == 0x47 {
		return 192, nil
	}
	return 0, fmt.Errorf("ig: no TS sync byte at 188/192 packet size")
}

// parsePESHeader returns pts/dts (90kHz, -1 if absent) and payload body.
func parsePESHeader(b []byte) (pts, dts int64, body []byte, ok bool) {
	pts, dts = -1, -1
	if len(b) < 9 || b[0] != 0 || b[1] != 0 || b[2] != 1 {
		return pts, dts, nil, false
	}
	// Stream ids without optional header (program_stream_map etc.) not used for IG.
	flags := b[7]
	hdrLen := int(b[8])
	off := 9
	if flags&0x80 != 0 && len(b) >= off+5 {
		pts = decodeTimestamp(b[off:])
		if flags&0x40 != 0 && len(b) >= off+10 {
			dts = decodeTimestamp(b[off+5:])
		} else {
			dts = pts
		}
	}
	off += hdrLen
	if off > len(b) {
		return pts, dts, nil, false
	}
	return pts, dts, b[off:], true
}

func decodeTimestamp(b []byte) int64 {
	return int64(b[0]>>1&0x07)<<30 | int64(b[1])<<22 | int64(b[2]>>1&0x7F)<<15 |
		int64(b[3])<<7 | int64(b[4]>>1&0x7F)
}

// LoadClip opens path (e.g. "BDMV/STREAM/00001.m2ts") from a disc Source and
// demuxes its IG stream. pid 0 means any 0x14xx PID.
func LoadClip(ctx context.Context, src disc.Source, path string, pid uint16) (*Stream, error) {
	f, err := src.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if pid != 0 {
		return DemuxPID(f, pid)
	}
	return Demux(f)
}

// ClipPath formats a Blu-ray clip name: ClipPath("00001") = BDMV/STREAM/00001.m2ts.
func ClipPath(clipID string) string { return "BDMV/STREAM/" + clipID + ".m2ts" }

const SoundBDMVPath = "BDMV/AUXDATA/sound.bdmv"

// LoadSounds reads BDMV/AUXDATA/sound.bdmv from src; returns (nil,nil) if absent
// is not distinguishable here — callers check err for fs.ErrNotExist.
func LoadSounds(ctx context.Context, src disc.Source) (*SoundData, error) {
	f, err := src.Open(ctx, SoundBDMVPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return ParseSoundBDMV(data)
}
