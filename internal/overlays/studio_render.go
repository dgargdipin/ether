package overlays

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"strings"

	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// PosterElements carries structured, truthful facts for studio layout placement
// without requiring fragile string parsing of flattened labels.
type PosterElements struct {
	titleFallback      string
	CreditsFallback    string     `json:"creditsFallback,omitempty"`
	CreditsLabel       string     `json:"creditsLabel,omitempty"`
	Frame              *frameMark `json:"frame,omitempty"`
	networkImage       image.Image
	networkDigest      [32]byte
	statusFallback     string
	StatusColor        string   `json:"statusColor,omitempty"`
	StatusLabels       []string `json:"statusLabels,omitempty"`
	QualityTokens      []string `json:"qualityTokens,omitempty"`
	RatingLabels       []string `json:"ratingLabels,omitempty"`
	ratingIcons        []ratingIcon
	ratingRunsForPaint ratingLine
	certificationBadge string
	certificationImage image.Image
	bottomAgeRun       ratingRun
	DetailParts        []string `json:"detailParts,omitempty"` // Year and runtime only; ContentRating is stored separately to prevent duplication.
	PluginLabels       []string `json:"pluginLabels,omitempty"`
	NumericScore       float64  `json:"numericScore,omitempty"`
	ContentRating      string   `json:"contentRating,omitempty"`
	Year               int      `json:"year,omitempty"`
	Genre              string   `json:"genre,omitempty"`
}

// score100 is the averaged score out of 100, 0 when there is none.
func (e PosterElements) score100() int {
	return int(math.Round(e.NumericScore * 10))
}

func (e PosterElements) hasVisualContent(cfg Settings, hasLogo bool) bool {
	visible := func(id string) bool {
		return cfg.Canvas == nil || !cfg.Canvas.isHidden(id)
	}
	if cfg.usesLandscapeLook() {
		shade := cfg.Canvas.LandscapeLook.Shade
		if (shade == "black" || shade == "colored") && visible("landscape-shade") {
			return true
		}
		if visible("ratings") && cfg.Details && cfg.RatingLayout != RatingLayoutOff && e.Genre != "" {
			return true
		}
	}
	if cfg.Layers.hasFraming() || (visible("vignette") && cfg.Layers.hasVisibleShade()) {
		return true
	}
	if e.Frame != nil || (visible("ratings") && cfg.RatingLayout == RatingLayoutInfoStrip && cfg.ShowAgeRating() && e.ContentRating != "") {
		return true
	}
	if (hasLogo || e.titleFallback != "") && visible("logo") && cfg.ArtworkMode == ArtworkModeTextless {
		return true
	}
	if visible("vignette") && (cfg.Vignette == VignetteDark || cfg.Vignette == VignetteTinted) {
		return true
	}
	if e.CreditsLabel != "" && cfg.showsCreditsLayer() {
		return true
	}
	if e.networkImage != nil && cfg.hasNetworkLayer() && visible("network") {
		return true
	}
	if visible("ribbon") && cfg.Status && cfg.RibbonShape != RibbonShapeOff {
		if (cfg.networkRibbon() && e.networkImage != nil) || len(e.StatusLabels) > 0 ||
			((cfg.RibbonTrigger == "" || cfg.RibbonTrigger == RibbonTriggerAutomatic) && len(e.PluginLabels) > 0) ||
			(cfg.RibbonTrigger == RibbonTriggerCustom && sanitizeLabel(cfg.RibbonText) != "") {
			return true
		}
	}
	if visible("marks") && cfg.Quality && cfg.QualityStyle != QualityStyleOff {
		if len(e.QualityTokens) > 0 || (cfg.ShowAgeRating() && (cfg.QualityStyle == QualityStyleAgeOnly || cfg.QualityStyle == QualityStyleQualityAge) && strings.TrimSpace(e.ContentRating) != "") {
			return true
		}
	}
	if cfg.ShowAgeRating() && cfg.Canvas != nil && cfg.Canvas.hasVisibleAgeObject() && strings.TrimSpace(e.ContentRating) != "" {
		return true
	}
	if visible("ratings") && cfg.Ratings && cfg.RatingLayout != RatingLayoutOff && (len(e.RatingLabels) > 0 || e.NumericScore > 0) {
		return true
	}
	if visible("ratings") && cfg.Details && cfg.RatingLayout != RatingLayoutOff && (len(e.DetailParts) > 0 || strings.TrimSpace(e.ContentRating) != "") {
		return true
	}
	if cfg.Canvas != nil && cfg.Canvas.hasVisibleCustomElements() {
		return true
	}
	return false
}

// bottomDetailParts builds the bottom-line metadata parts (year, runtime, and
// optionally content rating) while guaranteeing content rating is omitted if
// the top corner mark already displays it.
func bottomDetailParts(elements PosterElements, cfg Settings, ageAlreadyShown bool) []string {
	if !cfg.Details {
		return nil
	}
	parts := append([]string{}, elements.DetailParts...)
	if !ageAlreadyShown && cfg.ShowAgeRating() && strings.TrimSpace(elements.ContentRating) != "" {
		parts = append(parts, strings.TrimSpace(elements.ContentRating))
	}
	return parts
}

// bottomDetailLine preserves the original text run when there is no badge.
func bottomDetailLine(elements PosterElements, cfg Settings, ageAlreadyShown bool) ratingLine {
	parts := bottomDetailParts(elements, cfg, ageAlreadyShown)
	if len(parts) == 0 {
		return nil
	}
	if elements.bottomAgeRun.icon == nil || ageAlreadyShown || !cfg.ShowAgeRating() || strings.TrimSpace(elements.ContentRating) == "" {
		return ratingLine{{text: strings.Join(parts, " · ")}}
	}
	line := ratingLine{elements.bottomAgeRun}
	if len(parts) > 1 {
		line = append(ratingLine{{text: strings.Join(parts[:len(parts)-1], " · ") + " · "}}, line...)
	}
	return line
}

// canonicalQualityTokens returns verified quality tokens in strict priority
// order: resolution first (never dropped), HDR flavour second, audio third.
func canonicalQualityTokens(tokens []string) []string {
	var res, hdr, audio string
	var other []string
	for _, raw := range tokens {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		upper := strings.ToUpper(tok)
		switch upper {
		case "4K", "1080P", "720P", "SD":
			if res == "" {
				res = tok
			}
		case "DV", "HDR", "HDR10", "HDR10+":
			if hdr == "" {
				hdr = upper
			}
		case "ATMOS", "DTS:X":
			if audio == "" {
				audio = upper
			}
		default:
			other = append(other, tok)
		}
	}
	var out []string
	if res != "" {
		out = append(out, res)
	}
	if hdr != "" {
		out = append(out, hdr)
	}
	if audio != "" {
		out = append(out, audio)
	}
	out = append(out, other...)
	return out
}

type qualityCandidate struct {
	tokens []string
	age    string
}

// qualityDropCandidates returns progressively more compact quality token sets
// following the fixed drop order: Atmos first, then HDR flavour, then age (when
// resolution is present), NEVER dropping resolution.
func qualityDropCandidates(tokens []string, age string) []qualityCandidate {
	canon := canonicalQualityTokens(tokens)
	age = strings.TrimSpace(age)
	if len(canon) == 0 {
		if age != "" {
			return []qualityCandidate{{age: age}}
		}
		return nil
	}
	var out []qualityCandidate
	add := func(toks []string, a string) {
		key := strings.Join(toks, "|") + "#" + a
		for _, prev := range out {
			if strings.Join(prev.tokens, "|")+"#"+prev.age == key {
				return
			}
		}
		cp := append([]string{}, toks...)
		out = append(out, qualityCandidate{tokens: cp, age: a})
	}
	add(canon, age)
	// Step 1: drop audio (Atmos) first.
	noAudio := make([]string, 0, len(canon))
	for _, tok := range canon {
		u := strings.ToUpper(tok)
		if u == "ATMOS" || u == "DTS:X" {
			continue
		}
		noAudio = append(noAudio, tok)
	}
	if len(noAudio) > 0 {
		add(noAudio, age)
	}
	// Step 2: drop HDR flavour second, keeping resolution intact.
	resOnly := make([]string, 0, 1)
	for _, tok := range noAudio {
		u := strings.ToUpper(tok)
		if u == "DV" || u == "HDR" || u == "HDR10" || u == "HDR10+" {
			continue
		}
		resOnly = append(resOnly, tok)
	}
	if len(resOnly) == 0 {
		resOnly = []string{canon[0]}
	}
	add(resOnly, age)
	// Step 3: if age was combined with quality, allow dropping age from top corner
	// (so bottom bar carries it cleanly) while still preserving resolution.
	if age != "" {
		add(resOnly, "")
	}
	return out
}

// topZonePlan holds exact measured bounds for both top-zone elements so they
// are guaranteed never to overlap on any preset or poster width.
type topZonePlan struct {
	ribbonLogo        image.Image
	ribbonStatusColor string
	ribbonFallback    string
	ribbonText        string
	ribbonShape       string
	ribbonRect        image.Rectangle
	ribbonFontSize    float64
	ribbonSample      bool

	qualityStyle       string
	qualityTokens      []string
	qualityAge         string
	qualityCertificate image.Image
	qualityRect        image.Rectangle
	qualityFont        float64
	qualityScale       float64
	qualityLineFonts   []float64
	qualityText        string
	qualityChips       []string
	qualityPadX        int
	qualitySplitX      int
	qualitySample      bool
	showsAge           bool

	standaloneAgeRect image.Rectangle
}

func sampleRibbonText(cfg Settings) string {
	if custom := sanitizeLabel(cfg.RibbonText); custom != "" {
		return custom
	}
	switch cfg.RibbonTrigger {
	case RibbonTriggerLeaving:
		return "LEAVING SOON"
	case RibbonTriggerTopRated:
		return "TOP RATED"
	case RibbonTriggerQuality:
		return "4K UHD"
	case RibbonTriggerCollection, RibbonTriggerCustom:
		return "FEATURED"
	default:
		return "NEW RELEASE"
	}
}

func (s *Service) planTopZone(w, h int, elements PosterElements, cfg Settings, scale float64) (topZonePlan, error) {
	return s.planTopZoneWithPreview(w, h, elements, cfg, scale, false, false)
}

func (s *Service) planTopZoneWithPreview(w, h int, elements PosterElements, cfg Settings, scale float64, isPreview, standaloneAgeActive bool) (topZonePlan, error) {
	var plan topZonePlan
	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
	margin := max(10, sc(18))
	gutter := max(8, sc(10))

	// 1. Measure ribbon (higher visual anchor priority at the top edge).
	ribbonShape := cfg.RibbonShape
	if ribbonShape == "" {
		ribbonShape = RibbonShapePill
	}
	if cfg.Status && ribbonShape != RibbonShapeOff {
		ribbonText := ""
		automatic := cfg.RibbonTrigger == "" || cfg.RibbonTrigger == RibbonTriggerAutomatic
		if len(elements.StatusLabels) > 0 {
			ribbonText = sanitizeLabel(elements.StatusLabels[0])
		} else if cfg.RibbonTrigger == RibbonTriggerCustom && sanitizeLabel(cfg.RibbonText) != "" {
			ribbonText = sanitizeLabel(cfg.RibbonText)
		} else if automatic && len(elements.PluginLabels) > 0 {
			ribbonText = sanitizeLabel(elements.PluginLabels[0])
		}
		var ribbonLogo image.Image
		if cfg.networkRibbon() && (automatic || ribbonText != "") {
			ribbonLogo = elements.networkImage
		}
		if cfg.RibbonContent == RibbonContentNetwork {
			ribbonText = ""
		}
		if ribbonText == "" && ribbonLogo == nil && isPreview && !cfg.networkRibbon() && cfg.RibbonTrigger != RibbonTriggerStatus {
			ribbonText = sampleRibbonText(cfg)
			plan.ribbonSample = true
		}
		if ribbonText != "" || ribbonLogo != nil {
			plan.ribbonLogo = ribbonLogo
			plan.ribbonStatusColor = elements.StatusColor
			plan.ribbonFallback = elements.statusFallback
			plan.ribbonText = ribbonText
			plan.ribbonShape = ribbonShape
			switch ribbonShape {
			case RibbonShapeTop:
				fs := math.Max(10.5, 13*scale)
				sh := max(24, sc(34))
				plan.ribbonFontSize = fs
				plan.ribbonRect = image.Rect(0, 0, w, sh)
			case RibbonShapeBottom:
				fs := math.Max(10.5, 13*scale)
				sh := max(24, sc(34))
				plan.ribbonFontSize = fs
				plan.ribbonRect = image.Rect(0, h-sh, w, h)
			case RibbonShapeNotch:
				fs := math.Max(10.5, 13.5*scale)
				face, err := s.renderFace(fs)
				if err != nil {
					return plan, err
				}
				tw := font.MeasureString(face, ribbonText).Ceil()
				face.Close()
				padX := max(14, sc(22))
				nh := max(24, sc(34))
				nw := min(w-2*margin, tw+2*padX)
				x0 := (w - nw) / 2
				plan.ribbonFontSize = fs
				plan.ribbonRect = image.Rect(x0, 0, x0+nw, nh)
			case RibbonShapeBanner:
				fs := math.Max(10.5, 13*scale)
				face, err := s.renderFace(fs)
				if err != nil {
					return plan, err
				}
				tw := font.MeasureString(face, ribbonText).Ceil()
				face.Close()
				padX := max(18, sc(28))
				bh := max(25, sc(34))
				bw := min(w-2*margin, tw+2*padX)
				x0 := (w - bw) / 2
				plan.ribbonFontSize = fs
				plan.ribbonRect = image.Rect(x0, margin, x0+bw, margin+bh)
			case RibbonShapeSash:
				fs := math.Max(10, 12*scale)
				plan.ribbonFontSize = fs
				// Diagonal top-left sash occupies the upper-left corner; across the
				// top badge band its outer edge clears ~136*scale horizontally.
				sashClear := min(w/2, max(96, sc(136)))
				plan.ribbonRect = image.Rect(0, 0, sashClear, sashClear)
			default:
				fs := math.Max(10.5, 13*scale)
				face, err := s.renderFace(fs)
				if err != nil {
					return plan, err
				}
				tw := font.MeasureString(face, ribbonText).Ceil()
				face.Close()
				padX := max(12, sc(16))
				ph := max(24, sc(32))
				pw := min(w-2*margin, tw+2*padX)
				plan.ribbonFontSize = fs
				plan.ribbonRect = image.Rect(margin, margin, margin+pw, margin+ph)
			}
			if ribbonLogo != nil && ribbonShape != RibbonShapeSash {
				r := plan.ribbonRect
				r.Max.Y = r.Min.Y + max(r.Dy(), sc(48))
				if ribbonShape == RibbonShapeBottom {
					r = r.Add(image.Pt(0, h-r.Max.Y))
				}
				if r.Dx() < min(w-2*margin, sc(112)) {
					r.Max.X = r.Min.X + min(w-2*margin, sc(112))
					if ribbonShape == RibbonShapeNotch || ribbonShape == RibbonShapeBanner {
						r = r.Add(image.Pt((w-r.Dx())/2-r.Min.X, 0))
					}
				}
				plan.ribbonRect = r
			}
		}
	}

	// 2. Measure quality & age mark and enforce collision-free placement.
	qStyle := cfg.QualityStyle
	if qStyle == "" || qStyle == QualityStylePills {
		qStyle = QualityStyleEdgePill
	}
	if !cfg.Quality || qStyle == QualityStyleOff {
		return plan, nil
	}
	tokens := canonicalQualityTokens(elements.QualityTokens)
	age := ""
	certificate := elements.certificationImage
	if cfg.ShowAgeRating() && !standaloneAgeActive && (qStyle == QualityStyleQualityAge || qStyle == QualityStyleAgeOnly) {
		age = strings.TrimSpace(elements.ContentRating)
	}
	if qStyle == QualityStyleAgeOnly {
		tokens = nil
	}
	if isPreview {
		if qStyle != QualityStyleAgeOnly && len(tokens) == 0 {
			tokens = []string{"4K", "DV", "ATMOS"}
			plan.qualitySample = true
		}
		if cfg.ShowAgeRating() && !standaloneAgeActive && (qStyle == QualityStyleAgeOnly || qStyle == QualityStyleQualityAge) && age == "" {
			age = "PG-13"
			if cfg.isNumericAgeRating() {
				age = "13+"
			}
			plan.qualitySample = true
		}
	}
	if len(tokens) == 0 && age == "" {
		return plan, nil
	}

	qualityMargin, qualityY, bookmarkY := margin, margin, 0
	framePlacement := cfg.Canvas.objectPlacement("status-frame")
	if elements.Frame != nil && cfg.StatusFrame.active() && !framePlacement.Hidden && (framePlacement.Opacity == nil || *framePlacement.Opacity > 0) {
		frame := cfg.StatusFrame.layout(image.Rect(0, 0, w, h), sc, scale)
		qualityMargin = max(margin, frame.inset+gutter)
		qualityY = max(qualityMargin, frame.radius)
		if cfg.StatusFrame.Banner == "top" && !frame.band.Empty() {
			qualityY = max(qualityY, frame.band.Max.Y+gutter)
		}
		bookmarkY = qualityY
	}

	// Bottom strips do not occupy the top edge, so top-right marks have full width.
	topRibbonRect := plan.ribbonRect
	if plan.ribbonShape == RibbonShapeBottom || (bookmarkY > 0 && qualityY >= topRibbonRect.Max.Y+gutter) {
		topRibbonRect = image.Rectangle{}
	}

	qualityRight := w - qualityMargin
	availFullW := qualityRight - qualityMargin
	availBesideW := availFullW
	if !topRibbonRect.Empty() {
		availBesideW = min(availFullW, qualityRight-topRibbonRect.Max.X-gutter)
	}

	// Bookmark hangs from the top edge or below a release frame. Measure each
	// line against the available width before dropping optional tokens.
	if qStyle == QualityStyleBookmark {
		minBW := max(56, sc(76))
		padX := max(8, sc(11))
		maxBW := min(max(minBW, sc(126)), availBesideW)
		cands := qualityDropCandidates(tokens, "")
		if maxBW >= minBW {
			for _, cand := range cands {
				// First measure natural token widths so the bookmark flag expands cleanly to fit tokens like "1080p".
				neededW := minBW
				for i, tok := range cand.tokens {
					fs := bookmarkLineFontSize(i, scale)
					face, err := s.renderFace(fs)
					if err != nil {
						return plan, err
					}
					tw := font.MeasureString(face, tok).Ceil()
					face.Close()
					if wNeed := tw + 2*padX; wNeed > neededW {
						neededW = wNeed
					}
				}
				bw := min(maxBW, neededW)
				maxLineW := max(16, bw-2*padX)
				lineFonts := make([]float64, len(cand.tokens))
				allFit := true
				for i, tok := range cand.tokens {
					baseFS := bookmarkLineFontSize(i, scale)
					minFS := math.Max(8.5, 9.2*scale)
					chosenFS := baseFS
					fitsTok := false
					for _, mult := range []float64{1.0, 0.9, 0.82, 0.74, 0.66} {
						tryFS := math.Max(minFS, baseFS*mult)
						face, err := s.renderFace(tryFS)
						if err != nil {
							return plan, err
						}
						tw := font.MeasureString(face, tok).Ceil()
						face.Close()
						chosenFS = tryFS
						if tw <= maxLineW {
							fitsTok = true
							break
						}
					}
					lineFonts[i] = chosenFS
					if !fitsTok {
						allFit = false
						break
					}
				}
				if !allFit && len(cand.tokens) > 1 {
					continue
				}
				bh := bookmarkHeight(len(cand.tokens), scale)
				bmRect := image.Rect(qualityRight-bw, bookmarkY, qualityRight, bookmarkY+bh)
				if topRibbonRect.Empty() || !bmRect.Overlaps(topRibbonRect.Inset(-gutter)) {
					plan.qualityStyle = QualityStyleBookmark
					plan.qualityTokens = cand.tokens
					plan.qualityLineFonts = lineFonts
					plan.qualityRect = bmRect
					return plan, nil
				}
				break
			}
		}
		if len(cands) > 0 {
			// If a full-width top strip or wide centered notch touches the top-right
			// bookmark, fall through to a clean right-aligned pill placed below the
			// ribbon so all quality facts remain visible with zero overlap.
			qStyle = QualityStyleEdgePill
		}
	}

	// Pill / icon-row / split-pill / shield placement solver:
	// Pass A: try full facts beside the ribbon at y=margin (1.0x then 0.88x).
	// Pass B: for a centered notch, banner, or top strip, move cleanly below the
	//         ribbon band BEFORE dropping any quality fact (full width available!).
	// Pass C: drop optional tokens in fixed order (Atmos -> HDR -> age, NEVER
	//         resolution) until it fits cleanly without overlapping topRibbonRect.
	tryMeasure := func(style string, cand qualityCandidate, fontScale float64, maxW int) (width, height, padX, splitX int, fs float64, text string, chips []string, ok bool, err error) {
		switch style {
		case QualityStyleIconRow:
			if len(cand.tokens) == 0 {
				return 0, 0, 0, 0, 0, "", nil, false, nil
			}
			fs = math.Max(9.5, 11.5*scale*fontScale)
			face, ferr := s.renderFace(fs)
			if ferr != nil {
				return 0, 0, 0, 0, 0, "", nil, false, ferr
			}
			defer face.Close()
			gap := max(4, sc(6*fontScale))
			padX = max(7, sc(10*fontScale))
			height = max(22, sc(28*fontScale))
			totalW := 0
			for i, tok := range cand.tokens {
				cw := font.MeasureString(face, tok).Ceil() + 2*padX
				if i > 0 {
					totalW += gap
				}
				totalW += cw
			}
			return totalW, height, padX, 0, fs, "", cand.tokens, totalW <= maxW, nil
		case QualityStyleMediaBadges:
			if len(cand.tokens) == 0 {
				return 0, 0, 0, 0, 0, "", nil, false, nil
			}
			fs = math.Max(10, 16*scale*fontScale)
			face, ferr := s.renderFace(fs)
			if ferr != nil {
				return 0, 0, 0, 0, 0, "", nil, false, ferr
			}
			defer face.Close()
			gap := max(4, sc(6*fontScale))
			padX = max(6, sc(8*fontScale))
			height = max(36, sc(42*fontScale))
			minTileW := max(36, sc(46*fontScale))
			totalW := 0
			for i, tok := range cand.tokens {
				tw := qualityInlineWidth(face, tok, max(14, sc(16*fontScale)), max(3, sc(5*fontScale))) + 2*padX
				cw := max(minTileW, tw)
				if i > 0 {
					totalW += gap
				}
				totalW += cw
			}
			return totalW, height, padX, 0, fs, "", cand.tokens, totalW <= maxW, nil
		case QualityStyleGlassStack:
			if len(cand.tokens) == 0 {
				return 0, 0, 0, 0, 0, "", nil, false, nil
			}
			fs = math.Max(10, 14*scale*fontScale)
			face, ferr := s.renderFace(fs)
			if ferr != nil {
				return 0, 0, 0, 0, 0, "", nil, false, ferr
			}
			defer face.Close()
			padX = max(7, sc(9*fontScale))
			rowH := max(21, sc(26*fontScale))
			vGap := max(4, sc(5*fontScale))
			iconH := max(11, sc(13*fontScale))
			iconGap := max(4, sc(5*fontScale))
			maxRowW := 0
			for _, tok := range cand.tokens {
				rw := qualityInlineWidth(face, tok, iconH, iconGap) + 2*padX
				if rw > maxRowW {
					maxRowW = rw
				}
			}
			totalH := len(cand.tokens)*rowH + (len(cand.tokens)-1)*vGap
			return maxRowW, totalH, padX, 0, fs, "", cand.tokens, maxRowW <= maxW, nil
		case QualityStyleMinimalIcons:
			if len(cand.tokens) == 0 {
				return 0, 0, 0, 0, 0, "", nil, false, nil
			}
			fs = math.Max(10, 14*scale*fontScale)
			face, ferr := s.renderFace(fs)
			if ferr != nil {
				return 0, 0, 0, 0, 0, "", nil, false, ferr
			}
			defer face.Close()
			itemGap := max(8, sc(11*fontScale))
			height = max(20, sc(25*fontScale))
			iconH := max(12, sc(14*fontScale))
			iconGap := max(3, sc(4*fontScale))
			totalW := 0
			for i, tok := range cand.tokens {
				iw := qualityInlineWidth(face, tok, iconH, iconGap)
				if i > 0 {
					totalW += itemGap
				}
				totalW += iw
			}
			return totalW, height, iconGap, 0, fs, "", cand.tokens, totalW <= maxW, nil
		case QualityStyleAgeOnly:
			ageLabel := strings.ToUpper(strings.TrimSpace(cand.age))
			if ageLabel == "" {
				return 0, 0, 0, 0, 0, "", nil, false, nil
			}
			fs = math.Max(10.5, 13.5*scale*fontScale)
			face, ferr := s.renderFace(fs)
			if ferr != nil {
				return 0, 0, 0, 0, 0, "", nil, false, ferr
			}
			defer face.Close()
			padX = max(10, sc(14*fontScale))
			height = max(25, sc(33*fontScale))
			width = max(height, (ratingLine{numericAgeRun(ageLabel, cfg.AgeRatingFormat)}).width(face)+2*padX)
			if certificate != nil {
				width = certificationWidth(certificate, height)
			}
			return width, height, padX, 0, fs, ageLabel, nil, width <= maxW, nil
		case QualityStyleQualityAge:
			if len(cand.tokens) > 0 && cand.age != "" {
				fs = math.Max(9.5, 12*scale*fontScale)
				face, ferr := s.renderFace(fs)
				if ferr != nil {
					return 0, 0, 0, 0, 0, "", nil, false, ferr
				}
				defer face.Close()
				leftText := strings.Join(cand.tokens, " · ")
				ageLabel := strings.ToUpper(strings.TrimSpace(cand.age))
				padX = max(9, sc(12*fontScale))
				innerGap := max(7, sc(10*fontScale))
				height = max(23, sc(31*fontScale))
				leftW := padX + font.MeasureString(face, leftText).Ceil() + innerGap
				rightW := innerGap + (ratingLine{numericAgeRun(ageLabel, cfg.AgeRatingFormat)}).width(face) + padX
				if certificate != nil {
					rightW = certificationWidth(certificate, height-6) + 8
				} else if cfg.studioAgeStyle() != "" {
					rightW = max(height, rightW) + 4
				}
				width = leftW + 1 + rightW
				return width, height, padX, leftW, fs, leftText, nil, width <= maxW, nil
			}
			if cand.age != "" {
				ageLabel := strings.ToUpper(strings.TrimSpace(cand.age))
				fs = math.Max(10, 13*scale*fontScale)
				face, ferr := s.renderFace(fs)
				if ferr != nil {
					return 0, 0, 0, 0, 0, "", nil, false, ferr
				}
				defer face.Close()
				padX = max(10, sc(13*fontScale))
				height = max(24, sc(31*fontScale))
				width = max(height, (ratingLine{numericAgeRun(ageLabel, cfg.AgeRatingFormat)}).width(face)+2*padX)
				if certificate != nil {
					width = certificationWidth(certificate, height)
				}
				return width, height, padX, 0, fs, ageLabel, nil, width <= maxW, nil
			}
			fallthrough
		default:
			parts := append([]string{}, cand.tokens...)
			if cand.age != "" {
				parts = append(parts, cand.age)
			}
			if len(parts) == 0 {
				return 0, 0, 0, 0, 0, "", nil, false, nil
			}
			text = strings.Join(parts, " · ")
			fs = math.Max(9.5, 12.2*scale*fontScale)
			face, ferr := s.renderFace(fs)
			if ferr != nil {
				return 0, 0, 0, 0, 0, "", nil, false, ferr
			}
			defer face.Close()
			padX = max(10, sc(14*fontScale))
			height = max(23, sc(30*fontScale))
			width = font.MeasureString(face, text).Ceil() + 2*padX
			return width, height, padX, 0, fs, text, nil, width <= maxW, nil
		}
	}

	cands := qualityDropCandidates(tokens, age)
	if len(cands) == 0 {
		return plan, nil
	}

	commit := func(cand qualityCandidate, qRect image.Rectangle, fs float64, text string, chips []string, padX, splitX int, fontScale float64) {
		plan.qualityStyle = qStyle
		plan.qualityTokens = cand.tokens
		plan.qualityAge = cand.age
		plan.qualityRect = qRect
		plan.qualityFont = fs
		plan.qualityScale = scale * fontScale
		plan.qualityText = text
		plan.qualityChips = chips
		plan.qualityPadX = padX
		plan.qualitySplitX = splitX
		plan.showsAge = cand.age != ""
		if plan.showsAge {
			plan.qualityCertificate = certificate
		}
	}

	// Pass A: Full facts beside ribbon at top y=margin.
	if availBesideW > 0 {
		for _, fScale := range []float64{1.0, 0.88} {
			pw, ph, padX, splitX, fs, text, chips, fits, err := tryMeasure(qStyle, cands[0], fScale, availBesideW)
			if err != nil {
				return plan, err
			}
			if fits {
				qRect := image.Rect(qualityRight-pw, qualityY, qualityRight, qualityY+ph)
				if topRibbonRect.Empty() || !qRect.Overlaps(topRibbonRect) {
					commit(cands[0], qRect, fs, text, chips, padX, splitX, fScale)
					return plan, nil
				}
			}
		}
	}

	// Pass B: If top ribbon is a centered notch, banner, or top strip, move the
	// quality mark cleanly below the ribbon band so full facts stay intact with zero overlap.
	if !topRibbonRect.Empty() && (plan.ribbonShape == RibbonShapeNotch || plan.ribbonShape == RibbonShapeBanner || plan.ribbonShape == RibbonShapeTop) {
		yBelow := max(qualityY, topRibbonRect.Max.Y+gutter)
		for _, cand := range cands {
			for _, fScale := range []float64{1.0, 0.88} {
				pw, ph, padX, splitX, fs, text, chips, fits, err := tryMeasure(qStyle, cand, fScale, availFullW)
				if err != nil {
					return plan, err
				}
				if fits {
					commit(cand, image.Rect(qualityRight-pw, yBelow, qualityRight, yBelow+ph), fs, text, chips, padX, splitX, fScale)
					return plan, nil
				}
			}
		}
	}

	// Pass C: Drop optional tokens in fixed order (Atmos -> HDR -> age, never resolution)
	// beside the ribbon; if still tight, place below the ribbon band.
	for _, cand := range cands {
		if availBesideW > 0 {
			for _, fScale := range []float64{1.0, 0.88} {
				pw, ph, padX, splitX, fs, text, chips, fits, err := tryMeasure(qStyle, cand, fScale, availBesideW)
				if err != nil {
					return plan, err
				}
				if fits {
					qRect := image.Rect(qualityRight-pw, qualityY, qualityRight, qualityY+ph)
					if topRibbonRect.Empty() || !qRect.Overlaps(topRibbonRect) {
						commit(cand, qRect, fs, text, chips, padX, splitX, fScale)
						return plan, nil
					}
				}
			}
		}
	}

	// Final guaranteed non-overlapping fallback below the ribbon band.
	yBelow := qualityY
	if !topRibbonRect.Empty() {
		yBelow = max(yBelow, topRibbonRect.Max.Y+gutter)
	}
	for _, cand := range cands {
		pw, ph, padX, splitX, fs, text, chips, fits, err := tryMeasure(qStyle, cand, 0.85, availFullW)
		if err != nil {
			return plan, err
		}
		if fits || cand.age == "" {
			pw = min(pw, availFullW)
			commit(cand, image.Rect(qualityRight-pw, yBelow, qualityRight, yBelow+ph), fs, text, chips, padX, splitX, 0.85)
			return plan, nil
		}
	}
	return plan, nil
}

func bookmarkLineFontSize(lineIdx int, scale float64) float64 {
	switch lineIdx {
	case 0:
		return math.Max(10, 14*scale)
	case 1:
		return math.Max(9, 11*scale)
	default:
		return math.Max(8.5, 9.5*scale)
	}
}

func bookmarkHeight(lines int, scale float64) int {
	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
	switch {
	case lines >= 3:
		return max(58, sc(78))
	case lines == 2:
		return max(48, sc(64))
	default:
		return max(40, sc(50))
	}
}

// samplePosterColor inspects a bounded 16x24 grid across the poster to derive a
// deep artwork-tinted base color and a legible highlight accent in under 0.2ms.
func samplePosterColor(img image.Image) (tint color.NRGBA, accent color.NRGBA) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return color.NRGBA{R: 12, G: 18, B: 28, A: 255}, color.NRGBA{R: 212, G: 165, B: 116, A: 255}
	}
	const cols, rows = 16, 24
	var sumR, sumG, sumB float64
	var bestSat float64 = -1
	bestR, bestG, bestB := uint8(212), uint8(165), uint8(116)
	count := 0
	for ry := 0; ry < rows; ry++ {
		y := b.Min.Y + (ry*h)/rows
		for rx := 0; rx < cols; rx++ {
			x := b.Min.X + (rx*w)/cols
			r16, g16, b16, _ := img.At(x, y).RGBA()
			r, g, bl := float64(r16>>8), float64(g16>>8), float64(b16>>8)
			sumR += r
			sumG += g
			sumB += bl
			count++

			maxC := math.Max(r, math.Max(g, bl))
			minC := math.Min(r, math.Min(g, bl))
			lum := (maxC + minC) / 510.0
			sat := 0.0
			if maxC > 0 {
				sat = (maxC - minC) / maxC
			}
			// Prefer moderately bright, saturated tones for artwork-matched accents.
			score := sat * (1.0 - math.Abs(lum-0.55))
			if score > bestSat && maxC > 70 {
				bestSat = score
				bestR, bestG, bestB = uint8(r), uint8(g), uint8(bl)
			}
		}
	}
	if count == 0 {
		return color.NRGBA{R: 12, G: 18, B: 28, A: 255}, color.NRGBA{R: 212, G: 165, B: 116, A: 255}
	}
	// Deepen the average hue so frosted surfaces and vignettes stay readable.
	avgR := uint8(math.Min(48, (sumR/float64(count))*0.26))
	avgG := uint8(math.Min(48, (sumG/float64(count))*0.26))
	avgB := uint8(math.Min(56, (sumB/float64(count))*0.28))
	return color.NRGBA{R: avgR, G: avgG, B: avgB, A: 255}, color.NRGBA{R: bestR, G: bestG, B: bestB, A: 255}
}

func parseHexAccent(hexStr string) color.NRGBA {
	if len(hexStr) == 7 && hexStr[0] == '#' {
		if raw, err := hex.DecodeString(hexStr[1:]); err == nil && len(raw) == 3 {
			return color.NRGBA{R: raw[0], G: raw[1], B: raw[2], A: 255}
		}
	}
	return color.NRGBA{R: 212, G: 165, B: 116, A: 255}
}

func scoreTierColor(score float64, palette string, sampledAccent, customAccent color.NRGBA) color.NRGBA {
	switch palette {
	case RatingPalettePoster:
		return sampledAccent
	case RatingPaletteAccent:
		return customAccent
	default:
		switch {
		case score >= 8.0:
			return color.NRGBA{R: 234, G: 179, B: 8, A: 255} // Gold
		case score >= 6.5:
			return color.NRGBA{R: 203, G: 213, B: 225, A: 255} // Silver
		default:
			return color.NRGBA{R: 217, G: 119, B: 6, A: 255} // Bronze
		}
	}
}

func (s *Service) paintStudio(ctx context.Context, dst *image.RGBA, elements PosterElements, _ []string, logoBytes []byte, cfg Settings) error {
	var border *BorderLayer
	if cfg.Layers != nil {
		applyArtFrame(dst, cfg.Layers.Frame)
		dimArt(dst, cfg.Layers.ArtGain)
		border = cfg.Layers.Border
	}
	px := border.inset(dst.Bounds())
	if px == 0 {
		return s.paintStudioInterior(ctx, dst, elements, logoBytes, cfg)
	}

	// All artwork layers, including user placements, share the interior's
	// origin. The rebased view shares the rendered poster's pixels and stride.
	inner := dst.SubImage(dst.Bounds().Inset(px)).(*image.RGBA)
	inner.Rect = inner.Rect.Sub(inner.Rect.Min)
	hexColor := border.hexColor()
	if preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview); preview != nil {
		preview.Border = &BorderLayer{Width: px, Color: hexColor}
	}
	if err := s.paintStudioInterior(ctx, inner, elements, logoBytes, cfg); err != nil {
		return err
	}
	paintPosterBorder(dst, px, hexColor)
	return nil
}

func (s *Service) paintStudioInterior(ctx context.Context, dst *image.RGBA, elements PosterElements, logoBytes []byte, cfg Settings) error {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	scale := float64(w) / 500.0
	if w > h {
		// Landscape 16:9 card scales relative to height so overlays match portrait density.
		scale = float64(h) / 540.0
	}
	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }

	preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview)
	isPreview := preview != nil

	tint, posterAccent := samplePosterColor(dst)
	if preview != nil {
		preview.Tint = formatHexColor(tint)
		preview.PosterAccent = formatHexColor(posterAccent)
	}
	customAccent := parseHexAccent(cfg.Accent)
	scoreColor := scoreTierColor(elements.NumericScore, cfg.RatingPalette, posterAccent, customAccent)

	hasAgeObj := cfg.Canvas != nil && cfg.Canvas.hasAgeObject()
	if preview != nil {
		if err := s.paintAgeStylePreviews(ctx, preview, tint); err != nil {
			return err
		}
	}
	if cfg.ShowAgeRating() && cfg.AgeRatingFormat == AgeRatingBadge {
		key := elements.certificationBadge
		if isPreview && strings.TrimSpace(elements.ContentRating) == "" && preview.officialAgeText == "" {
			key = certificationBadgeKey("US", "PG-13")
		}
		elements.certificationImage = loadCertificationBadge(ctx, key)
	}

	// Standalone age certification layer (when configured in Canvas.Objects["age"]).
	ageObjVisible := cfg.Canvas != nil && cfg.Canvas.hasVisibleAgeObject()
	standaloneAgeText := strings.TrimSpace(elements.ContentRating)
	standaloneAgeSample := false
	if isPreview && cfg.ShowAgeRating() && hasAgeObj && standaloneAgeText == "" {
		standaloneAgeText = "PG-13"
		if cfg.isNumericAgeRating() {
			standaloneAgeText = "13+"
		}
		standaloneAgeSample = true
	}
	standaloneAgeActive := cfg.ShowAgeRating() && hasAgeObj && standaloneAgeText != ""

	// Plan collision-free top zone (ribbon + quality/age) BEFORE painting.
	topPlan, err := s.planTopZoneWithPreview(w, h, elements, cfg, scale, isPreview, standaloneAgeActive && ageObjVisible)
	if err != nil {
		return err
	}
	ribbonVisible := cfg.Canvas == nil || !cfg.Canvas.isHidden("ribbon")
	bottomStrip := ribbonVisible && topPlan.ribbonShape == RibbonShapeBottom && !topPlan.ribbonRect.Empty()
	showsAge := topPlan.showsAge || (standaloneAgeActive && ageObjVisible)

	bottomReserve := sc(28)
	if bottomStrip {
		bottomReserve += topPlan.ribbonRect.Dy()
	}
	if (cfg.Ratings || cfg.Details) && cfg.RatingLayout != RatingLayoutOff && (len(elements.RatingLabels) > 0 || elements.NumericScore > 0 || len(elements.DetailParts) > 0 || elements.ContentRating != "") {
		switch cfg.RatingLayout {
		case RatingLayoutFrostedBar, RatingLayoutScoreBar:
			bottomReserve += sc(58)
		case RatingLayoutMinimalist, RatingLayoutClean:
			bottomReserve += sc(34)
		default:
			bottomReserve += sc(42)
		}
	}
	if standaloneAgeActive && (isPreview || ageObjVisible) {
		topPlan.standaloneAgeRect, err = s.planStandaloneAge(w, h, standaloneAgeText, elements.certificationImage, topPlan, bottomReserve, cfg, scale)
		if err != nil {
			return err
		}
	}
	if cfg.Ratings && cfg.RatingSourceFormat == RatingSourceIcon && cfg.RatingStyle != "combined" && len(elements.ratingIcons) > 0 && (cfg.Canvas == nil || !cfg.Canvas.isHidden("ratings")) {
		elements.ratingRunsForPaint = elements.ratingRuns(ctx)
	}
	overflow, err := s.planRatingOverflow(w, &elements, cfg, scale)
	if err != nil {
		return err
	}
	logoBottomReserve := bottomReserve + len(overflow)*sc(25)

	// Colours come from the art as it is before any layer.
	var art *artColors
	exact := cfg.Layers
	if exact == nil {
		exact = &DesignLayers{}
	}
	if exact.usesArtColor() {
		art = readArtColors(dst, exact.Tint)
		if exact.BottomShade != nil && exact.BottomShade.Height > 0 {
			art.foot = 1 - exact.BottomShade.Height
		}
	}

	var layers []studioLayer
	addBuiltin := func(id, kind string, sample bool, fn func(*image.RGBA) error) {
		layers = append(layers, studioLayer{
			id:        id,
			kind:      kind,
			sample:    sample,
			placement: cfg.Canvas.objectPlacement(id),
			paint:     fn,
		})
	}
	addOver := func(id string, sample bool, fn func(dst, under *image.RGBA) error) {
		addBuiltin(id, id, sample, nil)
		layers[len(layers)-1].paintOver = fn
	}

	landscape := cfg.usesLandscapeLook()
	var landscapePlan landscapelook.Layout
	var landscapePalette landscapelook.Palette
	var titleLogo image.Image
	if elements.titleFallback != "" {
		var err error
		style := defaultTitleTextStyle()
		if exact.TitleText != nil {
			style = *exact.TitleText
		}
		titleLogo, err = renderTitleText(elements.titleFallback, style, dst.Bounds())
		if err != nil {
			return err
		}
	}
	if landscape {
		logo := titleLogo
		if cfg.ArtworkMode == ArtworkModeTextless && len(logoBytes) > 0 {
			logo = decodeLandscapeLogo(logoBytes)
			if logo != nil && exact.Logo != nil {
				logo = tintStudioLogo(logo, nil, *exact.Logo, posterAccent)
			}
		}
		content := landscapelook.Content{Label: topPlan.ribbonText, Logo: logo}
		if cfg.Details {
			content.Genre, content.Year = elements.Genre, elements.Year
		}
		if cfg.Ratings {
			content.Score = float64(elements.score100())
		}
		landscapePlan = landscapelook.Plan(dst.Bounds(), content, *cfg.Canvas.LandscapeLook)
		landscapePalette = landscapePlan.Sample(dst)
		if shade := cfg.Canvas.LandscapeLook.Shade; shade == "black" || shade == "colored" {
			addBuiltin("landscape-shade", "landscape-shade", false, func(target *image.RGBA) error {
				landscapePlan.PaintShade(target, landscapePalette)
				return nil
			})
		}
	}

	// 1. Vignette scrim (artwork-tinted or dark cinema scrim), or the
	// design's exact shade bands.
	if !landscape && (exact.TopShade != nil || exact.BottomShade != nil) {
		hasRibbon := ribbonVisible && (topPlan.ribbonText != "" || topPlan.ribbonLogo != nil)
		addOver("vignette", false, func(target, under *image.RGBA) error {
			paintShadeBands(target, under, exact, art, hasRibbon)
			return nil
		})
	} else if !landscape && (cfg.Vignette == VignetteTinted || cfg.Vignette == VignetteDark) {
		base := color.NRGBA{R: 9, G: 13, B: 20, A: 255}
		if cfg.Vignette == VignetteTinted {
			base = tint
		}
		addBuiltin("vignette", "vignette", false, func(target *image.RGBA) error {
			paintStudioVignette(target, base)
			return nil
		})
	}

	// 2. Clearlogo overlay (when textless mode is enabled and logo bytes exist)
	if cfg.ArtworkMode == ArtworkModeTextless && (len(logoBytes) > 0 || titleLogo != nil) {
		addBuiltin("logo", "logo", false, func(target *image.RGBA) error {
			if landscape {
				landscapePlan.PaintLogo(target)
				return nil
			}
			if titleLogo != nil {
				draw.Draw(target, target.Bounds(), titleLogo, titleLogo.Bounds().Min, draw.Over)
				return nil
			}
			if cfg.Layers != nil && cfg.Layers.Logo != nil {
				paintLogoBox(target, logoBytes, *cfg.Layers.Logo, posterAccent)
				return nil
			}
			paintClearlogo(target, logoBytes, cfg.LogoSize, logoBottomReserve, scale)
			return nil
		})
	}

	if cfg.hasCreditsLayer() && (isPreview || cfg.showsCreditsLayer()) {
		label, fallback := elements.CreditsLabel, elements.CreditsFallback
		sample := label == "" && isPreview
		if sample {
			label = creditsLabel("post", preview.creditsLang)
			fallback = creditsLabel("post", "en")
		}
		if label != "" {
			safe := creditsSafeArea(dst.Bounds(), cfg, elements, sc, scale)
			addBuiltin("credits", "credits", sample, func(target *image.RGBA) error {
				return s.paintCreditsBadge(ctx, target, label, fallback, cfg, topPlan, safe, tint, customAccent, sc, scale)
			})
			layers[len(layers)-1].safeArea = safe
		}
	}

	// 3. Ribbon layer (from unified collision-free plan)
	if cfg.hasNetworkLayer() && elements.networkImage != nil && (isPreview || !cfg.Canvas.isHidden("network")) {
		addBuiltin("network", "network", false, networkLayer(dst, elements.networkImage, cfg.Canvas, tint, customAccent, scale))
	}
	if topPlan.ribbonText != "" || topPlan.ribbonLogo != nil {
		addOver("ribbon", topPlan.ribbonSample, func(target, under *image.RGBA) error {
			switch {
			case landscape && topPlan.ribbonLogo == nil:
				return landscapePlan.PaintBadge(target, landscapePalette)
			case topPlan.ribbonText == "":
			case exact.Notch != nil && topPlan.ribbonShape == RibbonShapeNotch:
				return s.paintNotch(target, under, exact, art, topPlan.ribbonText)
			case exact.Sash != nil:
				return s.paintSash(target, exact, art, topPlan.ribbonText)
			}
			return s.paintPlannedRibbon(target, topPlan, cfg, tint, posterAccent, customAccent, scale)
		})
	}

	shieldFallback := cfg.AgeRatingFormat == AgeRatingBadge && elements.certificationImage == nil

	// 4. Quality & age marks layer
	if !topPlan.qualityRect.Empty() {
		addBuiltin("marks", "marks", topPlan.qualitySample, func(target *image.RGBA) error {
			if exact.Marks != nil {
				return s.paintMarks(target, exact, elements.QualityTokens)
			}
			return s.paintPlannedQuality(ctx, target, topPlan, cfg, tint, scoreColor, customAccent, scale)
		})
		layers[len(layers)-1].ageShieldFallback = shieldFallback && topPlan.showsAge
	}

	// 5. Standalone age certification layer
	if !topPlan.standaloneAgeRect.Empty() {
		addBuiltin("age", "age", standaloneAgeSample, func(target *image.RGBA) error {
			if elements.certificationImage != nil {
				paintCertification(target, elements.certificationImage, topPlan.standaloneAgeRect)
				return nil
			}
			label := strings.ToUpper(standaloneAgeText)
			return s.paintAgeBadgeAt(target, topPlan.standaloneAgeRect, label, standaloneAgeFontSize(scale), cfg.studioAgeStyle(), tint, scale)
		})
		layers[len(layers)-1].ageShieldFallback = shieldFallback
	}

	// 6. Bottom ratings & details zone (content rating omitted if already shown in top/standalone age)
	if (cfg.Ratings || cfg.Details || (cfg.RatingLayout == RatingLayoutInfoStrip && cfg.ShowAgeRating())) && cfg.RatingLayout != RatingLayoutOff {
		if !showsAge && cfg.ShowAgeRating() && elements.ContentRating != "" {
			elements.bottomAgeRun = numericAgeRun(elements.ContentRating, cfg.AgeRatingFormat)
			switch {
			case elements.certificationImage != nil:
				elements.bottomAgeRun = ratingRun{icon: elements.certificationImage}
			case cfg.studioAgeStyle() != "" && !cfg.isNumericAgeRating():
				badge, err := s.rasterAgeMark(elements.ContentRating, cfg.studioAgeStyle(), tint)
				if err != nil {
					return err
				}
				elements.bottomAgeRun = ratingRun{icon: badge}
			}
		}
		addOver("ratings", false, func(target, under *image.RGBA) error {
			if landscape {
				return landscapePlan.PaintDetails(target)
			}
			if exact.Info != nil && exact.Info.Kind == "bar" {
				return s.paintBarLine(target, under, exact, art, elements.Genre, elements.Year, elements.score100())
			}
			if cfg.Layers != nil && cfg.Layers.Info != nil {
				return s.paintInfoLine(target, cfg.Layers, elements.Genre, elements.Year, elements.score100())
			}
			if bottomStrip {
				target = target.SubImage(image.Rect(0, 0, w, topPlan.ribbonRect.Min.Y)).(*image.RGBA)
			}
			if len(overflow) > 0 {
				face, err := s.renderFace(math.Max(12, 17*scale))
				if err != nil {
					return err
				}
				defer face.Close()
				margin, rowH := sc(22), sc(25)
				y := target.Bounds().Max.Y - bottomReserve - len(overflow)*rowH
				if bottomStrip {
					y += topPlan.ribbonRect.Dy()
				}
				for _, line := range overflow {
					rect := image.Rect(margin, y, w-margin, y+rowH)
					rounded(target, rect, sc(6), color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 220})
					line.paint(target, face, margin+sc(10), rect, color.NRGBA{R: 248, G: 249, B: 251, A: 255}, false)
					y += rowH
				}
			}
			switch cfg.RatingLayout {
			case RatingLayoutInfoStrip:
				return s.paintInfoStrip(target, elements, cfg, showsAge, sc, scale)
			case RatingLayoutFrostedBar:
				return s.paintFrostedBar(target, elements, cfg, tint, scoreColor, showsAge, scale)
			case RatingLayoutScoreBar:
				return s.paintScoreBar(target, elements, cfg, tint, scoreColor, showsAge, scale)
			case RatingLayoutMinimalist:
				return s.paintMinimalistRating(target, elements, cfg, scoreColor, showsAge, scale)
			case RatingLayoutClean:
				return s.paintCleanRating(target, elements, cfg, scoreColor, showsAge, scale)
			default:
				// Single compact row of studio-formatted pills (cinema_glass / spotlight_solid).
				return s.paintStudioPills(target, elements, cfg, tint, scoreColor, customAccent, showsAge, scale)
			}
		})
	}

	// 7. Legacy shorthand shape/text and custom Canvas.Elements
	if cfg.Canvas != nil {
		if cfg.Canvas.Shape != "" {
			shapeKind := cfg.Canvas.Shape
			addBuiltin("shape", "shape", false, func(target *image.RGBA) error {
				paintPosterShape(target, shapeKind, customAccent, scale)
				return nil
			})
		}
		if sanitizeLabel(cfg.Canvas.Text) != "" {
			textVal := cfg.Canvas.Text
			addBuiltin("text", "text", false, func(target *image.RGBA) error {
				return s.paintPosterText(target, textVal, customAccent, scale)
			})
		}
		for _, el := range cfg.Canvas.Elements {
			elCopy := el
			layers = append(layers, studioLayer{
				id:        elCopy.ID,
				kind:      elCopy.Kind,
				name:      elCopy.Name,
				placement: elCopy.placement(),
				paint: func(target *image.RGBA) error {
					return s.paintCanvasElement(target, elCopy, tint, customAccent, scale)
				},
			})
		}
	}

	if elements.Frame != nil {
		addBuiltin("status-frame", "status-frame", false, func(target *image.RGBA) error {
			return s.paintStatusFrame(target, cfg.StatusFrame, elements.Frame, sc, scale)
		})
	}
	return paintStudioLayers(ctx, dst, cfg.Canvas, layers)
}

// planRatingOverflow keeps long source lists readable in layouts with one
// footer line. The last line shares the existing footer with title details.
func (s *Service) planRatingOverflow(width int, elements *PosterElements, cfg Settings, scale float64) ([]ratingLine, error) {
	if !cfg.Ratings || cfg.RatingSources == nil || len(elements.RatingLabels) < 2 {
		return nil, nil
	}
	switch cfg.RatingLayout {
	case RatingLayoutFrostedBar, RatingLayoutScoreBar, RatingLayoutMinimalist, RatingLayoutClean:
	default:
		return nil, nil
	}
	face, err := s.renderFace(math.Max(16, 25*scale))
	if err != nil {
		return nil, err
	}
	defer face.Close()

	runs := elements.ratingRunsForPaint
	if len(runs) == 0 {
		runs = make(ratingLine, len(elements.RatingLabels))
		for i, label := range elements.RatingLabels {
			runs[i].text = label
		}
	}
	// Reserve space for the widest footer details (year, runtime and age).
	last := len(runs) - 1
	for last > 0 && joinRatingRuns(runs[last-1:], " · ").width(face) <= width-int(185*scale) {
		last--
	}
	if last == 0 {
		return nil, nil
	}
	var rows []ratingLine
	start := 0
	for i := 1; i < last; i++ {
		if joinRatingRuns(runs[start:i+1], " · ").width(face) > width-int(64*scale) {
			rows = append(rows, joinRatingRuns(runs[start:i], " · "))
			start = i
		}
	}
	rows = append(rows, joinRatingRuns(runs[start:last], " · "))
	elements.RatingLabels = elements.RatingLabels[last:]
	if len(elements.ratingRunsForPaint) > 0 {
		elements.ratingRunsForPaint = runs[last:]
	}
	return rows, nil
}

func paintStudioVignette(dst *image.RGBA, base color.NRGBA) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	bottomH := int(float64(h) * 0.46)
	for offset := 0; offset < bottomH; offset++ {
		y := h - 1 - offset
		t := 1.0 - float64(offset)/float64(bottomH)
		// Smooth quadratic ease so the gradient never forms a hard shelf line.
		alpha := uint8(math.Round(228 * t * t))
		c := color.NRGBA{R: base.R, G: base.G, B: base.B, A: alpha}
		draw.Draw(dst, image.Rect(0, y, w, y+1), image.NewUniform(c), image.Point{}, draw.Over)
	}
	topH := int(float64(h) * 0.20)
	for offset := 0; offset < topH; offset++ {
		t := 1.0 - float64(offset)/float64(topH)
		alpha := uint8(math.Round(135 * t * t))
		c := color.NRGBA{R: base.R, G: base.G, B: base.B, A: alpha}
		draw.Draw(dst, image.Rect(0, offset, w, offset+1), image.NewUniform(c), image.Point{}, draw.Over)
	}
}

func decodeLandscapeLogo(data []byte) image.Image {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
		return nil
	}
	logo, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	return logo
}

func paintClearlogo(dst *image.RGBA, logoBytes []byte, sizeMode string, bottomReserve int, scale float64) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(logoBytes))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
		return
	}
	logoImg, _, err := image.Decode(bytes.NewReader(logoBytes))
	if err != nil {
		return
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	maxWFrac, maxHFrac := 0.72, 0.20
	switch sizeMode {
	case "small":
		maxWFrac, maxHFrac = 0.56, 0.15
	case "large":
		maxWFrac, maxHFrac = 0.84, 0.25
	}
	if w > h {
		// Keep landscape clearlogos comfortably inset inside 16:9 cards without edge clipping.
		maxWFrac = math.Min(maxWFrac, 0.62)
		maxHFrac = math.Min(maxHFrac+0.04, 0.26)
	}
	marginX := max(14, int(math.Round(22*scale)))
	maxW := min(int(float64(w)*maxWFrac), max(1, w-2*marginX))
	maxH := int(float64(h) * maxHFrac)
	if maxW <= 0 || maxH <= 0 {
		return
	}
	ratio := math.Min(float64(maxW)/float64(cfg.Width), float64(maxH)/float64(cfg.Height))
	tw := max(1, int(math.Round(float64(cfg.Width)*ratio)))
	th := max(1, int(math.Round(float64(cfg.Height)*ratio)))

	scaled := image.NewRGBA(image.Rect(0, 0, tw, th))
	xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), logoImg, logoImg.Bounds(), draw.Src, nil)

	x := (w - tw) / 2
	y := h - bottomReserve - th - max(8, int(math.Round(12*scale)))
	if y < int(float64(h)*0.42) {
		y = int(float64(h) * 0.42)
	}

	// Soft drop shadow from logo alpha channel so white logos read on bright frames.
	shadowOffset := max(2, int(math.Round(3*scale)))
	shadowMask := image.NewAlpha(image.Rect(0, 0, tw, th))
	for sy := 0; sy < th; sy++ {
		for sx := 0; sx < tw; sx++ {
			a := scaled.RGBAAt(sx, sy).A
			if a > 0 {
				shadowMask.SetAlpha(sx, sy, color.Alpha{A: uint8(uint16(a) * 165 / 255)})
			}
		}
	}
	shadowRect := image.Rect(x, y+shadowOffset, x+tw, y+shadowOffset+th)
	draw.DrawMask(dst, shadowRect, image.NewUniform(color.NRGBA{R: 0, G: 0, B: 0, A: 255}), image.Point{}, shadowMask, image.Point{}, draw.Over)
	draw.Draw(dst, image.Rect(x, y, x+tw, y+th), scaled, image.Point{}, draw.Over)
}

func (s *Service) paintPlannedRibbon(dst *image.RGBA, plan topZonePlan, cfg Settings, tint, posterAccent, customAccent color.NRGBA, scale float64) error {
	fill := color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 212}
	ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
	border := color.NRGBA{R: 255, G: 255, B: 255, A: 78}

	if cfg.RibbonFinish == RibbonFinishFilled {
		fill = posterAccent
		if cfg.RibbonColor != "artwork" && (cfg.RatingPalette == RatingPaletteAccent || cfg.Style == "solid") {
			fill = customAccent
		}
		fill.A = 242
		ink = readableInk(fill)
		border = color.NRGBA{R: 255, G: 255, B: 255, A: 95}
	}

	swatch := cfg.RibbonColor
	if swatch == "" || swatch == "auto" {
		swatch = plan.ribbonStatusColor
	}
	if validHexColor(swatch) {
		fill = parseHexAccent(swatch)
		if cfg.RibbonFinish == RibbonFinishFilled {
			fill.A = 244
		} else {
			fill.A = 212
		}
		ink = readableInk(fill)
		border = color.NRGBA{R: 255, G: 255, B: 255, A: 90}
	}

	face, label, err := s.ribbonFace(plan.ribbonFontSize, plan.ribbonText, plan.ribbonFallback)
	if err != nil {
		return err
	}
	defer face.Close()
	plan.ribbonText = label

	content := func(rect image.Rectangle, pad int) {
		rect.Min.X += pad
		rect.Max.X -= pad
		drawRibbonContent(dst, face, plan.ribbonText, plan.ribbonLogo, rect, ink, scale)
	}
	switch plan.ribbonShape {
	case RibbonShapeTop:
		r := plan.ribbonRect
		// Subtle drop shadow directly below the top edge strip.
		shadowH := max(2, int(math.Round(3*scale)))
		for dy := 0; dy < shadowH; dy++ {
			a := uint8(90 * (shadowH - dy) / shadowH)
			draw.Draw(dst, image.Rect(r.Min.X, r.Max.Y+dy, r.Max.X, r.Max.Y+dy+1), image.NewUniform(color.NRGBA{A: a}), image.Point{}, draw.Over)
		}
		draw.Draw(dst, r, image.NewUniform(fill), image.Point{}, draw.Over)
		draw.Draw(dst, image.Rect(r.Min.X, r.Max.Y-1, r.Max.X, r.Max.Y), image.NewUniform(border), image.Point{}, draw.Over)
		content(r, 8)
	case RibbonShapeBottom:
		r := plan.ribbonRect
		shadowH := max(2, int(math.Round(3*scale)))
		for dy := 1; dy <= shadowH; dy++ {
			a := uint8(85 * (shadowH - dy + 1) / shadowH)
			draw.Draw(dst, image.Rect(r.Min.X, r.Min.Y-dy, r.Max.X, r.Min.Y-dy+1), image.NewUniform(color.NRGBA{A: a}), image.Point{}, draw.Over)
		}
		draw.Draw(dst, r, image.NewUniform(fill), image.Point{}, draw.Over)
		draw.Draw(dst, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+1), image.NewUniform(border), image.Point{}, draw.Over)
		content(r, 8)
	case RibbonShapeNotch:
		drawTopNotch(dst, plan.ribbonRect, max(8, int(math.Round(10*scale))), fill, border)
		content(plan.ribbonRect, 9)
	case RibbonShapeBanner:
		r := plan.ribbonRect
		radius := max(8, min(r.Dy()/2, int(math.Round(10*scale))))
		drawSoftDropShadow(dst, r, radius, max(2, int(math.Round(2*scale))), 125)
		rounded(dst, r, radius, border)
		rounded(dst, r.Inset(1), max(1, radius-1), fill)
		// Subtle cinema side accent ticks inside the floating banner.
		tickW := max(2, int(math.Round(3*scale)))
		tickH := max(8, r.Dy()/2)
		tickY := r.Min.Y + (r.Dy()-tickH)/2
		tickInset := max(7, int(math.Round(9*scale)))
		tickColor := ink
		tickColor.A = 115
		if r.Dx() > tickInset*2+40 {
			rounded(dst, image.Rect(r.Min.X+tickInset, tickY, r.Min.X+tickInset+tickW, tickY+tickH), tickW/2, tickColor)
			rounded(dst, image.Rect(r.Max.X-tickInset-tickW, tickY, r.Max.X-tickInset, tickY+tickH), tickW/2, tickColor)
		}
		content(r, tickInset+6)
	case RibbonShapeSash:
		paintDiagonalSash(dst, face, plan.ribbonText, plan.ribbonLogo, fill, ink, scale)
	default:
		r := plan.ribbonRect
		radius := r.Dy() / 2
		drawSoftDropShadow(dst, r, radius, max(2, int(math.Round(2*scale))), 115)
		pillBorder := border
		if cfg.RibbonFinish == RibbonFinishFilled {
			pillBorder = color.NRGBA{R: 255, G: 255, B: 255, A: 85}
		}
		rounded(dst, r, radius, pillBorder)
		rounded(dst, r.Inset(1), max(1, radius-1), fill)
		content(r, 8)
	}
	return nil
}

func drawTopNotch(dst *image.RGBA, rect image.Rectangle, radius int, fill, border color.NRGBA) {
	mask := image.NewAlpha(rect)
	taper := max(4, radius/2)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		frac := float64(y-rect.Min.Y) / math.Max(1, float64(rect.Dy()))
		inset := int(math.Round(frac * float64(taper)))
		left := rect.Min.X + inset
		right := rect.Max.X - inset
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if x < left || x >= right {
				continue
			}
			cov := 1.0
			if y >= rect.Max.Y-radius {
				cx := max(left+radius, min(x, right-radius-1))
				cy := rect.Max.Y - radius - 1
				dist := math.Hypot(float64(x-cx), float64(y-cy))
				cov = math.Max(0, math.Min(1, float64(radius)+0.5-dist))
			}
			mask.SetAlpha(x, y, color.Alpha{A: uint8(255 * cov)})
		}
	}
	// Soft shadow beneath notch (only outside the notch body).
	shadowRect := rect.Add(image.Pt(0, 2))
	shadowMask := image.NewAlpha(shadowRect)
	for y := shadowRect.Min.Y; y < shadowRect.Max.Y; y++ {
		for x := shadowRect.Min.X; x < shadowRect.Max.X; x++ {
			sa := mask.AlphaAt(x, y-2).A
			if sa == 0 {
				continue
			}
			fg := uint8(0)
			if image.Pt(x, y).In(rect) {
				fg = mask.AlphaAt(x, y).A
			}
			outA := float64(sa) * (105.0 / 255.0) * (1.0 - float64(fg)/255.0)
			if outA > 0.5 {
				shadowMask.SetAlpha(x, y, color.Alpha{A: uint8(min(255, int(math.Round(outA))))})
			}
		}
	}
	draw.DrawMask(dst, shadowRect, image.NewUniform(color.NRGBA{A: 255}), image.Point{}, shadowMask, shadowRect.Min, draw.Over)
	draw.DrawMask(dst, rect, image.NewUniform(border), image.Point{}, mask, rect.Min, draw.Over)
	inner := image.Rect(rect.Min.X+1, rect.Min.Y, rect.Max.X-1, rect.Max.Y-1)
	if inner.Dx() > 2 && inner.Dy() > 2 {
		innerMask := image.NewAlpha(inner)
		for y := inner.Min.Y; y < inner.Max.Y; y++ {
			frac := float64(y-inner.Min.Y) / math.Max(1, float64(inner.Dy()))
			inset := int(math.Round(frac * float64(taper)))
			left := inner.Min.X + inset
			right := inner.Max.X - inset
			for x := inner.Min.X; x < inner.Max.X; x++ {
				if x < left || x >= right {
					continue
				}
				cov := 1.0
				if y >= inner.Max.Y-max(1, radius-1) {
					r := max(1, radius-1)
					cx := max(left+r, min(x, right-r-1))
					cy := inner.Max.Y - r - 1
					dist := math.Hypot(float64(x-cx), float64(y-cy))
					cov = math.Max(0, math.Min(1, float64(r)+0.5-dist))
				}
				innerMask.SetAlpha(x, y, color.Alpha{A: uint8(255 * cov)})
			}
		}
		draw.DrawMask(dst, inner, image.NewUniform(fill), image.Point{}, innerMask, inner.Min, draw.Over)
	}
}

// paintDiagonalSash renders a crisp 45-degree corner ribbon in pure Go by
// drawing the horizontal strip (plus soft shadow band) and bilinear-rotating onto top-left dst.
func paintDiagonalSash(dst *image.RGBA, face font.Face, label string, logo image.Image, fill, ink color.NRGBA, scale float64) {
	stripW := max(160, int(math.Round(240*scale)))
	bandH := max(24, int(math.Round(34*scale)))
	if logo != nil {
		bandH = max(bandH, int(math.Round(52*scale)))
	}
	shadowPad := max(3, int(math.Round(4*scale)))
	stripH := bandH + shadowPad
	strip := image.NewRGBA(image.Rect(0, 0, stripW, stripH))

	// Soft drop shadow along the lower edge of the diagonal ribbon.
	for sy := 0; sy < shadowPad; sy++ {
		a := uint8(115 * (shadowPad - sy) / shadowPad)
		draw.Draw(strip, image.Rect(0, bandH+sy, stripW, bandH+sy+1), image.NewUniform(color.NRGBA{A: a}), image.Point{}, draw.Src)
	}
	bandRect := image.Rect(0, 0, stripW, bandH)
	draw.Draw(strip, bandRect, image.NewUniform(fill), image.Point{}, draw.Src)
	border := color.NRGBA{R: 255, G: 255, B: 255, A: 88}
	draw.Draw(strip, image.Rect(0, 0, stripW, 1), image.NewUniform(border), image.Point{}, draw.Over)
	draw.Draw(strip, image.Rect(0, bandH-1, stripW, bandH), image.NewUniform(border), image.Point{}, draw.Over)

	cx := float64(max(44, int(math.Round(60*scale))))
	cy := cx
	maxTextW := max(48, int(cx*1.414*1.55))
	if logo == nil {
		drawCenteredText(strip, face, fitStudioLabel(face, label, maxTextW), bandRect, ink)
	} else {
		contentW := min(stripW, maxTextW)
		contentRect := image.Rect((stripW-contentW)/2, 0, (stripW+contentW)/2, bandH)
		drawRibbonContent(strip, face, label, logo, contentRect, ink, scale)
	}

	const invSqrt2 = 0.7071067811865476
	halfW := float64(stripW) / 2.0
	halfBandH := float64(bandH) / 2.0
	limit := min(dst.Bounds().Dx(), min(dst.Bounds().Dy(), max(124, int(math.Round(200*scale)))))

	for dy := 0; dy < limit; dy++ {
		for dx := 0; dx < limit; dx++ {
			rx := float64(dx) - cx
			ry := float64(dy) - cy
			sx := (rx-ry)*invSqrt2 + halfW
			sy := (rx+ry)*invSqrt2 + halfBandH
			if sx < 0 || sx >= float64(stripW-1) || sy < 0 || sy >= float64(stripH-1) {
				continue
			}
			srcColor := sampleBilinear(strip, sx, sy)
			if srcColor.A == 0 {
				continue
			}
			blendOver(dst, dx, dy, srcColor)
		}
	}
}

func fitStudioLabel(face font.Face, label string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	if font.MeasureString(face, label).Ceil() <= maxWidth {
		return label
	}
	chars := []rune(label)
	for len(chars) > 0 {
		chars = chars[:len(chars)-1]
		candidate := string(chars) + "…"
		if font.MeasureString(face, candidate).Ceil() <= maxWidth {
			return candidate
		}
	}
	return ""
}

func sampleBilinear(src *image.RGBA, x, y float64) color.NRGBA {
	x0, y0 := int(x), int(y)
	fx, fy := x-float64(x0), y-float64(y0)
	c00 := src.RGBAAt(x0, y0)
	c10 := src.RGBAAt(x0+1, y0)
	c01 := src.RGBAAt(x0, y0+1)
	c11 := src.RGBAAt(x0+1, y0+1)
	lerp := func(a, b, c, d uint8) uint8 {
		top := float64(a)*(1-fx) + float64(b)*fx
		bot := float64(c)*(1-fx) + float64(d)*fx
		return uint8(math.Round(top*(1-fy) + bot*fy))
	}
	a := lerp(c00.A, c10.A, c01.A, c11.A)
	if a == 0 {
		return color.NRGBA{}
	}
	pr := lerp(c00.R, c10.R, c01.R, c11.R)
	pg := lerp(c00.G, c10.G, c01.G, c11.G)
	pb := lerp(c00.B, c10.B, c01.B, c11.B)
	return color.NRGBA{
		R: uint8(min(255, int(pr)*255/int(a))),
		G: uint8(min(255, int(pg)*255/int(a))),
		B: uint8(min(255, int(pb)*255/int(a))),
		A: a,
	}
}

// blendOver composites straight-alpha src over premultiplied-alpha dst,
// preserving exact premultiplied alpha on transparent canvas scratch buffers.
func blendOver(dst *image.RGBA, x, y int, src color.NRGBA) {
	if src.A == 0 {
		return
	}
	if src.A == 255 {
		dst.SetRGBA(x, y, color.RGBA{R: src.R, G: src.G, B: src.B, A: 255})
		return
	}
	bg := dst.RGBAAt(x, y)
	sa := float64(src.A) / 255.0
	inv := 1.0 - sa
	dst.SetRGBA(x, y, color.RGBA{
		R: uint8(min(255, int(math.Round(float64(src.R)*sa+float64(bg.R)*inv)))),
		G: uint8(min(255, int(math.Round(float64(src.G)*sa+float64(bg.G)*inv)))),
		B: uint8(min(255, int(math.Round(float64(src.B)*sa+float64(bg.B)*inv)))),
		A: uint8(min(255, int(math.Round(float64(src.A)+float64(bg.A)*inv)))),
	})
}

func qualityChipColors(tok string, tint color.NRGBA) (fill, border, ink color.NRGBA) {
	switch strings.ToUpper(strings.TrimSpace(tok)) {
	case "4K":
		return color.NRGBA{R: 16, G: 20, B: 28, A: 234},
			color.NRGBA{R: 234, G: 197, B: 112, A: 225},
			color.NRGBA{R: 255, G: 252, B: 242, A: 255}
	case "DV":
		return color.NRGBA{R: 48, G: 26, B: 108, A: 238},
			color.NRGBA{R: 176, G: 148, B: 255, A: 230},
			color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	case "HDR", "HDR10", "HDR10+":
		return color.NRGBA{R: 46, G: 28, B: 12, A: 238},
			color.NRGBA{R: 245, G: 176, B: 65, A: 230},
			color.NRGBA{R: 254, G: 243, B: 199, A: 255}
	case "ATMOS", "DTS:X":
		return color.NRGBA{R: 14, G: 36, B: 60, A: 238},
			color.NRGBA{R: 96, G: 178, B: 248, A: 230},
			color.NRGBA{R: 224, G: 242, B: 254, A: 255}
	default:
		return color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 226},
			color.NRGBA{R: 226, G: 232, B: 240, A: 145},
			color.NRGBA{R: 248, G: 250, B: 252, A: 255}
	}
}

func (s *Service) paintPlannedQuality(ctx context.Context, dst *image.RGBA, plan topZonePlan, cfg Settings, tint, scoreColor, customAccent color.NRGBA, scale float64) error {
	bg := color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 220}
	border := color.NRGBA{R: 255, G: 255, B: 255, A: 92}
	ink := color.NRGBA{R: 250, G: 251, B: 253, A: 255}
	if cfg.Style == "solid" && cfg.RatingLayout == RatingLayoutPills {
		bg = customAccent
		bg.A = 242
		border = color.NRGBA{R: 255, G: 255, B: 255, A: 90}
		ink = readableInk(bg)
	}

	switch plan.qualityStyle {
	case QualityStyleBookmark:
		rect := plan.qualityRect
		notchDepth := max(8, int(math.Round(12*scale)))
		drawBookmark(dst, rect, notchDepth, bg, border)
		// Crisp top accent rule inside the bookmark.
		ruleH := max(2, int(math.Round(2.5*scale)))
		ruleColor := scoreColor
		ruleColor.A = 235
		draw.Draw(dst, image.Rect(rect.Min.X+1, rect.Min.Y, rect.Max.X-1, rect.Min.Y+ruleH), image.NewUniform(ruleColor), image.Point{}, draw.Over)

		usableH := rect.Dy() - notchDepth - ruleH - max(4, int(math.Round(6*scale)))
		topY := rect.Min.Y + ruleH + max(3, int(math.Round(4*scale)))
		lines := plan.qualityTokens
		if len(lines) == 0 {
			return nil
		}
		lineH := usableH / len(lines)
		innerPad := max(8, int(math.Round(10*scale)))
		for i, tok := range lines {
			fs := bookmarkLineFontSize(i, scale)
			if i < len(plan.qualityLineFonts) && plan.qualityLineFonts[i] > 0 {
				fs = plan.qualityLineFonts[i]
			}
			var c color.NRGBA
			switch i {
			case 0:
				c = ink
			case 1:
				c = scoreColor
			default:
				c = color.NRGBA{R: 226, G: 232, B: 240, A: 245}
			}
			face, err := s.renderFace(fs)
			if err != nil {
				return err
			}
			band := image.Rect(rect.Min.X, topY+i*lineH, rect.Max.X, topY+(i+1)*lineH)
			drawCenteredText(dst, face, fitStudioLabel(face, tok, max(12, rect.Dx()-innerPad)), band, c)
			face.Close()
		}
	case QualityStyleIconRow:
		face, err := s.renderFace(plan.qualityFont)
		if err != nil {
			return err
		}
		defer face.Close()
		gap := max(4, int(math.Round(6*scale)))
		radius := max(5, int(math.Round(7*scale)))
		rightX := plan.qualityRect.Max.X
		for i := len(plan.qualityChips) - 1; i >= 0; i-- {
			tok := plan.qualityChips[i]
			cw := font.MeasureString(face, tok).Ceil() + 2*plan.qualityPadX
			r := image.Rect(rightX-cw, plan.qualityRect.Min.Y, rightX, plan.qualityRect.Max.Y)
			chipFill, chipBorder, chipInk := qualityChipColors(tok, tint)
			drawSoftDropShadow(dst, r, radius, max(2, int(math.Round(2*scale))), 120)
			rounded(dst, r, radius, chipBorder)
			rounded(dst, r.Inset(1), max(1, radius-1), chipFill)
			drawCenteredText(dst, face, tok, r, chipInk)
			rightX -= cw + gap
		}
	case QualityStyleMediaBadges:
		face, err := s.renderFace(plan.qualityFont)
		if err != nil {
			return err
		}
		defer face.Close()
		sc := func(v float64) int { return max(1, int(math.Round(v*plan.qualityScale))) }
		gap, radius := max(4, sc(6)), max(6, sc(8))
		iconH, iconGap := max(14, sc(16)), max(3, sc(5))
		barH := max(2, sc(2.5))
		rightX := plan.qualityRect.Max.X
		for i := len(plan.qualityChips) - 1; i >= 0; i-- {
			tok := plan.qualityChips[i]
			contentWidth := qualityInlineWidth(face, tok, iconH, iconGap)
			width := max(max(36, sc(46)), contentWidth+2*plan.qualityPadX)
			rect := image.Rect(rightX-width, plan.qualityRect.Min.Y, rightX, plan.qualityRect.Max.Y)
			accent := qualityAccentColor(tok)
			drawSoftDropShadow(dst, rect, radius, max(2, sc(3)), 140)
			rounded(dst, rect, radius, color.NRGBA{R: accent.R, G: accent.G, B: accent.B, A: 110})
			inner := rect.Inset(1)
			rounded(dst, inner, max(1, radius-1), color.NRGBA{R: 11, G: 15, B: 22, A: 234})
			bar := image.Rect(inner.Min.X+2, inner.Min.Y, inner.Max.X-2, inner.Min.Y+barH)
			draw.Draw(dst, bar, image.NewUniform(accent), image.Point{}, draw.Over)
			content := image.Rect(inner.Min.X+2, bar.Max.Y, inner.Max.X-2, inner.Max.Y)
			paintQualityInline(ctx, dst, content, face, tok, iconH, iconGap, accent, ink)
			rightX -= width + gap
		}
	case QualityStyleGlassStack, QualityStyleMinimalIcons:
		face, err := s.renderFace(plan.qualityFont)
		if err != nil {
			return err
		}
		defer face.Close()
		sc := func(v float64) int { return max(1, int(math.Round(v*plan.qualityScale))) }
		if plan.qualityStyle == QualityStyleGlassStack {
			rowH, rowGap := max(21, sc(26)), max(4, sc(5))
			iconH, iconGap := max(11, sc(13)), max(4, sc(5))
			for i, tok := range plan.qualityChips {
				y := plan.qualityRect.Min.Y + i*(rowH+rowGap)
				rect := image.Rect(plan.qualityRect.Min.X, y, plan.qualityRect.Max.X, y+rowH)
				accent := qualityAccentColor(tok)
				drawSoftDropShadow(dst, rect, rowH/2, max(2, sc(2)), 130)
				rounded(dst, rect, rowH/2, color.NRGBA{R: accent.R, G: accent.G, B: accent.B, A: 145})
				rounded(dst, rect.Inset(1), rowH/2-1, color.NRGBA{R: 12, G: 16, B: 24, A: 226})
				textRect := image.Rect(rect.Min.X+plan.qualityPadX, rect.Min.Y, rect.Max.X-plan.qualityPadX, rect.Max.Y)
				paintQualityInline(ctx, dst, textRect, face, tok, iconH, iconGap, accent, ink)
			}
			break
		}
		itemGap, iconH := max(8, sc(11)), max(12, sc(14))
		rightX := plan.qualityRect.Max.X
		for i := len(plan.qualityChips) - 1; i >= 0; i-- {
			tok := plan.qualityChips[i]
			width := qualityInlineWidth(face, tok, iconH, plan.qualityPadX)
			rect := image.Rect(rightX-width, plan.qualityRect.Min.Y, rightX, plan.qualityRect.Max.Y)
			shadow := color.NRGBA{A: 190}
			paintQualityInline(ctx, dst, rect.Add(image.Pt(0, 1)), face, tok, iconH, plan.qualityPadX, shadow, shadow)
			paintQualityInline(ctx, dst, rect, face, tok, iconH, plan.qualityPadX, ink, ink)
			rightX -= width + itemGap
			if i > 0 {
				divX := rightX + itemGap/2
				insetY := max(3, rect.Dy()/5)
				divider := image.Rect(divX, rect.Min.Y+insetY, divX+1, rect.Max.Y-insetY)
				draw.Draw(dst, divider, image.NewUniform(color.NRGBA{R: 255, G: 255, B: 255, A: 92}), image.Point{}, draw.Over)
			}
		}
	case QualityStyleAgeOnly:
		if plan.qualityCertificate != nil {
			paintCertification(dst, plan.qualityCertificate, plan.qualityRect)
			return nil
		}
		return s.paintAgeBadgeAt(dst, plan.qualityRect, plan.qualityText, plan.qualityFont, cfg.studioAgeStyle(), tint, scale)
	case QualityStyleQualityAge:
		if plan.qualitySplitX > 0 && plan.qualityAge != "" {
			return s.paintQualityAgeSplitPill(dst, plan, cfg, bg, border, ink, tint, scale)
		}
		if len(plan.qualityTokens) == 0 && plan.qualityAge != "" {
			if plan.qualityCertificate != nil {
				paintCertification(dst, plan.qualityCertificate, plan.qualityRect)
				return nil
			}
			return s.paintAgeBadgeAt(dst, plan.qualityRect, plan.qualityAge, plan.qualityFont, cfg.studioAgeStyle(), tint, scale)
		}
		fallthrough
	default:
		// Edge pill (sleek frosted capsule pill with specular border & drop shadow).
		face, err := s.renderFace(plan.qualityFont)
		if err != nil {
			return err
		}
		defer face.Close()
		r := plan.qualityRect
		radius := r.Dy() / 2
		drawSoftDropShadow(dst, r, radius, max(2, int(math.Round(2*scale))), 120)
		rounded(dst, r, radius, border)
		rounded(dst, r.Inset(1), max(1, radius-1), bg)
		drawCenteredText(dst, face, fitStudioLabel(face, plan.qualityText, r.Dx()-12), r, ink)
	}
	return nil
}

func (s *Service) paintQualityAgeSplitPill(dst *image.RGBA, plan topZonePlan, cfg Settings, bg, border, ink, tint color.NRGBA, scale float64) error {
	face, err := s.renderFace(plan.qualityFont)
	if err != nil {
		return err
	}
	defer face.Close()

	r := plan.qualityRect
	radius := max(7, int(math.Round(9*scale)))
	drawSoftDropShadow(dst, r, radius, max(2, int(math.Round(2*scale))), 125)
	outerBorder := border
	outerBorder.A = 120
	rounded(dst, r, radius, outerBorder)
	inner := r.Inset(1)
	innerRadius := max(1, radius-1)
	rounded(dst, inner, innerRadius, bg)

	divX := r.Min.X + plan.qualitySplitX
	if divX > inner.Min.X+4 && divX < inner.Max.X-4 {
		// Subtle elevated contrast compartment on the right (flat left edge, rounded right corners).
		rightZone := image.Rect(divX+1, inner.Min.Y, inner.Max.X, inner.Max.Y)
		compMask := image.NewAlpha(rightZone)
		for y := rightZone.Min.Y; y < rightZone.Max.Y; y++ {
			for x := rightZone.Min.X; x < rightZone.Max.X; x++ {
				cov := roundedRectCoverage(inner, innerRadius, x, y)
				if cov > 0 {
					compMask.SetAlpha(x, y, color.Alpha{A: uint8(math.Round(255 * cov))})
				}
			}
		}
		draw.DrawMask(dst, rightZone, image.NewUniform(color.NRGBA{R: 255, G: 255, B: 255, A: 30}), image.Point{}, compMask, rightZone.Min, draw.Over)
		// Crisp vertical divider line.
		divColor := color.NRGBA{R: 255, G: 255, B: 255, A: 125}
		draw.Draw(dst, image.Rect(divX, inner.Min.Y+3, divX+1, inner.Max.Y-3), image.NewUniform(divColor), image.Point{}, draw.Over)

		leftRect := image.Rect(r.Min.X, r.Min.Y, divX, r.Max.Y)
		rightRect := image.Rect(divX+1, r.Min.Y, r.Max.X, r.Max.Y)
		drawCenteredText(dst, face, fitStudioLabel(face, plan.qualityText, leftRect.Dx()-8), leftRect, ink)
		if plan.qualityCertificate != nil {
			paintCertification(dst, plan.qualityCertificate, rightRect.Inset(3))
		} else if cfg.studioAgeStyle() != "" {
			return s.paintAgeBadgeAt(dst, rightRect.Inset(2), plan.qualityAge, plan.qualityFont, cfg.studioAgeStyle(), tint, scale)
		} else {
			drawCenteredText(dst, face, fitStudioLabel(face, strings.ToUpper(strings.TrimSpace(plan.qualityAge)), rightRect.Dx()-6), rightRect, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
		}
		return nil
	}
	combined := plan.qualityText + " · " + strings.ToUpper(strings.TrimSpace(plan.qualityAge))
	drawCenteredText(dst, face, fitStudioLabel(face, combined, r.Dx()-12), r, ink)
	return nil
}

func standaloneAgeFontSize(scale float64) float64 {
	return math.Max(10.5, 13.5*scale)
}

func (s *Service) planStandaloneAge(w, h int, ageText string, certificate image.Image, topPlan topZonePlan, bottomReserve int, cfg Settings, scale float64) (image.Rectangle, error) {
	label := strings.ToUpper(ageText)
	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
	margin := max(10, sc(18))
	gutter := max(8, sc(10))

	face, err := s.renderFace(standaloneAgeFontSize(scale))
	if err != nil {
		return image.Rectangle{}, err
	}
	tw := (ratingLine{numericAgeRun(label, cfg.AgeRatingFormat)}).width(face)
	face.Close()

	padX := max(10, sc(14))
	bh := max(25, sc(33))
	bw := max(bh, tw+2*padX)
	if certificate != nil {
		bw = certificationWidth(certificate, bh)
	}

	// Place naturally at top-left when clear; otherwise drop cleanly below a top
	// ribbon or anchor at bottom-right above ratings when a diagonal sash occupies top-left.
	x := margin
	y := margin
	candidate := image.Rect(x, y, x+bw, y+bh)
	if !topPlan.ribbonRect.Empty() && topPlan.ribbonShape != RibbonShapeBottom && candidate.Overlaps(topPlan.ribbonRect.Inset(-gutter)) {
		if topPlan.ribbonShape == RibbonShapeSash {
			x = w - margin - bw
			y = max(margin, h-bottomReserve-bh-gutter)
		} else {
			y = topPlan.ribbonRect.Max.Y + gutter
		}
		candidate = image.Rect(x, y, x+bw, y+bh)
	}
	if !topPlan.qualityRect.Empty() && candidate.Overlaps(topPlan.qualityRect.Inset(-gutter)) {
		x = margin
		y = max(margin, h-bottomReserve-bh-gutter)
		candidate = image.Rect(x, y, x+bw, y+bh)
	}
	return candidate, nil
}

// Render the card samples with the same shapes, font and artwork as the poster.
func (s *Service) paintAgeStylePreviews(ctx context.Context, preview *canvasPreview, tint color.NRGBA) error {
	text, official, number := preview.ageText, preview.officialAgeText, preview.numericAgeText
	key := preview.ageBadgeKey
	if text == "" && official == "" && number == "" {
		text, official, number = "PG-13", "PG-13", "13+"
		key = certificationBadgeKey("US", "PG-13")
	}
	certificate := loadCertificationBadge(ctx, key)
	preview.AgeStylePreviews = make(map[string]string, 6)
	for _, card := range []struct{ key, style, label string }{
		{"official", AgeStyleShield, official},
		{AgeStyleShield, AgeStyleShield, text},
		{AgeStylePill, AgeStylePill, text},
		{AgeStyleMinimal, AgeStyleMinimal, text},
		{AgeRatingNumber, AgeRatingNumber, number},
		{AgeRatingCheck, AgeRatingCheck, number},
	} {
		sample := image.NewRGBA(image.Rect(0, 0, 112, 37))
		if card.key == "official" && certificate != nil {
			paintCertification(sample, certificate, sample.Bounds().Inset(2))
		} else {
			mark, err := s.rasterAgeMark(card.label, card.style, tint)
			if err != nil {
				return err
			}
			x := (sample.Bounds().Dx() - mark.Bounds().Dx()) / 2
			draw.Draw(sample, mark.Bounds().Add(image.Pt(x, 0)), mark, image.Point{}, draw.Over)
		}
		var data bytes.Buffer
		if err := png.Encode(&data, sample); err != nil {
			return err
		}
		preview.AgeStylePreviews[card.key] = canvasDataURL("image/png", data.Bytes())
	}
	return nil
}

func (s *Service) rasterAgeMark(label, style string, tint color.NRGBA) (*image.RGBA, error) {
	const size = 13.5
	face, err := s.renderFace(size)
	if err != nil {
		return nil, err
	}
	width := min(112, max(37, (ratingLine{numericAgeRun(strings.ToUpper(label), style)}).width(face)+32))
	face.Close()
	mark := image.NewRGBA(image.Rect(0, 0, width, 37))
	return mark, s.paintAgeBadgeAt(mark, mark.Bounds().Inset(2), label, size, style, tint, 1)
}

func (s *Service) paintAgeBadgeAt(dst *image.RGBA, rect image.Rectangle, label string, fontSize float64, style string, tint color.NRGBA, scale float64) error {
	upper := strings.ToUpper(strings.TrimSpace(label))
	if upper == "" || rect.Empty() {
		return nil
	}
	face, err := s.renderFace(fontSize)
	if err != nil {
		return err
	}
	defer face.Close()

	fitted := fitStudioLabel(face, upper, max(12, rect.Dx()-10))
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}

	switch style {
	case AgeRatingNumber, AgeRatingCheck:
		line := ratingLine{numericAgeRun(fitted, style)}
		line.paint(dst, face, rect.Min.X+max(0, (rect.Dx()-line.width(face))/2), rect, white, true)
	case AgeStylePill:
		radius := rect.Dy() / 2
		drawSoftDropShadow(dst, rect, radius, max(2, int(math.Round(2*scale))), 120)
		rounded(dst, rect, radius, color.NRGBA{R: 255, G: 255, B: 255, A: 115})
		rounded(dst, rect.Inset(1), max(1, radius-1), color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 222})
		drawCenteredText(dst, face, fitted, rect, white)
	case AgeStyleMinimal:
		// Crisp typographic stamp with subtle left accent rule and drop shadow.
		ruleW := max(2, int(math.Round(3*scale)))
		ruleH := max(12, rect.Dy()*3/5)
		ruleY := rect.Min.Y + (rect.Dy()-ruleH)/2
		tw := font.MeasureString(face, fitted).Ceil()
		contentW := ruleW + max(5, int(math.Round(7*scale))) + tw
		startX := rect.Min.X + max(0, (rect.Dx()-contentW)/2)
		rounded(dst, image.Rect(startX, ruleY+1, startX+ruleW, ruleY+ruleH+1), ruleW/2, color.NRGBA{A: 170})
		rounded(dst, image.Rect(startX, ruleY, startX+ruleW, ruleY+ruleH), ruleW/2, color.NRGBA{R: 255, G: 255, B: 255, A: 225})
		drawLeftTextWithShadow(dst, face, fitted, startX+ruleW+max(5, int(math.Round(7*scale))), rect, white)
	default:
		// Cinema certification shield: thick bright outer frame, rich dark plate, inner hairline.
		radius := max(5, int(math.Round(7*scale)))
		borderW := max(2, int(math.Round(2*scale)))
		drawSoftDropShadow(dst, rect, radius, max(2, int(math.Round(2*scale))), 145)
		rounded(dst, rect, radius, color.NRGBA{R: 255, G: 255, B: 255, A: 238})
		plate := rect.Inset(borderW)
		if !plate.Empty() {
			rounded(dst, plate, max(1, radius-borderW), color.NRGBA{R: 10, G: 14, B: 22, A: 234})
		}
		hairline := plate.Inset(max(2, int(math.Round(2*scale))))
		if hairline.Dx() > 6 && hairline.Dy() > 6 {
			drawRoundedFrame(dst, hairline, max(1, radius-borderW-2), 1, color.NRGBA{R: 255, G: 255, B: 255, A: 72})
		}
		drawCenteredText(dst, face, fitted, rect, white)
	}
	return nil
}

func drawBookmark(dst *image.RGBA, rect image.Rectangle, notchDepth int, fill, border color.NRGBA) {
	midX := (rect.Min.X + rect.Max.X) / 2
	halfW := math.Max(1, float64(rect.Dx())/2.0)
	// Subtle drop shadow directly below the notched bottom edge (never under the translucent body).
	shadow := color.NRGBA{R: 0, G: 0, B: 0, A: 95}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			distFromCenter := math.Abs(float64(x - midX))
			cutoffY := float64(rect.Max.Y-notchDepth) + float64(notchDepth)*(distFromCenter/halfW)
			if float64(y) > cutoffY {
				continue
			}
			isBorder := x == rect.Min.X || x == rect.Max.X-1 || math.Abs(float64(y)-cutoffY) < 1.2
			if isBorder {
				blendOver(dst, x, y, border)
			} else {
				blendOver(dst, x, y, fill)
			}
			for dy := 1; dy <= 2; dy++ {
				sy := y + dy
				if float64(sy) > cutoffY && sy < dst.Bounds().Max.Y {
					blendOver(dst, x, sy, shadow)
				}
			}
		}
	}
}

func (s *Service) paintFrostedBar(dst *image.RGBA, elements PosterElements, cfg Settings, tint, scoreColor color.NRGBA, ageAlreadyShown bool, scale float64) error {
	left := primaryRatingLine(elements, cfg)
	right := bottomDetailLine(elements, cfg, ageAlreadyShown)
	if len(left) == 0 && len(right) == 0 {
		return nil
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	margin := max(12, int(math.Round(20*scale)))
	barH := max(36, int(math.Round(50*scale)))
	rect := image.Rect(margin, h-margin-barH, w-margin, h-margin)

	rounded(dst, rect, max(9, int(math.Round(12*scale))), color.NRGBA{R: 255, G: 255, B: 255, A: 68})
	rounded(dst, rect.Inset(1), max(8, int(math.Round(11*scale))), color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 205})

	padX := max(12, int(math.Round(18*scale)))
	ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
	muted := color.NRGBA{R: 224, G: 230, B: 238, A: 225}

	if len(left) > 0 {
		fScore, err := s.renderFace(math.Max(13, 19*scale))
		if err != nil {
			return err
		}
		defer fScore.Close()
		dotR := max(4, int(math.Round(5.5*scale)))
		cy := rect.Min.Y + barH/2
		cx := rect.Min.X + padX + dotR
		if !cfg.HideDot {
			rounded(dst, image.Rect(cx-dotR, cy-dotR, cx+dotR, cy+dotR), dotR, scoreColor)
		}
		textX := rect.Min.X + padX
		if !cfg.HideDot {
			textX = cx + dotR + max(7, int(math.Round(10*scale)))
		}
		left.paint(dst, fScore, textX, rect, ink, false)
	}
	if len(right) > 0 {
		fMeta, err := s.renderFace(math.Max(11, 14.5*scale))
		if err != nil {
			return err
		}
		defer fMeta.Close()
		right.paint(dst, fMeta, rect.Max.X-padX-right.width(fMeta), rect, muted, false)
	}
	return nil
}

func (s *Service) paintScoreBar(dst *image.RGBA, elements PosterElements, cfg Settings, tint, scoreColor color.NRGBA, ageAlreadyShown bool, scale float64) error {
	left := primaryRatingLine(elements, cfg)
	right := bottomDetailLine(elements, cfg, ageAlreadyShown)
	if len(left) == 0 && len(right) == 0 {
		return nil
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	stripH := max(44, int(math.Round(62*scale)))
	stripRect := image.Rect(0, h-stripH, w, h)
	draw.Draw(dst, stripRect, image.NewUniform(color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 215}), image.Point{}, draw.Over)

	margin := max(14, int(math.Round(24*scale)))
	textBand := image.Rect(margin, h-stripH+max(4, int(math.Round(6*scale))), w-margin, h-max(14, int(math.Round(20*scale))))
	ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
	muted := color.NRGBA{R: 224, G: 230, B: 238, A: 220}

	if len(left) > 0 {
		fScore, err := s.renderFace(math.Max(13, 18*scale))
		if err != nil {
			return err
		}
		defer fScore.Close()
		left.paint(dst, fScore, margin, textBand, ink, false)
	}
	if len(right) > 0 {
		fMeta, err := s.renderFace(math.Max(11, 14*scale))
		if err != nil {
			return err
		}
		defer fMeta.Close()
		right.paint(dst, fMeta, w-margin-right.width(fMeta), textBand, muted, false)
	}
	// Proportional score progress track along the bottom edge.
	trackH := max(4, int(math.Round(6*scale)))
	trackY := h - max(8, int(math.Round(12*scale))) - trackH
	trackW := w - 2*margin
	trackRect := image.Rect(margin, trackY, margin+trackW, trackY+trackH)
	rounded(dst, trackRect, trackH/2, color.NRGBA{R: 255, G: 255, B: 255, A: 50})
	fillFrac := math.Max(0, math.Min(1, elements.NumericScore/10.0))
	if fillFrac > 0 {
		fillW := max(trackH, int(math.Round(float64(trackW)*fillFrac)))
		rounded(dst, image.Rect(margin, trackY, margin+fillW, trackY+trackH), trackH/2, scoreColor)
	}
	return nil
}

func (s *Service) paintMinimalistRating(dst *image.RGBA, elements PosterElements, cfg Settings, scoreColor color.NRGBA, ageAlreadyShown bool, scale float64) error {
	var parts ratingLine
	if cfg.Details && elements.Year > 0 {
		parts = append(parts, ratingRun{text: fmt.Sprint(elements.Year)})
	}
	if scores := primaryRatingLine(elements, cfg); len(scores) > 0 {
		if len(parts) > 0 {
			parts = append(parts, ratingRun{text: "  ·  "})
		}
		parts = append(parts, scores...)
	}
	if cfg.Details && !ageAlreadyShown && cfg.ShowAgeRating() && strings.TrimSpace(elements.ContentRating) != "" {
		if len(parts) > 0 {
			parts = append(parts, ratingRun{text: "  ·  "})
		}
		parts = append(parts, elements.bottomAgeRun)
	}
	if len(parts) == 0 {
		return nil
	}
	line := joinRatingRuns(parts, "")
	face, err := s.renderFace(math.Max(12, 16.5*scale))
	if err != nil {
		return err
	}
	defer face.Close()
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	band := image.Rect(0, h-max(34, int(math.Round(46*scale))), w, h-max(8, int(math.Round(12*scale))))
	line.paint(dst, face, band.Min.X+(band.Dx()-line.width(face))/2, band, scoreColor, true)
	return nil
}

func (s *Service) paintCleanRating(dst *image.RGBA, elements PosterElements, cfg Settings, scoreColor color.NRGBA, ageAlreadyShown bool, scale float64) error {
	score := primaryRatingLine(elements, cfg)
	// Preserve natural runtime casing ("48m") rather than uppercasing.
	right := bottomDetailLine(elements, cfg, ageAlreadyShown)
	if len(score) == 0 && len(right) == 0 {
		return nil
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	margin := max(16, int(math.Round(26*scale)))
	band := image.Rect(margin, h-max(42, int(math.Round(54*scale))), w-margin, h-max(10, int(math.Round(14*scale))))

	if len(score) > 0 {
		fScore, err := s.renderFace(math.Max(16, 25*scale))
		if err != nil {
			return err
		}
		defer fScore.Close()
		score.paint(dst, fScore, margin, band, scoreColor, true)
	}
	if len(right) > 0 {
		fMeta, err := s.renderFace(math.Max(11, 15*scale))
		if err != nil {
			return err
		}
		defer fMeta.Close()
		right.paint(dst, fMeta, w-margin-right.width(fMeta), band, color.NRGBA{R: 240, G: 244, B: 248, A: 240}, true)
	}
	return nil
}

// Studio pills keep the original single-row layout for legacy settings.
// An explicit source list can wrap to keep every selected score visible.
type studioPillItem struct {
	line ratingLine
	rect image.Rectangle
}

func (s *Service) planStudioPillRow(w, h int, elements PosterElements, cfg Settings, ageAlreadyShown bool, scale float64) ([]studioPillItem, float64, int, int, error) {
	var lines []ratingLine
	var labels ratingLine
	if cfg.Ratings {
		if len(elements.ratingRunsForPaint) > 0 {
			labels = append(labels, elements.ratingRunsForPaint...)
		} else {
			for _, rl := range elements.RatingLabels {
				if clean := sanitizeLabel(rl); clean != "" {
					labels = append(labels, ratingRun{text: clean})
				}
			}
		}
		if len(labels) == 0 && elements.NumericScore > 0 {
			labels = append(labels, ratingRun{text: primaryRatingText(elements, cfg)})
		}
	}
	for _, label := range labels {
		lines = append(lines, ratingLine{label})
	}
	if detail := bottomDetailLine(elements, cfg, ageAlreadyShown); len(detail) > 0 {
		lines = append(lines, detail)
	}
	if len(lines) == 0 {
		return nil, 0, 0, 0, nil
	}

	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
	margin := max(12, sc(18))
	maxRowW := w - 2*margin
	baseFont := 14.5
	if cfg.Size == "large" || cfg.Size == "extra-large" {
		baseFont = 15.5
	} else if cfg.Size == "small" {
		baseFont = 12.5
	}

	// Try normal then progressively more compact scales to fit the pills.
	var bestItems []studioPillItem
	var bestFS float64
	var bestPadX, bestMarker int
	for _, fScale := range []float64{1.0, 0.88, 0.78} {
		fs := math.Max(10, baseFont*scale*fScale)
		face, err := s.renderFace(fs)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		padX := max(8, sc(12*fScale))
		gap := max(5, sc(8*fScale))
		pillH := max(26, sc(36*fScale))
		markerW := 0
		if !cfg.HideDot {
			markerW = max(9, sc(12*fScale))
		}
		y := h - margin - pillH
		if cfg.Position == "top" {
			y = margin
		}
		x := margin
		var items []studioPillItem
		allFit := true
		for _, line := range lines {
			pw := line.width(face) + 2*padX + markerW
			if x+pw > w-margin {
				if cfg.RatingSources == nil || pw > maxRowW {
					allFit = false
					break
				}
				x = margin
				y += pillH + gap
			}
			items = append(items, studioPillItem{
				line: line,
				rect: image.Rect(x, y, x+pw, y+pillH),
			})
			x += pw + gap
		}
		face.Close()
		// Lay out the explicit order from the top of the strip, then anchor
		// the last row at the bottom of the poster.
		if cfg.RatingLayout != RatingLayoutOutlined || cfg.Position != "top" {
			offset := h - margin - pillH - y
			for i := range items {
				items[i].rect = items[i].rect.Add(image.Pt(0, offset))
			}
		}
		if len(items) > len(bestItems) {
			bestItems, bestFS, bestPadX, bestMarker = items, fs, padX, markerW
		}
		if allFit {
			return items, fs, padX, markerW, nil
		}
	}
	// Guarantee at least the first pill fits cleanly within maxRowW.
	if len(bestItems) == 0 && len(lines) > 0 {
		fs := math.Max(10, 11*scale)
		pillH := max(24, sc(30))
		y := h - margin - pillH
		if cfg.Position == "top" {
			y = margin
		}
		bestItems = []studioPillItem{{line: lines[0], rect: image.Rect(margin, y, margin+maxRowW, y+pillH)}}
		bestFS, bestPadX, bestMarker = fs, max(8, sc(10)), 0
	}
	return bestItems, bestFS, bestPadX, bestMarker, nil
}

func (s *Service) paintStudioPills(dst *image.RGBA, elements PosterElements, cfg Settings, tint, scoreColor, customAccent color.NRGBA, ageAlreadyShown bool, scale float64) error {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	items, fs, padX, markerW, err := s.planStudioPillRow(w, h, elements, cfg, ageAlreadyShown, scale)
	if err != nil || len(items) == 0 {
		return err
	}
	face, err := s.renderFace(fs)
	if err != nil {
		return err
	}
	defer face.Close()

	radius := max(7, int(math.Round(10*scale)))
	dotR := max(3, int(math.Round(3.5*scale)))
	for _, it := range items {
		r := it.rect
		ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
		marker := scoreColor
		if cfg.RatingLayout == RatingLayoutOutlined {
			lineColor := scoreColor
			lineColor.A = 235
			paintCanvasPlate(dst, r, radius, color.NRGBA{A: 218}, lineColor, max(1, int(math.Round(scale))))
		} else if cfg.Style == "solid" {
			fill := customAccent
			fill.A = 242
			rounded(dst, r, radius, fill)
			ink = readableInk(fill)
			marker = ink
		} else {
			rounded(dst, r, radius, color.NRGBA{R: 255, G: 255, B: 255, A: 72})
			rounded(dst, r.Inset(1), max(1, radius-1), color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 212})
		}
		if markerW > 0 {
			cy := r.Min.Y + r.Dy()/2
			cx := r.Min.X + padX + dotR
			rounded(dst, image.Rect(cx-dotR, cy-dotR, cx+dotR, cy+dotR), dotR, marker)
		}
		it.line.paint(dst, face, r.Min.X+padX+markerW, r, ink, false)
	}
	return nil
}

func primaryRatingText(elements PosterElements, cfg Settings) string {
	if !cfg.Ratings {
		return ""
	}
	if len(elements.RatingLabels) > 0 {
		if cfg.RatingStyle == "combined" {
			label := elements.RatingLabels[0]
			if !cfg.HideDenominator && !strings.Contains(label, "/") {
				return label + "/10"
			}
			return label
		}
		return strings.Join(elements.RatingLabels, " · ")
	}
	if elements.NumericScore > 0 {
		if cfg.HideDenominator {
			return fmt.Sprintf("%.1f", elements.NumericScore)
		}
		return fmt.Sprintf("%.1f/10", elements.NumericScore)
	}
	return ""
}

func sanitizeLabel(label string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 32 {
			return -1
		}
		return r
	}, label))
}

func baselineY(face font.Face, rect image.Rectangle) int {
	m := face.Metrics()
	return rect.Min.Y + (rect.Dy()-m.Height.Ceil())/2 + m.Ascent.Ceil()
}

func drawCenteredText(dst *image.RGBA, face font.Face, text string, rect image.Rectangle, ink color.NRGBA) {
	tw := font.MeasureString(face, text).Ceil()
	dot := fixed.P(rect.Min.X+(rect.Dx()-tw)/2, baselineY(face, rect))
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawCenteredTextWithShadow(dst *image.RGBA, face font.Face, text string, rect image.Rectangle, ink color.NRGBA) {
	tw := font.MeasureString(face, text).Ceil()
	dot := fixed.P(rect.Min.X+(rect.Dx()-tw)/2, baselineY(face, rect))
	sh := font.Drawer{Dst: dst, Src: image.NewUniform(color.NRGBA{A: 210}), Face: face, Dot: dot.Add(fixed.P(0, 2))}
	sh.DrawString(text)
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawLeftText(dst *image.RGBA, face font.Face, text string, x int, rect image.Rectangle, ink color.NRGBA) {
	dot := fixed.P(x, baselineY(face, rect))
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawLeftTextWithShadow(dst *image.RGBA, face font.Face, text string, x int, rect image.Rectangle, ink color.NRGBA) {
	dot := fixed.P(x, baselineY(face, rect))
	sh := font.Drawer{Dst: dst, Src: image.NewUniform(color.NRGBA{A: 210}), Face: face, Dot: dot.Add(fixed.P(0, 2))}
	sh.DrawString(text)
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawRightText(dst *image.RGBA, face font.Face, text string, rightX int, rect image.Rectangle, ink color.NRGBA) {
	tw := font.MeasureString(face, text).Ceil()
	dot := fixed.P(rightX-tw, baselineY(face, rect))
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawRightTextWithShadow(dst *image.RGBA, face font.Face, text string, rightX int, rect image.Rectangle, ink color.NRGBA) {
	tw := font.MeasureString(face, text).Ceil()
	dot := fixed.P(rightX-tw, baselineY(face, rect))
	sh := font.Drawer{Dst: dst, Src: image.NewUniform(color.NRGBA{A: 210}), Face: face, Dot: dot.Add(fixed.P(0, 2))}
	sh.DrawString(text)
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}
