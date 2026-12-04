package dvd

import (
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

func isMissing(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// table selects a DVD table whose size is encoded as its inclusive last byte.
func table(b []byte, start uint64, endField, header int) ([]byte, error) {
	if start > uint64(len(b)) || uint64(len(b))-start < uint64(header) {
		return nil, fmt.Errorf("dvd: table header outside IFO at %#x", start)
	}
	b = b[start:]
	n := uint64(be.Uint32(b[endField:])) + 1
	if n < uint64(header) || n > uint64(len(b)) {
		return nil, fmt.Errorf("dvd: invalid table length %d at %#x", n, start)
	}
	return b[:n], nil
}

func sectorTable(b []byte, ptr, endField, header int) ([]byte, error) {
	sector := be.Uint32(b[ptr:])
	if sector == 0 {
		return nil, nil
	}
	t, err := table(b, uint64(sector)*SectorSize, endField, header)
	if err != nil {
		return nil, fmt.Errorf("sector pointer %#x: %w", ptr, err)
	}
	return t, nil
}

func rows(b []byte, start, count, width int) ([]byte, error) {
	if start > len(b) || count > (len(b)-start)/width {
		return nil, fmt.Errorf("dvd: truncated table at %#x (%d entries of %d bytes)", start, count, width)
	}
	return b[start : start+count*width], nil
}

func attributes(b []byte, maxAudio, maxSub int) (StreamAttributes, error) {
	var a StreamAttributes
	if len(b) < 0x56 {
		return a, fmt.Errorf("dvd: truncated stream attributes")
	}
	copy(a.Video[:], b)
	na, ns := int(be.Uint16(b[2:])), int(be.Uint16(b[0x54:]))
	if na > maxAudio || ns > maxSub || 0x56+ns*6 > len(b) {
		return a, fmt.Errorf("dvd: invalid stream counts %d/%d", na, ns)
	}
	for i := range na {
		a.Audio = append(a.Audio, [8]byte(b[4+i*8:]))
	}
	for i := range ns {
		a.Subpicture = append(a.Subpicture, [6]byte(b[0x56+i*6:]))
	}
	return a, nil
}

func ParseVMGI(b []byte) (*Disc, error) {
	if len(b) < 0x15c || len(b) > maxIFO || string(b[:12]) != "DVDVIDEO-VMG" {
		return nil, fmt.Errorf("dvd: invalid VMGI header")
	}
	n := int(be.Uint16(b[0x3e:]))
	if n > 99 {
		return nil, fmt.Errorf("dvd: invalid title set count %d", n)
	}
	d := &Disc{Version: b[0x21], RegionProhibited: b[0x23], TitleSets: make(map[int]*TitleSet),
		ProviderID: strings.TrimRight(string(b[0x40:0x60]), "\x00 ")}
	var err error
	if off := uint64(be.Uint32(b[0x84:])); off != 0 {
		end := uint64(be.Uint32(b[0x80:])) + 1
		if off < 0x15c || off >= end || end > uint64(len(b)) {
			return nil, fmt.Errorf("dvd: invalid first-play range")
		}
		if d.FirstPlay, err = parsePGC(b[off:end]); err != nil {
			return nil, fmt.Errorf("first play: %w", err)
		}
	}
	t, err := sectorTable(b, 0xc4, 4, 8)
	if err != nil {
		return nil, err
	}
	if t != nil {
		count := int(be.Uint16(t))
		if count > 99 {
			return nil, fmt.Errorf("dvd: invalid title count %d", count)
		}
		r, err := rows(t, 8, count, 12)
		if err != nil {
			return nil, err
		}
		for len(r) > 0 {
			vts, number := int(r[6]), int(r[7])
			if vts == 0 || vts > n || number == 0 || number > 99 {
				return nil, fmt.Errorf("dvd: invalid title reference %d/%d", vts, number)
			}
			d.Titles = append(d.Titles, Title{r[0], r[1], be.Uint16(r[2:]), be.Uint16(r[4:]), vts, number, be.Uint32(r[8:])})
			r = r[12:]
		}
	}
	d.Menu, err = parseDomain(b, 0x100, 0xc0, 0xc8, 0xd8, 0xdc, false)
	if err != nil {
		return nil, err
	}
	t, err = sectorTable(b, 0xd0, 4, 8)
	if err != nil {
		return nil, err
	}
	if t != nil {
		count := int(be.Uint16(t))
		if count > 99 {
			return nil, fmt.Errorf("dvd: invalid VTS_ATRT count %d", count)
		}
		list, err := offsetSections(t, count, 4, 0)
		if err != nil {
			return nil, err
		}
		for _, section := range list {
			section, err = table(section, 0, 0, 8)
			if err != nil {
				return nil, err
			}
			a := TitleSetAttributes{Category: be.Uint32(section[4:])}
			a.Menu, err = attributes(section[8:], 1, 1)
			if err != nil {
				return nil, err
			}
			if len(section) < 0x108 {
				return nil, fmt.Errorf("dvd: truncated VTS_ATRT title attributes")
			}
			a.Title, err = attributes(section[0x108:], 8, 32)
			if err != nil {
				return nil, err
			}
			d.Attributes = append(d.Attributes, a)
		}
	}
	return d, nil
}

func ParseVTSI(b []byte) (*TitleSet, error) {
	if len(b) < 0x256 || len(b) > maxIFO || string(b[:12]) != "DVDVIDEO-VTS" {
		return nil, fmt.Errorf("dvd: invalid VTSI header")
	}
	v := &TitleSet{Version: b[0x21], Category: be.Uint32(b[0x22:])}
	var err error
	if v.Menu, err = parseDomain(b, 0x100, 0xc0, 0xd0, 0xd8, 0xdc, false); err != nil {
		return nil, err
	}
	if v.Title, err = parseDomain(b, 0x200, 0xc4, 0, 0xe0, 0xe4, true); err != nil {
		return nil, err
	}
	t, err := sectorTable(b, 0xcc, 4, 8)
	if err != nil {
		return nil, err
	}
	if t != nil {
		v.Chains, err = parseChains(t)
		if err != nil {
			return nil, err
		}
	}
	t, err = sectorTable(b, 0xc8, 4, 8)
	if err != nil {
		return nil, err
	}
	if t != nil {
		count := int(be.Uint16(t))
		if count > 99 {
			return nil, fmt.Errorf("dvd: invalid PTT title count %d", count)
		}
		list, err := offsetSections(t, count, 4, 0)
		if err != nil {
			return nil, err
		}
		for _, section := range list {
			if len(section)%4 != 0 || len(section)/4 > 1023 {
				return nil, fmt.Errorf("dvd: invalid part table length %d", len(section))
			}
			parts := make([]Part, 0, len(section)/4)
			for len(section) > 0 {
				parts = append(parts, Part{int(be.Uint16(section)), int(be.Uint16(section[2:]))})
				section = section[4:]
			}
			v.Parts = append(v.Parts, parts)
		}
	}
	return v, nil
}

// offsetSections bounds each child by the next distinct offset rather than
// letting a malformed child consume bytes from its neighbour.
func offsetSections(b []byte, count, stride, field int) ([][]byte, error) {
	records, err := rows(b, 8, count, stride)
	if err != nil {
		return nil, err
	}
	offsets := make([]int, count)
	for i := range offsets {
		x := uint64(be.Uint32(records[i*stride+field:]))
		if x < uint64(8+len(records)) || x > uint64(len(b)) {
			return nil, fmt.Errorf("dvd: bad child table offset %#x", x)
		}
		offsets[i] = int(x)
	}
	sorted := append([]int(nil), offsets...)
	sort.Ints(sorted)
	result := make([][]byte, count)
	for i, x := range offsets {
		n := sort.Search(len(sorted), func(j int) bool { return sorted[j] > x })
		end := len(b)
		if n < len(sorted) {
			end = sorted[n]
		}
		result[i] = b[x:end]
	}
	return result, nil
}

func parseDomain(b []byte, attrs, vob, menus, cells, vobus int, title bool) (DomainInfo, error) {
	d := DomainInfo{VOBStartSector: be.Uint32(b[vob:])}
	na, ns := 1, 1
	if title {
		na, ns = 8, 32
	}
	var err error
	d.Streams, err = attributes(b[attrs:], na, ns)
	if err != nil {
		return d, err
	}
	if menus != 0 {
		t, err := sectorTable(b, menus, 4, 8)
		if err != nil {
			return d, err
		}
		if t != nil {
			sections, err := offsetSections(t, int(be.Uint16(t)), 8, 4)
			if err != nil {
				return d, err
			}
			languages := make(map[*byte][]*PGC)
			for i, s := range sections {
				if len(s) == 0 {
					return d, fmt.Errorf("dvd: empty language unit")
				}
				key := &s[0]
				chains, cached := languages[key]
				if !cached {
					s, err = table(s, 0, 4, 8)
					if err != nil {
						return d, err
					}
					chains, err = parseChains(s)
					if err != nil {
						return d, err
					}
					languages[key] = chains
				}
				rec := t[8+8*i:]
				d.Languages = append(d.Languages, LanguageUnit{be.Uint16(rec), rec[3], chains})
			}
		}
	}
	t, err := sectorTable(b, cells, 4, 8)
	if err != nil {
		return d, err
	}
	if t != nil {
		if (len(t)-8)%12 != 0 {
			return d, fmt.Errorf("dvd: truncated cell address entry")
		}
		for r := t[8:]; len(r) > 0; r = r[12:] {
			d.Cells = append(d.Cells, CellAddress{be.Uint16(r), r[2], be.Uint32(r[4:]), be.Uint32(r[8:])})
		}
	}
	t, err = sectorTable(b, vobus, 0, 4)
	if err != nil {
		return d, err
	}
	if t != nil {
		if (len(t)-4)%4 != 0 {
			return d, fmt.Errorf("dvd: truncated VOBU address entry")
		}
		for r := t[4:]; len(r) > 0; r = r[4:] {
			d.VOBUs = append(d.VOBUs, be.Uint32(r))
		}
	}
	return d, nil
}

func parseChains(t []byte) ([]*PGC, error) {
	sections, err := offsetSections(t, int(be.Uint16(t)), 8, 4)
	if err != nil {
		return nil, err
	}
	out := make([]*PGC, 0, len(sections))
	parsed := make(map[*byte]*PGC)
	for i, s := range sections {
		if len(s) == 0 {
			return nil, fmt.Errorf("dvd: empty PGC")
		}
		p := parsed[&s[0]]
		if p == nil {
			p, err = parsePGC(s)
			if err != nil {
				return nil, fmt.Errorf("PGC %d: %w", i+1, err)
			}
			parsed[&s[0]] = p
		}
		rec := t[8+i*8:]
		// Search pointers may share the same PGC table while specifying
		// different entry IDs and parental masks.
		chain := *p
		chain.EntryID, chain.BlockFlags, chain.ParentalMask = rec[0], rec[1], be.Uint16(rec[2:])
		out = append(out, &chain)
	}
	return out, nil
}

func parsePGC(b []byte) (*PGC, error) {
	const header = 0xec
	if len(b) < header {
		return nil, fmt.Errorf("dvd: truncated PGC header")
	}
	p := &PGC{
		Duration: dvdTime(b[4:]), UserOps: be.Uint32(b[8:]),
		Next: int(be.Uint16(b[0x9c:])), Previous: int(be.Uint16(b[0x9e:])), GoUp: int(be.Uint16(b[0xa0:])),
		Still: b[0xa2], PlaybackMode: b[0xa3],
	}
	for i := range p.Audio {
		p.Audio[i] = be.Uint16(b[12+i*2:])
	}
	for i := range p.Subpicture {
		p.Subpicture[i] = be.Uint32(b[28+i*4:])
	}
	for i := range p.Palette {
		p.Palette[i] = be.Uint32(b[0xa4+i*4:])
	}
	offsets := [4]int{}
	for i := range offsets {
		offsets[i] = int(be.Uint16(b[0xe4+i*2:]))
		if offsets[i] != 0 && (offsets[i] < header || offsets[i] >= len(b)) {
			return nil, fmt.Errorf("dvd: invalid PGC child offset")
		}
	}
	section := func(slot, count, width int) ([]byte, error) {
		if count == 0 {
			return nil, nil
		}
		start := offsets[slot]
		if start == 0 {
			return nil, fmt.Errorf("dvd: missing PGC child table %d", slot)
		}
		end := len(b)
		for i, offset := range offsets {
			if i == slot || offset == 0 {
				continue
			}
			if offset == start {
				return nil, fmt.Errorf("dvd: overlapping PGC child tables")
			}
			if offset > start && offset < end {
				end = offset
			}
		}
		return rows(b[:end], start, count, width)
	}
	if offsets[0] != 0 {
		h, err := section(0, 1, 8)
		if err != nil {
			return nil, err
		}
		pre, post, cell := int(be.Uint16(h)), int(be.Uint16(h[2:])), int(be.Uint16(h[4:]))
		if pre+post+cell > 128 {
			return nil, fmt.Errorf("dvd: too many PGC commands")
		}
		c, err := section(0, 1+pre+post+cell, 8)
		if err != nil {
			return nil, err
		}
		cmds := make([]Command, 0, pre+post+cell)
		for r := c[8:]; len(r) > 0; r = r[8:] {
			cmds = append(cmds, Command(r))
		}
		p.Pre, p.Post, p.CellCommands = cmds[:pre:pre], cmds[pre:pre+post:pre+post], cmds[pre+post:]
	}
	programs, err := section(1, int(b[2]), 1)
	if err != nil {
		return nil, err
	}
	for i, n := range programs {
		if n == 0 || n > b[3] || (i > 0 && n <= programs[i-1]) {
			return nil, fmt.Errorf("dvd: invalid program map")
		}
	}
	p.Programs = append([]byte(nil), programs...)
	play, err := section(2, int(b[3]), 24)
	if err != nil {
		return nil, err
	}
	pos, err := section(3, int(b[3]), 4)
	if err != nil {
		return nil, err
	}
	for len(play) > 0 {
		c := Cell{
			CellAddress: CellAddress{be.Uint16(pos), pos[3], be.Uint32(play[8:]), be.Uint32(play[20:])},
			Category:    be.Uint16(play), Still: play[2], Command: play[3], Duration: dvdTime(play[4:]),
			FirstInterleaveEnd: be.Uint32(play[12:]), LastVOBUStart: be.Uint32(play[16:]),
		}
		if c.LastSector < c.FirstSector || int(c.Command) > len(p.CellCommands) {
			return nil, fmt.Errorf("dvd: invalid cell playback entry")
		}
		p.Cells = append(p.Cells, c)
		play, pos = play[24:], pos[4:]
	}
	return p, nil
}
