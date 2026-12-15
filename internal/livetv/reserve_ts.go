package livetv

import (
	"slices"
	"time"
)

// The reserve keeps a raw MPEG-TS input as packet-aligned bytes with a media
// clock beside them, so a reader can be held N seconds behind the live edge
// and a provider reconnect can be spliced in without the reader noticing.
//
// tsSplicer sits between the provider body and the tap's ring:
//
//   - It forwards whole 188-byte packets only, resyncing on garbage, and
//     commits them a video frame at a time: the frame a dying connection
//     cuts short is discarded with the connection, never left torn in the
//     ring.
//   - It indexes the stream: a continuous 90 kHz media clock from the PCR
//     (jumps and wraps contribute nothing), and every video random-access
//     point together with the PAT that precedes it, where a new reader can
//     start decoding at once.
//   - After a reconnect it splices the new connection onto the old timeline.
//     When the provider re-sends what was already received (an initial
//     burst from its own buffer) and the stream is the same one, the new
//     connection simply continues after the last committed frame: no
//     repeated content, no rewrite. Otherwise it enters at the new
//     connection's first keyframe (after the old content, when the clocks
//     match), replays the PAT/PMT in front of it, and shifts every PCR, PTS
//     and DTS so the keyframe displays one frame after the last picture.
//     Continuity counters are renumbered per PID, and PES that would overlap
//     the old timeline on their PID are dropped.
//
// To every reader (Steady's decoder, a relay's ffmpeg) the reconnect is an
// ordinary cut in one continuous stream: no EOF, no timestamp jump, no
// continuity error.

const (
	tsClockHz    = 90000
	tsWrap       = int64(1) << 33
	tsNoPID      = -1
	tsMarkEvery  = tsClockHz / 10 // a time mark at most every 100 ms
	tsHeldLimit  = (4 << 20) / tsPacket
	tsSeekLimit  = 24 << 20      // give up waiting for a keyframe after this much
	tsPCRMaxStep = 2 * tsClockHz // a larger PCR step is a discontinuity, not playtime
	// tsSameClock is how close two connections' clocks must be to count as
	// one provider timeline.
	tsSameClock = 60 * tsClockHz
)

// tsMark is one index entry. off is the absolute ring offset of a packet.
// clock is the continuous media time at that packet. A key mark is a video
// random-access point; entry is where a reader starting there should begin
// (the PAT before the keyframe, or the keyframe itself).
type tsMark struct {
	off, entry int64
	clock      int64
	key        bool
	format     int // program format generation (bumped on every PMT change)
}

type tsHeld struct {
	pkt    []byte
	key    bool
	video  bool
	format int
}

type tsSplicer struct {
	pend   []byte // carried partial packet
	synced bool
	held   []tsHeld // packets since the last video frame start, not yet committed

	// Current epoch's program description.
	pmtPID, pcrPID, videoPID int
	videoType                byte
	pesPIDs                  map[int]bool
	pat, pmt                 [][]byte // latest PAT/PMT section packets
	patSection, pmtSection   tsSection
	pmtSig                   string // version and streams of the current PMT
	format                   int    // bumped whenever pmtSig changes

	// Splice state.
	epoch   int
	seeking bool // after a reconnect: waiting for the splice point
	follow  bool // the new connection carries the committed frame: continue after it
	// dedupe waits for the new connection to pass content the readers
	// already have. Worth it only while they still have a reserve to play;
	// a starving reader gets the first keyframe at once instead.
	dedupe    bool
	seekBytes int
	tsOff     int64         // added to PCR/PTS/DTS in this epoch (mod 2^33)
	ccOff     map[int]byte  // per-PID continuity adjustment in this epoch
	lastCC    map[int]byte  // last continuity counter committed per PID
	guard     map[int]int64 // per-PID floor a PES must reach after a splice
	dropPES   map[int]bool  // dropping the rest of a PES that failed the guard
	lastDTS   map[int]int64 // last committed PES DTS (or PTS) per PID, output timeline
	lastStep  map[int]int64 // last positive DTS step per PID
	maxPTS    int64         // highest committed video PTS, output timeline; -1 none
	rebasePTS bool          // first video PTS committed after a splice starts a new high-water mark
	frameDur  int64         // estimated video frame duration, 90 kHz
	// The last committed video PES as the provider sent it: its original
	// DTS and a fingerprint of its first packet, to recognise a re-sent copy.
	lastOrig     int64
	lastPrint    [tsPacket]byte
	haveOrig     bool
	lastVideo    int
	lastVideoOff int64
	// The previous connection's program, assumed until the new one's PMT.
	prevVideo int
	prevPES   map[int]bool

	// Evidence for the source history, as the provider sent it.
	inputCC map[int]byte // last continuity counter seen per PID, this connection
	damage  int64        // continuity breaks, transport-error packets, lost sync
	lastKey int64        // clock of the last committed keyframe, -1 none
	maxGap  time.Duration
	// Recent gaps for copy cadence, independent of source history reports.
	copyGaps    [8]time.Duration
	copyGapNext int
	// Index.
	clock     int64 // continuous media clock, 90 kHz
	lastPCR   int64 // last committed PCR base, -1 none
	lastMark  int64 // clock of the last time mark
	marked    bool
	lastPAT   int64 // offset of the last PAT committed, -1 none
	haveClock bool
}

func newTSSplicer() *tsSplicer {
	return &tsSplicer{pmtPID: tsNoPID, pcrPID: tsNoPID, videoPID: tsNoPID, pesPIDs: map[int]bool{},
		ccOff: map[int]byte{}, lastCC: map[int]byte{}, guard: map[int]int64{}, dropPES: map[int]bool{},
		lastDTS: map[int]int64{}, lastStep: map[int]int64{}, maxPTS: -1, lastPCR: -1, lastPAT: -1, frameDur: 3600,
		inputCC: map[int]byte{}, lastKey: -1, prevVideo: tsNoPID}
}

func (s *tsSplicer) cadence() time.Duration { return slices.Max(s.copyGaps[:]) }

// looksTS reports whether b starts (after at most one packet of junk) with
// three packets' worth of sync bytes.
func looksTS(b []byte) bool {
	for i := 0; i < tsPacket && i+2*tsPacket < len(b); i++ {
		if b[i] == 0x47 && b[i+tsPacket] == 0x47 && b[i+2*tsPacket] == 0x47 {
			return true
		}
	}
	return false
}

// reconnect starts a new epoch: the next bytes come from a fresh provider
// connection. The uncommitted tail of the old one (a frame it may have cut
// short) is dropped. dedupe says whether readers can afford to wait for
// re-sent content to pass rather than see it again.
func (s *tsSplicer) reconnect(dedupe bool) {
	s.dedupe = dedupe
	s.pend = s.pend[:0]
	s.held = s.held[:0]
	s.synced = false
	s.epoch++
	s.seeking = true
	s.follow = false
	s.seekBytes = 0
	if s.videoPID != tsNoPID {
		s.prevVideo, s.prevPES = s.videoPID, s.pesPIDs
	}
	s.pat, s.pmt = nil, nil
	s.patSection, s.pmtSection = tsSection{}, tsSection{}
	s.pmtPID, s.pcrPID, s.videoPID, s.videoType = tsNoPID, tsNoPID, tsNoPID, 0
	s.pesPIDs = map[int]bool{}
	s.ccOff = map[int]byte{}
	s.dropPES = map[int]bool{}
	s.inputCC = map[int]byte{}
	s.lastKey = -1
}

// feed consumes upstream bytes and appends what the ring should receive to
// out. at is the absolute ring offset where out's first new byte will land.
// It returns out and the index marks for the appended packets.
func (s *tsSplicer) feed(p []byte, out []byte, at int64) ([]byte, []tsMark) {
	var marks []tsMark
	base := len(out)
	commit := func() {
		for _, h := range s.held {
			pkt := h.pkt
			s.continuity(pkt)
			s.observe(pkt, h.video)
			off := at + int64(len(out)-base)
			if pid(pkt) == 0 && pkt[1]&0x40 != 0 {
				s.lastPAT = off
			}
			out = append(out, pkt...)
			if s.haveClock && (h.key || !s.marked || s.clock-s.lastMark >= tsMarkEvery) {
				m := tsMark{off: off, entry: off, clock: s.clock, key: h.key, format: h.format}
				if h.key {
					if s.lastKey >= 0 {
						if gap := time.Duration(s.clock-s.lastKey) * time.Second / tsClockHz; gap > 0 && gap <= time.Minute {
							s.maxGap = max(s.maxGap, gap)
							s.copyGaps[s.copyGapNext] = gap
							s.copyGapNext = (s.copyGapNext + 1) % len(s.copyGaps)
						}
					}
					s.lastKey = s.clock
				}
				if h.key && s.lastPAT >= 0 && s.lastPAT <= off {
					m.entry = s.lastPAT
				}
				if !h.key {
					s.lastMark, s.marked = s.clock, true
				}
				marks = append(marks, m)
			}
		}
		clear(s.held)
		s.held = s.held[:0]
	}
	queue := func(pkt []byte, key bool) {
		id := pid(pkt)
		if s.videoPID == tsNoPID || id == s.videoPID && pkt[1]&0x40 != 0 {
			// A new frame starts: everything before it is whole.
			commit()
		}
		s.held = append(s.held, tsHeld{pkt: pkt, key: key, video: id == s.videoPID, format: s.format})
		if s.videoPID == tsNoPID || len(s.held) >= tsHeldLimit {
			// A broken video PID may never announce another frame.
			commit()
		}
	}
	data := p
	if len(s.pend) > 0 {
		need := tsPacket - len(s.pend)
		if len(p) < need {
			s.pend = append(s.pend, p...)
			return out, marks
		}
		s.pend = append(s.pend, p[:need]...)
		pkt := s.pend
		data = p[need:]
		if pkt[0] == 0x47 {
			s.packet(pkt, queue)
		} else {
			s.synced = false
		}
		s.pend = s.pend[:0]
	}
	for len(data) > 0 {
		if !s.synced || data[0] != 0x47 {
			if s.synced {
				s.damage++ // lost sync mid-connection
			}
			i := syncAt(data)
			if i < 0 {
				s.pend = s.pend[:0]
				s.synced = false
				return out, marks
			}
			data = data[i:]
			s.synced = true
		}
		if len(data) < tsPacket {
			s.pend = append(s.pend[:0], data...)
			break
		}
		s.packet(data[:tsPacket], queue)
		data = data[tsPacket:]
	}
	return out, marks
}

// syncAt finds a sync byte confirmed by the next packet's, or by the end of
// the buffer when the next packet is not here yet.
func syncAt(b []byte) int {
	for i := range b {
		if b[i] != 0x47 {
			continue
		}
		if i+tsPacket < len(b) {
			if b[i+tsPacket] == 0x47 {
				return i
			}
			continue
		}
		return i
	}
	return -1
}

func pid(pkt []byte) int { return int(pkt[1]&0x1f)<<8 | int(pkt[2]) }

// payloadAt returns the payload start of a packet, or -1 when it has none.
func payloadAt(pkt []byte) int {
	afc := (pkt[3] >> 4) & 3
	at := 4
	if afc&2 != 0 {
		at = 5 + int(pkt[4])
	}
	if afc&1 == 0 || at >= tsPacket {
		return -1
	}
	return at
}

// packet handles one aligned packet. The packet is copied before rewriting.
func (s *tsSplicer) packet(in []byte, queue func([]byte, bool)) {
	pkt := make([]byte, tsPacket)
	copy(pkt, in)
	id := pid(pkt)
	pusi := pkt[1]&0x40 != 0
	pl := payloadAt(pkt)
	s.inspect(pkt, id)
	switch {
	case id == 0:
		if section, packets := s.patSection.feed(pkt, pl, pusi); section != nil && s.parsePAT(section) {
			s.pat = packets
		}
	case id == s.pmtPID:
		if section, packets := s.pmtSection.feed(pkt, pl, pusi); section != nil && s.parsePMT(section) {
			s.pmt = packets
		}
	}
	key := id == s.videoPID && pusi && s.isKey(pkt, pl)
	if s.seeking && s.seekBytes > 2*tsSeekLimit {
		// A connection without a usable program or keyframe: relay it as is
		// rather than hold the reserve's refill hostage.
		s.seeking, s.tsOff = false, 0
		// Raw timestamps may start a different timeline. A later splice can
		// only anchor against timestamps committed from here on.
		s.maxPTS, s.haveOrig = -1, false
		clear(s.lastDTS)
		clear(s.lastStep)
		clear(s.guard)
	}
	if s.seeking {
		s.seekBytes += tsPacket
		if !s.seek(pkt, pl, id, pusi, key, queue) {
			return
		}
	}
	if s.epoch > 0 && s.tsOff != 0 {
		s.shift(pkt, pl)
	}
	if s.pesPIDs[id] && !s.monotonic(pkt, pl, id, pusi) {
		return
	}
	queue(pkt, key)
}

// seek decides whether pkt is where the new connection joins the old
// timeline. It reports true once the splice is made (pkt is then the first
// packet of the new epoch).
func (s *tsSplicer) seek(pkt []byte, pl, id int, pusi, key bool, queue func([]byte, bool)) bool {
	ready := s.pat != nil && s.pmt != nil && s.videoPID != tsNoPID
	video := s.videoPID
	if s.pmt == nil && video == tsNoPID {
		video = s.prevVideo
	}
	if !pusi {
		return false
	}
	pts, dts := pesTimes(pkt, pl)
	if dts < 0 {
		dts = pts
	}
	if id == video && id == s.lastVideo && dts >= 0 && s.haveOrig {
		orig := readTS(pkt[dts:])
		ahead := (orig - s.lastOrig + tsWrap) % tsWrap
		same := ahead < tsSameClock || tsWrap-ahead < tsSameClock
		if s.follow {
			// The previous frame was the last committed one, re-sent: this
			// one continues it on the provider's own timeline.
			s.follow = false
			if ahead > 0 && ahead < tsSameClock {
				if s.videoPID == tsNoPID {
					s.videoPID, s.pesPIDs = s.prevVideo, s.prevPES
				}
				s.tsOff = s.lastVideoOff
				s.enter()
				return true
			}
		}
		if same && ahead == 0 && samePrint(pkt, s.lastPrint[:]) {
			s.follow = true
			return false
		}
		if s.dedupe && same && (ahead == 0 || ahead > tsWrap/2) {
			return false // content the reader already has
		}
	}
	if !ready || !s.pesPIDs[id] {
		return false
	}
	giveUp := s.seekBytes > tsSeekLimit
	if !key && !giveUp {
		return false
	}
	if !s.anchor(pkt, pl) {
		return false
	}
	s.enter()
	for _, psi := range append(append([][]byte{}, s.pat...), s.pmt...) {
		queue(append([]byte(nil), psi...), false)
	}
	return true
}

// samePrint compares a packet's payload with a recorded fingerprint;
// continuity counters and adaptation stuffing aside, a re-sent copy of the
// same frame is byte-identical.
func samePrint(pkt, print []byte) bool {
	pl := payloadAt(pkt)
	if pl < 0 || len(print) != tsPacket {
		return false
	}
	ppl := payloadAt(print)
	return ppl >= 0 && string(pkt[pl:]) == string(print[ppl:])
}

// enter finishes a splice. A keyframe entry rewrites timestamps (anchor
// set tsOff); a follow-on entry keeps the old epoch's offset.
func (s *tsSplicer) enter() {
	s.seeking = false
	s.rebasePTS = true
	s.guard = map[int]int64{}
	for p, v := range s.lastDTS {
		step := s.lastStep[p]
		if step <= 0 || step > tsClockHz {
			step = 1
		}
		s.guard[p] = (v + step) % tsWrap
	}
	// The video PES that starts the epoch is in order by construction.
	delete(s.guard, s.videoPID)
	// PES already in progress when the connection started have no header
	// here: drop their continuation packets until each PID's next start.
	for p := range s.pesPIDs {
		s.dropPES[p] = true
	}
}

// tsSection collects one PAT or PMT section starting at the payload pointer.
type tsSection struct {
	data    []byte
	packets [][]byte
	cc      byte
}

func (s *tsSection) feed(pkt []byte, pl int, start bool) ([]byte, [][]byte) {
	if pkt[1]&0x80 != 0 || pkt[3]&0xc0 != 0 {
		*s = tsSection{}
		return nil, nil
	}
	if pl < 0 {
		if start || pkt[3]&0x10 != 0 {
			*s = tsSection{}
		}
		return nil, nil
	}
	cc := pkt[3] & 0x0f
	payload := pkt[pl:]
	if start {
		*s = tsSection{}
		offset := 1 + int(payload[0])
		if offset >= len(payload) {
			return nil, nil
		}
		payload = payload[offset:]
	} else if len(s.data) == 0 {
		return nil, nil
	} else if cc == s.cc {
		return nil, nil
	} else if cc != (s.cc+1)&0x0f {
		*s = tsSection{}
		return nil, nil
	}
	s.cc = cc
	s.data = append(s.data, payload...)
	s.packets = append(s.packets, append([]byte(nil), pkt...))
	if len(s.data) < 3 {
		return nil, nil
	}
	length := int(s.data[1]&0x0f)<<8 | int(s.data[2])
	if length > 1021 || length < 4 {
		*s = tsSection{}
		return nil, nil
	}
	if len(s.data) < 3+length {
		return nil, nil
	}
	section, packets := s.data[:3+length-4], s.packets
	*s = tsSection{}
	return section, packets
}

func (s *tsSplicer) parsePAT(b []byte) bool {
	if len(b) < 8 || b[0] != 0 || (len(b)-8)%4 != 0 {
		return false
	}
	for i := 8; i < len(b); i += 4 {
		prog := int(b[i])<<8 | int(b[i+1])
		if prog != 0 {
			id := int(b[i+2]&0x1f)<<8 | int(b[i+3])
			if id != s.pmtPID {
				s.pmtPID, s.pmt, s.pmtSection = id, nil, tsSection{}
			}
			return true
		}
	}
	return false
}

func (s *tsSplicer) parsePMT(b []byte) bool {
	if len(b) < 12 || b[0] != 2 {
		return false
	}
	info := int(b[10]&0x0f)<<8 | int(b[11])
	start := 12 + info
	if start > len(b) || !tsDescriptors(b[12:start]) {
		return false
	}
	video, vtype := tsNoPID, byte(0)
	pes := map[int]bool{}
	for i := start; i < len(b); {
		if len(b)-i < 5 {
			return false
		}
		st := b[i]
		ep := int(b[i+1]&0x1f)<<8 | int(b[i+2])
		es := int(b[i+3]&0x0f)<<8 | int(b[i+4])
		next := i + 5 + es
		if next > len(b) || !tsDescriptors(b[i+5:next]) {
			return false
		}
		pes[ep] = true
		if video == tsNoPID && tsVideoType(st) {
			video, vtype = ep, st
		}
		i = next
	}
	s.pcrPID = int(b[8]&0x1f)<<8 | int(b[9])
	s.pesPIDs = pes
	s.videoPID, s.videoType = video, vtype
	// A changed program (codec, PIDs, version) starts a new format.
	if sig := string(b[5:6]) + string(b[start:]); sig != s.pmtSig {
		if s.pmtSig != "" {
			s.format++
			clear(s.copyGaps[:])
			s.lastKey = -1
		}
		s.pmtSig = sig
	}
	return true
}

func tsDescriptors(b []byte) bool {
	for len(b) > 0 {
		if len(b) < 2 || int(b[1]) > len(b)-2 {
			return false
		}
		b = b[2+int(b[1]):]
	}
	return true
}

func tsVideoType(t byte) bool {
	switch t {
	case 0x01, 0x02, 0x10, 0x1b, 0x24, 0x42, 0xd1, 0xea:
		return true
	}
	return false
}

// isKey reports a video random-access point: the adaptation field's flag,
// or an IDR/IRAP/sequence header at the start of the PES payload.
func (s *tsSplicer) isKey(pkt []byte, pl int) bool {
	if (pkt[3]>>4)&2 != 0 && pkt[4] > 0 && pkt[4] <= tsPacket-5 && pkt[5]&0x40 != 0 {
		return true
	}
	if pl < 0 || pl+9 > tsPacket || pkt[pl] != 0 || pkt[pl+1] != 0 || pkt[pl+2] != 1 {
		return false
	}
	es := pl + 9 + int(pkt[pl+8])
	for i := es; i+3 < tsPacket; i++ {
		if pkt[i] != 0 || pkt[i+1] != 0 || pkt[i+2] != 1 {
			continue
		}
		n := pkt[i+3]
		switch s.videoType {
		case 0x1b:
			if t := n & 0x1f; t == 5 || t == 7 {
				return true
			}
		case 0x24:
			if t := (n >> 1) & 0x3f; t >= 16 && t <= 21 || t >= 32 && t <= 34 {
				return true
			}
		case 0x01, 0x02:
			if n == 0xb3 {
				return true
			}
		}
	}
	return false
}

// pesTimes returns the PES header's PTS and DTS positions in pkt (-1 absent).
func pesTimes(pkt []byte, pl int) (pts, dts int) {
	pts, dts = -1, -1
	if pl < 0 || pl+9 > tsPacket || pkt[pl] != 0 || pkt[pl+1] != 0 || pkt[pl+2] != 1 {
		return
	}
	switch sid := pkt[pl+3]; {
	case sid == 0xbc, sid == 0xbe, sid == 0xbf, sid >= 0xf0 && sid <= 0xf2, sid == 0xf8, sid == 0xff:
		return
	}
	flags := pkt[pl+7] >> 6
	headerBytes := int(pkt[pl+8])
	if pl+14 <= tsPacket && (flags == 2 && headerBytes >= 5 || flags == 3 && headerBytes >= 10) {
		pts = pl + 9
	}
	if flags == 3 && headerBytes >= 10 && pl+19 <= tsPacket {
		dts = pl + 14
	}
	return
}

func readTS(b []byte) int64 {
	return int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

func writeTS(b []byte, v int64) {
	v &= tsWrap - 1
	b[0] = b[0]&0xf1 | byte(v>>29)&0x0e
	b[1] = byte(v >> 22)
	b[2] = b[2]&0x01 | byte(v>>14)&0xfe
	b[3] = byte(v >> 7)
	b[4] = b[4]&0x01 | byte(v<<1)&0xfe
}

// pcrAt returns the position of a packet's PCR, or -1.
func pcrAt(pkt []byte) int {
	if (pkt[3]>>4)&2 == 0 || pkt[4] < 7 || pkt[4] > tsPacket-5 || pkt[5]&0x10 == 0 {
		return -1
	}
	return 6
}

func readPCR(b []byte) int64 {
	return int64(b[0])<<25 | int64(b[1])<<17 | int64(b[2])<<9 | int64(b[3])<<1 | int64(b[4]>>7)
}

func writePCR(b []byte, v int64) {
	v &= tsWrap - 1
	b[0], b[1], b[2], b[3] = byte(v>>25), byte(v>>17), byte(v>>9), byte(v>>1)
	b[4] = b[4]&0x7f | byte(v<<7)&0x80
}

// anchor sets the new epoch's offset from its first keyframe packet so the
// keyframe displays one frame after the last committed picture and decodes
// after the last committed frame. It reports false when the packet carries
// no timestamp to anchor on.
func (s *tsSplicer) anchor(pkt []byte, pl int) bool {
	pts, dts := pesTimes(pkt, pl)
	if pts < 0 {
		return false
	}
	if dts < 0 {
		dts = pts
	}
	if !s.haveOrig {
		s.tsOff = 0
		return true
	}
	// The last committed video can have a different PID from the new PMT.
	prev := (s.lastOrig + s.lastVideoOff) % tsWrap
	byDTS := ((prev+s.frameDur-readTS(pkt[dts:]))%tsWrap + tsWrap) % tsWrap
	s.tsOff = byDTS
	if s.maxPTS >= 0 {
		byPTS := ((s.maxPTS+s.frameDur-readTS(pkt[pts:]))%tsWrap + tsWrap) % tsWrap
		// The later of the two keeps both decode and display order.
		if d := (byPTS - byDTS + tsWrap) % tsWrap; d < tsWrap/2 {
			s.tsOff = byPTS
		}
	}
	return true
}

// shift moves the packet's PCR, PTS and DTS by the epoch offset.
func (s *tsSplicer) shift(pkt []byte, pl int) {
	if at := pcrAt(pkt); at >= 0 {
		writePCR(pkt[at:], readPCR(pkt[at:])+s.tsOff)
	}
	if pkt[1]&0x40 == 0 || !s.pesPIDs[pid(pkt)] {
		return
	}
	pts, dts := pesTimes(pkt, pl)
	if pts >= 0 {
		writeTS(pkt[pts:], readTS(pkt[pts:])+s.tsOff)
	}
	if dts >= 0 {
		writeTS(pkt[dts:], readTS(pkt[dts:])+s.tsOff)
	}
}

// monotonic drops PES that would step backwards on their PID right after a
// splice (audio muxed ahead of the keyframe). It reports whether to keep pkt.
func (s *tsSplicer) monotonic(pkt []byte, pl, id int, pusi bool) bool {
	if !pusi {
		return !s.dropPES[id]
	}
	floor, guarded := s.guard[id]
	if !guarded {
		delete(s.dropPES, id)
		return true
	}
	pts, dts := pesTimes(pkt, pl)
	at := dts
	if at < 0 {
		at = pts
	}
	if at < 0 {
		return !s.dropPES[id]
	}
	v := readTS(pkt[at:])
	if d := (v - floor + tsWrap) % tsWrap; d > tsWrap/2 {
		s.dropPES[id] = true
		return false
	}
	delete(s.guard, id)
	delete(s.dropPES, id)
	return true
}

// continuity renumbers the packet's continuity counter so each PID stays
// continuous across epochs.
func (s *tsSplicer) continuity(pkt []byte) {
	id := pid(pkt)
	if id == 0x1fff {
		return
	}
	cc := pkt[3] & 0x0f
	hasPayload := (pkt[3]>>4)&1 != 0
	off, ok := s.ccOff[id]
	if !ok {
		last, seen := s.lastCC[id]
		if seen && s.epoch > 0 {
			next := last
			if hasPayload {
				next = (last + 1) & 0x0f
			}
			off = (next - cc) & 0x0f
		}
		s.ccOff[id] = off
	}
	cc = (cc + off) & 0x0f
	pkt[3] = pkt[3]&0xf0 | cc
	s.lastCC[id] = cc
}

// observe updates the clock and timestamp history from a committed packet.
func (s *tsSplicer) observe(pkt []byte, video bool) {
	id := pid(pkt)
	if id == s.pcrPID || s.pcrPID == tsNoPID {
		if at := pcrAt(pkt); at >= 0 {
			v := readPCR(pkt[at:])
			if s.lastPCR >= 0 {
				if d := (v - s.lastPCR + tsWrap) % tsWrap; d <= tsPCRMaxStep {
					s.clock += d
				}
			}
			s.lastPCR = v
			s.haveClock = true
		}
	}
	if pkt[1]&0x40 == 0 || (!video && !s.pesPIDs[id]) {
		return
	}
	pl := payloadAt(pkt)
	pts, dts := pesTimes(pkt, pl)
	if dts < 0 {
		dts = pts
	}
	if pts < 0 {
		return
	}
	v := readTS(pkt[dts:])
	if prev, ok := s.lastDTS[id]; ok {
		if d := (v - prev + tsWrap) % tsWrap; d > 0 && d <= tsClockHz {
			s.lastStep[id] = d
			if video && s.haveOrig && id == s.lastVideo && d >= 900 && d <= 9000 {
				s.frameDur = d
			}
		}
	}
	s.lastDTS[id] = v
	if video {
		p := readTS(pkt[pts:])
		if s.rebasePTS || !s.haveOrig || id != s.lastVideo || (p-s.maxPTS+tsWrap)%tsWrap < tsWrap/2 {
			s.maxPTS = p
		}
		s.rebasePTS = false
		s.lastVideo = id
		s.lastVideoOff = s.tsOff
		s.lastOrig, s.haveOrig = (v-s.tsOff+tsWrap)%tsWrap, true
		// Fingerprint the packet as the provider sent it.
		copy(s.lastPrint[:], pkt)
		if s.tsOff != 0 {
			writeTS(s.lastPrint[pts:], readTS(s.lastPrint[pts:])-s.tsOff)
			if _, d := pesTimes(pkt, pl); d >= 0 {
				writeTS(s.lastPrint[d:], readTS(s.lastPrint[d:])-s.tsOff)
			}
		}
	}
}

// inspect counts provider damage for the source history: transport-error
// packets and continuity-counter breaks the provider did not announce with
// a discontinuity indicator. Duplicates (a repeated counter) are legal.
func (s *tsSplicer) inspect(pkt []byte, id int) {
	if pkt[1]&0x80 != 0 {
		s.damage++
	}
	if id == 0x1fff || (pkt[3]>>4)&1 == 0 {
		return
	}
	cc := pkt[3] & 0x0f
	announced := (pkt[3]>>4)&2 != 0 && pkt[4] > 0 && pkt[4] <= tsPacket-5 && pkt[5]&0x80 != 0
	if last, ok := s.inputCC[id]; ok && !announced && cc != last && cc != (last+1)&0x0f {
		s.damage++
	}
	s.inputCC[id] = cc
}
