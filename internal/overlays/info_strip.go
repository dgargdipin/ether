package overlays

import (
	"image"
	"image/color"
	"image/draw"
	"strings"
)

func (s *Service) paintInfoStrip(dst *image.RGBA, e PosterElements, cfg Settings, showsAge bool, sc func(float64) int, scale float64) error {
	var items []ratingLine
	if cfg.ShowAgeRating() && !showsAge && e.ContentRating != "" {
		items = append(items, ratingLine{e.bottomAgeRun})
	}
	if cfg.Ratings {
		for i, label := range e.RatingLabels {
			run := ratingRun{text: label}
			if i < len(e.ratingRunsForPaint) {
				run = e.ratingRunsForPaint[i]
			}
			items = append(items, ratingLine{run})
		}
	}
	if cfg.Details && len(e.DetailParts) > 0 {
		items = append(items, ratingLine{{text: strings.Join(e.DetailParts, " · ")}})
	}
	if len(items) == 0 {
		return nil
	}
	bounds := dst.Bounds()
	margin := sc(16)
	if e.Frame != nil {
		margin = max(margin, sc(float64(cfg.StatusFrame.Thickness+8)))
	}
	bottom := bounds.Max.Y - margin
	if e.Frame != nil && cfg.StatusFrame.Banner == "bottom" {
		bottom = min(bottom, bounds.Max.Y-sc(42))
	}
	band := image.Rect(bounds.Min.X+margin, bottom-sc(31), bounds.Max.X-margin, bottom)
	if band.Empty() {
		return nil
	}
	size := max(5, 24*scale)
	var columns int
	for columns = len(items); columns > 1; columns-- {
		cell := band.Dx() / columns
		face, err := s.renderFace(size)
		if err != nil {
			return err
		}
		fits := true
		for _, item := range items {
			if item.width(face) > cell-sc(5) {
				fits = false
				break
			}
		}
		face.Close()
		if fits {
			break
		}
		// Fit three normal marks on one line before splitting denser selections.
		if columns <= 3 && size > max(5, 17*scale) {
			size = max(5, 17*scale)
			columns++
		}
	}
	rows := (len(items) + columns - 1) / columns
	top := max(bounds.Min.Y, band.Min.Y-(rows-1)*band.Dy()-sc(69))
	for y := top; y < bounds.Max.Y; y++ {
		progress := float64(y-top) / float64(bounds.Max.Y-top)
		draw.Draw(dst, image.Rect(bounds.Min.X, y, bounds.Max.X, y+1),
			image.NewUniform(color.NRGBA{R: 6, G: 8, B: 13, A: uint8(233 * progress * progress * (3 - 2*progress))}),
			image.Point{}, draw.Over)
	}
	face, err := s.renderFace(size)
	if err != nil {
		return err
	}
	defer face.Close()
	for i := 0; i < rows; i++ {
		row := items[i*columns : min((i+1)*columns, len(items))]
		rect := band.Add(image.Pt(0, (i-rows+1)*band.Dy()))
		for j, item := range row {
			center := rect.Min.X + rect.Dx()*(2*j+1)/(2*len(row))
			item.paint(dst, face, center-item.width(face)/2, rect, color.NRGBA{R: 249, G: 250, B: 255, A: 255}, true)
		}
	}
	return nil
}

func numericAgeRun(label, format string) ratingRun {
	run := ratingRun{text: label}
	if format == AgeRatingCheck && strings.HasSuffix(label, "+") {
		run.icon = ageCheckIcon()
	}
	return run
}

func ageCheckIcon() image.Image {
	icon := image.NewRGBA(image.Rect(0, 0, 32, 32))
	drawEllipse(icon, icon.Bounds().Inset(2), color.NRGBA{R: 15, G: 73, B: 54, A: 255})
	drawRoundedFrame(icon, icon.Bounds().Inset(2), 14, 2, color.NRGBA{R: 109, G: 232, B: 173, A: 255})
	for i := 0; i <= 6; i++ {
		drawEllipse(icon, image.Rect(7+i, 13+i, 11+i, 17+i), color.NRGBA{R: 235, G: 255, B: 243, A: 255})
	}
	for i := 0; i <= 10; i++ {
		drawEllipse(icon, image.Rect(13+i, 19-i, 17+i, 23-i), color.NRGBA{R: 235, G: 255, B: 243, A: 255})
	}
	return icon
}
