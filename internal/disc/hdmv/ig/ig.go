// Package ig parses and renders Blu-ray HDMV Interactive Graphics (IG)
// streams: ICS (interactive composition), PDS (palettes) and ODS (RLE
// objects), plus the sound.bdmv button-sound database.
//
// Formats follow the Blu-ray PG/IG segment layout as implemented by
// libbluray (LGPL-2.1+), used here only as a format reference; this is an
// independent pure-Go implementation. Only already-decrypted sources are
// read; there is no decryption code.
package ig

// Command is one raw 12-byte HDMV navigation command. Decoding/execution is
// the HDMV VM's job (internal/disc/hdmv); keeping commands raw avoids an
// import cycle.
type Command [12]byte

// Segment types in an IG/PG PES payload.
const (
	SegPalette  = 0x14 // PDS
	SegObject   = 0x15 // ODS
	SegPCS      = 0x16 // presentation composition (PG only, skipped)
	SegWindow   = 0x17 // WDS (PG only, skipped)
	SegICS      = 0x18 // interactive composition
	SegEnd      = 0x80
	NoObjectRef = 0xFFFF
	NoSoundRef  = 0xFF
	NoButtonRef = 0xFFFF
)

// UO mask bit indexes (MSB-first over the 8-byte table).
const (
	UOMenuCall = iota
	UOTitleSearch
	UOChapterSearch
	UOTimeSearch
	UOSkipToNextPoint
	UOSkipBackToPrevPoint
	UOPlayFirstPlay
	UOStop
	UOPauseOn
	UOPauseOff
	UOStillOff
	UOForwardPlay
	UOBackwardPlay
	UOResume
	UOMoveUpSelectedButton
	UOMoveDownSelectedButton
	UOMoveLeftSelectedButton
	UOMoveRightSelectedButton
	UOSelectButton
	UOActivateButton
	UOSelectAndActivate
	UOPrimaryAudioChange
	_ // reserved
	UOAngleChange
	UOPopupOn
	UOPopupOff
	UOPGTextSTEnableDisable
	UOPGTextSTChange
	UOSecondaryVideoEnableDisable
	UOSecondaryVideoChange
	UOSecondaryAudioEnableDisable
	UOSecondaryAudioChange
	_ // reserved
	UOPiPPGTextSTChange
)

// UOMask is the raw 64-bit prohibited-user-operation table. Bit i (counting
// from the most-significant bit of the on-disc table) set means prohibited.
// Use Prohibits(index).
type UOMask uint64

func (m UOMask) Prohibits(index int) bool {
	if index < 0 || index >= 64 {
		return false
	}
	return uint64(m)>>(63-index)&1 != 0
}

// PaletteEntry is one YCrCb + alpha (T) entry.
type PaletteEntry struct{ Y, Cr, Cb, Alpha uint8 }

type Palette struct {
	ID      uint8
	Version uint8
	Entries [256]PaletteEntry
	Defined [256]bool
}

// Object is one decoded ODS. RLE is the raw run-length data; Pixels is the
// decoded palette-index bitmap (Width*Height), filled lazily by Decode.
type Object struct {
	ID      uint16
	Version uint8
	Width   int
	Height  int
	RLE     []byte
	Pixels  []uint8
}

// Window is an effect window rectangle.
type Window struct {
	ID                  uint8
	X, Y, Width, Height int
}

// CompositionObject places an object inside a window, optionally cropped.
type CompositionObject struct {
	ObjectIDRef                         uint16
	WindowIDRef                         uint8
	ForcedOn                            bool
	X, Y                                int
	Cropped                             bool
	CropX, CropY, CropWidth, CropHeight int
}

// Effect is one frame of an in/out effect sequence. Duration is in 90 kHz ticks.
type Effect struct {
	DurationTicks uint32
	PaletteIDRef  uint8
	Objects       []CompositionObject
}

type EffectSequence struct {
	Windows []Window
	Effects []Effect
}

func (s EffectSequence) Window(id uint8) (Window, bool) {
	for _, w := range s.Windows {
		if w.ID == id {
			return w, true
		}
	}
	return Window{}, false
}

// ButtonState is the animated object range for one button state.
// StartObjectIDRef == NoObjectRef (or Start > End) means no graphics.
type ButtonState struct {
	StartObjectIDRef uint16
	EndObjectIDRef   uint16
	Repeat           bool
}

type Neighbours struct{ Upper, Lower, Left, Right uint16 }

type Button struct {
	ID                  uint16
	NumericSelectValue  uint16 // 0xFFFF = none
	AutoAction          bool
	X, Y                int
	Neighbours          Neighbours
	Normal              ButtonState
	SelectedSoundIDRef  uint8 // 0xFF = none
	Selected            ButtonState
	ActivatedSoundIDRef uint8 // 0xFF = none
	Activated           ButtonState
	Commands            []Command
}

// ButtonOverlapGroup (BOG): only one button of the group is visible at a
// time; the HDMV VM's EnableButton command changes which.
type ButtonOverlapGroup struct {
	// DefaultValidButtonIDRef is the button visible when the page appears;
	// 0xFFFF means the group has no visible button initially.
	DefaultValidButtonIDRef uint16
	Buttons                 []*Button
}

// DefaultButtonIDRef is an alias accessor for DefaultValidButtonIDRef.
func (g *ButtonOverlapGroup) DefaultButtonIDRef() uint16 { return g.DefaultValidButtonIDRef }

func (g *ButtonOverlapGroup) Button(id uint16) *Button {
	for _, b := range g.Buttons {
		if b.ID == id {
			return b
		}
	}
	return nil
}

type Page struct {
	ID                          uint8
	Version                     uint8
	UOMask                      UOMask
	InEffects, OutEffects       EffectSequence
	AnimationFrameRateCode      uint8
	DefaultSelectedButtonIDRef  uint16 // 0 = use previously selected, 0xFFFF = none
	DefaultActivatedButtonIDRef uint16
	PaletteIDRef                uint8
	BOGs                        []*ButtonOverlapGroup
}

func (p *Page) Button(id uint16) *Button {
	for _, g := range p.BOGs {
		if b := g.Button(id); b != nil {
			return b
		}
	}
	return nil
}

func (p *Page) AllButtons() []*Button {
	var out []*Button
	for _, g := range p.BOGs {
		out = append(out, g.Buttons...)
	}
	return out
}

// UI models from interactive_composition.
const (
	UIModelAlwaysOn = 0
	UIModelPopup    = 1
)

// DisplaySet is one complete IG display set (segments terminated by END, or
// flushed at an epoch boundary): one ICS plus the palettes/objects that
// accompany it, merged over the epoch per composition state.
type DisplaySet struct {
	PTS, DTS int64 // 90 kHz, from the PES carrying the ICS; -1 if unknown

	Width, Height     int // video descriptor, e.g. 1920x1080
	FrameRateCode     uint8
	CompositionNumber uint16
	CompositionState  uint8 // 0 normal, 1 acquisition point, 2 epoch start

	// Interactive composition:
	StreamModel           uint8 // 0 = muxed, 1 = out-of-mux/subpath
	UserInterfaceModel    uint8 // UIModelAlwaysOn | UIModelPopup
	CompositionTimeoutPTS int64 // 33-bit, muxed streams only
	SelectionTimeoutPTS   int64
	UserTimeoutDuration   uint32 // 90 kHz ticks? (authored value, raw)
	Pages                 []*Page

	Palettes map[uint8]*Palette
	Objects  map[uint16]*Object
}

// Popup reports the ICS user_interface_model popup bit.
func (d *DisplaySet) Popup() bool { return d.UserInterfaceModel == UIModelPopup }

func (d *DisplaySet) Page(id uint8) *Page {
	for _, p := range d.Pages {
		if p.ID == id {
			return p
		}
	}
	return nil
}

// PaletteFor returns the palette a page references, falling back to any.
func (d *DisplaySet) PaletteFor(p *Page) *Palette {
	if pal, ok := d.Palettes[p.PaletteIDRef]; ok {
		return pal
	}
	for _, pal := range d.Palettes {
		return pal
	}
	return nil
}

// Stream is a demuxed IG elementary stream: all display sets in order.
type Stream struct {
	PID         uint16
	DisplaySets []*DisplaySet
}

// FrameRateFPS maps a video_descriptor frame_rate code to frames/second.
func FrameRateFPS(code uint8) float64 {
	switch code {
	case 1:
		return 24000.0 / 1001
	case 2:
		return 24
	case 3:
		return 25
	case 4:
		return 30000.0 / 1001
	case 5:
		return 50
	case 6:
		return 60000.0 / 1001
	case 7:
		return 60
	}
	return 25
}

// AnimationFrameDurationMS is how long one button-animation object shows:
// (animation_frame_rate_code+1) video frames.
func (d *DisplaySet) AnimationFrameDurationMS(p *Page) int {
	ms := float64(p.AnimationFrameRateCode+1) * 1000 / FrameRateFPS(d.FrameRateCode)
	if ms < 1 {
		ms = 1
	}
	return int(ms + 0.5)
}
