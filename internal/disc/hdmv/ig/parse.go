package ig

import (
	"encoding/binary"
	"fmt"
)

// segment is one joined (fragment-reassembled) PG/IG segment payload.
type segment struct {
	typ     byte
	payload []byte
	pts     int64
}

// splitSegments splits one PES payload into raw segments. Trailing garbage
// smaller than a header is ignored, as players do.
func splitSegments(data []byte, pts int64) []segment {
	var out []segment
	for len(data) >= 3 {
		typ := data[0]
		n := int(binary.BigEndian.Uint16(data[1:3]))
		data = data[3:]
		if n > len(data) {
			break
		}
		out = append(out, segment{typ: typ, payload: append([]byte(nil), data[:n]...), pts: pts})
		data = data[n:]
	}
	return out
}

// seqDescriptor returns (first,last,offset-of-continuation-data) for the
// fragmentable segment types, mirroring libbluray's fragment join offsets.
func seqInfo(s segment) (first, last bool, sdOff, dataOff, idOff, idLen int, ok bool) {
	switch s.typ {
	case SegObject: // id(2) version(1) seq(1) ...
		sdOff, dataOff, idOff, idLen = 3, 4, 0, 3
	case SegICS: // video_desc(5) composition_desc(3) seq(1) ...
		sdOff, dataOff, idOff, idLen = 8, 9, 5, 3
	default:
		return false, false, 0, 0, 0, 0, false
	}
	if len(s.payload) <= sdOff {
		return false, false, 0, 0, 0, 0, false
	}
	sd := s.payload[sdOff]
	return sd&0x80 != 0, sd&0x40 != 0, sdOff, dataOff, idOff, idLen, true
}

// joinFragments reassembles first..last fragment sequences for ODS and ICS.
func joinFragments(segs []segment) []segment {
	var out []segment
	used := make([]bool, len(segs))
	for i, s := range segs {
		if used[i] {
			continue
		}
		first, last, sdOff, dataOff, idOff, idLen, ok := seqInfo(s)
		if !ok || !first || last {
			out = append(out, s)
			continue
		}
		joined := s
		joined.payload = append([]byte(nil), s.payload...)
		for j := i + 1; j < len(segs); j++ {
			n := segs[j]
			if n.typ != s.typ || len(n.payload) < idOff+idLen || len(s.payload) < idOff+idLen {
				continue
			}
			if string(n.payload[idOff:idOff+idLen]) != string(s.payload[idOff:idOff+idLen]) {
				continue
			}
			_, nLast, _, _, _, _, nok := seqInfo(n)
			if !nok {
				continue
			}
			used[j] = true
			if len(n.payload) > dataOff {
				joined.payload = append(joined.payload, n.payload[dataOff:]...)
			}
			if nLast {
				joined.payload[sdOff] = 0xC0
				break
			}
		}
		out = append(out, joined)
	}
	return out
}

// ParseSegments parses a sequence of PES payloads (each with its PTS, -1 if
// unknown) into display sets. Objects/palettes accumulate across sets in an
// epoch (composition_state: epoch start clears, acquisition point and normal
// inherit), matching PG/IG epoch semantics.
func ParsePESPayloads(payloads []PESPacket) (*Stream, error) {
	var raw []segment
	for _, p := range payloads {
		raw = append(raw, splitSegments(p.Payload, p.PTS)...)
	}
	segs := joinFragments(raw)
	st := &Stream{}
	var curPalettes map[uint8]*Palette
	var curObjects map[uint16]*Object
	var pendingPalettes []*Palette
	var pendingObjects []*Object
	flushPendingInto := func() {
		if curPalettes == nil {
			curPalettes = map[uint8]*Palette{}
		}
		if curObjects == nil {
			curObjects = map[uint16]*Object{}
		}
		for _, p := range pendingPalettes {
			curPalettes[p.ID] = p
		}
		for _, o := range pendingObjects {
			curObjects[o.ID] = o
		}
		pendingPalettes, pendingObjects = nil, nil
	}
	for _, s := range segs {
		switch s.typ {
		case SegPalette:
			pal, err := parsePalette(s.payload)
			if err != nil {
				return nil, fmt.Errorf("ig: PDS: %w", err)
			}
			pendingPalettes = append(pendingPalettes, pal)
		case SegObject:
			obj, err := parseObject(s.payload)
			if err != nil {
				return nil, fmt.Errorf("ig: ODS: %w", err)
			}
			pendingObjects = append(pendingObjects, obj)
		case SegICS:
			ds, err := parseICS(s.payload)
			if err != nil {
				return nil, fmt.Errorf("ig: ICS: %w", err)
			}
			ds.PTS = s.pts
			if ds.CompositionState == 2 { // epoch start: clear inherited
				curPalettes, curObjects = nil, nil
			}
			flushPendingInto()
			// Snapshot copies so later sets don't mutate this one.
			ds.Palettes = make(map[uint8]*Palette, len(curPalettes))
			for k, v := range curPalettes {
				ds.Palettes[k] = v
			}
			ds.Objects = make(map[uint16]*Object, len(curObjects))
			for k, v := range curObjects {
				ds.Objects[k] = v
			}
			st.DisplaySets = append(st.DisplaySets, ds)
		}
	}
	// Objects/palettes may also arrive after the ICS in the same PES/display
	// set on some discs; attach leftovers to the last set.
	if len(pendingPalettes)+len(pendingObjects) > 0 && len(st.DisplaySets) > 0 {
		last := st.DisplaySets[len(st.DisplaySets)-1]
		for _, p := range pendingPalettes {
			last.Palettes[p.ID] = p
		}
		for _, o := range pendingObjects {
			last.Objects[o.ID] = o
		}
	}
	return st, nil
}

// PESPacket is one PES payload with timing.
type PESPacket struct {
	PTS, DTS int64 // 90 kHz, -1 unknown
	Payload  []byte
}

func parsePalette(data []byte) (*Palette, error) {
	r := newBitReader(data)
	p := &Palette{ID: r.u8(), Version: r.u8()}
	for !r.eof() {
		id := r.u8()
		e := PaletteEntry{Y: r.u8(), Cr: r.u8(), Cb: r.u8(), Alpha: r.u8()}
		if r.err != nil {
			return nil, r.err
		}
		p.Entries[id] = e
		p.Defined[id] = true
	}
	return p, r.err
}

func parseObject(data []byte) (*Object, error) {
	r := newBitReader(data)
	o := &Object{ID: r.u16(), Version: r.u8()}
	first, last := r.flag(), r.flag()
	r.skip(6)
	if r.err != nil {
		return nil, r.err
	}
	if !first || !last {
		return nil, fmt.Errorf("object %d: fragmented ODS not joined (first=%v last=%v)", o.ID, first, last)
	}
	dataLen := int(r.bits(24))
	if r.err != nil {
		return nil, r.err
	}
	if dataLen != r.remaining() {
		// Tolerate a mismatch by trusting the buffer; some authoring tools
		// pad. Only fail if the buffer is clearly too small for w/h.
		if r.remaining() < 4 {
			return nil, fmt.Errorf("object %d: data_len %d but %d bytes present", o.ID, dataLen, r.remaining())
		}
	}
	o.Width = int(r.u16())
	o.Height = int(r.u16())
	if o.Width <= 0 || o.Height <= 0 || o.Width > 8192 || o.Height > 8192 {
		return nil, fmt.Errorf("object %d: bad size %dx%d", o.ID, o.Width, o.Height)
	}
	o.RLE = append([]byte(nil), data[r.bytePos():]...)
	return o, r.err
}

func parseICS(data []byte) (*DisplaySet, error) {
	r := newBitReader(data)
	d := &DisplaySet{PTS: -1, DTS: -1, CompositionTimeoutPTS: -1, SelectionTimeoutPTS: -1}
	d.Width = int(r.u16())
	d.Height = int(r.u16())
	if d.Width > 4096 || d.Height > 2160 {
		return nil, fmt.Errorf("ig: invalid video size %dx%d", d.Width, d.Height)
	}
	d.FrameRateCode = uint8(r.bits(4))
	r.skip(4)
	d.CompositionNumber = r.u16()
	d.CompositionState = uint8(r.bits(2))
	r.skip(6)
	first, last := r.flag(), r.flag()
	r.skip(6)
	if r.err != nil {
		return nil, r.err
	}
	if !first || !last {
		return nil, fmt.Errorf("fragmented ICS not joined (first=%v last=%v)", first, last)
	}
	dataLen := int(r.bits(24))
	if r.err != nil {
		return nil, r.err
	}
	if dataLen != r.remaining() && r.remaining() < 2 {
		return nil, fmt.Errorf("interactive_composition length %d but %d bytes present", dataLen, r.remaining())
	}
	d.StreamModel = uint8(r.bits(1))
	d.UserInterfaceModel = uint8(r.bits(1))
	r.skip(6)
	if d.StreamModel == 0 {
		r.skip(7)
		d.CompositionTimeoutPTS = int64(r.bits64(33))
		r.skip(7)
		d.SelectionTimeoutPTS = int64(r.bits64(33))
	}
	d.UserTimeoutDuration = r.bits(24)
	numPages := int(r.u8())
	for i := 0; i < numPages; i++ {
		p, err := parsePage(r)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", i, err)
		}
		d.Pages = append(d.Pages, p)
	}
	return d, r.err
}

func parseWindow(r *bitReader) Window {
	return Window{ID: r.u8(), X: int(r.u16()), Y: int(r.u16()), Width: int(r.u16()), Height: int(r.u16())}
}

func parseCompositionObject(r *bitReader) CompositionObject {
	o := CompositionObject{ObjectIDRef: r.u16(), WindowIDRef: r.u8()}
	o.Cropped = r.flag()
	o.ForcedOn = r.flag()
	r.skip(6)
	o.X = int(r.u16())
	o.Y = int(r.u16())
	if o.Cropped {
		o.CropX, o.CropY = int(r.u16()), int(r.u16())
		o.CropWidth, o.CropHeight = int(r.u16()), int(r.u16())
	}
	return o
}

func parseEffectSequence(r *bitReader) EffectSequence {
	var s EffectSequence
	nw := int(r.u8())
	for i := 0; i < nw; i++ {
		s.Windows = append(s.Windows, parseWindow(r))
	}
	ne := int(r.u8())
	for i := 0; i < ne; i++ {
		e := Effect{DurationTicks: r.bits(24), PaletteIDRef: r.u8()}
		no := int(r.u8())
		for j := 0; j < no; j++ {
			e.Objects = append(e.Objects, parseCompositionObject(r))
		}
		s.Effects = append(s.Effects, e)
	}
	return s
}

func parsePage(r *bitReader) (*Page, error) {
	p := &Page{ID: r.u8(), Version: r.u8()}
	uo := make([]byte, 8)
	r.bytes(uo)
	p.UOMask = UOMask(binary.BigEndian.Uint64(uo))
	p.InEffects = parseEffectSequence(r)
	p.OutEffects = parseEffectSequence(r)
	p.AnimationFrameRateCode = r.u8()
	p.DefaultSelectedButtonIDRef = r.u16()
	p.DefaultActivatedButtonIDRef = r.u16()
	p.PaletteIDRef = r.u8()
	nb := int(r.u8())
	for i := 0; i < nb; i++ {
		g := &ButtonOverlapGroup{DefaultValidButtonIDRef: r.u16()}
		nbtn := int(r.u8())
		for j := 0; j < nbtn; j++ {
			g.Buttons = append(g.Buttons, parseButton(r))
		}
		p.BOGs = append(p.BOGs, g)
	}
	if r.err != nil {
		return nil, r.err
	}
	return p, nil
}

func parseButtonState(r *bitReader, withRepeat bool) ButtonState {
	s := ButtonState{StartObjectIDRef: r.u16(), EndObjectIDRef: r.u16()}
	if withRepeat {
		s.Repeat = r.flag()
		r.skip(7)
	}
	return s
}

func parseButton(r *bitReader) *Button {
	b := &Button{ID: r.u16(), NumericSelectValue: r.u16()}
	b.AutoAction = r.flag()
	r.skip(7)
	b.X, b.Y = int(r.u16()), int(r.u16())
	b.Neighbours = Neighbours{Upper: r.u16(), Lower: r.u16(), Left: r.u16(), Right: r.u16()}
	b.Normal = parseButtonState(r, true)
	b.SelectedSoundIDRef = r.u8()
	b.Selected = parseButtonState(r, true)
	b.ActivatedSoundIDRef = r.u8()
	b.Activated = parseButtonState(r, false)
	n := int(r.u16())
	for i := 0; i < n; i++ {
		var c Command
		r.bytes(c[:])
		b.Commands = append(b.Commands, c)
	}
	return b
}
