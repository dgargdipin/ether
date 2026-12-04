// Package render parses DVD menu VOB navigation packs (PCI/DSI), decodes
// the DVD subpicture stream, and renders per-button sprites packed into PNG
// atlases for the Vela disc-menu scene contract (see scene.go).
//
// It operates only on already-decrypted backups. There is no CSS code here.
package render

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/braedonsaunders/ether/internal/disc"
)

// DVDTime is a DVD elapsed-time value (BCD-ish fields as stored on disc).
type DVDTime struct {
	Hour, Minute, Second uint8
	// FrameU packs the frame rate code in its top two bits and the frame
	// number in the low six bits.
	FrameU uint8
}

// Frame returns the frame number within the second.
func (t DVDTime) Frame() int { return int(t.FrameU>>4&3)*10 + int(t.FrameU&15) }

// Rect is the disc.ts Rect (DM1 model type): position and size in disc
// coordinates.
type Rect = disc.Rect

// Button is one PCI highlight button (btni_t) with numbers resolved to the
// disc's 1-based global numbering (BTN_OFN applied).
type Button struct {
	Number         int // 1-based
	ColourScheme   int // btn_coln, 0..3 (0 = group default scheme 1 pre-applied by callers via SchemeIndex)
	X0, Y0, X1, Y1 int // inclusive bounds in disc coordinates
	AutoActionMode int // raw auto_action_mode
	Up             int // 1-based neighbour button numbers; 0 or == Number means no move
	Down           int
	Left           int
	Right          int
	Command        [8]byte // raw DVD VM command bytes
}

// AutoAction reports whether the button activates as soon as it is selected.
func (b Button) AutoAction() bool { return b.AutoActionMode == 1 }

// Rect returns the button bounds as a disc.ts Rect.
func (b Button) Rect() Rect {
	return Rect{X: b.X0, Y: b.Y0, Width: b.X1 - b.X0 + 1, Height: b.Y1 - b.Y0 + 1}
}

// SchemeIndex returns the 0-based index into Highlight.Schemes for this
// button. btn_coln 0 means the button has no highlight of its own in some
// authoring tools; per spec a value of 0 falls back to scheme 1.
func (b Button) SchemeIndex() int {
	if b.ColourScheme <= 0 {
		return 0
	}
	return b.ColourScheme - 1
}

// ColourScheme holds the highlight colours for one button state. Entries are
// indexed by subpicture pixel type: 0 background, 1 pattern, 2 emphasis 1,
// 3 emphasis 2. Colours are indices into the PGC CLUT; Contrasts are 0-15
// (0 transparent, 15 opaque).
type ColourScheme struct {
	Colours   [4]uint8
	Contrasts [4]uint8
}

// DisplayType identifies which TV display mode a button group targets.
type DisplayType int

const (
	Display43Only    DisplayType = 0 // source is 4:3; the only group
	DisplayWide      DisplayType = 1 // 16:9 enhanced (wide TV)
	DisplayLetterbox DisplayType = 2
	DisplayPanScan   DisplayType = 4
)

// ButtonGroup is one BTNGR: buttons for a single display mode.
type ButtonGroup struct {
	DisplayType DisplayType
	Buttons     []Button
}

// Highlight is the parsed PCI HLI.
type Highlight struct {
	Status         int    // hli_ss raw: 0 no highlight, 1 new, 2 inherited, 3 new commands only
	StartPTM       uint32 // 90 kHz
	EndPTM         uint32
	ButtonEndPTM   uint32
	ButtonOffset   int // btn_ofn raw; already applied to Button.Number and neighbours
	ButtonCount    int // btn_ns in each group
	NumSelectable  int // nsl_btn_ns raw
	ForcedSelect   int // fosl_btnn raw: 0 none, 1-36 button number, 63 special (keep current)
	ForcedActivate int // foac_btnn raw: 0 none, 1-36 button number, 63 activate ForcedSelect
	Groups         []ButtonGroup
	// Schemes[group colour scheme 0..2][state] where state 0 = selected,
	// 1 = activated.
	Schemes [3][2]ColourScheme
}

// Present reports whether this VOBU carries a usable highlight.
func (h Highlight) Present() bool { return h.Status != 0 && h.ButtonCount > 0 && len(h.Groups) > 0 }

// GroupForDisplay picks the button group for a display mode, falling back to
// the first group.
func (h Highlight) GroupForDisplay(mode DisplayType) *ButtonGroup {
	for i := range h.Groups {
		kind := h.Groups[i].DisplayType
		if kind == mode || kind&mode != 0 {
			return &h.Groups[i]
		}
	}
	if len(h.Groups) > 0 {
		return &h.Groups[0]
	}
	return nil
}

// ButtonsForDisplay returns the buttons for a display mode.
func (h Highlight) ButtonsForDisplay(mode DisplayType) []Button {
	if g := h.GroupForDisplay(mode); g != nil {
		return g.Buttons
	}
	return nil
}

// AngleAvail is one seamless/non-seamless angle address entry.
type AngleAvail struct {
	Address uint32 // relative block address of the next VOBU of that angle
	Size    uint16 // byte size of the ILVU (DSI only)
}

// PCI is the Presentation Control Information of one NAV pack.
type PCI struct {
	LBN             uint32 // logical block number of this NAV pack within the VOB
	VOBUCategory    uint16
	UserOps         uint32 // prohibited user operations bitmask
	VOBUStartPTM    uint32 // 90 kHz
	VOBUEndPTM      uint32
	VOBUStillEndPTM uint32
	Elapsed         DVDTime
	CellID          [32]byte // authoring-tool cell identifier string bytes
	Angles          [9]AngleAvail
	Highlight       Highlight
}

// ButtonAtNormalized hit-tests pointer coordinates in 0..1 of the disc frame
// against the buttons of the given display mode. It returns the 1-based
// button number, or 0 when no button is under the point.
func (p *PCI) ButtonAtNormalized(nx, ny float64, mode DisplayType, width, height int) int {
	if width <= 0 || height <= 0 {
		return 0
	}
	x := int(nx * float64(width))
	y := int(ny * float64(height))
	for _, b := range p.Highlight.ButtonsForDisplay(mode) {
		if x >= b.X0 && x <= b.X1 && y >= b.Y0 && y <= b.Y1 {
			return b.Number
		}
	}
	return 0
}

// SeamlessInfo is DSI SML_PBI.
type SeamlessInfo struct {
	Category      uint16 // raw; bit fields describe seamless/interleaved angles
	ILVUEndAddr   uint32 // end address of the interleaved unit
	ILVUStartAddr uint32 // start address of the next interleaved unit
	Size          uint16 // size of the next interleaved unit in blocks
	VideoStartPTM uint32 // first video frame PTM of this VOB
	VideoEndPTM   uint32 // last video frame PTM of this VOB
}

// SearchInfo is DSI VOBU_SRI: forward/backward scan addresses. The top bit of
// each entry marks validity/direction; use Addr to strip it.
type SearchInfo struct {
	NextVideo     uint32
	Forward       [19]uint32 // +0.5s .. +240s scan addresses
	NextVOBU      uint32
	PreviousVOBU  uint32
	Backward      [19]uint32
	PreviousVideo uint32
}

// Addr strips the flag bit from a scan address entry.
func Addr(v uint32) uint32 { return v & 0x7fffffff }

// DSI is the Data Search Information of one NAV pack.
type DSI struct {
	SCR            uint32 // system clock reference of this NAV pack
	LBN            uint32
	VOBUEndAddr    uint32 // last block of this VOBU, relative to the NAV pack
	FirstRefEnd    uint32 // end of first reference picture (I/P1), relative
	SecondRefEnd   uint32
	ThirdRefEnd    uint32
	VOBID          uint16
	CellID         uint8
	CellElapsed    DVDTime
	Seamless       SeamlessInfo
	Angles         [9]AngleAvail // seamless angle addresses (Size carries block count)
	Search         SearchInfo
	AudioSync      [8]uint16  // per-stream A/V sync offsets in blocks
	SubpictureSync [32]uint32 // per-stream: top bit = present in this VOBU, low bits = start block offset
}

// NAVPack is one parsed 2048-byte navigation pack.
type NAVPack struct {
	PCI PCI
	DSI DSI
}

func parseDVDTime(b []byte) DVDTime {
	return DVDTime{Hour: b[0], Minute: b[1], Second: b[2], FrameU: b[3]}
}

// ParsePCI parses PCI data starting at the first byte after the PCI
// substream id (979 bytes on disc).
func ParsePCI(data []byte) (PCI, error) {
	var p PCI
	const buttonTableEnd = 60 + 9*4 + 22 + 24 + 36*18
	if len(data) < buttonTableEnd {
		return p, fmt.Errorf("render: PCI too short (%d bytes)", len(data))
	}
	be := binary.BigEndian
	p.LBN = be.Uint32(data[0:])
	p.VOBUCategory = be.Uint16(data[4:])
	p.UserOps = be.Uint32(data[8:])
	p.VOBUStartPTM = be.Uint32(data[12:])
	p.VOBUEndPTM = be.Uint32(data[16:])
	p.VOBUStillEndPTM = be.Uint32(data[20:])
	p.Elapsed = parseDVDTime(data[24:])
	copy(p.CellID[:], data[28:60])
	off := 60
	for i := range p.Angles {
		p.Angles[i] = AngleAvail{Address: be.Uint32(data[off:])}
		off += 4
	}
	// HLI at 96: HL_GI (22 bytes), BTN_COLIT (24), BTNIT (36*18).
	h := &p.Highlight
	h.Status = int(be.Uint16(data[off:]) & 3)
	h.StartPTM = be.Uint32(data[off+2:])
	h.EndPTM = be.Uint32(data[off+6:])
	h.ButtonEndPTM = be.Uint32(data[off+10:])
	groups := be.Uint16(data[off+14:])
	groupCount := int(groups>>12) & 0x3
	displayTypes := [3]DisplayType{
		DisplayType(int(groups>>8) & 0x7),
		DisplayType(int(groups>>4) & 0x7),
		DisplayType(int(groups) & 0x7),
	}
	h.ButtonOffset = int(data[off+16])
	h.ButtonCount = int(data[off+17]) & 0x3f
	h.NumSelectable = int(data[off+18]) & 0x3f
	// data[off+19] is reserved.
	h.ForcedSelect = int(data[off+20]) & 0x3f
	h.ForcedActivate = int(data[off+21]) & 0x3f
	off += 22
	for g := 0; g < 3; g++ {
		for s := 0; s < 2; s++ {
			v := be.Uint32(data[off:])
			off += 4
			// Nibbles MSB->LSB: e2,e1,p,bg colours then e2,e1,p,bg contrasts.
			h.Schemes[g][s] = ColourScheme{
				Colours:   [4]uint8{uint8(v >> 16 & 0xf), uint8(v >> 20 & 0xf), uint8(v >> 24 & 0xf), uint8(v >> 28 & 0xf)},
				Contrasts: [4]uint8{uint8(v & 0xf), uint8(v >> 4 & 0xf), uint8(v >> 8 & 0xf), uint8(v >> 12 & 0xf)},
			}
		}
	}
	// Each display group has a fixed share of the 36 slots, including
	// its unused buttons.
	btnBase := off
	rawButton := func(idx, number int) Button {
		b := data[btnBase+idx*18:]
		v1 := uint64(b[0])<<40 | uint64(b[1])<<32 | uint64(b[2])<<24 | uint64(b[3])<<16 | uint64(b[4])<<8 | uint64(b[5])
		v2 := be.Uint32(b[6:])
		adj := func(n int) int {
			if n == 0 {
				return 0
			}
			return n + h.ButtonOffset
		}
		btn := Button{
			Number:         number + h.ButtonOffset,
			ColourScheme:   int(v1 >> 46 & 0x3),
			X0:             int(v1 >> 36 & 0x3ff),
			X1:             int(v1 >> 24 & 0x3ff),
			AutoActionMode: int(v1 >> 22 & 0x3),
			Y0:             int(v1 >> 12 & 0x3ff),
			Y1:             int(v1 & 0x3ff),
			Up:             adj(int(v2 >> 24 & 0x3f)),
			Down:           adj(int(v2 >> 16 & 0x3f)),
			Left:           adj(int(v2 >> 8 & 0x3f)),
			Right:          adj(int(v2 & 0x3f)),
		}
		copy(btn.Command[:], b[10:18])
		return btn
	}
	if groupCount > 0 && h.ButtonCount > 0 && groupCount*h.ButtonCount <= 36 {
		for g := 0; g < groupCount; g++ {
			grp := ButtonGroup{DisplayType: displayTypes[g]}
			for i := 0; i < h.ButtonCount; i++ {
				grp.Buttons = append(grp.Buttons, rawButton(g*(36/groupCount)+i, i+1))
			}
			h.Groups = append(h.Groups, grp)
		}
	}
	return p, nil
}

// ParseDSI parses DSI data starting at the first byte after the DSI
// substream id (1017 bytes on disc).
func ParseDSI(data []byte) (DSI, error) {
	var d DSI
	const syncEnd = 32 + 20 + 8*16 + 9*6 + 42*4 + 8*2 + 32*4
	if len(data) < syncEnd {
		return d, fmt.Errorf("render: DSI too short (%d bytes)", len(data))
	}
	be := binary.BigEndian
	d.SCR = be.Uint32(data[0:])
	d.LBN = be.Uint32(data[4:])
	d.VOBUEndAddr = be.Uint32(data[8:])
	d.FirstRefEnd = be.Uint32(data[12:])
	d.SecondRefEnd = be.Uint32(data[16:])
	d.ThirdRefEnd = be.Uint32(data[20:])
	d.VOBID = be.Uint16(data[24:])
	d.CellID = data[27]
	d.CellElapsed = parseDVDTime(data[28:])
	off := 32
	d.Seamless = SeamlessInfo{
		Category:      be.Uint16(data[off:]),
		ILVUEndAddr:   be.Uint32(data[off+2:]),
		ILVUStartAddr: be.Uint32(data[off+6:]),
		Size:          be.Uint16(data[off+10:]),
		VideoStartPTM: be.Uint32(data[off+12:]),
		VideoEndPTM:   be.Uint32(data[off+16:]),
	}
	// The DSI seamless block includes timing and gap data for eight audio streams.
	off += 20 + 8*16
	for i := range d.Angles {
		d.Angles[i] = AngleAvail{Address: be.Uint32(data[off:]), Size: be.Uint16(data[off+4:])}
		off += 6
	}
	d.Search.NextVideo = be.Uint32(data[off:])
	off += 4
	for i := range d.Search.Forward {
		d.Search.Forward[i] = be.Uint32(data[off:])
		off += 4
	}
	d.Search.NextVOBU = be.Uint32(data[off:])
	d.Search.PreviousVOBU = be.Uint32(data[off+4:])
	off += 8
	for i := range d.Search.Backward {
		d.Search.Backward[i] = be.Uint32(data[off:])
		off += 4
	}
	d.Search.PreviousVideo = be.Uint32(data[off:])
	off += 4
	for i := range d.AudioSync {
		d.AudioSync[i] = be.Uint16(data[off:])
		off += 2
	}
	for i := range d.SubpictureSync {
		d.SubpictureSync[i] = be.Uint32(data[off:])
		off += 4
	}
	return d, nil
}

var errNotNAV = errors.New("render: not a NAV pack")

// ParseNAVPack parses one 2048-byte MPEG-PS sector. It locates the PCI and
// DSI PES packets (private stream 2, substreams 0x00 and 0x01) wherever they
// sit after the pack/system headers rather than assuming fixed offsets.
func ParseNAVPack(sector []byte) (*NAVPack, error) {
	if len(sector) < 2048 {
		return nil, errNotNAV
	}
	var pciData, dsiData []byte
	for i := 0; i+6 <= len(sector); i++ {
		if sector[i] != 0x00 || sector[i+1] != 0x00 || sector[i+2] != 0x01 || sector[i+3] != 0xbf {
			continue
		}
		length := int(binary.BigEndian.Uint16(sector[i+4:]))
		if length < 1 || i+6+length > len(sector) {
			continue
		}
		payload := sector[i+6 : i+6+length]
		switch payload[0] {
		case 0x00:
			pciData = payload[1:]
		case 0x01:
			dsiData = payload[1:]
		}
		i += 5 + length
	}
	if pciData == nil || dsiData == nil {
		return nil, errNotNAV
	}
	pci, err := ParsePCI(pciData)
	if err != nil {
		return nil, err
	}
	dsi, err := ParseDSI(dsiData)
	if err != nil {
		return nil, err
	}
	return &NAVPack{PCI: pci, DSI: dsi}, nil
}

// IsNAVPack reports whether a 2048-byte sector is a NAV pack (cheap check:
// pack start code plus a PCI PES start code).
func IsNAVPack(sector []byte) bool {
	if len(sector) < 2048 || sector[0] != 0 || sector[1] != 0 || sector[2] != 1 || sector[3] != 0xba {
		return false
	}
	_, err := ParseNAVPack(sector)
	return err == nil
}

// VOBU is one video object unit located during a VOB scan.
type VOBU struct {
	Offset int64 // byte offset of the NAV pack within the source
	LBN    uint32
	PCI    PCI
	DSI    DSI
}

// EndOffset returns the byte offset just past this VOBU's last block.
func (v VOBU) EndOffset() int64 { return v.Offset + (int64(v.DSI.VOBUEndAddr)+1)*2048 }

// ScanVOBUs walks a VOB (2048-byte sectors) and returns every VOBU in order.
// It steps by DSI VOBUEndAddr when sane and falls back to a sector-by-sector
// search, so a single corrupt NAV pack does not lose the rest of the VOB.
func ScanVOBUs(r io.ReaderAt, size int64) ([]VOBU, error) {
	var vobus []VOBU
	sector := make([]byte, 2048)
	for off := int64(0); off+2048 <= size; {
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
		if step <= 0 || off+step > size {
			step = 2048
		}
		off += step
	}
	return vobus, nil
}
