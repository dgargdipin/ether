package overlays

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/ratings"
	"golang.org/x/image/font"
)

//go:embed rating_icons/*.svg
var ratingIconAssets embed.FS

var ratingIconRasterizer = artwork.NewSVGRasterizer()

type ratingIcon struct {
	Score  string
	SVG    string
	Plugin bool
}

func posterRatingIcons(scores []ratings.Badge, sets []PluginBadgeSet, cfg Settings) []ratingIcon {
	if cfg.RatingSourceFormat != RatingSourceIcon || cfg.RatingStyle == "combined" {
		return nil
	}
	var icons []ratingIcon
	for i, score := range scores {
		var svg string
		for _, set := range sets {
			if set.LayerKey == score.Source {
				svg = set.RatingIconSVG
				break
			}
		}
		plugin := svg != ""
		if !plugin {
			svg = builtinRatingIcon(score)
		}
		if svg != "" {
			if icons == nil {
				icons = make([]ratingIcon, len(scores))
			}
			value := formatStudioRatingValue(score, cfg.HideDenominator)
			if cfg.RatingLayout == RatingLayoutInfoStrip && score.Scale > 0 {
				value = fmt.Sprintf("%.0f%%", score.Value/score.Scale*100)
			}
			icons[i] = ratingIcon{Score: value, SVG: svg, Plugin: plugin}
		}
	}
	return icons
}

func builtinRatingIcon(b ratings.Badge) string {
	var name string
	switch b.Source {
	case "tomatoes", "rt_critic":
		name = "rt-rotten"
		if b.State == "certified" {
			name = "rt-certified"
		} else if b.Value >= 0.6*b.Scale {
			name = "rt-fresh"
		}
	case "popcorn", "rt_audience":
		name = "rt-stale"
		if b.Value >= 0.6*b.Scale {
			name = "rt-hot"
		}
	case "mal", "myanimelist":
		name = "myanimelist"
	case "imdb", "metacritic", "letterboxd", "tmdb", "trakt", "anilist", "kitsu":
		name = b.Source
	default:
		return ""
	}
	svg, _ := ratingIconAssets.ReadFile("rating_icons/" + name + ".svg")
	return string(svg)
}

type ratingRun struct {
	text        string
	icon        image.Image
	iconBacking bool
}

type ratingLine []ratingRun

// ratingRunForLabel keeps the original label whenever its mark cannot be rendered.
func ratingRunForLabel(ctx context.Context, label string, icon ratingIcon) ratingRun {
	if icon.SVG != "" {
		data, _, err := ratingIconRasterizer.Rasterize(ctx, "", []byte(icon.SVG), artwork.RasterOptions{Height: 96, Format: "png"})
		if err == nil {
			if img, err := png.Decode(bytes.NewReader(data)); err == nil {
				return ratingRun{text: icon.Score, icon: img, iconBacking: icon.Plugin}
			}
		}
	}
	return ratingRun{text: label}
}

func (e PosterElements) ratingRuns(ctx context.Context) ratingLine {
	runs := make(ratingLine, len(e.RatingLabels))
	for i, label := range e.RatingLabels {
		runs[i] = ratingRunForLabel(ctx, label, e.ratingIcons[i])
	}
	return runs
}

type legacyRatingMarks struct {
	Start         int
	Icons         []ratingIcon
	Certification *legacyCertificationMark `json:",omitempty"`
}

type legacyCertificationMark struct {
	Index   int
	Key     string
	Details string
}

func (p Presentation) legacyMarks() legacyRatingMarks {
	return legacyRatingMarks{Start: p.ratingStart, Icons: p.Elements.ratingIcons, Certification: p.legacyCertification}
}

func primaryRatingLine(e PosterElements, cfg Settings) ratingLine {
	if !cfg.Ratings {
		return nil
	}
	if cfg.RatingStyle != "combined" && len(e.ratingRunsForPaint) > 0 {
		return joinRatingRuns(e.ratingRunsForPaint, " · ")
	}
	if text := primaryRatingText(e, cfg); text != "" {
		return ratingLine{{text: text}}
	}
	return nil
}

// Consolidate adjacent text so Text mode keeps the existing font measurement.
func joinRatingRuns(runs ratingLine, sep string) ratingLine {
	var line ratingLine
	var pending strings.Builder
	for i, run := range runs {
		if i > 0 {
			pending.WriteString(sep)
		}
		if run.icon == nil {
			pending.WriteString(run.text)
			continue
		}
		if pending.Len() > 0 {
			line = append(line, ratingRun{text: pending.String()})
			pending.Reset()
		}
		line = append(line, run)
	}
	if pending.Len() > 0 {
		line = append(line, ratingRun{text: pending.String()})
	}
	return line
}

func ratingIconSize(face font.Face, icon image.Image) (width, height, gap int) {
	h := max(8, face.Metrics().Height.Ceil())
	bounds := icon.Bounds()
	w := max(1, h*bounds.Dx()/bounds.Dy())
	if w > h*5/2 {
		h = max(1, h*(h*5/2)/w)
		w = max(1, h*bounds.Dx()/bounds.Dy())
	}
	return w, h, max(4, face.Metrics().Height.Ceil()/4)
}

func (line ratingLine) width(face font.Face) int {
	var width int
	for _, run := range line {
		if run.icon != nil {
			w, _, gap := ratingIconSize(face, run.icon)
			width += w + gap
		}
		width += font.MeasureString(face, run.text).Ceil()
	}
	return width
}

func (line ratingLine) paint(dst *image.RGBA, face font.Face, x int, band image.Rectangle, ink color.NRGBA, shadow bool) {
	for _, run := range line {
		if run.icon != nil {
			w, h, gap := ratingIconSize(face, run.icon)
			y := band.Min.Y + (band.Dy()-h)/2
			rect := image.Rect(x, y, x+w, y+h)
			if shadow && run.iconBacking {
				rounded(dst, rect.Inset(-1), 3, color.NRGBA{A: 190})
			}
			paintPosterIcon(dst, rect, run.icon)
			x += w + gap
		}
		if shadow {
			drawLeftTextWithShadow(dst, face, run.text, x, band, ink)
		} else {
			drawLeftText(dst, face, run.text, x, band, ink)
		}
		x += font.MeasureString(face, run.text).Ceil()
	}
}
