package overlays

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

type StatusFrame struct {
	Enabled   bool   `json:"enabled"`
	Thickness int    `json:"thickness"`
	Radius    int    `json:"radius"`
	Shadow    bool   `json:"shadow"`
	Banner    string `json:"banner"`
	Coming    string `json:"coming,omitempty"`
	Expected  string `json:"expected,omitempty"`
	Waiting   string `json:"waiting,omitempty"`
	New       string `json:"new,omitempty"`
}

func (f *StatusFrame) active() bool { return f != nil && f.Enabled }

func (f *StatusFrame) validate() error {
	if !f.active() {
		return nil
	}
	if f.Thickness < 2 || f.Thickness > 24 || f.Radius < 0 || f.Radius > 48 {
		return errors.New("invalid status frame size")
	}
	if f.Banner != "top" && f.Banner != "bottom" {
		return errors.New("invalid status frame banner position")
	}
	for _, c := range []string{f.Coming, f.Expected, f.Waiting, f.New} {
		if c != "" && !validHexColor(c) {
			return errors.New("invalid status frame color")
		}
	}
	return nil
}

type frameEvidenceKey struct{}

type frameEvidence struct {
	awaiting bool
	playable bool
}

func (s *Service) withFrameEvidence(ctx context.Context, titles []core.Title) context.Context {
	if s.o.ReleaseEvidence == nil {
		return ctx
	}
	previous, _ := ctx.Value(frameEvidenceKey{}).(map[core.RatingKey]frameEvidence)
	var missing []core.Title
	for _, title := range titles {
		if _, prepared := previous[title.Key]; !prepared && !title.Key.IsPluginKey() && (title.Type == core.TypeMovie || title.Type == core.TypeShow) {
			missing = append(missing, title)
		}
	}
	if len(missing) == 0 {
		return ctx
	}
	cfg, _ := s.resolvedSettings(ctx)
	if !cfg.StatusFrame.active() {
		return ctx
	}
	awaiting, playable := s.o.ReleaseEvidence(ctx, missing)
	next := make(map[core.RatingKey]frameEvidence, len(previous)+len(missing))
	for key, evidence := range previous {
		next[key] = evidence
	}
	for _, title := range missing {
		next[title.Key] = frameEvidence{awaiting[title.Key], playable[title.Key]}
	}
	return context.WithValue(ctx, frameEvidenceKey{}, next)
}

type frameMark struct {
	releaseDate time.Time
	Label       string
	Fallback    string
	Color       string
}

func (f *StatusFrame) mark(t *core.Title, now time.Time, state frameEvidence, lang string) *frameMark {
	if !f.active() || (t.Type != core.TypeMovie && t.Type != core.TypeShow) || t.Key.IsPluginKey() {
		return nil
	}
	locale := rowtext.Locale(lang)
	mark := func(source, configured, standard string) *frameMark {
		if configured == "" {
			configured = standard
		}
		return &frameMark{Label: rowtext.Phrase(source, locale), Fallback: source, Color: configured}
	}
	expected := func(date time.Time) *frameMark {
		result := mark("Expected {date}", f.Expected, "#C62542")
		result.releaseDate = date
		result.Fallback = "Expected " + rowtext.RelativeReleaseDate(date, now, "en")
		result.Label = rowtext.Template("Expected {date}", "date", rowtext.RelativeReleaseDate(date, now, locale)).
			Render(locale, result.Fallback)
		return result
	}
	if !state.playable {
		if t.IsFutureRelease(now) {
			if !t.Released.After(now.AddDate(0, 0, 7)) {
				return expected(t.Released)
			}
			result := mark("Coming soon", f.Coming, "#C62542")
			result.releaseDate = t.Released
			return result
		}
		if state.awaiting {
			if t.HomeReleased.After(now) {
				return expected(t.HomeReleased)
			}
			return mark("Not available yet", f.Waiting, "#7738A3")
		}
	}
	if added := time.Unix(t.CatalogAddedAt, 0); t.CatalogAddedAt > 0 && !added.After(now) && now.Before(added.AddDate(0, 0, 7)) && t.IsReleased(now) {
		return mark("Newly added", f.New, "#116C57")
	}
	return nil
}

func numericAge(label, country string) string {
	age := -1
	if country == "" || country == "US" {
		switch strings.ToUpper(label) {
		case "R", "TV-MA", "NC-17":
			age = 17
		case "TV-14":
			age = 14
		case "TV-Y7", "TV-Y7-FV":
			age = 7
		}
	}
	if age < 0 {
		for _, field := range strings.FieldsFunc(label, func(r rune) bool { return !unicode.IsDigit(r) }) {
			if n, err := strconv.Atoi(field); err == nil && n <= 21 {
				age = n
				break
			}
		}
	}
	if age < 0 {
		level := contentrating.Parse(contentrating.Qualify(country, label)).Level
		// A parental-guidance certificate without a stated age is still
		// guidance. Keep its official text rather than inventing a minimum.
		if level != contentrating.Parental {
			age = level.Age()
		}
	}
	if age < 0 {
		return label
	}
	return fmt.Sprintf("%d+", age)
}

type statusFrameLayout struct {
	thickness int
	radius    int
	inset     int
	band      image.Rectangle
}

var statusFrameShadowAlphas = [...]uint8{65, 38, 15}

func (f *StatusFrame) layout(bounds image.Rectangle, sc func(float64) int, scale float64) statusFrameLayout {
	layout := statusFrameLayout{
		thickness: sc(float64(f.Thickness)),
		radius:    min(bounds.Dx()/2, bounds.Dy()/2, int(float64(f.Radius)*scale)),
	}
	layout.inset = layout.thickness
	if f.Shadow {
		layout.inset += len(statusFrameShadowAlphas) * sc(2)
	}
	// Keep the top-left clear for rank artwork, including small pill badges.
	left := max(sc(75), layout.radius)
	right := max(sc(36), layout.radius)
	if left+right < bounds.Dx() {
		layout.band = image.Rect(bounds.Min.X+left, bounds.Min.Y, bounds.Max.X-right, bounds.Min.Y+sc(39))
		if f.Banner == "bottom" {
			layout.band = layout.band.Add(image.Pt(0, bounds.Dy()-layout.band.Dy()))
		}
	}
	return layout
}

func (s *Service) paintStatusFrame(dst *image.RGBA, f *StatusFrame, mark *frameMark, sc func(float64) int, scale float64) error {
	bounds := dst.Bounds()
	layout := f.layout(bounds, sc, scale)
	thickness, radius := layout.thickness, layout.radius
	ink := parseHexAccent(mark.Color)
	if f.Shadow {
		for i, alpha := range statusFrameShadowAlphas {
			inset := thickness + i*sc(2)
			drawRoundedFrame(dst, bounds.Inset(inset), max(0, radius-inset), sc(2), color.NRGBA{A: alpha})
		}
	}
	drawRoundedFrame(dst, bounds, radius, thickness, ink)
	band := layout.band
	if band.Empty() {
		return nil
	}
	rounded(dst, band, sc(8), ink)
	join := band
	if f.Banner == "bottom" {
		join.Min.Y = join.Max.Y - thickness
	} else {
		join.Max.Y = join.Min.Y + thickness
	}
	draw.Draw(dst, join, image.NewUniform(ink), image.Point{}, draw.Over)

	label := strings.ToUpper(mark.Label)
	gap := fixed.Int26_6(48 * scale)
	for size := max(8, 22*scale); size >= 4; size-- {
		face, text, err := s.ribbonFace(size, label, strings.ToUpper(mark.Fallback))
		if err != nil {
			return err
		}
		width := fixed.Int26_6(0)
		runes := []rune(text)
		for _, r := range runes {
			advance, _ := face.GlyphAdvance(r)
			width += advance
		}
		width += fixed.Int26_6(max(0, len(runes)-1)) * gap
		if width.Ceil() <= band.Dx()-2*sc(10) && face.Metrics().Height.Ceil() <= band.Dy() {
			fg := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
			linear := func(c uint8) float64 {
				v := float64(c) / 255
				if v <= .04045 {
					return v / 12.92
				}
				return math.Pow((v+.055)/1.055, 2.4)
			}
			if .2126*linear(ink.R)+.7152*linear(ink.G)+.0722*linear(ink.B) > .179 {
				fg = color.NRGBA{A: 255}
			}
			d := font.Drawer{Dst: dst, Src: image.NewUniform(fg), Face: face,
				Dot: fixed.P(band.Min.X+(band.Dx()-width.Ceil())/2, baselineY(face, band))}
			for _, r := range runes {
				d.DrawString(string(r))
				d.Dot.X += gap
			}
			face.Close()
			break
		}
		face.Close()
	}
	return nil
}
