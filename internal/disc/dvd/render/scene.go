package render

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"io"
	"sort"

	"github.com/braedonsaunders/ether/internal/disc"
)

// AssetStore matches disc.Disc.Asset: it registers immutable bytes under a
// session-scoped URL and returns it.
type AssetStore func(contentType string, data []byte) (string, error)

// ButtonID returns the scene button id for a 1-based DVD button number.
func ButtonID(number int) string { return fmt.Sprintf("button-%d", number) }

// atlasBuilder shelf-packs images into one PNG atlas.
type atlasBuilder struct {
	images []*image.RGBA
	rects  []Rect // atlas-space rect per image, filled by build
}

func (a *atlasBuilder) add(img *image.RGBA) int {
	a.images = append(a.images, img)
	return len(a.images) - 1
}

const atlasMaxWidth = 1024

func (a *atlasBuilder) build() ([]byte, error) {
	order := make([]int, len(a.images))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(x, y int) bool {
		return a.images[order[x]].Bounds().Dy() > a.images[order[y]].Bounds().Dy()
	})
	a.rects = make([]Rect, len(a.images))
	x, y, shelfH, width := 0, 0, 0, 0
	for _, idx := range order {
		b := a.images[idx].Bounds()
		w, h := b.Dx(), b.Dy()
		if x > 0 && x+w > atlasMaxWidth {
			y += shelfH
			x, shelfH = 0, 0
		}
		a.rects[idx] = Rect{X: x, Y: y, Width: w, Height: h}
		x += w
		if h > shelfH {
			shelfH = h
		}
		if x > width {
			width = x
		}
	}
	height := y + shelfH
	if width == 0 || height == 0 {
		return nil, fmt.Errorf("render: empty atlas")
	}
	atlas := image.NewRGBA(image.Rect(0, 0, width, height))
	for i, img := range a.images {
		r := a.rects[i]
		for yy := 0; yy < r.Height; yy++ {
			for xx := 0; xx < r.Width; xx++ {
				atlas.SetRGBA(r.X+xx, r.Y+yy, img.RGBAAt(img.Bounds().Min.X+xx, img.Bounds().Min.Y+yy))
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, atlas); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (a *atlasBuilder) sprite(idx int, atlasURL string) *disc.Sprite {
	if idx < 0 {
		return nil
	}
	return &disc.Sprite{
		Atlas:  atlasURL,
		Frames: []disc.SpriteFrame{{Rect: a.rects[idx], DurationMS: 0}},
		Loop:   false,
	}
}

func anyVisible(contrasts [4]uint8) bool {
	for _, c := range contrasts {
		if c != 0 {
			return true
		}
	}
	return false
}

// SceneInput is everything BuildScene needs for one menu page.
type SceneInput struct {
	ID          string
	Width       int    // disc coordinate space, e.g. 720
	Height      int    // 480 (NTSC) or 576 (PAL)
	Aspect      string // "4:3" or "16:9"
	Display     DisplayType
	PCI         *PCI
	SPU         *Subpicture // menu subpicture for this page; may be nil
	Palette     Palette
	Background  *disc.MenuBackground
	FocusButton int // 1-based; 0 = PCI forced select, else first button
	Assets      AssetStore
}

// BuildScene renders one DVD menu page into a disc.MenuScene: the subpicture
// becomes a background layer with button rects punched out, and each button
// gets normal/selected/activated sprites (full button-rect sized, so the
// client draws them at the button rect with no extra offset math).
func BuildScene(in SceneInput) (*disc.MenuScene, error) {
	if in.PCI == nil {
		return nil, fmt.Errorf("render: BuildScene needs a PCI")
	}
	buttons := in.PCI.Highlight.ButtonsForDisplay(in.Display)
	scene := &disc.MenuScene{
		ID:         in.ID,
		Width:      in.Width,
		Height:     in.Height,
		Aspect:     in.Aspect,
		Overlay:    false,
		Background: in.Background,
		Layers:     []disc.MenuLayer{},
		Buttons:    []disc.MenuButton{},
	}
	if scene.ID == "" {
		scene.ID = fmt.Sprintf("dvd-menu-%d-%d", in.PCI.LBN, len(buttons))
	}
	if in.SPU == nil {
		for _, b := range buttons {
			scene.Buttons = append(scene.Buttons, menuButton(b, nil, nil, nil))
		}
		scene.Focus = focusID(in, buttons)
		return scene, nil
	}
	if in.Assets == nil {
		return nil, fmt.Errorf("render: BuildScene with a subpicture needs an AssetStore")
	}
	atlas := &atlasBuilder{}

	// Layer: the subpicture in its own colours, button rects cleared so the
	// per-button sprites replace (not blend over) those pixels.
	layerIdx := -1
	if anyVisible(in.SPU.Contrast) {
		img := in.SPU.RenderRGBA(in.Palette, in.SPU.Colours, in.SPU.Contrast, in.SPU.Rect)
		for _, b := range buttons {
			clearRect(img, b.Rect(), in.SPU.Rect)
		}
		if imageHasVisible(img) {
			layerIdx = atlas.add(img)
		}
	}
	type btnSprites struct{ normal, selected, activated int }
	sprites := make([]btnSprites, len(buttons))
	for i, b := range buttons {
		sprites[i] = btnSprites{-1, -1, -1}
		r := b.Rect()
		if r.Width <= 0 || r.Height <= 0 {
			continue
		}
		if _, ok := in.SPU.OpaqueBounds(in.SPU.Contrast, r); ok {
			sprites[i].normal = atlas.add(in.SPU.RenderRGBA(in.Palette, in.SPU.Colours, in.SPU.Contrast, r))
		}
		scheme := in.PCI.Highlight.Schemes[b.SchemeIndex()]
		if _, ok := in.SPU.OpaqueBounds(scheme[0].Contrasts, r); ok {
			sprites[i].selected = atlas.add(in.SPU.RenderRGBA(in.Palette, scheme[0].Colours, scheme[0].Contrasts, r))
		}
		if _, ok := in.SPU.OpaqueBounds(scheme[1].Contrasts, r); ok {
			sprites[i].activated = atlas.add(in.SPU.RenderRGBA(in.Palette, scheme[1].Colours, scheme[1].Contrasts, r))
		}
	}
	if len(atlas.images) == 0 {
		for _, b := range buttons {
			scene.Buttons = append(scene.Buttons, menuButton(b, nil, nil, nil))
		}
		scene.Focus = focusID(in, buttons)
		return scene, nil
	}
	pngBytes, err := atlas.build()
	if err != nil {
		return nil, err
	}
	url, err := in.Assets("image/png", pngBytes)
	if err != nil {
		return nil, err
	}
	if layerIdx >= 0 {
		scene.Layers = append(scene.Layers, disc.MenuLayer{
			ID:     "subpicture",
			Rect:   in.SPU.Rect,
			Sprite: *atlas.sprite(layerIdx, url),
		})
	}
	for i, b := range buttons {
		scene.Buttons = append(scene.Buttons, menuButton(b,
			atlas.sprite(sprites[i].normal, url),
			atlas.sprite(sprites[i].selected, url),
			atlas.sprite(sprites[i].activated, url)))
	}
	scene.Focus = focusID(in, buttons)
	return scene, nil
}

func imageHasVisible(img *image.RGBA) bool {
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 0 {
			return true
		}
	}
	return false
}

func clearRect(img *image.RGBA, r, origin Rect) {
	for y := r.Y; y < r.Y+r.Height; y++ {
		for x := r.X; x < r.X+r.Width; x++ {
			lx, ly := x-origin.X, y-origin.Y
			if lx >= 0 && ly >= 0 && lx < img.Bounds().Dx() && ly < img.Bounds().Dy() {
				img.Pix[(ly*img.Stride)+lx*4+3] = 0
			}
		}
	}
}

func menuButton(b Button, normal, selected, activated *disc.Sprite) disc.MenuButton {
	neighbour := func(n int) string {
		if n <= 0 || n == b.Number {
			return ""
		}
		return ButtonID(n)
	}
	return disc.MenuButton{
		ID:        ButtonID(b.Number),
		Rect:      b.Rect(),
		Normal:    normal,
		Selected:  selected,
		Activated: activated,
		Neighbours: disc.Neighbours{
			Up: neighbour(b.Up), Down: neighbour(b.Down),
			Left: neighbour(b.Left), Right: neighbour(b.Right),
		},
		AutoActivate: b.AutoAction(),
		Number:       b.Number,
	}
}

func focusID(in SceneInput, buttons []Button) string {
	pick := in.FocusButton
	if pick <= 0 && in.PCI.Highlight.ForcedSelect >= 1 && in.PCI.Highlight.ForcedSelect <= 36 {
		pick = in.PCI.Highlight.ForcedSelect + in.PCI.Highlight.ButtonOffset
	}
	for _, b := range buttons {
		if b.Number == pick {
			return ButtonID(b.Number)
		}
	}
	if len(buttons) > 0 {
		return ButtonID(buttons[0].Number)
	}
	return ""
}

// BackgroundRange describes the menu cell's video for DM1/DM2 plumbing: byte
// and sector extents within the VOB source, duration, and whether the cell
// is a still. Sector numbers are relative to the start of the source passed
// to RenderMenuCell; the VM adds its VOB-set base from the IFO cell table.
type BackgroundRange struct {
	StartOffset     int64
	EndOffset       int64
	FirstSector     uint32
	LastSector      uint32 // inclusive
	DurationSeconds float64
	Still           bool
	Loop            bool
}

// MenuCellInput is everything RenderMenuCell needs.
type MenuCellInput struct {
	Source           io.ReaderAt
	Start, End       int64 // byte range of the menu cell in Source
	SubpictureStream int   // 0-31, or -1 to auto-pick the first stream with an SPU
	Palette          Palette
	Width, Height    int
	Aspect           string
	Display          DisplayType
	ID               string
	FocusButton      int
	Background       *disc.MenuBackground // pre-built by the caller via Disc.Playback / ExtractStill
	Assets           AssetStore
}

// RenderedMenu is the result of rendering one menu cell.
type RenderedMenu struct {
	Scene      *disc.MenuScene
	VOBUs      []VOBU
	PCI        PCI // first VOBU with a highlight, else the first VOBU
	SPU        *Subpicture
	Background BackgroundRange
}

// RenderMenuCell scans a menu cell's VOB range, picks the highlight PCI and
// the menu subpicture, and builds the scene.
func RenderMenuCell(in MenuCellInput) (*RenderedMenu, error) {
	vobus, err := ScanVOBUsInRange(in.Source, in.Start, in.End)
	if err != nil {
		return nil, err
	}
	if len(vobus) == 0 {
		return nil, fmt.Errorf("render: no VOBUs in menu cell range [%d,%d)", in.Start, in.End)
	}
	pci := vobus[0].PCI
	for _, v := range vobus {
		if v.PCI.Highlight.Present() {
			pci = v.PCI
			break
		}
	}
	stream := in.SubpictureStream
	packets, err := ExtractSubpictures(in.Source, in.Start, in.End, stream)
	if err != nil {
		return nil, err
	}
	var spu *Subpicture
	for _, pkt := range packets {
		decoded, derr := DecodeSPU(pkt.Data)
		if derr != nil {
			continue
		}
		spu = decoded
		break
	}
	bg := BackgroundRange{
		StartOffset: in.Start,
		EndOffset:   in.End,
		FirstSector: uint32(in.Start / 2048),
		Loop:        true,
	}
	if in.End > in.Start {
		bg.LastSector = uint32((in.End - 1) / 2048)
	}
	first, last := vobus[0].PCI, vobus[len(vobus)-1].PCI
	if last.VOBUEndPTM > first.VOBUStartPTM {
		bg.DurationSeconds = float64(last.VOBUEndPTM-first.VOBUStartPTM) / 90000.0
	}
	// A still cell: the VOBU still-end PTM extends past the VOBU end PTM
	// (0xffffffff is the "infinite still" marker of authored still menus).
	bg.Still = first.VOBUStillEndPTM > first.VOBUEndPTM
	if bg.Still {
		bg.Loop = false
	}
	scene, err := BuildScene(SceneInput{
		ID: in.ID, Width: in.Width, Height: in.Height, Aspect: in.Aspect,
		Display: in.Display, PCI: &pci, SPU: spu, Palette: in.Palette,
		Background: in.Background, FocusButton: in.FocusButton, Assets: in.Assets,
	})
	if err != nil {
		return nil, err
	}
	return &RenderedMenu{Scene: scene, VOBUs: vobus, PCI: pci, SPU: spu, Background: bg}, nil
}
