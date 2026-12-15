package playbackbuffer

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"sort"

	"github.com/braedonsaunders/ether/internal/mpegts"
)

// Facts describe container observations, not a decoder verdict or sample-end
// durations. Verified is deliberately false for unsupported formats, transport
// discontinuities, clock wrap, missing tracks, and structural parse failures.
// An initial per-PID discontinuity marker is a legal muxer reset, not an
// intra-segment discontinuity.
// MPEGTS timestamps are unsigned 33-bit ticks at exactly 90000 Hz. Wrap is
// rejected, never silently normalized against an unrelated generation.
type Facts struct {
	Verified bool
	// UnboundedPES means at least one video PES lacked a declared length.
	// Packet framing alone cannot establish whether all its bytes arrived.
	UnboundedPES bool
	Reason       string
	Tracks       []TrackFacts
}

// TrackFacts timestamps are the first and maximum observed PES PTS and first/last
// PES DTS, not every access-unit timestamp. In particular an AAC PES can contain
// several ADTS frames after LastPTS. No sample-end time is inferred.
type TrackFacts struct {
	PID                                  uint16
	StreamType                           byte
	FirstPTS, LastPTS, FirstDTS, LastDTS int64
	Independent                          bool
	Config                               [32]byte
}

func inspect(f Format, k Kind, b []byte) Facts {
	if f != MPEGTS || k != Segment {
		return Facts{Reason: "unsupported format or init"}
	}
	tracks, unbounded, ok := parseTS(b)
	if !ok {
		return Facts{Reason: "unsupported, incomplete, discontinuous, or corrupt TS"}
	}
	return Facts{Verified: true, UnboundedPES: unbounded, Tracks: tracks}
}
func follows(a, b Facts) bool {
	if !a.Verified || !b.Verified || a.UnboundedPES || b.UnboundedPES || len(a.Tracks) == 0 || len(a.Tracks) != len(b.Tracks) {
		return false
	}
	for i, x := range a.Tracks {
		y := b.Tracks[i]
		if x.PID != y.PID || x.StreamType != y.StreamType || x.Config != y.Config || !y.Independent || y.FirstDTS <= x.LastDTS || y.FirstPTS <= x.LastPTS {
			return false
		}
	}
	return true
}

type tsTrack struct {
	fact         TrackFacts
	pes          []byte
	count        int
	config       []byte
	sps, pps     bool
	firstVCL     bool
	unboundedPES bool
}

func parseTS(b []byte) ([]TrackFacts, bool, bool) {
	if len(b) == 0 || len(b)%mpegts.PacketSize != 0 {
		return nil, false, false
	}
	var program uint16
	pmt := -1
	tracks := map[uint16]*tsTrack{}
	continuity := map[uint16]mpegts.Continuity{}
	var patBytes, pmtBytes []byte
	for off := 0; off < len(b); off += mpegts.PacketSize {
		p, ok := mpegts.DecodePacket(b[off:off+mpegts.PacketSize], 0xff)
		if !ok {
			return nil, false, false
		}
		pid := p.PID
		if pid == 8191 {
			continue
		}
		state := continuity[pid]
		if !state.Observe(p, true) {
			return nil, false, false
		}
		continuity[pid] = state
		payload, start := p.Payload, p.Start
		if len(payload) == 0 {
			continue
		}
		if pid == 0 {
			v, ok := mpegts.Section(p, 0, true)
			selected, pmtPID, patOK := mpegts.PAT(v)
			if !ok || !patOK || (patBytes != nil && !bytes.Equal(patBytes, v)) {
				return nil, false, false
			}
			patBytes, program, pmt = v, selected, int(pmtPID)
			continue
		}
		if int(pid) == pmt {
			v, ok := mpegts.Section(p, 2, true)
			if !ok || !mpegts.PMTMatches(v, program) {
				return nil, false, false
			}
			if pmtBytes != nil {
				if !bytes.Equal(pmtBytes, v) {
					return nil, false, false
				}
				continue
			}
			pmtBytes = v
			i := 12 + int(binary.BigEndian.Uint16(v[10:12])&4095)
			end := len(v) - 4
			for i < end {
				if i+5 > end {
					return nil, false, false
				}
				typ := v[i]
				id := binary.BigEndian.Uint16(v[i+1:i+3]) & 8191
				n := int(binary.BigEndian.Uint16(v[i+3:i+5]) & 4095)
				if (typ != tsH264 && typ != tsAAC) || tracks[id] != nil || i+5+n > end || id == 0 || int(id) == pmt {
					return nil, false, false
				}
				tracks[id] = &tsTrack{fact: TrackFacts{PID: id, StreamType: typ}}
				i += 5 + n
			}
			continue
		}
		t := tracks[pid]
		if t == nil {
			if pid == 17 {
				continue
			}
			return nil, false, false
		}
		if start {
			if len(t.pes) > 0 && !finishPES(t) {
				return nil, false, false
			}
			t.pes = t.pes[:0]
		} else if len(t.pes) == 0 {
			return nil, false, false
		}
		t.pes = append(t.pes, payload...)
	}
	if pmtBytes == nil || len(tracks) == 0 {
		return nil, false, false
	}
	unbounded := false
	out := make([]TrackFacts, 0, len(tracks))
	for _, t := range tracks {
		if !finishPES(t) || t.count == 0 {
			return nil, false, false
		}
		unbounded = unbounded || t.unboundedPES
		t.fact.Config = sha256.Sum256(t.config)
		out = append(out, t.fact)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, unbounded, true
}
func finishPES(t *tsTrack) bool {
	video := t.fact.StreamType == 0x1b
	p, ok := mpegts.DecodePES(t.pes, mpegts.PESProfile{
		AllowUnbounded:      video,
		AllowOptionalHeader: true,
	})
	if !ok {
		return false
	}
	t.unboundedPES = t.unboundedPES || p.Unbounded
	pts, dts := p.PTS, p.DTS
	if t.count == 0 {
		t.fact.FirstPTS = pts
		t.fact.FirstDTS = dts
	} else if dts <= t.fact.LastDTS || pts < t.fact.FirstPTS {
		return false
	}
	if pts > t.fact.LastPTS || t.count == 0 {
		t.fact.LastPTS = pts
	}
	t.fact.LastDTS = dts
	if video {
		if p.StreamID < 0xe0 || p.StreamID > 0xef || !h264(t, p.Payload) {
			return false
		}
	} else {
		if p.StreamID < 0xc0 || p.StreamID > 0xdf || !adts(t, p.Payload) {
			return false
		}
	}
	t.count++
	return true
}

// Accept repeated SPS/PPS when their bytes match the initial configuration.
// Independence remains a property of the first picture.
func h264(t *tsTrack, b []byte) bool {
	vcl := false
	for len(b) > 0 {
		nal, rest, ok := mpegts.AnnexBNAL(b, true)
		if !ok {
			return false
		}
		typ := nal[0] & 31
		switch typ {
		case 7, 8:
			if t.count == 0 && !t.firstVCL {
				t.config = append(t.config, byte(typ), byte(len(nal)>>8), byte(len(nal)))
				t.config = append(t.config, nal...)
				if typ == 7 {
					t.sps = true
				} else {
					t.pps = true
				}
			} else if !hasH264ParameterSet(t.config, nal) {
				return false
			}
		case 1, 5:
			if !t.firstVCL {
				t.fact.Independent = typ == 5 && t.sps && t.pps
				t.firstVCL = true
			}
			vcl = true
		}
		b = rest
	}
	return vcl
}

// Repeated SPS/PPS at later IDRs are normal. Match each against the
// initial configuration without changing the first picture's independence or
// the configuration fingerprint used across generations.
func hasH264ParameterSet(config, nal []byte) bool {
	for len(config) > 0 {
		n := int(binary.BigEndian.Uint16(config[1:3]))
		if bytes.Equal(config[3:3+n], nal) {
			return true
		}
		config = config[3+n:]
	}
	return false
}

func adts(t *tsTrack, b []byte) bool {
	frames := 0
	for len(b) > 0 {
		f, ok := mpegts.ADTS(b)
		if !ok {
			return false
		}
		config := []byte{f.MPEGVersion, f.Profile, f.RateIndex, f.Channels}
		if t.config == nil {
			t.config = config
		} else if !bytes.Equal(t.config, config) {
			return false
		}
		frames++
		b = b[f.Size:]
	}
	if frames == 0 {
		return false
	}
	t.fact.Independent = true
	return true
}
