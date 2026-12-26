package overlays

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
)

// ObjectPlacement uses the poster's width and height as the normalized
// coordinate space. A nil X or Y leaves that axis under the automatic layout.
type ObjectPlacement struct {
	X       *float64 `json:"x,omitempty"`       // normalized 0..1 of poster width (top-left of layer)
	Y       *float64 `json:"y,omitempty"`       // normalized 0..1 of poster height (top-left of layer)
	Scale   float64  `json:"scale,omitempty"`   // 0 (default 1.0) .. 3.0
	Opacity *float64 `json:"opacity,omitempty"` // nil (default 1.0) or 0..1
	Hidden  bool     `json:"hidden,omitempty"`
	Locked  bool     `json:"locked,omitempty"`
}

// CanvasElement represents a custom text or geometric shape layer placed on
// the poster canvas.
type CanvasElement struct {
	ID           string   `json:"id"`   // e.g. "text-1", "shape-1"
	Kind         string   `json:"kind"` // "text" | "shape"
	Name         string   `json:"name,omitempty"`
	Text         string   `json:"text,omitempty"`         // for kind=="text", max 80 runes
	FontSize     float64  `json:"fontSize,omitempty"`     // relative size 0.5..3.0 (default 1.0)
	Align        string   `json:"align,omitempty"`        // "left" | "center" | "right"
	TextBackdrop string   `json:"textBackdrop,omitempty"` // "" | "none" | "frosted" | "filled"
	Shape        string   `json:"shape,omitempty"`        // "rectangle" | "rounded" | "ellipse" | "frame" | "line"
	Color        string   `json:"color,omitempty"`        // "#rrggbb"
	StrokeColor  string   `json:"strokeColor,omitempty"`  // "#rrggbb"
	StrokeWidth  float64  `json:"strokeWidth,omitempty"`  // 0..16
	Width        float64  `json:"width,omitempty"`        // normalized 0.04..1.0 (for shapes)
	Height       float64  `json:"height,omitempty"`       // normalized 0.01..1.0 (for shapes)
	X            *float64 `json:"x,omitempty"`
	Y            *float64 `json:"y,omitempty"`
	Scale        float64  `json:"scale,omitempty"`
	Opacity      *float64 `json:"opacity,omitempty"`
	Hidden       bool     `json:"hidden,omitempty"`
	Locked       bool     `json:"locked,omitempty"`
}

func (el CanvasElement) placement() ObjectPlacement {
	return ObjectPlacement{
		X:       el.X,
		Y:       el.Y,
		Scale:   el.Scale,
		Opacity: el.Opacity,
		Hidden:  el.Hidden,
		Locked:  el.Locked,
	}
}

// CanvasDesign stores per-layer placement, custom elements, and explicit
// bottom-to-top stacking order so the server compositor renders WYSIWYG.
type CanvasDesign struct {
	LandscapeLook   *landscapelook.Settings    `json:"landscapeLook,omitempty"`
	CreditsIcon     string                     `json:"creditsIcon,omitempty"`
	CreditsBackdrop string                     `json:"creditsBackdrop,omitempty"`
	NetworkColor    string                     `json:"networkColor,omitempty"`
	NetworkBackdrop string                     `json:"networkBackdrop,omitempty"`
	Objects         map[string]ObjectPlacement `json:"objects,omitempty"`  // built-in IDs: vignette, logo, network, ribbon, marks, age, ratings, text, shape
	Elements        []CanvasElement            `json:"elements,omitempty"` // up to 12 custom text/shape elements
	Order           []string                   `json:"order,omitempty"`    // z-order bottom-to-top (built-in IDs + element IDs)
	Text            string                     `json:"text,omitempty"`     // legacy shorthand text
	Shape           string                     `json:"shape,omitempty"`    // legacy shorthand shape
}

const (
	maxCanvasElements    = 12
	builtinCanvasObjects = 11
)

func canvasObjectID(id string) bool {
	switch id {
	case "landscape-shade", "vignette", "logo", "network", "credits", "ribbon", "marks", "ratings", "age", "text", "shape":
		return true
	default:
		return false
	}
}

func validCanvasShape(shape string) bool {
	switch shape {
	case "", "rectangle", "rounded", "ellipse", "frame", "line":
		return true
	default:
		return false
	}
}

func validHexColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	_, err := hex.DecodeString(s[1:])
	return err == nil
}

func formatHexColor(c color.NRGBA) string {
	return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B)
}

func validCanvasCoord(v *float64) bool {
	if v == nil {
		return true
	}
	return !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v >= -0.1 && *v <= 1.1
}

func validCanvasScale(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 3
}

func validCanvasOpacity(v *float64) bool {
	if v == nil {
		return true
	}
	return !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v >= 0 && *v <= 1
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneCanvas(d *CanvasDesign) *CanvasDesign {
	if d == nil {
		return nil
	}
	out := &CanvasDesign{
		CreditsIcon: d.CreditsIcon, CreditsBackdrop: d.CreditsBackdrop,
		NetworkColor: d.NetworkColor, NetworkBackdrop: d.NetworkBackdrop,
		Text:  d.Text,
		Shape: d.Shape,
	}
	if d.LandscapeLook != nil {
		look := *d.LandscapeLook
		out.LandscapeLook = &look
	}
	if len(d.Objects) > 0 {
		out.Objects = make(map[string]ObjectPlacement, len(d.Objects))
		for k, p := range d.Objects {
			out.Objects[k] = ObjectPlacement{
				X:       cloneFloatPtr(p.X),
				Y:       cloneFloatPtr(p.Y),
				Scale:   p.Scale,
				Opacity: cloneFloatPtr(p.Opacity),
				Hidden:  p.Hidden,
				Locked:  p.Locked,
			}
		}
	}
	if len(d.Elements) > 0 {
		out.Elements = make([]CanvasElement, len(d.Elements))
		for i, el := range d.Elements {
			el.X = cloneFloatPtr(el.X)
			el.Y = cloneFloatPtr(el.Y)
			el.Opacity = cloneFloatPtr(el.Opacity)
			out.Elements[i] = el
		}
	}
	if len(d.Order) > 0 {
		out.Order = append([]string(nil), d.Order...)
	}
	return out
}

func normalizeCanvas(d *CanvasDesign) *CanvasDesign {
	if d == nil {
		return nil
	}
	out := cloneCanvas(d)
	out.CreditsIcon = strings.ToLower(strings.TrimSpace(out.CreditsIcon))
	out.CreditsBackdrop = strings.ToLower(strings.TrimSpace(out.CreditsBackdrop))
	out.NetworkColor = strings.ToLower(strings.TrimSpace(out.NetworkColor))
	out.NetworkBackdrop = strings.ToLower(strings.TrimSpace(out.NetworkBackdrop))
	out.Text = sanitizeLabel(out.Text)
	out.Shape = strings.ToLower(strings.TrimSpace(out.Shape))
	if len(out.Objects) > 0 {
		clean := make(map[string]ObjectPlacement, len(out.Objects))
		for k, p := range out.Objects {
			clean[strings.ToLower(strings.TrimSpace(k))] = p
		}
		out.Objects = clean
	}
	for i := range out.Elements {
		el := &out.Elements[i]
		el.ID = strings.TrimSpace(el.ID)
		el.Kind = strings.ToLower(strings.TrimSpace(el.Kind))
		el.Name = sanitizeLabel(el.Name)
		el.Text = sanitizeLabel(el.Text)
		el.Align = strings.ToLower(strings.TrimSpace(el.Align))
		el.TextBackdrop = strings.ToLower(strings.TrimSpace(el.TextBackdrop))
		el.Shape = strings.ToLower(strings.TrimSpace(el.Shape))
		el.Color = strings.ToLower(strings.TrimSpace(el.Color))
		el.StrokeColor = strings.ToLower(strings.TrimSpace(el.StrokeColor))
	}
	if len(out.Order) > 0 {
		for i, id := range out.Order {
			out.Order[i] = strings.TrimSpace(id)
		}
	}
	return out
}

func validateCanvas(d *CanvasDesign) error {
	if d == nil {
		return nil
	}
	if d.LandscapeLook != nil {
		if err := d.LandscapeLook.Validate(); err != nil {
			return err
		}
	}
	if len(d.Objects) > builtinCanvasObjects || len(d.Elements) > maxCanvasElements || utf8.RuneCountInString(d.Text) > 80 {
		return errors.New("invalid poster design")
	}
	switch d.NetworkColor {
	case "", "original", "white", "black", "auto":
	default:
		return errors.New("Choose an available network logo color")
	}
	switch d.NetworkBackdrop {
	case "", "none", "frosted", "filled":
	default:
		return errors.New("Choose an available network logo backing")
	}
	switch d.CreditsIcon {
	case "", "film", "star", "clapper", "popcorn", "sparkles", "ticket", "text":
	default:
		return errors.New("invalid poster design")
	}
	switch d.CreditsBackdrop {
	case "", "filled", "none", "frosted":
	default:
		return errors.New("invalid poster design")
	}
	if !validCanvasShape(d.Shape) {
		return errors.New("unknown poster shape")
	}
	elementIDs := make(map[string]bool, len(d.Elements))
	for _, el := range d.Elements {
		if el.ID == "" || len(el.ID) > 64 || canvasObjectID(el.ID) || elementIDs[el.ID] {
			return errors.New("invalid poster element id")
		}
		elementIDs[el.ID] = true
		switch el.Kind {
		case "text", "shape":
		default:
			return errors.New("unknown poster element kind")
		}
		if utf8.RuneCountInString(el.Name) > 64 || utf8.RuneCountInString(el.Text) > 80 {
			return errors.New("poster element text exceeds maximum length")
		}
		if math.IsNaN(el.FontSize) || math.IsInf(el.FontSize, 0) || (el.FontSize != 0 && (el.FontSize < 0.5 || el.FontSize > 3.0)) {
			return errors.New("invalid poster element font size")
		}
		switch el.Align {
		case "", "left", "center", "right":
		default:
			return errors.New("unknown poster element alignment")
		}
		switch el.TextBackdrop {
		case "", "none", "frosted", "filled":
		default:
			return errors.New("unknown poster text backdrop")
		}
		if !validCanvasShape(el.Shape) {
			return errors.New("unknown poster element shape")
		}
		if el.Color != "" && !validHexColor(el.Color) {
			return errors.New("invalid poster element color")
		}
		if el.StrokeColor != "" && !validHexColor(el.StrokeColor) {
			return errors.New("invalid poster element stroke color")
		}
		if math.IsNaN(el.StrokeWidth) || math.IsInf(el.StrokeWidth, 0) || el.StrokeWidth < 0 || el.StrokeWidth > 16 {
			return errors.New("invalid poster element stroke width")
		}
		minW := 0.04
		if el.Shape == "line" {
			minW = 0.01
		}
		if math.IsNaN(el.Width) || math.IsInf(el.Width, 0) || (el.Width != 0 && (el.Width < minW || el.Width > 1.0)) {
			return errors.New("invalid poster element width")
		}
		if math.IsNaN(el.Height) || math.IsInf(el.Height, 0) || (el.Height != 0 && (el.Height < 0.01 || el.Height > 1.0)) {
			return errors.New("invalid poster element height")
		}
		if !validCanvasCoord(el.X) || !validCanvasCoord(el.Y) {
			return errors.New("invalid poster element position")
		}
		if !validCanvasScale(el.Scale) {
			return errors.New("invalid poster element scale")
		}
		if !validCanvasOpacity(el.Opacity) {
			return errors.New("invalid poster element opacity")
		}
	}
	for id, p := range d.Objects {
		if !canvasObjectID(id) || !validCanvasScale(p.Scale) {
			return errors.New("invalid poster object")
		}
		if !validCanvasCoord(p.X) || !validCanvasCoord(p.Y) {
			return errors.New("invalid poster object position")
		}
		if !validCanvasOpacity(p.Opacity) {
			return errors.New("invalid poster object opacity")
		}
	}
	if len(d.Order) > builtinCanvasObjects+len(d.Elements) {
		return errors.New("invalid poster layer order")
	}
	seen := make(map[string]bool, len(d.Order))
	for _, id := range d.Order {
		if (!canvasObjectID(id) && !elementIDs[id]) || seen[id] {
			return errors.New("invalid poster layer order")
		}
		seen[id] = true
	}
	return nil
}

func (d *CanvasDesign) objectPlacement(id string) ObjectPlacement {
	if d == nil {
		return ObjectPlacement{}
	}
	return d.Objects[id]
}

func (d *CanvasDesign) isHidden(id string) bool {
	if d == nil {
		return false
	}
	return d.Objects[id].Hidden
}

func (d *CanvasDesign) hasAgeObject() bool {
	if d == nil {
		return false
	}
	_, ok := d.Objects["age"]
	return ok
}

func (d *CanvasDesign) hasVisibleAgeObject() bool {
	if d == nil {
		return false
	}
	p, ok := d.Objects["age"]
	return ok && !p.Hidden
}

func (d *CanvasDesign) hasVisibleCustomElements() bool {
	if d == nil {
		return false
	}
	if !d.isHidden("text") && sanitizeLabel(d.Text) != "" {
		return true
	}
	if !d.isHidden("shape") && d.Shape != "" {
		return true
	}
	for _, el := range d.Elements {
		if el.Hidden {
			continue
		}
		if el.Kind == "text" && sanitizeLabel(el.Text) != "" {
			return true
		}
		if el.Kind == "shape" {
			return true
		}
	}
	return false
}

func (v Settings) hasDesign() bool {
	if v.Canvas == nil {
		return v.Enabled
	}
	visible := func(id string) bool { return !v.Canvas.isHidden(id) }
	return v.Localize || v.Personalize || v.Landscape || v.Canvas.LandscapeLook != nil ||
		(v.hasNetworkLayer() && visible("network")) ||
		v.showsCreditsLayer() ||
		(visible("logo") && v.ArtworkMode == ArtworkModeTextless) ||
		v.ArtworkMode == ArtworkModeTextlessOnly ||
		(visible("vignette") && (v.Vignette == VignetteDark || v.Vignette == VignetteTinted || v.Layers.hasVisibleShade())) ||
		v.Layers.hasFraming() ||
		(visible("ribbon") && v.Status && v.RibbonShape != RibbonShapeOff) ||
		(visible("marks") && v.Quality && v.QualityStyle != QualityStyleOff) ||
		(visible("ratings") && (v.Ratings || v.Details) && v.RatingLayout != RatingLayoutOff) ||
		(v.ShowAgeRating() && v.Canvas.hasVisibleAgeObject()) ||
		v.Canvas.hasVisibleCustomElements()
}

type canvasPreviewKey struct{}

// CanvasLayer describes one measured raster overlay layer returned by /canvas/{key}.
type canvasLayerArea struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type CanvasLayer struct {
	SafeArea          *canvasLayerArea `json:"safeArea,omitempty"`
	ID                string           `json:"id"`
	Kind              string           `json:"kind"` // vignette, logo, network, ribbon, marks, age, ratings, text, shape
	Name              string           `json:"name,omitempty"`
	Src               string           `json:"src"` // data:image/png;base64,...
	X                 float64          `json:"x"`
	Y                 float64          `json:"y"`
	Width             float64          `json:"width"`
	Height            float64          `json:"height"`
	NaturalX          float64          `json:"naturalX"`
	NaturalY          float64          `json:"naturalY"`
	NaturalWidth      float64          `json:"naturalWidth"`
	NaturalHeight     float64          `json:"naturalHeight"`
	AgeShieldFallback bool             `json:"ageShieldFallback,omitempty"`
	Sample            bool             `json:"sample,omitempty"` // true when studio preview used representative sample text/tokens because this title lacks live facts
}

type canvasPreview struct {
	creditsLang       string
	ageBadgeKey       string
	ageText           string
	officialAgeText   string
	numericAgeText    string
	AgeStylePreviews  map[string]string `json:"ageStylePreviews,omitempty"`
	landscape         bool
	Base              string                     `json:"base"`             // data:image/jpeg;base64,...
	Border            *BorderLayer               `json:"border,omitempty"` // width in output pixels
	Width             int                        `json:"width"`
	Height            int                        `json:"height"`
	Tint              string                     `json:"tint,omitempty"`         // #rrggbb sampled dark tint
	PosterAccent      string                     `json:"posterAccent,omitempty"` // #rrggbb sampled highlight
	MediuxAttribution *artwork.MediuxAttribution `json:"mediuxAttribution,omitempty"`
	Layers            []CanvasLayer              `json:"layers"`
}

func canvasDataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

type studioLayer struct {
	safeArea          image.Rectangle
	id                string
	kind              string
	name              string
	sample            bool
	ageShieldFallback bool
	placement         ObjectPlacement
	paint             func(*image.RGBA) error
	// paintOver replaces paint for a layer that also reads the poster
	// under it, such as frosted glass. The two may be the same image.
	paintOver func(dst, under *image.RGBA) error
}

func (l *studioLayer) draw(dst, under *image.RGBA) error {
	if l.paintOver != nil {
		return l.paintOver(dst, under)
	}
	return l.paint(dst)
}

// paintStudioLayers renders the poster overlays either into the canvas preview
// payload (separating each layer into a measured PNG) or directly onto dst at
// the exact saved placement, scale, opacity, and z-order for WYSIWYG parity.
func paintStudioLayers(ctx context.Context, dst *image.RGBA, design *CanvasDesign, layers []studioLayer) error {
	preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview)
	if preview == nil && design == nil {
		for _, layer := range layers {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := layer.draw(dst, dst); err != nil {
				return err
			}
		}
		return nil
	}
	// under is the poster so far. The preview keeps dst as bare art, so it
	// builds one of its own when a layer reads it.
	under := dst
	if preview != nil && slices.ContainsFunc(layers, func(l studioLayer) bool { return l.paintOver != nil }) {
		under = image.NewRGBA(dst.Bounds())
		draw.Draw(under, under.Bounds(), dst, dst.Bounds().Min, draw.Src)
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if preview != nil {
		var base bytes.Buffer
		mime := "image/jpeg"
		var err error
		if preview.landscape && design != nil && design.LandscapeLook != nil {
			mime = "image/png"
			err = png.Encode(&base, dst)
		} else {
			err = jpeg.Encode(&base, dst, &jpeg.Options{Quality: 88})
		}
		if err != nil {
			return err
		}
		preview.Base = canvasDataURL(mime, base.Bytes())
		preview.Width, preview.Height = w, h
		preview.Layers = []CanvasLayer{}
	}
	if design != nil && len(design.Order) > 0 {
		order := make(map[string]int, len(design.Order))
		for i, id := range design.Order {
			order[id] = i + 1
		}
		defaultRank := len(design.Order) + 1
		rankOf := func(id string) int {
			if r, ok := order[id]; ok {
				return r
			}
			if id == "vignette" || id == "landscape-shade" {
				return 0
			}
			return defaultRank
		}
		sort.SliceStable(layers, func(i, j int) bool {
			return rankOf(layers[i].id) < rankOf(layers[j].id)
		})
	}
	var scratch *image.RGBA
	for _, layer := range layers {
		if err := ctx.Err(); err != nil {
			return err
		}
		p := layer.placement
		if preview == nil {
			if p.Hidden {
				continue
			}
			if p.Opacity != nil && *p.Opacity <= 0 {
				continue
			}
			if p.X == nil && p.Y == nil && (p.Scale == 0 || p.Scale == 1) && (p.Opacity == nil || *p.Opacity >= 1) {
				if err := layer.draw(dst, dst); err != nil {
					return err
				}
				continue
			}
		}
		if scratch == nil {
			scratch = image.NewRGBA(dst.Bounds())
		} else {
			clear(scratch.Pix)
		}
		if err := layer.draw(scratch, under); err != nil {
			return err
		}
		bounds := alphaBounds(scratch)
		if bounds.Empty() {
			continue
		}
		if under != dst && !p.Hidden {
			draw.Draw(under, bounds, scratch, bounds.Min, draw.Over)
		}
		natX := float64(bounds.Min.X) / float64(w)
		natY := float64(bounds.Min.Y) / float64(h)
		natW := float64(bounds.Dx()) / float64(w)
		natH := float64(bounds.Dy()) / float64(h)
		layerScale := p.Scale
		if layerScale <= 0 {
			layerScale = 1
		}
		var safeArea *canvasLayerArea
		placedX := natX
		if p.X != nil {
			placedX = *p.X
		}
		placedY := natY
		if p.Y != nil {
			placedY = *p.Y
		}
		if safe := layer.safeArea; !safe.Empty() {
			safeArea = &canvasLayerArea{
				X:      float64(safe.Min.X) / float64(w),
				Y:      float64(safe.Min.Y) / float64(h),
				Width:  float64(safe.Dx()) / float64(w),
				Height: float64(safe.Dy()) / float64(h),
			}
			layerScale = min(layerScale, safeArea.Width/natW, safeArea.Height/natH)
			placedX = max(safeArea.X, min(placedX, safeArea.X+safeArea.Width-natW*layerScale))
			placedY = max(safeArea.Y, min(placedY, safeArea.Y+safeArea.Height-natH*layerScale))
		}
		placedW := natW * layerScale
		placedH := natH * layerScale

		if preview != nil {
			crop := scratch.SubImage(bounds)
			var data bytes.Buffer
			if err := png.Encode(&data, crop); err != nil {
				return err
			}
			preview.Layers = append(preview.Layers, CanvasLayer{
				ID:                layer.id,
				SafeArea:          safeArea,
				Kind:              layer.kind,
				Name:              layer.name,
				Src:               canvasDataURL("image/png", data.Bytes()),
				X:                 placedX,
				Y:                 placedY,
				Width:             placedW,
				Height:            placedH,
				NaturalX:          natX,
				NaturalY:          natY,
				NaturalWidth:      natW,
				NaturalHeight:     natH,
				Sample:            layer.sample,
				AgeShieldFallback: layer.ageShieldFallback,
			})
			continue
		}

		if p.Opacity != nil && *p.Opacity < 1 {
			applyPremulOpacity(scratch, bounds, *p.Opacity)
		}
		crop := scratch.SubImage(bounds)
		tw := min(w*3, max(1, int(math.Round(float64(bounds.Dx())*layerScale))))
		th := min(h*3, max(1, int(math.Round(float64(bounds.Dy())*layerScale))))
		x := int(math.Round(placedX * float64(w)))
		y := int(math.Round(placedY * float64(h)))
		dstRect := image.Rect(x, y, x+tw, y+th)
		switch {
		case tw == bounds.Dx() && th == bounds.Dy():
			draw.Draw(dst, dstRect, crop, bounds.Min, draw.Over)
		case dstRect.In(dst.Bounds()):
			xdraw.CatmullRom.Scale(dst, dstRect, crop, bounds, draw.Over, nil)
		default:
			scaled := image.NewRGBA(image.Rect(0, 0, tw, th))
			xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), crop, bounds, draw.Src, nil)
			draw.Draw(dst, dstRect, scaled, image.Point{}, draw.Over)
		}
	}
	return nil
}

func applyPremulOpacity(img *image.RGBA, bounds image.Rectangle, opacity float64) {
	if opacity >= 1 {
		return
	}
	if opacity <= 0 {
		clear(img.Pix)
		return
	}
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		off := (y-img.Rect.Min.Y)*img.Stride + (bounds.Min.X-img.Rect.Min.X)*4
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if img.Pix[off+3] != 0 {
				img.Pix[off+0] = uint8(math.Round(float64(img.Pix[off+0]) * opacity))
				img.Pix[off+1] = uint8(math.Round(float64(img.Pix[off+1]) * opacity))
				img.Pix[off+2] = uint8(math.Round(float64(img.Pix[off+2]) * opacity))
				img.Pix[off+3] = uint8(math.Round(float64(img.Pix[off+3]) * opacity))
			}
			off += 4
		}
	}
}

func alphaBounds(img *image.RGBA) image.Rectangle {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	minX, minY := w, h
	maxX, maxY := -1, -1
	for y := 0; y < h; y++ {
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < w; x++ {
			if row[x*4+3] != 0 {
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if maxX < 0 {
		return image.Rectangle{}
	}
	return image.Rect(img.Rect.Min.X+minX, img.Rect.Min.Y+minY, img.Rect.Min.X+maxX+1, img.Rect.Min.Y+maxY+1)
}

func (s *Service) paintCanvasElement(dst *image.RGBA, el CanvasElement, tint, customAccent color.NRGBA, scale float64) error {
	switch el.Kind {
	case "text":
		return s.paintCanvasTextElement(dst, el, tint, customAccent, scale)
	case "shape":
		paintCanvasShapeElement(dst, el, customAccent, scale)
		return nil
	default:
		return nil
	}
}

func (s *Service) paintCanvasTextElement(dst *image.RGBA, el CanvasElement, tint, customAccent color.NRGBA, scale float64) error {
	text := sanitizeLabel(el.Text)
	if text == "" {
		return nil
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
	margin := max(12, sc(20))

	fontMult := el.FontSize
	if fontMult <= 0 {
		fontMult = 1.0
	}
	backdrop := el.TextBackdrop
	padX := 0
	padY := 0
	if backdrop == "frosted" || backdrop == "filled" {
		padX = max(10, int(math.Round(15*scale*math.Sqrt(fontMult))))
		padY = max(6, int(math.Round(9*scale*math.Sqrt(fontMult))))
	}
	maxTextW := max(24, w-2*margin-2*padX)

	baseFS := math.Max(11, 24*scale*fontMult)
	minFS := math.Max(11, 13*scale)
	fs := baseFS
	face, err := s.renderFace(fs)
	if err != nil {
		return err
	}
	// Auto-scale long text down to fit cleanly inside poster margins before truncating.
	for font.MeasureString(face, text).Ceil() > maxTextW && fs > minFS {
		face.Close()
		fs = math.Max(minFS, fs*0.88)
		face, err = s.renderFace(fs)
		if err != nil {
			return err
		}
	}
	defer face.Close()

	fitted := fitStudioLabel(face, text, maxTextW)
	if fitted == "" {
		return nil
	}
	tw := font.MeasureString(face, fitted).Ceil()
	th := face.Metrics().Height.Ceil()
	boxW := min(w-2*margin, tw+2*padX)
	boxH := max(22, th+2*padY)

	var x int
	switch el.Align {
	case "left":
		x = margin
	case "right":
		x = w - margin - boxW
	default:
		x = (w - boxW) / 2
	}
	y := int(math.Round(float64(h)*0.42)) - boxH/2
	y = max(margin, min(y, h-margin-boxH))
	rect := image.Rect(x, y, x+boxW, y+boxH)

	ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
	if validHexColor(el.Color) {
		ink = parseHexAccent(el.Color)
	}

	switch backdrop {
	case "frosted":
		radius := max(8, min(boxH/2, sc(12)))
		drawSoftDropShadow(dst, rect, radius, max(2, sc(2)), 110)
		border := color.NRGBA{R: 255, G: 255, B: 255, A: 86}
		if validHexColor(el.StrokeColor) {
			border = parseHexAccent(el.StrokeColor)
			border.A = 220
		}
		fill := color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 214}
		paintCanvasPlate(dst, rect, radius, fill, border, 1)
		drawAlignedText(dst, face, fitted, rect, padX, el.Align, ink, false)
	case "filled":
		radius := max(8, min(boxH/2, sc(12)))
		drawSoftDropShadow(dst, rect, radius, max(2, sc(2)), 125)
		fill := customAccent
		if validHexColor(el.Color) {
			fill = parseHexAccent(el.Color)
		}
		fill.A = 242
		textInk := readableInk(fill)
		if validHexColor(el.StrokeColor) && el.StrokeWidth > 0 {
			sw := max(1, int(math.Round(el.StrokeWidth*scale)))
			stroke := parseHexAccent(el.StrokeColor)
			paintCanvasPlate(dst, rect, radius, fill, stroke, sw)
		} else {
			paintCanvasPlate(dst, rect, radius, fill, color.NRGBA{}, 0)
		}
		drawAlignedText(dst, face, fitted, rect, padX, el.Align, textInk, false)
	default:
		drawAlignedText(dst, face, fitted, rect, 0, el.Align, ink, true)
	}
	return nil
}

func paintCanvasPlate(dst *image.RGBA, rect image.Rectangle, radius int, fill, border color.NRGBA, stroke int) {
	if stroke > 0 {
		rounded(dst, rect, radius, border)
		rect = rect.Inset(stroke)
		radius = max(1, radius-stroke)
	}
	rounded(dst, rect, radius, fill)
}

func drawAlignedText(dst *image.RGBA, face font.Face, text string, rect image.Rectangle, padX int, align string, ink color.NRGBA, shadow bool) {
	switch align {
	case "left":
		if shadow {
			drawLeftTextWithShadow(dst, face, text, rect.Min.X+padX, rect, ink)
		} else {
			drawLeftText(dst, face, text, rect.Min.X+padX, rect, ink)
		}
	case "right":
		if shadow {
			drawRightTextWithShadow(dst, face, text, rect.Max.X-padX, rect, ink)
		} else {
			drawRightText(dst, face, text, rect.Max.X-padX, rect, ink)
		}
	default:
		if shadow {
			drawCenteredTextWithShadow(dst, face, text, rect, ink)
		} else {
			drawCenteredText(dst, face, text, rect, ink)
		}
	}
}

func paintCanvasShapeElement(dst *image.RGBA, el CanvasElement, customAccent color.NRGBA, scale float64) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	shape := el.Shape
	if shape == "" {
		shape = "rounded"
	}
	wf, hf := el.Width, el.Height
	switch shape {
	case "frame":
		if wf <= 0 {
			wf = 0.92
		}
		if hf <= 0 {
			hf = 0.94
		}
	case "line":
		if wf <= 0 {
			wf = 0.60
		}
		if hf <= 0 {
			hf = 0.012
		}
	default:
		if wf <= 0 {
			wf = 0.28
		}
		if hf <= 0 {
			hf = 0.16
		}
	}
	bw := min(w, max(4, int(math.Round(wf*float64(w)))))
	bh := min(h, max(2, int(math.Round(hf*float64(h)))))

	cx := w / 2
	cy := int(math.Round(float64(h) * 0.45))
	if shape == "frame" {
		cy = h / 2
	}
	x0 := max(0, min(w-bw, cx-bw/2))
	y0 := max(0, min(h-bh, cy-bh/2))
	rect := image.Rect(x0, y0, x0+bw, y0+bh)

	fill := customAccent
	if validHexColor(el.Color) {
		fill = parseHexAccent(el.Color)
	}
	fill.A = 230

	hasStroke := validHexColor(el.StrokeColor) && el.StrokeWidth > 0
	var stroke color.NRGBA
	if validHexColor(el.StrokeColor) {
		stroke = parseHexAccent(el.StrokeColor)
		stroke.A = 250
	} else {
		stroke = fill
		stroke.A = 242
	}
	sw := int(math.Round(el.StrokeWidth * scale))

	switch shape {
	case "rectangle":
		if hasStroke && sw > 0 {
			draw.Draw(dst, rect, image.NewUniform(stroke), image.Point{}, draw.Over)
			if inner := rect.Inset(sw); !inner.Empty() {
				draw.Draw(dst, inner, image.NewUniform(fill), image.Point{}, draw.Over)
			}
		} else {
			draw.Draw(dst, rect, image.NewUniform(fill), image.Point{}, draw.Over)
		}
	case "rounded":
		radius := min(bw/2, bh/2, max(8, int(math.Round(14*scale))))
		if hasStroke && sw > 0 {
			rounded(dst, rect, radius, stroke)
			if inner := rect.Inset(sw); !inner.Empty() {
				rounded(dst, inner, max(1, radius-sw), fill)
			}
		} else {
			rounded(dst, rect, radius, fill)
		}
	case "ellipse":
		if hasStroke && sw > 0 {
			drawEllipseStroke(dst, rect, sw, fill, stroke)
		} else {
			drawEllipse(dst, rect, fill)
		}
	case "frame":
		if sw <= 0 {
			sw = max(3, int(math.Round(4*scale)))
		}
		frameColor := stroke
		if !validHexColor(el.StrokeColor) && validHexColor(el.Color) {
			frameColor = parseHexAccent(el.Color)
			frameColor.A = 242
		}
		radius := min(bw/2, bh/2, max(8, int(math.Round(12*scale))))
		drawRoundedFrame(dst, rect, radius, sw, frameColor)
	case "line":
		lineFill := fill
		lineFill.A = 242
		radius := min(bw, bh) / 2
		rounded(dst, rect, radius, lineFill)
	}
}

func (s *Service) paintPosterText(dst *image.RGBA, text string, accent color.NRGBA, scale float64) error {
	clean := sanitizeLabel(text)
	if clean == "" {
		return nil
	}
	face, err := s.renderFace(math.Max(12, 25*scale))
	if err != nil {
		return err
	}
	defer face.Close()
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	drawCenteredTextWithShadow(dst, face, fitStudioLabel(face, clean, w*9/10),
		image.Rect(0, h*2/5, w, h*2/5+max(22, int(40*scale))), accent)
	return nil
}

func paintPosterShape(dst *image.RGBA, shape string, accent color.NRGBA, scale float64) {
	paintCanvasShapeElement(dst, CanvasElement{
		Kind:  "shape",
		Shape: shape,
		Color: formatHexColor(accent),
	}, accent, scale)
}

func drawEllipse(dst *image.RGBA, rect image.Rectangle, fill color.NRGBA) {
	rx := float64(rect.Dx()) / 2.0
	ry := float64(rect.Dy()) / 2.0
	if rx <= 0 || ry <= 0 {
		return
	}
	cx := float64(rect.Min.X) + rx - 0.5
	cy := float64(rect.Min.Y) + ry - 0.5
	mask := image.NewAlpha(rect)
	invRx := 1.0 / rx
	invRy := 1.0 / ry
	edgeScale := math.Min(rx, ry)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		dy := (float64(y) - cy) * invRy
		for x := rect.Min.X; x < rect.Max.X; x++ {
			dx := (float64(x) - cx) * invRx
			d := math.Hypot(dx, dy)
			pxDist := (1.0 - d) * edgeScale
			cov := math.Max(0, math.Min(1, pxDist+0.5))
			if cov > 0 {
				mask.SetAlpha(x, y, color.Alpha{A: uint8(math.Round(255 * cov))})
			}
		}
	}
	draw.DrawMask(dst, rect, image.NewUniform(fill), image.Point{}, mask, rect.Min, draw.Over)
}

func drawEllipseStroke(dst *image.RGBA, rect image.Rectangle, strokeWidth int, fill, stroke color.NRGBA) {
	drawEllipse(dst, rect, stroke)
	if inner := rect.Inset(strokeWidth); inner.Dx() > 0 && inner.Dy() > 0 {
		drawEllipse(dst, inner, fill)
	}
}

func roundedRectCoverage(r image.Rectangle, rad, x, y int) float64 {
	if r.Empty() || x < r.Min.X || x >= r.Max.X || y < r.Min.Y || y >= r.Max.Y {
		return 0
	}
	if rad <= 0 {
		return 1
	}
	cx := max(r.Min.X+rad, min(x, r.Max.X-rad-1))
	cy := max(r.Min.Y+rad, min(y, r.Max.Y-rad-1))
	dist := math.Hypot(float64(x-cx), float64(y-cy))
	return math.Max(0, math.Min(1, float64(rad)+0.5-dist))
}

func drawRoundedFrame(dst *image.RGBA, rect image.Rectangle, radius, thickness int, c color.NRGBA) {
	if thickness > 0 {
		paintRoundedRaster(dst, rect, radius, thickness, c)
	}
}

// drawSoftDropShadow paints a subtle drop shadow exclusively outside rect so
// translucent frosted glass foregrounds stay evenly lit with zero dark bands.
func drawSoftDropShadow(dst *image.RGBA, rect image.Rectangle, radius, dy int, alpha uint8) {
	if rect.Empty() || alpha == 0 {
		return
	}
	outer := image.Rect(rect.Min.X-1, rect.Min.Y+dy, rect.Max.X+1, rect.Max.Y+dy+2)
	inner := rect.Add(image.Pt(0, dy))
	mask := image.NewAlpha(outer)
	for y := outer.Min.Y; y < outer.Max.Y; y++ {
		for x := outer.Min.X; x < outer.Max.X; x++ {
			fgCov := roundedRectCoverage(rect, radius, x, y)
			if fgCov >= 1 {
				continue
			}
			outerCov := roundedRectCoverage(outer, radius+1, x, y)
			innerCov := roundedRectCoverage(inner, radius, x, y)
			sAlpha := math.Max(outerCov*float64(alpha)/2.0, innerCov*float64(alpha))
			outA := sAlpha * (1.0 - fgCov)
			if outA > 0.5 {
				mask.SetAlpha(x, y, color.Alpha{A: uint8(min(255, int(math.Round(outA))))})
			}
		}
	}
	draw.DrawMask(dst, outer, image.NewUniform(color.NRGBA{R: 0, G: 0, B: 0, A: 255}), image.Point{}, mask, outer.Min, draw.Over)
}
