package ig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/disc"
)

// AssetFunc registers immutable bytes and returns a URL — disc.Disc.Asset
// matches it directly.
type AssetFunc func(contentType string, data []byte) (string, error)

type RenderOptions struct {
	// EnabledButton picks the visible button per BOG index; missing entries
	// use the BOG's DefaultValidButtonIDRef. 0xFFFF hides the group.
	EnabledButton map[int]uint16
	// FocusButtonID overrides the page's default-selected button (0 = auto).
	FocusButtonID uint16
	Sounds        *SoundData
	Assets        AssetFunc // optional; without it, URLs are "atlasN.png"/"soundN.wav"
	SceneID       string    // optional override
}

type RenderedPage struct {
	Scene   disc.MenuScene
	Page    *Page
	Enabled map[int]uint16 // BOG index -> visible button ID (0xFFFF = none)
	Atlases [][]byte       // PNG bytes, parallel to atlas numbering in sprites
	WAVs    map[string][]byte
}

// ButtonIDString / ParseButtonIDString: the wire id of a button ("b12").
func ButtonIDString(id uint16) string { return "b" + strconv.Itoa(int(id)) }
func ParseButtonIDString(s string) (uint16, error) {
	v, err := strconv.Atoi(strings.TrimPrefix(s, "b"))
	if err != nil || v < 0 || v > 0xFFFF {
		return 0, fmt.Errorf("ig: bad button id %q", s)
	}
	return uint16(v), nil
}

type atlasBuilder struct {
	placements []placedImage
}
type placedImage struct {
	img *image.NRGBA
}

func (a *atlasBuilder) add(img *image.NRGBA) int {
	a.placements = append(a.placements, placedImage{img: img})
	return len(a.placements) - 1
}

func (a *atlasBuilder) build() ([]byte, []image.Rectangle, error) {
	const maxW, pad = 2048, 2
	x, y, rowH, totalW := 0, 0, 0, 0
	rects := make([]image.Rectangle, len(a.placements))
	for i, p := range a.placements {
		w, h := p.img.Bounds().Dx(), p.img.Bounds().Dy()
		if w > maxW {
			x, rowH = 0, 0
			y += rowH
		}
		if x+w > maxW && x > 0 {
			x = 0
			y += rowH + pad
			rowH = 0
		}
		rects[i] = image.Rect(x, y, x+w, y+h)
		x += w + pad
		if h > rowH {
			rowH = h
		}
		if x-pad > totalW {
			totalW = x - pad
		}
	}
	totalH := y + rowH
	if totalW == 0 || totalH == 0 {
		totalW, totalH = 1, 1
	}
	out := image.NewNRGBA(image.Rect(0, 0, totalW, totalH))
	for i, p := range a.placements {
		draw.Draw(out, rects[i], p.img, p.img.Bounds().Min, draw.Src)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, out); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), rects, nil
}

// RenderPage renders one page of ds into a contract MenuScene (disc.MenuScene
// from DM1) plus the atlas PNG / sound WAV bytes behind it.
// Final signature: RenderPage(ds *DisplaySet, pageID uint8, opts RenderOptions) (*RenderedPage, error)
func RenderPage(ds *DisplaySet, pageID uint8, opts RenderOptions) (*RenderedPage, error) {
	page := ds.Page(pageID)
	if page == nil {
		return nil, fmt.Errorf("ig: no page %d in display set", pageID)
	}
	pal := ds.PaletteFor(page)
	atlas := &atlasBuilder{}
	var pendings []*pendingSprite
	var fixups []fixup
	mkSprite := func(objs []*Object, crop image.Rectangle, durationMS int, loop bool) *pendingSprite {
		ps := &pendingSprite{loop: loop}
		for _, o := range objs {
			img, err := o.RenderImage(pal, crop)
			if err != nil {
				continue
			}
			ps.frames = append(ps.frames, atlas.add(img))
			ps.durations = append(ps.durations, durationMS)
		}
		if len(ps.frames) == 0 {
			return nil
		}
		pendings = append(pendings, ps)
		return ps
	}
	stateObjs := func(s ButtonState) []*Object {
		if s.StartObjectIDRef == NoObjectRef || s.EndObjectIDRef == NoObjectRef || s.StartObjectIDRef > s.EndObjectIDRef {
			return nil
		}
		var out []*Object
		for id := int(s.StartObjectIDRef); id <= int(s.EndObjectIDRef) && len(out) < 512; id++ {
			if o, ok := ds.Objects[uint16(id)]; ok {
				out = append(out, o)
			}
		}
		return out
	}

	scene := disc.MenuScene{
		ID:      opts.SceneID,
		Width:   ds.Width,
		Height:  ds.Height,
		Aspect:  "16:9",
		Overlay: ds.Popup(),
		Layers:  []disc.MenuLayer{},
		Buttons: []disc.MenuButton{},
	}
	if scene.ID == "" {
		scene.ID = fmt.Sprintf("ig-%d-page-%d", ds.CompositionNumber, page.ID)
	}
	if scene.Width == 0 {
		scene.Width, scene.Height = 1920, 1080
	}
	// Layers: in-effect composition objects (non-button graphics). Objects
	// appearing in successive effects become animation frames; the last
	// frame is the resting page graphic.
	{
		type key struct {
			obj, win uint16
			x, y     int
		}
		var order []key
		frames := map[key]*pendingSprite{}
		rects := map[key]disc.Rect{}
		for _, eff := range page.InEffects.Effects {
			effPal := pal
			if p, ok := ds.Palettes[eff.PaletteIDRef]; ok {
				effPal = p
			}
			dur := int(eff.DurationTicks / 90)
			if dur <= 0 {
				dur = 40
			}
			for _, co := range eff.Objects {
				obj, ok := ds.Objects[co.ObjectIDRef]
				if !ok {
					continue
				}
				k := key{uint16(co.ObjectIDRef), uint16(co.WindowIDRef), co.X, co.Y}
				crop := image.Rectangle{}
				w, h := obj.Width, obj.Height
				if co.Cropped {
					crop = image.Rect(co.CropX, co.CropY, co.CropX+co.CropWidth, co.CropY+co.CropHeight)
					w, h = co.CropWidth, co.CropHeight
				}
				// Render with the effect palette by temporarily using it.
				img, err := obj.RenderImage(effPal, crop)
				if err != nil {
					continue
				}
				ps, seen := frames[k]
				if !seen {
					ps = &pendingSprite{}
					frames[k] = ps
					pendings = append(pendings, ps)
					order = append(order, k)
					rects[k] = disc.Rect{X: co.X, Y: co.Y, Width: w, Height: h}
				}
				ps.frames = append(ps.frames, atlas.add(img))
				ps.durations = append(ps.durations, dur)
			}
		}
		for i, k := range order {
			scene.Layers = append(scene.Layers, disc.MenuLayer{
				ID:   fmt.Sprintf("layer-%d-obj-%d", i, k.obj),
				Rect: rects[k],
				// Sprite filled below from pending index.
			})
		}
		for i := range scene.Layers {
			fixups = append(fixups, fixup{pending: frames[order[i]], set: func(s disc.Sprite) { scene.Layers[i].Sprite = s }})
		}
	}

	enabled := map[int]uint16{}
	animMS := ds.AnimationFrameDurationMS(page)
	soundRefs := map[uint8]bool{}
	for gi, g := range page.BOGs {
		en := g.DefaultValidButtonIDRef
		if v, ok := opts.EnabledButton[gi]; ok {
			en = v
		}
		enabled[gi] = en
		if en == NoButtonRef {
			continue
		}
		b := g.Button(en)
		if b == nil {
			continue
		}
		mb := disc.MenuButton{
			ID:           ButtonIDString(b.ID),
			AutoActivate: b.AutoAction,
			Neighbours:   neighboursOf(page, b),
		}
		if b.NumericSelectValue != 0xFFFF {
			mb.Number = int(b.NumericSelectValue)
		}
		// Rect from widest/tallest frame across states.
		w, h := 0, 0
		var btnFixups []fixup
		normal := mkSprite(stateObjs(b.Normal), image.Rectangle{}, animMS, b.Normal.Repeat)
		selected := mkSprite(stateObjs(b.Selected), image.Rectangle{}, animMS, b.Selected.Repeat)
		activated := mkSprite(stateObjs(b.Activated), image.Rectangle{}, animMS, false)
		for _, objs := range [][]*Object{stateObjs(b.Normal), stateObjs(b.Selected), stateObjs(b.Activated)} {
			for _, o := range objs {
				if o.Width > w {
					w = o.Width
				}
				if o.Height > h {
					h = o.Height
				}
			}
		}
		mb.Rect = disc.Rect{X: b.X, Y: b.Y, Width: w, Height: h}
		bi := len(scene.Buttons)
		if normal != nil {
			btnFixups = append(btnFixups, fixup{normal, func(s disc.Sprite) { scene.Buttons[bi].Normal = &s }})
		}
		if selected != nil {
			btnFixups = append(btnFixups, fixup{selected, func(s disc.Sprite) { scene.Buttons[bi].Selected = &s }})
		}
		if activated != nil {
			btnFixups = append(btnFixups, fixup{activated, func(s disc.Sprite) { scene.Buttons[bi].Activated = &s }})
		}
		fixups = append(fixups, btnFixups...)
		if b.SelectedSoundIDRef != NoSoundRef {
			mb.SelectSound = fmt.Sprintf("sound%d", b.SelectedSoundIDRef)
			soundRefs[b.SelectedSoundIDRef] = true
		}
		if b.ActivatedSoundIDRef != NoSoundRef {
			mb.ActivateSound = fmt.Sprintf("sound%d", b.ActivatedSoundIDRef)
			soundRefs[b.ActivatedSoundIDRef] = true
		}
		scene.Buttons = append(scene.Buttons, mb)
	}

	// Focus.
	focus := opts.FocusButtonID
	if focus == 0 {
		focus = page.DefaultSelectedButtonIDRef
	}
	if focus != 0 && focus != 0xFFFF {
		for _, mb := range scene.Buttons {
			if mb.ID == ButtonIDString(focus) {
				scene.Focus = mb.ID
			}
		}
	}
	if scene.Focus == "" && len(scene.Buttons) > 0 {
		scene.Focus = scene.Buttons[0].ID
	}

	// Build atlas and resolve sprites.
	atlasPNG, rects, err := atlas.build()
	if err != nil {
		return nil, err
	}
	atlasURL := "atlas0.png"
	if opts.Assets != nil {
		u, err := opts.Assets("image/png", atlasPNG)
		if err != nil {
			return nil, fmt.Errorf("ig: registering atlas: %w", err)
		}
		atlasURL = u
	}
	resolve := func(ps *pendingSprite) disc.Sprite {
		sp := disc.Sprite{Atlas: atlasURL, Loop: ps.loop}
		for i, fi := range ps.frames {
			r := rects[fi]
			sp.Frames = append(sp.Frames, disc.SpriteFrame{
				Rect:       disc.Rect{X: r.Min.X, Y: r.Min.Y, Width: r.Dx(), Height: r.Dy()},
				DurationMS: ps.durations[i],
			})
		}
		return sp
	}
	for _, f := range fixups {
		f.set(resolve(f.pending))
	}

	rp := &RenderedPage{Scene: scene, Page: page, Enabled: enabled, Atlases: [][]byte{atlasPNG}, WAVs: map[string][]byte{}}
	// Sounds.
	if opts.Sounds != nil && len(soundRefs) > 0 {
		rp.Scene.Sounds = map[string]string{}
		for id := range soundRefs {
			wav := opts.Sounds.WAV(int(id))
			if wav == nil {
				continue
			}
			key := fmt.Sprintf("sound%d", id)
			rp.WAVs[key] = wav
			url := key + ".wav"
			if opts.Assets != nil {
				u, err := opts.Assets("audio/wav", wav)
				if err != nil {
					return nil, fmt.Errorf("ig: registering sound: %w", err)
				}
				url = u
			}
			rp.Scene.Sounds[key] = url
		}
	}
	return rp, nil
}

type pendingSprite struct {
	frames    []int // atlas image indexes
	durations []int
	loop      bool
}

type fixup struct {
	pending *pendingSprite
	set     func(disc.Sprite)
}

func neighboursOf(page *Page, b *Button) disc.Neighbours {
	ref := func(id uint16) string {
		if id == NoButtonRef || id == b.ID || page.Button(id) == nil {
			return ""
		}
		return ButtonIDString(id)
	}
	return disc.Neighbours{
		Up: ref(b.Neighbours.Upper), Down: ref(b.Neighbours.Lower),
		Left: ref(b.Neighbours.Left), Right: ref(b.Neighbours.Right),
	}
}

// RenderComposite draws the resting page (last in-effect frame + normal
// button states, focus button in selected state) into one full-frame PNG.
func RenderComposite(ds *DisplaySet, pageID uint8, opts RenderOptions) ([]byte, error) {
	page := ds.Page(pageID)
	if page == nil {
		return nil, fmt.Errorf("ig: no page %d", pageID)
	}
	pal := ds.PaletteFor(page)
	w, h := ds.Width, ds.Height
	if w == 0 {
		w, h = 1920, 1080
	}
	canvas := image.NewNRGBA(image.Rect(0, 0, w, h))
	// Checkerboard-ish dark background so transparent graphics are visible.
	for i := 0; i < len(canvas.Pix); i += 4 {
		canvas.Pix[i+0], canvas.Pix[i+1], canvas.Pix[i+2], canvas.Pix[i+3] = 24, 24, 32, 255
	}
	drawObj := func(o *Object, x, y int, crop image.Rectangle, p *Palette) {
		img, err := o.RenderImage(p, crop)
		if err != nil {
			return
		}
		draw.Draw(canvas, image.Rectangle{Min: image.Pt(x, y), Max: image.Pt(x+img.Bounds().Dx(), y+img.Bounds().Dy())}, img, img.Bounds().Min, draw.Over)
	}
	if n := len(page.InEffects.Effects); n > 0 {
		eff := page.InEffects.Effects[n-1]
		ep := pal
		if p, ok := ds.Palettes[eff.PaletteIDRef]; ok {
			ep = p
		}
		for _, co := range eff.Objects {
			if o, ok := ds.Objects[co.ObjectIDRef]; ok {
				crop := image.Rectangle{}
				if co.Cropped {
					crop = image.Rect(co.CropX, co.CropY, co.CropX+co.CropWidth, co.CropY+co.CropHeight)
				}
				drawObj(o, co.X, co.Y, crop, ep)
			}
		}
	}
	focusID := opts.FocusButtonID
	if focusID == 0 {
		focusID = page.DefaultSelectedButtonIDRef
	}
	for gi, g := range page.BOGs {
		en := g.DefaultValidButtonIDRef
		if v, ok := opts.EnabledButton[gi]; ok {
			en = v
		}
		b := g.Button(en)
		if b == nil {
			continue
		}
		st := b.Normal
		if b.ID == focusID && b.Selected.StartObjectIDRef != NoObjectRef {
			st = b.Selected
		}
		if o, ok := ds.Objects[st.StartObjectIDRef]; ok {
			drawObj(o, b.X, b.Y, image.Rectangle{}, pal)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DumpDisplaySet writes atlas PNG(s), scene JSON, a composite preview PNG and
// referenced sound WAVs for every page of ds into dir.
func DumpDisplaySet(dir string, ds *DisplaySet, sounds *SoundData) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, page := range ds.Pages {
		rp, err := RenderPage(ds, page.ID, RenderOptions{Sounds: sounds})
		if err != nil {
			return err
		}
		base := fmt.Sprintf("set%d-page%d", ds.CompositionNumber, page.ID)
		for i, a := range rp.Atlases {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-atlas%d.png", base, i)), a, 0o644); err != nil {
				return err
			}
		}
		for name, wav := range rp.WAVs {
			if err := os.WriteFile(filepath.Join(dir, name+".wav"), wav, 0o644); err != nil {
				return err
			}
		}
		sceneJSON, _ := json.MarshalIndent(rp.Scene, "", "  ")
		if err := os.WriteFile(filepath.Join(dir, base+"-scene.json"), sceneJSON, 0o644); err != nil {
			return err
		}
		preview, err := RenderComposite(ds, page.ID, RenderOptions{})
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, base+"-preview.png"), preview, 0o644); err != nil {
			return err
		}
	}
	return nil
}
