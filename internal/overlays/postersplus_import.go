package overlays

import (
	_ "embed"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
)

// PostersPlus (github.com/UmbraProjects/PostersPlus) carries a whole poster
// design as the query of a /poster settings URL; "Share settings" adds
// share=1 and drops keys. The importer reads that text as data only: it never
// opens the URL, keeps nothing about the host it names, and drops any
// credential or title identity without echoing its value.

//go:embed postersplus_names.txt
var postersPlusNamesFile string

var postersPlusLongNames = func() map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(postersPlusNamesFile, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		short, long, ok := strings.Cut(line, " ")
		if ok {
			out[short] = long
		}
	}
	return out
}()

const maxPostersPlusParams = 600

var postersPlusParamName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,63}$`)

// postersPlusImport is the review the console shows before a design is used.
type postersPlusImport struct {
	designImport
	// Shape is the layout the link was shared from. Ether keeps a portrait
	// and a landscape value in one design only where the setting is shared.
	Shape string `json:"shape"`
	// Removed lists the names, never the values, of credentials and title
	// identity found in the link and left out of the import.
	Removed []string `json:"removed,omitempty"`
}

// postersPlusParams reads a pasted PostersPlus URL or query into long setting
// names. Later spellings never replace an earlier long one, as upstream reads
// them.
func postersPlusParams(text string) (map[string]string, []string, error) {
	text = strings.TrimSpace(text)
	query := text
	if strings.Contains(text, "?") || strings.Contains(text, "://") {
		u, err := url.Parse(text)
		if err != nil {
			return nil, nil, designImportError(extend.T("Paste a PostersPlus poster or share link."))
		}
		query = u.RawQuery
	}
	values, err := url.ParseQuery(query)
	if err != nil || len(values) == 0 {
		return nil, nil, designImportError(extend.T("Paste a PostersPlus poster or share link."))
	}
	if len(values) > maxPostersPlusParams {
		return nil, nil, designImportError(extend.T("This link has too many settings."))
	}
	params := map[string]string{}
	long := map[string]bool{}
	var removed []string
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, raw := range keys {
		name := strings.ToLower(strings.TrimSpace(raw))
		if !postersPlusParamName.MatchString(name) {
			continue
		}
		value := ""
		if v := values[raw]; len(v) > 0 {
			value = strings.TrimSpace(v[0])
		}
		if len(value) > 1000 {
			value = value[:1000]
		}
		spelled := postersPlusLongName(name)
		if postersPlusPrivate(spelled) {
			if !slices.Contains(removed, spelled) {
				removed = append(removed, spelled)
			}
			continue
		}
		if spelled == name {
			long[name] = true
		} else if long[spelled] {
			continue
		}
		params[spelled] = value
	}
	for _, name := range postersPlusWeightParams {
		if v, ok := params[name]; ok {
			params[name] = postersPlusExpandWeights(v)
		}
	}
	slices.Sort(removed)
	return params, removed, nil
}

func postersPlusLongName(name string) string {
	if long, ok := postersPlusLongNames[name]; ok {
		return long
	}
	if rest, ok := strings.CutPrefix(name, "_"); ok {
		if long, ok := postersPlusLongNames[rest]; ok {
			return "landscape_" + long
		}
	}
	return name
}

// Title identity, access keys and data-service keys never enter a design.
func postersPlusPrivate(name string) bool {
	switch name {
	case "tmdb_id", "imdb_id", "type", "stremio_id", "anilist_id", "kitsu_id", "mal_id", "pp_ts":
		return true
	}
	for _, word := range []string{"key", "token", "secret", "password", "auth"} {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

var postersPlusWeightParams = []string{"movie_weights", "tv_weights", "anime_movie_weights", "anime_tv_weights"}

var postersPlusWeightSources = map[string]string{
	"lb": "letterboxd", "tk": "trakt", "rt": "tomatoes", "pc": "popcorn", "im": "imdb", "mc": "metacritic",
	"mu": "metacriticuser", "tm": "tmdb", "re": "rogerebert", "mal": "myanimelist", "al": "anilist", "ki": "kitsu",
}

func postersPlusExpandWeights(value string) string {
	parts := strings.Split(value, ",")
	for i, part := range parts {
		name, weight, ok := strings.Cut(part, ":")
		if long, known := postersPlusWeightSources[strings.ToLower(strings.TrimSpace(name))]; known && ok {
			parts[i] = long + ":" + weight
		}
	}
	return strings.Join(parts, ",")
}

func readPostersPlusDesign(r io.Reader) (postersPlusImport, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxDesignBytes+1))
	if err != nil || len(raw) > maxDesignBytes {
		return postersPlusImport{}, designImportError(extend.T("This file is too large."))
	}
	params, removed, err := postersPlusParams(string(raw))
	if err != nil {
		return postersPlusImport{}, err
	}
	out := mapPostersPlusDesign(params)
	out.Removed = removed
	cfg := normalizeSettings(ApplyOverride(Settings{RatingSources: out.RatingSources}, out.Design))
	if err := validateSettings(cfg); err != nil {
		return postersPlusImport{}, designImportError(extend.T("The preset contains settings Ether cannot use."))
	}
	out.Design = normalizeStyleOverride(out.Design)
	return out, nil
}

// Settings the request carries that are not part of the look: who the client
// is, how big the poster is, or a debugging switch.
var postersPlusClientParams = map[string]bool{
	"share": true, "shape": true, "debug": true, "nocache": true, "resolution": true, "season": true, "episode": true,
	"primary_client": true, "logo_language": true, "logo_language_secondary": true,
	"bar_bottom_inset": true, "sash_badge_inset": true,
}

// Settings that choose data: score sources and weights, lists, awards and
// language choices. Ether uses its own catalogue, ratings and sources.
func postersPlusDataParam(name string) bool {
	if slices.Contains(postersPlusWeightParams, name) {
		return true
	}
	for _, prefix := range []string{"trending", "award", "festival", "watchlist", "fallback_", "imdb_rating", "tmdb_rating",
		"anime_", "cinemeta", "poster_pick", "art_source", "poster_lang", "logo_lang", "label_lang", "original_labels",
		"digital_", "cinema_assumed", "release_", "airing_", "wait_for_quality", "quality"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

type postersPlusMapper struct {
	params map[string]string
	used   map[string]bool
	out    postersPlusImport
}

func (m *postersPlusMapper) get(name, fallback string) string {
	m.used[name] = true
	if v, ok := m.params[name]; ok && v != "" {
		return strings.ToLower(v)
	}
	return fallback
}

// flag reads an on/off setting as upstream does: anything but 0, false or
// no is on, and an absent or empty value keeps the default.
// postersPlusTrue reads an upstream boolean that was set: anything but
// 0, false or no.
func postersPlusTrue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "false", "no":
		return false
	}
	return true
}

func (m *postersPlusMapper) flag(name, fallback string) bool {
	switch m.get(name, fallback) {
	case "0", "false", "no":
		return false
	}
	return true
}

func (m *postersPlusMapper) num(name string, fallback, lo, hi float64) float64 {
	m.used[name] = true
	v, err := strconv.ParseFloat(strings.TrimSpace(m.params[name]), 64)
	if err != nil || !finite(v) {
		return fallback
	}
	return max(lo, min(hi, v))
}

// postersPlusPalettes are upstream's score_color_mode palettes, measured
// as the colour each score band draws.
var postersPlusPalettes = map[string][]ScoreBand{
	"0": {{0, "#ff5050", "#a02828"}, {50, "#ffd25a", "#c89628"}, {70, "#78ffa0", "#28aa5a"}, {85, "#be8cff", "#ba55d3"}},
	"1": {
		{0, "#b41e1e", "#780f0f"}, {17, "#ff4646", "#c82d2d"}, {34, "#c88214", "#965a0a"},
		{50, "#ffd73c", "#d2a51e"}, {67, "#32a050", "#196e32"}, {84, "#6ef596", "#3cbe64"},
	},
	"2": PrestigeScorePalette,
}

// minimalist maps rating_display_mode=3 to an exact info line. Split
// layout is not built yet and returns nil.
func (m *postersPlusMapper) minimalist(hideGenre, hideYear, hideRating bool) *InfoLine {
	mode := m.get("minimalist_append_mode", "0")
	v := &InfoLine{Kind: "minimalist", ScoreAs: "number"}
	switch mode {
	case "0":
		v.Fields = []string{"genre", "year"}
		if !hideRating {
			v.ScoreAs = "color"
		}
		if hideYear && !hideRating {
			v.Fields, v.ScoreAs = []string{"genre", "rating"}, "number"
		}
	case "1":
		v.Fields = []string{"genre", "rating"}
	case "2":
		v.Fields = []string{"genre", "year", "rating"}
	default:
		return nil
	}
	v.Fields = slices.DeleteFunc(v.Fields, func(f string) bool {
		return (f == "genre" && hideGenre) || (f == "year" && hideYear) || (f == "rating" && hideRating)
	})
	v.Fields = m.metaOrder(v.Fields)
	if len(v.Fields) == 0 {
		return nil
	}
	v.Separator = "pip"
	if m.get("minimalist_separator", "pip") == "bullet" {
		v.Separator = "bullet"
	}
	v.ScoreMark = map[string]string{"pip": "pip", "bullet": "bullet", "pip_star": "pipStar", "bullet_star": "bulletStar"}[m.get("minimalist_rating_separator", "star")]
	if v.ScoreMark == "" {
		v.ScoreMark = "star"
	}
	v.Size = m.num("minimalist_mode_font_size_ratio", .055, .01, .5)
	v.X = m.num("minimalist_mode_font_x_offset", .05, 0, 1)
	v.Y = m.num("minimalist_mode_font_y_offset", .92, 0, 1)
	v.Center = m.flag("minimalist_center", "false")
	v.OutOf10 = m.flag("minimalist_score_out_of_10", "false")
	v.Color = m.textColor(infoDefaultColor)
	v.Palette = m.palette(false)
	if m.get("rating_badges", "") != "" {
		m.row("rating_badges", "skipped", "no_match")
	}
	return v
}

// palette is score_color_mode's palette. Frosted (4) takes the poster's
// frost tint on a Rating Bar, which is not built yet; elsewhere upstream
// reads it as Prestige.
func (m *postersPlusMapper) palette(bar bool) []ScoreBand {
	mode := m.get("score_color_mode", "2")
	if mode == "4" {
		if bar {
			m.row("Frosted score colours", "adjusted", "gradient")
		}
		mode = "2"
	}
	if bands, ok := postersPlusPalettes[mode]; ok {
		return slices.Clone(bands)
	}
	m.row("Custom score colours", "skipped", "no_match")
	return slices.Clone(PrestigeScorePalette)
}

func (m *postersPlusMapper) textColor(fallback string) string {
	c := strings.ToLower(strings.TrimPrefix(m.get("rating_text_color", ""), "#"))
	if c == "" {
		return fallback
	}
	if validHex("#" + c) {
		m.row("Rating text colour", "ready", "")
		return "#" + c
	}
	m.row("Rating text colour", "skipped", "no_match")
	return fallback
}

// metaOrder sorts fields by meta_order when it names all three.
func (m *postersPlusMapper) metaOrder(fields []string) []string {
	order := strings.Split(m.get("meta_order", ""), ",")
	if len(order) != 3 {
		return fields
	}
	rank := map[string]int{}
	for i, f := range order {
		rank[strings.TrimSpace(f)] = i + 1
	}
	if rank["genre"] > 0 && rank["year"] > 0 && rank["rating"] > 0 {
		slices.SortStableFunc(fields, func(a, b string) int { return rank[a] - rank[b] })
	}
	return fields
}

// clean maps rating_display_mode=2.
func (m *postersPlusMapper) clean(hideGenre, hideRating bool) *InfoLine {
	v := &InfoLine{Kind: "clean", Fields: m.metaOrder([]string{"genre", "rating"})}
	v.Fields = slices.DeleteFunc(v.Fields, func(f string) bool {
		return (f == "genre" && hideGenre) || (f == "rating" && hideRating)
	})
	if len(v.Fields) == 0 {
		return nil
	}
	v.Size = m.num("numeric_score_font_size_ratio", .10, .01, .5)
	v.Y = m.num("numeric_score_y_offset", .90, 0, 1)
	v.OutOf10 = m.flag("score_out_of_10", "false")
	v.Color = m.textColor(labelDefaultColor)
	v.Palette = slices.Clone(PrestigeScorePalette)
	if m.get("rating_badges", "") != "" {
		m.row("rating_badges", "skipped", "no_match")
	}
	return v
}

// ratingBar maps rating_display_mode=1. The sash-label append modes are not
// built and return nil.
func (m *postersPlusMapper) ratingBar(hideGenre, hideYear, hideRating bool) *InfoLine {
	if m.get("accent_bar_append_mode", "0") != "0" {
		return nil
	}
	v := &InfoLine{Kind: "ratingBar", Fields: m.metaOrder([]string{"genre", "year", "rating"})}
	v.Fields = slices.DeleteFunc(v.Fields, func(f string) bool {
		return (f == "genre" && hideGenre) || (f == "year" && hideYear) || (f == "rating" && hideRating)
	})
	if len(v.Fields) == 0 {
		return nil
	}
	v.Size = m.num("accent_bar_font_size_ratio", .08, .01, .5)
	v.Y = m.num("accent_bar_y_offset", .90, 0, 1)
	v.Color = m.textColor(labelDefaultColor)
	v.Palette = m.palette(true)
	v.Bar = &ScoreBar{Bottom: m.num("accent_bar_bottom_ratio", .04, 0, .5)}
	if m.get("accent_bar_style", "floating") == "edge" {
		inset := 0.0
		if m.get("primary_client", "") == "stremio_desktop_web" {
			inset = .007
		}
		v.Bar.Edge, v.Bar.Bottom = true, m.num("bar_bottom_inset", inset, 0, .1)
	}
	glow := &ScoreGlow{
		Threshold: int(m.num("score_glow_threshold", 85, 0, 100)),
		Blur:      m.num("score_glow_blur", 1, 0, 50),
		Alpha:     int(m.num("score_glow_alpha", 40, 0, 255)),
	}
	switch c := strings.ToLower(m.get("score_glow_color", "")); {
	case c == "match":
		glow.Color = "match"
	case validHex("#" + c):
		glow.Color = "#" + c
	}
	v.Bar.Glow = glow
	return v
}

// Upstream's named band strengths: depth as a share of the poster height and
// opacity at the edge, measured from its renders.
var postersPlusBands = map[string]map[string][2]float64{
	"top":    {"low": {.20, 150}, "medium": {.25, 190}, "high": {.40, 220}},
	"bottom": {"low": {.30, 180}, "medium": {.40, 210}, "high": {.50, 225}},
}

// band reads one edge's shade. Nil means the edge has none.
func (m *postersPlusMapper) band(edge string, tinted bool) (*ShadeBand, string) {
	level := m.get(edge+"_gradient", "high")
	switch level {
	case "true":
		level = "high"
	case "false":
		level = "off"
	}
	if level == "off" {
		return nil, level
	}
	preset, ok := postersPlusBands[edge][level]
	if level == "custom" {
		preset = postersPlusBands[edge]["high"]
	} else if !ok {
		level, preset = "high", postersPlusBands[edge]["high"]
	}
	height, opacity := preset[0], preset[1]
	if level == "custom" {
		height = m.num(edge+"_gradient_height", height, 0, 1)
		opacity = m.num(edge+"_gradient_opacity", opacity, 0, 255)
		if opacity < 2 { // a fraction rather than a 0-255 alpha
			opacity *= 255
		}
	}
	band := &ShadeBand{Height: height, Opacity: opacity / 255, Curve: 1}
	if edge == "bottom" {
		band.Curve = 1.5
		if c := m.num("bottom_gradient_curve", 0, 0, 4); c > 0 {
			band.Curve = max(.2, c)
		}
	}
	if tinted {
		band.Tint, band.Frost = "poster", 1
		if m.params[edge+"_gradient_curve"] == "" || m.num(edge+"_gradient_curve", 0, 0, 4) == 0 {
			band.Fade, band.Curve = "smooth", 1
		}
		// A coloured top band goes black while a sash or notch shows.
		band.PlainWithRibbon = edge == "top"
	}
	return band, level
}

// tint reads how the poster's colour is picked for its shade bands.
func (m *postersPlusMapper) tint() *TintLayer {
	t := defaultTintLayer()
	if !m.flag("vignette_color_local", "true") {
		t.Region = "whole"
	}
	switch m.get("vignette_color_style", "shade") {
	case "muted":
		t.Style = "muted"
	case "reference":
		t.Style = "exact"
	}
	t.Flat = !m.flag("vignette_color_ramp", "true")
	t.Saturation = max(.05, m.num("vignette_color_saturation", 2.5, 0, 3)/2.5)
	t.Lightness = max(.3, m.num("vignette_color_lightness", 1.3, .4, 2.5)/1.3)
	if m.num("vignette_color_blur", 1, 0, 1) != 1 {
		m.row("vignette_color_blur", "adjusted", "gradient")
	}
	return &t
}

// glass reads a frosted part's settings, prefix_opacity and
// prefix_saturation.
func (m *postersPlusMapper) glass(prefix string, opacity float64) *Glass {
	g := &Glass{Tone: "soft", Opacity: m.num(prefix+"_opacity", opacity, 0, 1)}
	if m.flag("frost_reference", "false") {
		g.Tone = "vivid"
	}
	if s := m.num(prefix+"_saturation", 1.2, 0, 2) / 1.2; s != 1 {
		g.Saturation = &s
	}
	return g
}

// notch maps sash_mode=notch.
func (m *postersPlusMapper) notch(tinted bool) *NotchLayer {
	v := &NotchLayer{
		Position: "center",
		Width:    m.num("sash_badge_size_w", 1.05, .5, 2),
		Height:   m.num("sash_badge_size_h", 1.05, .5, 2),
		Font:     m.num("sash_badge_font_ratio", .43, .1, 1),
		Pad:      m.num("sash_badge_pad", 1, .5, 1.5),
		Opacity:  m.num("sash_badge_opacity", .92, 0, 1),
	}
	inset := 0.0
	if m.get("primary_client", "") == "stremio_desktop_web" {
		inset = .004
	}
	inset = m.num("sash_badge_inset", inset, -.02, .02)
	chipX, chipY, edgeY := m.num("sash_chip_x", 0, -.045, .25), m.num("sash_chip_y", 0, -.02, .15), m.num("sash_edge_y", .5, .05, .95)
	switch m.get("sash_badge_pos", "center") {
	case "left":
		v.Position, v.OffsetX, v.OffsetY = "left", chipX, chipY
	case "right":
		v.Position, v.OffsetX, v.OffsetY = "right", chipX, chipY
	case "edge_left":
		v.Position, v.OffsetY = "edgeLeft", edgeY
	case "edge_right":
		v.Position, v.OffsetY = "edgeRight", edgeY
	case "auto", "auto_hug":
		m.row("Notch beside the badges", "adjusted", "closest")
		v.OffsetY = inset
	default:
		v.OffsetY = inset
	}
	opacity, saturation := m.used["sash_badge_frost_opacity"], m.used["sash_badge_frost_saturation"]
	switch style := m.get("sash_badge_style", "frosted"); style {
	case "black", "silver", "gold":
		v.Style = style
		m.used["notch_vignette_color"] = true
	default:
		v.Style = "frosted"
		m.used["sash_badge_frost_opacity"], m.used["sash_badge_frost_saturation"] = opacity, saturation
		v.Glass = m.glass("sash_badge_frost", .75)
		if m.flag("notch_vignette_color", "false") && tinted {
			v.Glass.Tone = "shade"
		}
	}
	if c := strings.ToLower(strings.TrimPrefix(m.get("sash_text_color", ""), "#")); validHex("#" + c) {
		v.TextColor = "#" + c
	}
	return v
}

// barLine maps rating_display_mode=4. The score-coloured plates and the
// ribbon text in the bar are not built and return nil.
func (m *postersPlusMapper) barLine(hideGenre, hideYear, hideRating bool) *InfoLine {
	plate := &BarPlate{Height: m.num("bar_height_ratio", .08, .04, .2)}
	switch m.get("bar_style", "frosted") {
	case "frosted":
		plate.Style, plate.Glass = "frosted", m.glass("bar_frost", .85)
	case "pure_black":
		plate.Style = "black"
	case "silver":
		plate.Style = "silver"
	case "gold":
		plate.Style = "gold"
	default:
		return nil
	}
	inset := 0.0
	if m.get("primary_client", "") == "stremio_desktop_web" {
		inset = .007
	}
	plate.Bottom = m.num("bar_bottom_inset", inset, 0, .1)
	v := &InfoLine{Kind: "bar", Plate: plate}
	switch m.get("bar_append", "rating_year") {
	case "rating_year":
		v.Fields = []string{"year", "genre", "rating"}
	case "rating":
		v.Fields = []string{"genre", "rating"}
	case "year":
		v.Fields = []string{"year", "genre"}
	default:
		return nil
	}
	v.Fields = m.metaOrder(v.Fields)
	v.Fields = slices.DeleteFunc(v.Fields, func(f string) bool {
		return (f == "genre" && hideGenre) || (f == "year" && hideYear) || (f == "rating" && hideRating)
	})
	if len(v.Fields) == 0 {
		return nil
	}
	// A plain bar prints every field in one ink, so its accent has nothing
	// to colour.
	m.used["bar_accent"] = true
	v.Size = m.num("bar_font_size_ratio", .55, .15, .7) * plate.Height * 1.5
	v.OutOf10 = m.flag("bar_score_out_of_10", "false")
	v.Color = m.textColor("")
	if m.get("rating_badges", "") != "" {
		m.row("rating_badges", "skipped", "no_match")
	}
	return v
}

func (m *postersPlusMapper) row(name, status, reason string) {
	m.out.Report = append(m.out.Report, overlayImport{Name: name, Status: status, Reason: reason})
}

// mapPostersPlusDesign maps the effective PostersPlus portrait design (link
// settings over upstream defaults) to Ether Studio layers. Every visible part
// of the upstream render gets a report row: "ready" where Ether draws the same
// thing, "adjusted" where Ether's own layer stands in for it, and "skipped"
// where Ether has nothing to draw it with.
func mapPostersPlusDesign(params map[string]string) postersPlusImport {
	m := &postersPlusMapper{params: params, used: map[string]bool{}}
	d := &m.out.Design
	layers := func() *DesignLayers {
		if d.Layers == nil {
			d.Layers = &DesignLayers{}
		}
		return d.Layers
	}
	d.Canvas = &CanvasDesign{Objects: map[string]ObjectPlacement{}}
	d.Enabled = boolPtr(true)
	d.RatingSourceFormat = RatingSourceIcon
	d.AgeRatingFormat = AgeRatingBadge
	d.StatusFrame = &StatusFrame{}
	m.out.Shape = "portrait"
	if m.get("shape", "") == "landscape" {
		m.out.Shape = "landscape"
		m.row("Landscape layout", "adjusted", "landscape")
		d.Landscape = boolPtr(true)
		// A landscape render reads landscape_<name> before <name>.
		view := make(map[string]string, len(params))
		for k, v := range params {
			view[k] = v
		}
		for k, v := range params {
			if rest, ok := strings.CutPrefix(k, "landscape_"); ok {
				view[rest] = v
				m.used[k] = true
			}
		}
		if view["art"] == "original" {
			view["use_original_art"] = "true"
		}
		delete(view, "art")
		params, m.params = view, view
		badge := strings.ReplaceAll(m.get("badge_pos", "top-left"), "_", "-")
		if !slices.Contains([]string{"top-left", "top-right", "bottom-left", "bottom-right"}, badge) {
			badge = "top-left"
		}
		look := &landscapelook.Settings{
			Shade:       "black",
			BadgeScale:  m.num("badge_scale", 1, .25, 3),
			BadgeAnchor: badge,
		}
		if m.flag("vignette_poster_color_bottom", "true") {
			look.Shade = "colored"
			saturation := m.num("vignette_color_saturation", 1, 0, 4)
			look.TintChroma = .90 + .10*saturation
		}
		d.Canvas.LandscapeLook = look
	}

	// Artwork: original one-sheet, or textless art with the title logo.
	original := m.flag("use_original_art", "false")
	textless := m.flag("textless", "false")
	switch {
	case original:
		d.ArtworkMode = ArtworkModeOriginal
		m.row("Original artwork", "ready", "")
	default:
		d.ArtworkMode = ArtworkModeTextless
		if textless {
			d.Canvas.Objects["logo"] = ObjectPlacement{Hidden: true}
			m.row("Textless artwork without a logo", "ready", "")
		} else {
			d.LogoSize = "medium"
			m.row("Textless artwork with title logo", "ready", "")
			anchor := "center"
			if m.flag("logo_bottom_anchor", "false") {
				anchor = "bottom"
			}
			layers().Logo = &LogoBox{
				MaxWidth:  m.num("logo_max_w_ratio", .75, 0, 1.5),
				MaxHeight: m.num("logo_max_h_ratio", .25, 0, 1),
				Bottom:    m.num("logo_bottom_ratio", .28, 0, 1),
				Anchor:    anchor,
			}
			style := defaultTitleTextStyle()
			layers().TitleText = &style
			m.row("Logo size and position", "ready", "")
			if kind := m.get("logo_shadow", "off"); logoShadows[kind][0] > 0 {
				layers().Logo.Shadow = kind
				m.row("Logo shadow", "ready", "")
			}
			for _, name := range []string{"logo_fit", "logo_punch"} {
				if v, ok := params[name]; ok && v != "" && v != "off" && v != "box" && v != "0" {
					m.row(name, "skipped", "no_match")
				}
			}
		}
	}
	for _, name := range []string{"logo_max_w_ratio", "logo_max_h_ratio", "logo_bottom_ratio", "logo_bottom_anchor", "logo_fit", "logo_shadow", "logo_punch"} {
		m.used[name] = true
	}

	// Shade bands at the top and bottom edges, black or tinted from the art.
	// The vignette layer draws them; with neither band it draws nothing.
	d.Vignette = VignetteNone
	tinted := m.flag("vignette_poster_color_bottom", m.get("vignette_poster_color", "false"))
	if band, label := m.band("bottom", tinted); band != nil {
		layers().BottomShade, d.Vignette = band, VignetteDark
		if tinted {
			m.row("Poster-tinted bottom shade ("+label+")", "ready", "")
		} else {
			m.row("Dark bottom shade ("+label+")", "ready", "")
		}
	}
	topTinted := m.flag("vignette_poster_color_top", m.get("vignette_poster_color", "false"))
	if band, label := m.band("top", topTinted); band != nil {
		band.WithRibbon = m.flag("top_vignette_sash_only", "false")
		layers().TopShade, d.Vignette = band, VignetteDark
		if topTinted {
			m.row("Poster-tinted top shade ("+label+")", "ready", "")
		} else {
			m.row("Dark top shade ("+label+")", "ready", "")
		}
	}

	if (tinted && layers().BottomShade != nil) || (topTinted && layers().TopShade != nil) {
		layers().Tint = m.tint()
	}
	if g := m.num("art_gain", 1, .5, 1); g < 1 {
		layers().ArtGain = g
		m.row("Dimmed artwork", "ready", "")
	}

	// Ratings and details line.
	hideRating, hideYear, hideGenre := m.flag("hide_rating", "false"), m.flag("hide_year", "false"), m.flag("hide_genre", "false")
	d.RatingStyle, d.RatingPalette, d.HideDenominator = "combined", RatingPaletteTiered, boolPtr(true)
	d.Ratings, d.Details = boolPtr(!hideRating), boolPtr(!hideYear)
	switch m.get("rating_display_mode", "1") {
	case "0":
		d.RatingLayout, d.Ratings, d.Details = RatingLayoutOff, boolPtr(false), boolPtr(false)
		m.row("No rating line", "ready", "")
		hideGenre = true
	case "2":
		d.RatingLayout = RatingLayoutClean
		if info := m.clean(hideGenre, hideRating); info != nil {
			layers().Info = info
			m.row("Clean rating", "ready", "")
			hideGenre = true
		} else {
			m.row("Clean rating", "adjusted", "closest")
		}
	case "3":
		d.RatingLayout = RatingLayoutMinimalist
		if info := m.minimalist(hideGenre, hideYear, hideRating); info != nil {
			layers().Info = info
			m.row("Minimalist line", "ready", "")
			hideGenre = true // printed by the line
		} else {
			m.row("Minimalist split layout", "adjusted", "closest")
		}
	case "4":
		d.RatingLayout = RatingLayoutFrostedBar
		if info := m.barLine(hideGenre, hideYear, hideRating); info != nil {
			layers().Info = info
			m.row("Bar rating", "ready", "")
			hideGenre = true
		} else {
			m.row("Bar rating", "adjusted", "closest")
		}
	default:
		d.RatingLayout = RatingLayoutScoreBar
		if info := m.ratingBar(hideGenre, hideYear, hideRating); info != nil {
			layers().Info = info
			m.row("Rating bar", "ready", "")
			hideGenre = true
		} else {
			m.row("Rating bar", "adjusted", "closest")
		}
	}
	if !hideGenre {
		m.row("Genre", "skipped", "no_match")
	}
	if c := m.get("rating_text_color", ""); c != "" && (d.Layers == nil || d.Layers.Info == nil) {
		m.row("Rating text colour", "skipped", "no_match")
	}

	// The top badge: a diagonal sash or a notch, chosen by title facts.
	switch m.get("sash_mode", "sash") {
	case "hidden":
		d.Status, d.RibbonShape = boolPtr(false), RibbonShapeOff
		m.row("No sash", "ready", "")
	case "notch":
		d.Status, d.RibbonShape, d.RibbonFinish = boolPtr(true), RibbonShapeNotch, RibbonFinishFrosted
		d.RibbonTrigger, d.RibbonContent = RibbonTriggerAutomatic, RibbonContentText
		layers().Notch = m.notch(tinted)
		m.row("Notch", "ready", "")
		m.row("Notch labels", "adjusted", "data_source")
	default:
		d.Status, d.RibbonShape, d.RibbonFinish = boolPtr(true), RibbonShapeSash, RibbonFinishFilled
		d.RibbonTrigger, d.RibbonContent = RibbonTriggerAutomatic, RibbonContentText
		sash := &SashLayer{
			Side:      m.get("sash_side", "right"),
			Length:    m.num("sash_length_ratio", 1.15, .8, 1.5),
			Thickness: m.num("sash_height_ratio", .12, .06, .2),
			Fill:      "tone",
			TextColor: sashDefaultText,
			Muted:     m.flag("muted", "false"),
		}
		if sash.Side != "left" {
			sash.Side = "right"
		}
		if c := strings.ToLower(strings.TrimPrefix(m.get("sash_text_color", ""), "#")); validHex("#" + c) {
			sash.TextColor = "#" + c
		}
		layers().Sash = sash
		if m.flag("sash_poster_color", "false") {
			sash.Fill, sash.Vivid = "poster", m.flag("frost_reference", "false")
			m.row("Poster-coloured sash", "ready", "")
		} else {
			m.row("Diagonal sash", "ready", "")
		}
		m.row("Sash labels", "adjusted", "data_source")
	}

	// Quality and age badges.
	// badge_display_mode: 0 hidden, 1 quality + age, 2 badge row, 3 age
	// only, 4 quality notch (upstream default), 5 combined, 6 bookmark,
	// 7 graphic badges.
	marks := func(style string) {
		v := &MarksLayer{
			Style: style, Side: "left",
			X:    m.num("badge_anchor_x", .05, 0, 1),
			Y:    m.num("badge_anchor_y", .05, 0, 1),
			Size: m.num("badge_height", 20, 1, 200) / 500,
			Gap:  m.num("badge_gap", 8, 0, 100) / 500,
		}
		// Badges step aside to the right for a chip in the left corner.
		if n := layers().Notch; n != nil && n.Position == "left" {
			v.Side = "right"
		}
		layers().Marks = v
	}
	defaultBadgeMode := "4"
	if m.out.Shape == "landscape" {
		defaultBadgeMode = "0"
	}
	switch mode := m.get("badge_display_mode", defaultBadgeMode); mode {
	case "0":
		d.Quality, d.QualityStyle, d.AgeRating = boolPtr(false), QualityStyleOff, boolPtr(false)
		m.row("No quality badges", "ready", "")
	case "1":
		d.Quality, d.QualityStyle, d.AgeRating = boolPtr(true), QualityStyleQualityAge, boolPtr(true)
		m.row("Quality and age badge", "adjusted", "closest")
	case "2":
		d.Quality, d.QualityStyle, d.AgeRating = boolPtr(true), QualityStyleIconRow, boolPtr(false)
		marks("tiles")
		m.row("Quality badge row", "adjusted", "closest")
	case "3":
		d.Quality, d.QualityStyle, d.AgeRating = boolPtr(true), QualityStyleAgeOnly, boolPtr(true)
		m.row("Age rating only", "adjusted", "closest")
	case "6":
		d.Quality, d.QualityStyle, d.AgeRating = boolPtr(true), QualityStyleBookmark, boolPtr(false)
		m.row("Quality bookmark", "adjusted", "closest")
	case "7":
		d.Quality, d.QualityStyle, d.AgeRating = boolPtr(true), QualityStyleIconRow, boolPtr(true)
		m.row("Graphic badges", "adjusted", "closest")
		for _, name := range []string{"badge_group1", "badge_group2", "badge_group3", "badge_group4"} {
			if _, ok := params[name]; ok {
				m.used[name] = true
				m.row("Graphic badge group "+strings.TrimPrefix(name, "badge_group"), "skipped", "no_match")
			}
		}
	default:
		d.Quality, d.QualityStyle, d.AgeRating = boolPtr(true), QualityStyleEdgePill, boolPtr(false)
		name := "Quality notch"
		if mode == "5" {
			name = "Combined quality badge"
		}
		if mode == "5" {
			m.row(name, "adjusted", "closest")
			break
		}
		marks("tier")
		m.row(name, "ready", "")
	}

	switch font := m.get("label_font", "inter"); {
	case labelFontKnown(font):
		layers().Font = font
		m.row("Label font: "+font, "ready", "")
	case strings.HasPrefix(font, "custom-"):
		m.row("Label font: "+font, "skipped", "instance")
	default:
		m.row("Label font: "+font, "skipped", "font")
	}
	if !original && !textless && (d.Vignette == VignetteDark || d.Canvas.LandscapeLook != nil && d.Canvas.LandscapeLook.Shade != "off") {
		m.row("Vignette", "adjusted", "printed_title")
	}

	// Everything else the link sets is listed so nothing is silently lost.
	var rest []string
	for name := range params {
		if !m.used[name] {
			rest = append(rest, name)
		}
	}
	slices.Sort(rest)
	// Frost settings only colour frosted or poster-coloured elements; with
	// none in the design they change nothing.
	param := func(name string) string { return strings.ToLower(strings.TrimSpace(m.params[name])) }
	sashMode, rating := param("sash_mode"), param("rating_display_mode")
	frosted := m.out.Shape == "landscape" ||
		(sashMode == "notch" && !slices.Contains([]string{"black", "silver", "gold"}, param("sash_badge_style"))) ||
		(sashMode != "notch" && sashMode != "hidden" && postersPlusTrue(m.params["sash_poster_color"])) ||
		(rating == "4" && (param("bar_style") == "" || strings.Contains(param("bar_style"), "frosted"))) ||
		((rating == "" || rating == "1") && param("score_color_mode") == "4")
	for _, name := range rest {
		switch {
		case !frosted && strings.Contains(name, "frost"):
			m.row(name, "skipped", "unused")
		case m.out.Shape != "landscape" && (name == "badge_pos" || name == "badge_scale"):
			m.row(name, "skipped", "unused") // landscape's own badge
		case name == "fallback_bg_style":
			// Upstream's genre backgrounds draw only for a title with no art.
			m.row(name, "skipped", "no_art")
		case postersPlusClientParams[name]:
		case postersPlusDataParam(name):
			m.row(name, "skipped", "data_source")
		case strings.HasPrefix(name, "landscape_"):
			m.row(name, "skipped", "landscape")
		default:
			m.row(name, "skipped", "no_match")
		}
	}
	return m.out
}
