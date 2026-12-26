package overlays

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/ratings"

	"golang.org/x/image/font"

	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

func normalizeSettings(v Settings) Settings {
	if v.RatingStyle == "" {
		v.RatingStyle = "sources"
	}
	if v.Style == "" {
		v.Style = "glass"
	}
	if v.Position == "" {
		v.Position = "bottom"
	}
	if v.Accent == "" {
		v.Accent = "#d4a574"
	}
	if v.Size == "" {
		v.Size = "medium"
	}
	v.Accent = strings.ToLower(v.Accent)
	if len(v.DisabledBadgeSets) > 0 {
		seen := make(map[string]bool, len(v.DisabledBadgeSets))
		clean := make([]string, 0, len(v.DisabledBadgeSets))
		for _, raw := range v.DisabledBadgeSets {
			k := strings.TrimSpace(raw)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			clean = append(clean, k)
		}
		if len(clean) == 0 {
			v.DisabledBadgeSets = nil
		} else {
			v.DisabledBadgeSets = clean
		}
	} else {
		v.DisabledBadgeSets = nil
	}
	return normalizeStudioSettings(v)
}

func validateSettings(v Settings) error {
	seen := make(map[string]bool, len(v.RatingSources))
	for _, id := range v.RatingSources {
		if id == "" || len(id) > 256 || seen[id] {
			return errors.New("choose distinct rating sources")
		}
		seen[id] = true
	}
	switch v.RatingStyle {
	case "sources", "combined":
	default:
		return errors.New("rating style must be sources or combined")
	}
	switch v.Style {
	case "glass", "solid", "minimal":
	default:
		return errors.New("style must be glass, solid, or minimal")
	}
	switch v.Position {
	case "bottom", "top":
	default:
		return errors.New("position must be bottom or top")
	}
	switch v.Size {
	case "small", "medium", "large", "extra-large":
	default:
		return errors.New("size must be small, medium, or large")
	}
	if len(v.Accent) != 7 || v.Accent[0] != '#' {
		return errors.New("accent must be a six-digit hex color")
	}
	if _, err := hex.DecodeString(v.Accent[1:]); err != nil {
		return errors.New("accent must be a six-digit hex color")
	}
	if len(v.DisabledBadgeSets) > 256 {
		return errors.New("too many disabled badge sets")
	}
	for _, k := range v.DisabledBadgeSets {
		if len(k) > 160 {
			return errors.New("disabled badge set key is too long")
		}
	}
	return validateStudioSettings(v)
}

// Each render owns its font face: opentype faces contain mutable glyph buffers.
func (s *Service) renderFace(size float64) (font.Face, error) {
	if s.fontErr != nil {
		return nil, s.fontErr
	}
	options := opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull}
	face, err := opentype.NewFace(s.parsedFont, &options)
	if err != nil {
		return nil, err
	}
	return posterFace{Face: face, source: s.parsedFont, options: options}, nil
}

func rounded(dst *image.RGBA, rect image.Rectangle, radius int, c color.NRGBA) {
	paintRoundedRaster(dst, rect, radius, 0, c)
}

func (s *Service) paintBadges(dst *image.RGBA, labels []string, cfg Settings) error {
	return s.paintBadgesWithRatingMarks(context.Background(), dst, labels, cfg, legacyRatingMarks{})
}

func (s *Service) paintBadgesWithRatingMarks(ctx context.Context, dst *image.RGBA, labels []string, cfg Settings, marks legacyRatingMarks) error {
	if len(labels) == 0 {
		return nil
	}
	size := 18.0
	switch cfg.Size {
	case "small":
		size = 15
	case "large":
		size = 22
	case "extra-large":
		size = 26
	}
	face, err := s.renderFace(size)
	if err != nil {
		return err
	}
	defer face.Close()
	accentBytes, _ := hex.DecodeString(cfg.Accent[1:])
	accent := color.NRGBA{R: accentBytes[0], G: accentBytes[1], B: accentBytes[2], A: 255}
	padding, gap, margin := 13, 8, 22
	markerWidth := 12
	if cfg.HideDot && cfg.Style != "minimal" {
		markerWidth = 0
	}
	height := int(size) + 22
	maxWidth := dst.Bounds().Dx() - 2*margin
	type badge struct {
		run           ratingRun
		x, row, width int
	}
	var badges []badge
	x, row := margin, 0
	if cfg.RatingSources == nil {
		labels = labels[:min(len(labels), 6)]
	}
	for i, label := range labels {
		label = strings.Map(func(r rune) rune {
			if r < 32 {
				return -1
			}
			return r
		}, label)
		run := ratingRun{text: label}
		if j := i - marks.Start; j >= 0 && j < len(marks.Icons) {
			run = ratingRunForLabel(ctx, label, marks.Icons[j])
		}
		if mark := marks.Certification; mark != nil && i == mark.Index {
			if badge := loadCertificationBadge(ctx, mark.Key); badge != nil {
				run = ratingRun{icon: badge, text: mark.Details}
			}
		}
		runes := []rune(run.text)
		availableWidth := maxWidth - 2*padding - markerWidth
		if run.icon != nil {
			w, _, gap := ratingIconSize(face, run.icon)
			availableWidth -= w + gap
		}
		for len(runes) > 0 && font.MeasureString(face, string(runes)).Ceil() > availableWidth {
			runes = runes[:len(runes)-1]
		}
		text := string(runes)
		if text != run.text && len(runes) > 0 {
			text = string(runes[:len(runes)-1]) + "…"
		}
		run.text = text
		width := (ratingLine{run}).width(face) + 2*padding + markerWidth
		if x+width > dst.Bounds().Dx()-margin && x > margin {
			row++
			x = margin
		}
		badges = append(badges, badge{run: run, x: x, row: row, width: width})
		x += width + gap
	}
	totalHeight := (row+1)*height + row*gap
	startY := dst.Bounds().Dy() - margin - totalHeight
	if cfg.Position == "top" {
		startY = margin
	}
	// A restrained scrim under the badges keeps text readable on bright artwork.
	for offset := 0; offset < totalHeight+margin*2; offset++ {
		y := dst.Bounds().Dy() - 1 - offset
		if cfg.Position == "top" {
			y = offset
		}
		alpha := uint8(95 * math.Max(0, 1-float64(offset)/float64(totalHeight+margin*2)))
		draw.Draw(dst, image.Rect(0, y, dst.Bounds().Dx(), y+1), image.NewUniform(color.NRGBA{A: alpha}), image.Point{}, draw.Over)
	}
	for _, b := range badges {
		y := startY + b.row*(height+gap)
		rect := image.Rect(b.x, y, b.x+b.width, y+height)
		ink := color.NRGBA{R: 246, G: 245, B: 241, A: 255}
		switch cfg.Style {
		case "solid":
			rounded(dst, rect, 10, accent)
			ink = readableInk(accent)
			if !cfg.HideDot {
				rounded(dst, image.Rect(b.x+padding, y+height/2-3, b.x+padding+6, y+height/2+3), 3, ink)
			}
		case "minimal":
			// An unboxed label with an accent rule; the scrim supplies contrast.
			draw.Draw(dst, image.Rect(b.x+padding, y+10, b.x+padding+2, y+height-10), image.NewUniform(accent), image.Point{}, draw.Src)
		default:
			rounded(dst, rect, 11, color.NRGBA{R: 255, G: 255, B: 255, A: 75})
			rounded(dst, rect.Inset(1), 10, color.NRGBA{R: 18, G: 24, B: 34, A: 215})
			if !cfg.HideDot {
				rounded(dst, image.Rect(b.x+padding, y+height/2-3, b.x+padding+6, y+height/2+3), 3, accent)
			}
		}
		textX := b.x + padding + markerWidth
		if b.run.icon != nil {
			(ratingLine{b.run}).paint(dst, face, textX, rect, ink, cfg.Style == "minimal")
			continue
		}
		dot := fixed.P(textX, y+(height-face.Metrics().Height.Ceil())/2+face.Metrics().Ascent.Ceil())
		if cfg.Style == "minimal" {
			shadow := font.Drawer{Dst: dst, Src: image.NewUniform(color.NRGBA{A: 200}), Face: face, Dot: dot.Add(fixed.P(0, 1))}
			shadow.DrawString(b.run.text)
		}
		d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
		d.DrawString(b.run.text)
	}
	return nil
}

// Use linear-light luminance, not raw RGB brightness; saturated custom colours
// otherwise choose white ink even when dark text is substantially more legible.
func readableInk(background color.NRGBA) color.NRGBA {
	dark := color.NRGBA{R: 13, G: 20, B: 28, A: 255}
	light := color.NRGBA{R: 246, G: 245, B: 241, A: 255}
	luminance := func(c color.NRGBA) float64 {
		linear := func(v uint8) float64 {
			n := float64(v) / 255
			if n <= .04045 {
				return n / 12.92
			}
			return math.Pow((n+.055)/1.055, 2.4)
		}
		return .2126*linear(c.R) + .7152*linear(c.G) + .0722*linear(c.B)
	}
	bg := luminance(background)
	contrast := func(c color.NRGBA) float64 {
		v := luminance(c)
		return (math.Max(bg, v) + .05) / (math.Min(bg, v) + .05)
	}
	if contrast(dark) >= contrast(light) {
		return dark
	}
	return light
}

// Sample is an original offline illustration. Its fictional facts are deliberately
// separate from Labels, which accepts only observed catalog/release information.
func (s *Service) Sample(cfg Settings) ([]byte, string, error) {
	return s.SampleContext(context.Background(), cfg)
}
func (s *Service) SampleContext(ctx context.Context, cfg Settings) ([]byte, string, error) {
	cfg = normalizeSettings(cfg)
	if err := validateSettings(cfg); err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	s.sampleOnce.Do(func() { s.sampleData, s.sampleErr = s.sampleOriginal() })
	if s.sampleErr != nil {
		return nil, "", s.sampleErr
	}
	fixture := core.Title{Type: core.TypeShow, Year: 2025, Runtime: 48 * time.Minute, ContentRating: "TV-14"}
	facts := Facts{NewSeason: true, Width: 3840, Height: 2160, HDR: true}
	scores := []ratings.Badge{{Source: "imdb", Value: 8.6, Scale: 10}}
	if cfg.RatingSources != nil {
		if registry, err := s.ratingSources(ctx); err == nil {
			scores = nil
			for _, source := range registry.Sources {
				score := ratings.Badge{Source: source.ID, Mark: source.Mark, Value: 8.6, Scale: 10}
				if cfg.RatingSourceFormat == RatingSourceIcon {
					switch source.ID {
					case "tomatoes", "popcorn", "metacritic", "trakt":
						score.Value, score.Scale = 86, 100
					case "letterboxd":
						score.Value, score.Scale = 4.3, 5
					}
				}
				scores = append(scores, score)
			}
			scores = selectPosterRatings(cfg.RatingSources, scores)
		}
	}
	var sets []PluginBadgeSet
	if cfg.RatingSourceFormat == RatingSourceIcon && cfg.RatingSources != nil {
		sets = s.PluginBadgeSets(ctx)
	}
	plan := posterPlan(&fixture, cfg, time.Time{}, facts, scores, sets, nil, "en-US")
	if cfg.UsesStudioCompositor() {
		if !plan.Elements.hasVisualContent(cfg, false) && len(plan.Labels) == 0 {
			return s.sampleData, "image/jpeg", nil
		}
		return s.compositeStudioSized(ctx, s.sampleData, plan.Elements, plan.Labels, nil, cfg, 500)
	}
	if len(plan.Labels) == 0 {
		return s.sampleData, "image/jpeg", nil
	}
	return s.compositeSized(ctx, s.sampleData, plan.Labels, cfg, 500, plan.legacyMarks())
}

func (s *Service) sampleOriginal() ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, 500, 750))
	for y := 0; y < 750; y++ {
		for x := 0; x < 500; x++ {
			glow := math.Exp(-(math.Pow(float64(x-300)/210, 2) + math.Pow(float64(y-240)/210, 2)))
			grain := float64((x*17+y*31)%9) - 4
			img.SetRGBA(x, y, color.RGBA{R: uint8(15 + glow*100 + grain), G: uint8(27 + glow*65 + grain), B: uint8(41 + glow*48 + grain), A: 255})
		}
	}
	// Sunset disk, layered coastal cliffs, and water make a legible poster at any size.
	rounded(img, image.Rect(220, 130, 360, 270), 70, color.NRGBA{R: 239, G: 195, B: 143, A: 255})
	for y := 330; y < 750; y++ {
		for x := 0; x < 500; x++ {
			ridge := 355 + 100*math.Sin(float64(x)/125) + 35*math.Cos(float64(x)/43)
			if float64(y) > ridge {
				img.SetRGBA(x, y, color.RGBA{R: 20, G: 47, B: 57, A: 255})
			}
			ridge2 := 490 + 65*math.Cos(float64(x)/95)
			if float64(y) > ridge2 {
				img.SetRGBA(x, y, color.RGBA{R: 11, G: 31, B: 43, A: 255})
			}
			if y > 580 && y%11 == 0 && x > 170 && x < 390 {
				img.SetRGBA(x, y, color.RGBA{R: 40, G: 58, B: 62, A: 255})
			}
		}
	}
	face, err := s.renderFace(45)
	if err != nil {
		return nil, err
	}
	defer face.Close()
	d := font.Drawer{Dst: img, Src: image.NewUniform(color.NRGBA{R: 244, G: 234, B: 218, A: 255}), Face: face}
	for i, line := range []string{"AFTER", "THE TIDE"} {
		d.Dot = fixed.P((500-font.MeasureString(face, line).Ceil())/2, 460+i*52)
		d.DrawString(line)
	}
	small, err := s.renderFace(11)
	if err != nil {
		return nil, err
	}
	defer small.Close()
	d.Face = small
	caption := "ETHER ORIGINAL ART • SAMPLE FACTS"
	d.Dot = fixed.P((500-font.MeasureString(small, caption).Ceil())/2, 545)
	d.DrawString(caption)
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, img, &jpeg.Options{Quality: 92}); err != nil {
		return nil, err
	}

	return raw.Bytes(), nil
}
