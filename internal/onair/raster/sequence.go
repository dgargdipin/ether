package raster

import (
	"encoding/json"
	"image"
	"image/draw"
	"maps"
	"math"
	"slices"
	"sync"

	"github.com/braedonsaunders/ether/internal/onair/scene"
	"golang.org/x/image/font/opentype"
)

type plateKey struct {
	parent  matrix
	opacity float64
}

type layerPlate struct {
	key   plateKey
	image *image.RGBA
}

func cropPlate(full *image.RGBA) *image.RGBA {
	minX, minY := full.Rect.Max.X, full.Rect.Max.Y
	maxX, maxY := full.Rect.Min.X, full.Rect.Min.Y
	for y := full.Rect.Min.Y; y < full.Rect.Max.Y; y++ {
		row := full.Pix[full.PixOffset(full.Rect.Min.X, y):][:full.Rect.Dx()*4]
		for i := 3; i < len(row); i += 4 {
			if row[i] != 0 {
				x := full.Rect.Min.X + i/4
				minX, minY = min(minX, x), min(minY, y)
				maxX, maxY = max(maxX, x+1), max(maxY, y+1)
			}
		}
	}
	bounds := image.Rectangle{Min: image.Pt(minX, minY), Max: image.Pt(maxX, maxY)}
	if bounds.Empty() {
		bounds = image.Rectangle{}
	}
	dst := image.NewRGBA(bounds)
	draw.Draw(dst, bounds, full, bounds.Min, draw.Src)
	return dst
}

type cachedRun struct {
	layers []scene.Layer
	image  *image.RGBA
	ready  bool
}

// Sequence renders static regions once and reuses immutable unchanged frames.
type Sequence struct {
	mu              sync.Mutex
	doc             scene.Document
	bind            Bindings
	w, h            int
	prefix          int
	runs            []cachedRun
	plate, previous *image.RGBA
	key             string
	keyframes       []any
	previousTime    float64
	procedural      bool
	renderer        render
	RasterCalls     int
}

// NewSequence compiles a snapshot. To render edits, create a new Sequence,
// which owns a fresh plate cache keyed by the document's unique layer IDs.
// The decoded image and font objects must remain immutable.
func NewSequence(d scene.Document, b Bindings, w, h int) *Sequence {
	d.Layers = cloneLayers(d.Layers)
	d.Post = slices.Clone(d.Post)
	for i := range d.Post {
		d.Post[i].Amount = cloneValue(d.Post[i].Amount)
	}
	d.Slots = slices.Clone(d.Slots)
	if d.Audio != nil {
		audio := *d.Audio
		d.Audio = &audio
	}
	b.Slots, b.Assets, b.Fonts = maps.Clone(b.Slots), maps.Clone(b.Assets), maps.Clone(b.Fonts)
	if b.Tokens != nil {
		b.Tokens = cloneValue(b.Tokens).(map[string]any)
	}
	s := &Sequence{doc: d, bind: b, w: w, h: h}
	s.renderer = render{
		b: b, w: w, h: h, parsed: map[string]*opentype.Font{}, scratch: &scratch{},
		cache: map[string]layerPlate{}, cacheable: map[string]bool{}, paths: map[string][]contour{},
	}
	for _, l := range d.Layers {
		s.renderer.compileLayer(l)
	}
	for _, l := range d.Layers {
		if moving(l) {
			break
		}
		s.prefix++
	}
	// Keep static runs in painter order. Destination-dependent blend modes
	// stay in the animated pass so their result sees the actual lower layers.
	for _, l := range d.Layers[s.prefix:] {
		cacheable := s.renderer.cacheable[l.ID]
		if len(s.runs) == 0 || (s.runs[len(s.runs)-1].image != nil) != cacheable {
			run := cachedRun{}
			if cacheable {
				run.image = image.NewRGBA(image.Rectangle{})
			}
			s.runs = append(s.runs, run)
		}
		i := len(s.runs) - 1
		s.runs[i].layers = append(s.runs[i].layers, l)
	}
	s.procedural = proceduralLayers(d.Layers[s.prefix:])
	if !s.procedural {
		for _, l := range d.Layers[s.prefix:] {
			s.collectKeyframes(l)
		}
	}
	return s
}

func (r *render) compileLayer(l scene.Layer) {
	r.cacheable[l.ID] = !moving(l) && plainBlend(l)
	for _, child := range l.Layers {
		r.compileLayer(child)
	}
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := maps.Clone(x)
		for k, value := range out {
			out[k] = cloneValue(value)
		}
		return out
	case []any:
		out := slices.Clone(x)
		for i, value := range out {
			out[i] = cloneValue(value)
		}
		return out
	default:
		return v
	}
}

func layerValues(l *scene.Layer) [18]*any {
	return [18]*any{&l.X, &l.Y, &l.W, &l.H, &l.Scale, &l.ScaleX, &l.ScaleY, &l.Rotate, &l.Opacity,
		&l.Fill, &l.Stroke, &l.StrokeWidth, &l.Text, &l.Font, &l.Size, &l.Track, &l.Src, &l.Tint}
}

func cloneLayers(ls []scene.Layer) []scene.Layer {
	out := slices.Clone(ls)
	for i := range out {
		l := &out[i]
		for _, v := range layerValues(l) {
			*v = cloneValue(*v)
		}
		l.Layers = cloneLayers(l.Layers)
		if l.Reveal != nil {
			reveal := *l.Reveal
			l.Reveal = &reveal
		}
		l.Behave = slices.Clone(l.Behave)
		for j := range l.Behave {
			b := &l.Behave[j]
			for _, p := range []**scene.Params{&b.Typewriter, &b.Flicker, &b.Wiggle, &b.Bounce, &b.Glint, &b.Chroma, &b.Drift, &b.Pop, &b.Squash} {
				if *p != nil {
					params := **p
					*p = &params
				}
			}
		}
	}
	return out
}
func proceduralLayers(ls []scene.Layer) bool {
	for _, l := range ls {
		if l.Start != 0 || l.End != 0 || len(l.Behave) > 0 || l.Reveal != nil {
			return true
		}
		switch l.Type {
		case "noise", "blob", "particles", "grid":
			return true
		}
		if proceduralLayers(l.Layers) {
			return true
		}
	}
	return false
}
func plainBlend(l scene.Layer) bool {
	if l.Blend != "" && l.Blend != "normal" {
		return false
	}
	for _, c := range l.Layers {
		if !plainBlend(c) {
			return false
		}
	}
	return true
}
func moving(l scene.Layer) bool {
	for _, c := range l.Layers {
		if moving(c) {
			return true
		}
	}
	if l.Start != 0 || l.End != 0 || len(l.Behave) > 0 || l.Reveal != nil {
		return true
	}
	switch l.Type {
	case "noise", "blob", "particles", "grid":
		return true
	}
	for _, v := range layerValues(&l) {
		if hasKeyframes(*v) {
			return true
		}
	}
	return false
}

func hasKeyframes(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	_, ok = m["keys"]
	return ok
}

func (s *Sequence) collectKeyframes(l scene.Layer) {
	for _, v := range layerValues(&l) {
		if hasKeyframes(*v) {
			s.keyframes = append(s.keyframes, *v)
		}
	}
	for _, child := range l.Layers {
		s.collectKeyframes(child)
	}
}

func (s *Sequence) frameKey(t float64) string {
	if s.procedural || len(s.keyframes)+len(s.doc.Post) == 0 {
		return ""
	}
	state := make([]any, 0, len(s.keyframes)+2*len(s.doc.Post))
	for _, v := range s.keyframes {
		state = append(state, scene.Eval(v, s.bind.Bindings, t))
	}
	for _, effect := range s.doc.Post {
		state = append(state, scene.Eval(effect.Amount, s.bind.Bindings, t))
		if effect.Type == "grain" || effect.Type == "flicker" {
			state = append(state, math.Floor(t*24))
		}
	}
	key, _ := json.Marshal(state)
	return string(key)
}

func (s *Sequence) Frame(t float64) *image.RGBA {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.plate == nil {
		d := s.doc
		d.Layers = d.Layers[:s.prefix]
		d.Post = nil
		s.plate = Render(d, s.bind, 0, s.w, s.h)
		s.RasterCalls++
	}
	key := s.frameKey(t)
	if s.previous != nil && s.key == key && (!s.procedural || s.previousTime == t) {
		return s.previous
	}
	dst := image.NewRGBA(s.plate.Rect)
	copy(dst.Pix, s.plate.Pix)
	r := &s.renderer
	r.t = t
	for i := range s.runs {
		run := &s.runs[i]
		if run.image != nil {
			if !run.ready {
				run.ready = true
				doc := s.doc
				doc.Layers = run.layers
				doc.Post = nil
				full := Render(doc, s.bind, 0, s.w, s.h)
				s.RasterCalls++
				run.image = cropPlate(full)
			}
			draw.Draw(dst, run.image.Rect, run.image, run.image.Rect.Min, draw.Over)
		} else {
			r.layers(&surface{dst, dst.Rect}, run.layers, matrix{a: float64(s.w) / 1920, d: float64(s.h) / 1080}, 1, nil)
			s.RasterCalls++
		}
	}

	r.post(dst, s.doc.Post)
	s.key = key
	s.previousTime = t
	s.previous = dst
	return dst
}
