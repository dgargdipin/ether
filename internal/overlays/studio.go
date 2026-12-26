package overlays

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/ratings"
)

// Studio visual modes are additive, clean-room rendering primitives inspired by
// preset-driven poster studios. When left empty on Settings, Ether preserves its
// classic pill badge compositor so existing configurations remain unchanged.
const (
	ArtworkModeOriginal     = "original"
	ArtworkModeTextless     = "textless"
	ArtworkModeTextlessOnly = "textless_only"

	VignetteNone   = "none"
	VignetteDark   = "dark"
	VignetteTinted = "tinted"

	RatingSourceIcon = "icon"
	RatingSourceText = "text"

	RatingLayoutPills      = "pills"
	RatingLayoutOutlined   = "outlined_pills"
	RatingLayoutFrostedBar = "frosted_bar"
	RatingLayoutScoreBar   = "score_bar"
	RatingLayoutMinimalist = "minimalist"
	RatingLayoutClean      = "clean"
	RatingLayoutOff        = "off"
	RatingLayoutInfoStrip  = "info_strip"

	RatingPaletteTiered = "tiered"
	RatingPalettePoster = "poster"
	RatingPaletteAccent = "accent"

	RibbonShapePill   = "pill"
	RibbonShapeNotch  = "notch"
	RibbonShapeSash   = "sash"
	RibbonShapeBanner = "banner"
	RibbonShapeTop    = "top_strip"
	RibbonShapeBottom = "bottom_strip"
	RibbonShapeOff    = "off"

	RibbonTriggerAutomatic  = "automatic"
	RibbonTriggerNew        = "new"
	RibbonTriggerLeaving    = "leaving"
	RibbonTriggerTopRated   = "top_rated"
	RibbonTriggerQuality    = "quality"
	RibbonTriggerCollection = "collection"
	RibbonTriggerCustom     = "custom"
	RibbonTriggerStatus     = "status"

	RibbonContentText          = "text"
	RibbonContentNetwork       = "network"
	RibbonContentNetworkStatus = "network_and_label"

	RibbonFinishFrosted = "frosted"
	RibbonFinishFilled  = "filled"

	QualityStylePills        = "pills"
	QualityStyleBookmark     = "bookmark"
	QualityStyleEdgePill     = "edge_pill"
	QualityStyleQualityAge   = "quality_age"
	QualityStyleIconRow      = "icon_row"
	QualityStyleMediaBadges  = "media_badges"
	QualityStyleGlassStack   = "glass_stack"
	QualityStyleMinimalIcons = "minimal_icons"
	QualityStyleAgeOnly      = "age_only"
	QualityStyleOff          = "off"

	AgeRatingBadge  = "badge"
	AgeRatingText   = "text"
	AgeRatingNumber = "number"
	AgeRatingCheck  = "check"

	AgeStyleShield  = "shield"
	AgeStylePill    = "pill"
	AgeStyleMinimal = "minimal"
)

// Scope identifies the library and frontend client requesting a poster so
// per-library and per-client style rules can resolve deterministically without
// extra database queries.
type Scope struct {
	Library string
	Client  string
}

type scopeContextKey struct{}

// WithScope attaches a library/client scope to ctx for poster styling and
// version hashing. Empty fields match default settings.
func WithScope(ctx context.Context, library, client string) context.Context {
	lib := strings.TrimSpace(library)
	cli := strings.ToLower(strings.TrimSpace(client))
	if lib == "" && cli == "" {
		return ctx
	}
	return context.WithValue(ctx, scopeContextKey{}, Scope{Library: lib, Client: cli})
}

// ScopeFromContext extracts any library/client scope attached via WithScope.
func ScopeFromContext(ctx context.Context) Scope {
	if ctx == nil {
		return Scope{}
	}
	if sc, ok := ctx.Value(scopeContextKey{}).(Scope); ok {
		return sc
	}
	return Scope{}
}

// StyleOverride holds optional field-level overrides applied by a Preset or
// StyleRule on top of the server's base Settings.
type StyleOverride struct {
	CreditsLocal    *bool         `json:"creditsLocal,omitempty"`
	StatusFrame     *StatusFrame  `json:"statusFrame,omitempty"`
	Enabled         *bool         `json:"enabled,omitempty"`
	Status          *bool         `json:"status,omitempty"`
	Quality         *bool         `json:"quality,omitempty"`
	Ratings         *bool         `json:"ratings,omitempty"`
	Details         *bool         `json:"details,omitempty"`
	EpisodeBadges   *bool         `json:"episodeBadges,omitempty"`
	Landscape       *bool         `json:"landscape,omitempty"`
	AgeRating       *bool         `json:"ageRating,omitempty"`
	Style           string        `json:"style,omitempty"`
	Position        string        `json:"position,omitempty"`
	Size            string        `json:"size,omitempty"`
	Accent          string        `json:"accent,omitempty"`
	RatingStyle     string        `json:"ratingStyle,omitempty"`
	RatingSources   *[]string     `json:"ratingSources,omitempty"`
	ArtworkMode     string        `json:"artworkMode,omitempty"`
	LogoSize        string        `json:"logoSize,omitempty"`
	Vignette        string        `json:"vignette,omitempty"`
	RatingLayout    string        `json:"ratingLayout,omitempty"`
	RatingPalette   string        `json:"ratingPalette,omitempty"`
	RibbonShape     string        `json:"ribbonShape,omitempty"`
	RibbonFinish    string        `json:"ribbonFinish,omitempty"`
	RibbonTrigger   string        `json:"ribbonTrigger,omitempty"`
	RibbonContent   string        `json:"ribbonContent,omitempty"`
	RibbonText      string        `json:"ribbonText,omitempty"`
	RibbonColor     string        `json:"ribbonColor,omitempty"`
	QualityStyle    string        `json:"qualityStyle,omitempty"`
	AgeRatingFormat string        `json:"ageRatingFormat,omitempty"`
	AgeStyle        string        `json:"ageStyle,omitempty"`
	Canvas          *CanvasDesign `json:"canvas,omitempty"`
	Layers          *DesignLayers `json:"layers,omitempty"`
	HideDenominator *bool         `json:"hideDenominator,omitempty"`
	HideDot         *bool         `json:"hideDot,omitempty"`

	RatingSourceFormat string `json:"ratingSourceFormat,omitempty"`
}

// StyleRule scopes a poster style override to a specific library, client
// family, or both. Specificity order: library+client > library > client > base.
type StyleRule struct {
	ID       string        `json:"id"`
	Name     string        `json:"name,omitempty"`
	Library  string        `json:"library,omitempty"`
	Client   string        `json:"client,omitempty"`
	Preset   string        `json:"preset,omitempty"`
	Override StyleOverride `json:"override,omitempty"`
}

// Preset is a curated clean-room poster studio look exposed to the console and
// usable directly by StyleRule.Preset.
type Preset struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Override    StyleOverride `json:"override"`
}

func boolPtr(v bool) *bool { return &v }

// Presets returns the built-in curated Poster Studio presets.
func Presets() []Preset {
	presets := []Preset{
		{
			ID:          "dark_matte",
			Name:        "Dark Matte",
			Description: "Dark bottom matte and white clearlogo",
			Override: StyleOverride{
				Enabled:            boolPtr(true),
				Status:             boolPtr(false),
				Quality:            boolPtr(true),
				Ratings:            boolPtr(true),
				Details:            boolPtr(false),
				AgeRating:          boolPtr(false),
				HideDenominator:    boolPtr(true),
				ArtworkMode:        ArtworkModeTextless,
				Vignette:           VignetteDark,
				RibbonShape:        RibbonShapeOff,
				QualityStyle:       QualityStyleEdgePill,
				RatingStyle:        "combined",
				RatingSourceFormat: RatingSourceIcon,
				RatingLayout:       RatingLayoutOutlined,
				RatingPalette:      RatingPaletteTiered,
				Position:           "top",
				Style:              "solid",
				Size:               "small",
				Layers: &DesignLayers{
					Frame:       &ArtFrame{ShiftY: -0.04},
					TopShade:    &ShadeBand{Height: 0.16, Opacity: 0.55, Fade: "smooth"},
					BottomShade: &ShadeBand{Matte: 0.12, Height: 0.30, Opacity: 0.96, Fade: "smooth"},
					Logo:        &LogoBox{MaxWidth: 0.72, MaxHeight: 0.16, Bottom: 0.08, Anchor: "center", CapHeight: 0.18, ColorMode: "white", Shadow: "soft"},
					TitleText:   &TitleTextStyle{Font: "bebasneue", Uppercase: true, MaxLines: 2, Size: 0.095, LineHeight: 0.92, Bottom: 0.11, Shadow: 0.004},
				},
			},
		},
		{
			ID:          "logoless_clean",
			Name:        "Logoless",
			Description: "Textless artwork",
			Override: StyleOverride{
				Enabled:      boolPtr(true),
				Status:       boolPtr(false),
				Quality:      boolPtr(false),
				Ratings:      boolPtr(false),
				Details:      boolPtr(false),
				AgeRating:    boolPtr(false),
				ArtworkMode:  ArtworkModeTextlessOnly,
				Vignette:     VignetteNone,
				RibbonShape:  RibbonShapeOff,
				QualityStyle: QualityStyleOff,
				RatingLayout: RatingLayoutOff,
				Canvas:       &CanvasDesign{},
				Layers:       &DesignLayers{},
			},
		},
		{
			ID:          "logoless_border",
			Name:        "Logoless Border",
			Description: "Textless artwork with a white border",
			Override: StyleOverride{
				Enabled:      boolPtr(true),
				Status:       boolPtr(false),
				Quality:      boolPtr(false),
				Ratings:      boolPtr(false),
				Details:      boolPtr(false),
				AgeRating:    boolPtr(false),
				ArtworkMode:  ArtworkModeTextlessOnly,
				Vignette:     VignetteNone,
				RibbonShape:  RibbonShapeOff,
				QualityStyle: QualityStyleOff,
				RatingLayout: RatingLayoutOff,
				Canvas:       &CanvasDesign{},
				Layers: &DesignLayers{
					Border: &BorderLayer{Width: 8, Color: "#ffffff"},
				},
			},
		},
		{
			ID: "release_frame", Name: "Release frame",
			Description: "A frame for release updates and a soft strip for scores and age",
			Override: StyleOverride{
				Enabled: boolPtr(true), Status: boolPtr(false), Quality: boolPtr(true),
				Ratings: boolPtr(true), Details: boolPtr(false), AgeRating: boolPtr(true),
				ArtworkMode: ArtworkModeOriginal, Vignette: VignetteNone,
				RibbonShape: RibbonShapeOff, QualityStyle: QualityStyleEdgePill,
				RatingStyle: "sources", RatingLayout: RatingLayoutInfoStrip,
				RatingSourceFormat: RatingSourceIcon, AgeRatingFormat: AgeRatingCheck,
				StatusFrame: &StatusFrame{Enabled: true, Thickness: 8, Radius: 22, Shadow: true, Banner: "top"},
				Canvas:      &CanvasDesign{},
			},
		},
		{
			ID:          "network_sash",
			Name:        "Network and show status",
			Description: "Network logo and show status in the top-left corner",
			Override: StyleOverride{
				Enabled: boolPtr(true), Status: boolPtr(true), Quality: boolPtr(true),
				Ratings: boolPtr(false), Details: boolPtr(false), AgeRating: boolPtr(false),
				ArtworkMode: ArtworkModeOriginal, Vignette: VignetteNone,
				RibbonShape: RibbonShapeSash, RibbonFinish: RibbonFinishFilled,
				RibbonTrigger: RibbonTriggerStatus, RibbonContent: RibbonContentNetworkStatus,
				RibbonColor: "auto", QualityStyle: QualityStyleEdgePill, Canvas: &CanvasDesign{},
			},
		},
		{
			ID:          "frosted_notch",
			Name:        "Frosted Bar + Notch",
			Description: "Textless poster with clearlogo, frosted bottom rating bar, top status notch, and corner quality mark",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(true),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeTextless,
				LogoSize:        "medium",
				Vignette:        VignetteTinted,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutFrostedBar,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeNotch,
				RibbonFinish:    RibbonFinishFrosted,
				QualityStyle:    QualityStyleBookmark,
			},
		},
		{
			ID:          "tinted_sash",
			Name:        "Tinted Mini + Sash",
			Description: "Poster-tinted bottom vignette, minimalist year and score line, and diagonal corner sash",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(true),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeTextless,
				LogoSize:        "medium",
				Vignette:        VignetteTinted,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutMinimalist,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeSash,
				RibbonFinish:    RibbonFinishFilled,
				QualityStyle:    QualityStyleEdgePill,
			},
		},
		{
			ID:          "scorebar_notch",
			Name:        "Score Bar + Notch",
			Description: "Color-coded score bar along the bottom edge with clearlogo and top status notch",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(true),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeTextless,
				LogoSize:        "medium",
				Vignette:        VignetteDark,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutScoreBar,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeNotch,
				RibbonFinish:    RibbonFinishFilled,
				QualityStyle:    QualityStyleQualityAge,
			},
		},
		{
			ID:          "clean_sash",
			Name:        "Clean Text + Sash",
			Description: "Crisp numeric score and details on a soft dark scrim with frosted diagonal sash and quality pill",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(true),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeTextless,
				LogoSize:        "medium",
				Vignette:        VignetteDark,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutClean,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeSash,
				RibbonFinish:    RibbonFinishFrosted,
				QualityStyle:    QualityStyleEdgePill,
			},
		},
		{
			ID:          "original_min",
			Name:        "Original Art Minimal",
			Description: "Keeps original poster typography intact with compact top notch and minimalist footer",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(false),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeOriginal,
				Vignette:        VignetteNone,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutMinimalist,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeNotch,
				RibbonFinish:    RibbonFinishFrosted,
				QualityStyle:    QualityStyleBookmark,
			},
		},
		{
			ID:          "cinema_glass",
			Name:        "Cinema Glass",
			Description: "Translucent glass pills anchored cleanly along one compact bottom row",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(false),
				HideDenominator: boolPtr(true),
				Style:           "glass",
				Position:        "bottom",
				RatingStyle:     "sources",
				ArtworkMode:     ArtworkModeOriginal,
				Vignette:        VignetteDark,
				RatingLayout:    RatingLayoutPills,
				RatingPalette:   RatingPaletteAccent,
				RibbonShape:     RibbonShapePill,
				RibbonFinish:    RibbonFinishFrosted,
				QualityStyle:    QualityStyleEdgePill,
			},
		},
		{
			ID:          "spotlight_solid",
			Name:        "Spotlight Solid",
			Description: "High-contrast solid accent pills sized for TV distance in a single compact row",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(false),
				HideDenominator: boolPtr(true),
				Style:           "solid",
				Position:        "bottom",
				Size:            "large",
				RatingStyle:     "sources",
				ArtworkMode:     ArtworkModeOriginal,
				Vignette:        VignetteDark,
				RatingLayout:    RatingLayoutPills,
				RatingPalette:   RatingPaletteAccent,
				RibbonShape:     RibbonShapePill,
				RibbonFinish:    RibbonFinishFilled,
				QualityStyle:    QualityStyleEdgePill,
			},
		},
		{
			ID:          "clean_posters",
			Name:        "Clean Posters",
			Description: "No visual overlays while preserving pinned artwork and language localization",
			Override: StyleOverride{
				Enabled:      boolPtr(true),
				Status:       boolPtr(false),
				Quality:      boolPtr(false),
				Ratings:      boolPtr(false),
				Details:      boolPtr(false),
				AgeRating:    boolPtr(false),
				Canvas:       &CanvasDesign{},
				Layers:       &DesignLayers{},
				ArtworkMode:  ArtworkModeOriginal,
				Vignette:     VignetteNone,
				RatingLayout: RatingLayoutOff,
				RibbonShape:  RibbonShapeOff,
				QualityStyle: QualityStyleOff,
			},
		},
	}
	for i := range presets {
		presets[i].Override.RatingSourceFormat = RatingSourceIcon
		if presets[i].Override.AgeRatingFormat == "" {
			presets[i].Override.AgeRatingFormat = AgeRatingBadge
		}
		if presets[i].Override.StatusFrame == nil {
			presets[i].Override.StatusFrame = &StatusFrame{}
		}
	}
	return presets
}

func presetByID(id string) (Preset, bool) {
	id = strings.TrimSpace(id)
	for _, p := range Presets() {
		if p.ID == id {
			return p, true
		}
	}
	return Preset{}, false
}

// ApplyOverride merges a StyleOverride onto base settings without mutating base.
func ApplyOverride(base Settings, ov StyleOverride) Settings {
	out := base
	out.Canvas = cloneCanvas(base.Canvas)
	if ov.RatingSources != nil {
		out.RatingSources = append([]string{}, (*ov.RatingSources)...)
	}
	if ov.CreditsLocal != nil {
		out.CreditsLocal = *ov.CreditsLocal
	}
	if ov.StatusFrame != nil {
		frame := *ov.StatusFrame
		out.StatusFrame = &frame
	}
	if ov.Enabled != nil {
		out.Enabled = *ov.Enabled
	}
	if ov.Status != nil {
		out.Status = *ov.Status
	}
	if ov.Quality != nil {
		out.Quality = *ov.Quality
	}
	if ov.Ratings != nil {
		out.Ratings = *ov.Ratings
	}
	if ov.Details != nil {
		out.Details = *ov.Details
	}
	if ov.EpisodeBadges != nil {
		v := *ov.EpisodeBadges
		out.EpisodeBadges = &v
	}
	if ov.Landscape != nil {
		out.Landscape = *ov.Landscape
	}
	if ov.AgeRating != nil {
		v := *ov.AgeRating
		out.AgeRating = &v
	}
	if ov.Style != "" {
		out.Style = ov.Style
	}
	if ov.Position != "" {
		out.Position = ov.Position
	}
	if ov.Size != "" {
		out.Size = ov.Size
	}
	if ov.Accent != "" {
		out.Accent = ov.Accent
	}
	if ov.RatingStyle != "" {
		out.RatingStyle = ov.RatingStyle
	}
	if ov.ArtworkMode != "" {
		out.ArtworkMode = ov.ArtworkMode
	}
	if ov.LogoSize != "" {
		out.LogoSize = ov.LogoSize
	}
	if ov.Vignette != "" {
		out.Vignette = ov.Vignette
	}
	if ov.RatingSourceFormat != "" {
		out.RatingSourceFormat = ov.RatingSourceFormat
	}
	if ov.RatingLayout != "" {
		out.RatingLayout = ov.RatingLayout
	}
	if ov.RatingPalette != "" {
		out.RatingPalette = ov.RatingPalette
	}
	if ov.RibbonShape != "" {
		out.RibbonShape = ov.RibbonShape
	}
	if ov.RibbonFinish != "" {
		out.RibbonFinish = ov.RibbonFinish
	}
	if ov.RibbonContent != "" {
		out.RibbonContent = ov.RibbonContent
	}
	if ov.RibbonTrigger != "" {
		out.RibbonTrigger = ov.RibbonTrigger
	}
	if ov.RibbonText != "" {
		out.RibbonText = ov.RibbonText
	}
	if ov.RibbonColor != "" {
		out.RibbonColor = ov.RibbonColor
	}
	if ov.QualityStyle != "" {
		out.QualityStyle = ov.QualityStyle
	}
	if ov.AgeRatingFormat != "" || ov.AgeStyle != "" {
		out.AgeRatingFormat, out.AgeStyle = ov.AgeRatingFormat, ov.AgeStyle
	}
	if ov.Canvas != nil {
		out.Canvas = cloneCanvas(ov.Canvas)
	}
	if ov.Layers != nil {
		out.Layers = cloneDesignLayers(ov.Layers)
	}
	if ov.HideDenominator != nil {
		out.HideDenominator = *ov.HideDenominator
	}
	if ov.HideDot != nil {
		out.HideDot = *ov.HideDot
	}
	return normalizeSettings(out)
}

func customPresetByID(presets []Preset, presetID string) (Preset, bool) {
	for _, custom := range presets {
		if strings.EqualFold(custom.ID, presetID) {
			return custom, true
		}
	}
	return Preset{}, false
}

// ApplyPreset merges a named preset onto base settings. Unknown preset IDs
// return base unchanged and false.
func ApplyPreset(base Settings, presetID string) (Settings, bool) {
	if custom, ok := customPresetByID(base.CustomPresets, presetID); ok {
		return ApplyOverride(base, custom.Override), true
	}
	p, ok := presetByID(presetID)
	if !ok {
		return base, false
	}
	return ApplyOverride(base, p.Override), true
}

// ResolveSettings selects the most specific matching StyleRule for (library,
// client) and applies its preset and field overrides on top of base.
// Specificity: exact library+client (3) > exact library (2) > exact client (1).
func ResolveSettings(base Settings, library, client string) Settings {
	lib := strings.TrimSpace(library)
	cli := strings.ToLower(strings.TrimSpace(client))
	if len(base.Rules) == 0 || (lib == "" && cli == "") {
		return base
	}
	bestRank := 0
	var best *StyleRule
	for i := range base.Rules {
		r := &base.Rules[i]
		rLib := strings.TrimSpace(r.Library)
		rCli := strings.ToLower(strings.TrimSpace(r.Client))
		if rLib == "" && rCli == "" {
			continue
		}
		if rLib != "" && !strings.EqualFold(rLib, lib) {
			continue
		}
		if rCli != "" && rCli != cli {
			continue
		}
		rank := 0
		switch {
		case rLib != "" && rCli != "":
			rank = 3
		case rLib != "":
			rank = 2
		case rCli != "":
			rank = 1
		}
		if rank > bestRank {
			bestRank = rank
			best = r
		}
	}
	if best == nil {
		return base
	}
	resolved := base
	resolved.Rules = nil // avoid recursive resolution on the resolved copy
	resolved.CustomPresets = nil
	if best.Preset != "" {
		if custom, ok := customPresetByID(base.CustomPresets, best.Preset); ok {
			resolved = ApplyOverride(resolved, custom.Override)
		} else if applied, ok := ApplyPreset(resolved, best.Preset); ok {
			// Rules inherit the saved design style unless they explicitly override it.
			if best.Preset != "release_frame" {
				applied.RatingSourceFormat = resolved.RatingSourceFormat
				applied.AgeRatingFormat = resolved.AgeRatingFormat
				applied.AgeStyle = resolved.AgeStyle
			}
			resolved = applied
		}
	}
	resolved = ApplyOverride(resolved, best.Override)
	return resolved
}

// UsesStudioCompositor reports whether settings enable any clean-room Poster
// Studio visual feature beyond Ether's legacy unset-studio pill renderer.
func (v Settings) UsesStudioCompositor() bool {
	if v.StatusFrame.active() || v.ArtworkMode != "" || v.Vignette != "" || v.RatingLayout != "" || v.RibbonShape != "" ||
		v.networkRibbon() || v.RibbonTrigger != "" || v.RibbonText != "" || v.RibbonColor != "" ||
		v.QualityStyle != "" || v.AgeStyle != "" || v.isNumericAgeRating() || v.Canvas != nil || v.Layers != nil {
		return true
	}
	return false
}

func (v Settings) usesRegionalAgeRating() bool {
	switch v.AgeRatingFormat {
	case AgeRatingBadge, AgeRatingNumber, AgeRatingCheck:
		return true
	}
	return false
}

func (v Settings) isNumericAgeRating() bool {
	return v.AgeRatingFormat == AgeRatingNumber || v.AgeRatingFormat == AgeRatingCheck
}

func normalizeAgeAppearance(format, style string) (string, string) {
	format = strings.ToLower(strings.TrimSpace(format))
	style = strings.ToLower(strings.TrimSpace(style))
	switch format {
	case AgeRatingBadge, AgeRatingNumber, AgeRatingCheck:
		style = ""
	case AgeRatingText:
		if style == "" {
			style = AgeStyleShield
		}
	case "":
		if style != "" {
			format = AgeRatingText
		}
	}
	return format, style
}

// studioAgeStyle is the typographic style used when no artwork is painted.
func (v Settings) studioAgeStyle() string {
	switch v.AgeRatingFormat {
	case AgeRatingBadge:
		return AgeStyleShield
	case AgeRatingNumber, AgeRatingCheck:
		return v.AgeRatingFormat
	}
	return v.AgeStyle
}

// ShowAgeRating reports whether content ratings (PG-13, TV-MA, etc.) are
// allowed in studio quality/age badges. Defaults to true when unspecified.
func (v Settings) ShowAgeRating() bool {
	return v.AgeRating == nil || *v.AgeRating
}

// formatLeavingDate formats a scheduled expiry date cleanly for posters without
// exposing internal terms like "ROW", adapting month/day order to viewer locale.
func formatLeavingDate(when time.Time, lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	l = strings.ReplaceAll(l, "_", "-")
	switch {
	case l == "" || l == "en" || strings.HasPrefix(l, "en-us") || strings.HasPrefix(l, "en-ca"):
		return "Leaving " + when.Format("Jan 2")
	case strings.HasPrefix(l, "ja") || strings.HasPrefix(l, "zh") || strings.HasPrefix(l, "ko"):
		return "Leaving " + when.Format("01/02")
	default:
		return "Leaving " + when.Format("2 Jan")
	}
}

// studioRatingSourceName maps canonical provider keys to concise poster labels.
func studioRatingSourceName(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "imdb":
		return "IMDb"
	case "tomatoes", "rotten", "rottentomatoes", "rt":
		return "RT"
	case "metacritic", "mc":
		return "MC"
	case "tmdb":
		return "TMDB"
	case "letterboxd", "lb":
		return "LB"
	case "trakt":
		return "Trakt"
	case "mal":
		return "MAL"
	case "anilist":
		return "AniList"
	case "kitsu":
		return "Kitsu"
	default:
		return strings.ToUpper(strings.TrimSpace(source))
	}
}

// formatStudioRatingBadge formats a single rating badge cleanly for posters:
// 100-point scales render as integer percentages ("RT 94%"), while 10-point
// and 5-point scales render compactly ("IMDb 7.2", "LB 4.1").
func formatStudioRatingBadge(b ratings.Badge, hideDenom bool) string {
	return ratingMark(b) + " " + formatStudioRatingValue(b, hideDenom)
}

func formatStudioRatingValue(b ratings.Badge, hideDenom bool) string {
	if b.Scale == 100 {
		return fmt.Sprintf("%.0f%%", math.Round(b.Value))
	}
	if hideDenom || b.Scale == 10 {
		return fmt.Sprintf("%.1f", b.Value)
	}
	return fmt.Sprintf("%.1f/%.0f", b.Value, b.Scale)
}

func normalizeStudioSettings(v Settings) Settings {
	v.ArtworkMode = strings.ToLower(strings.TrimSpace(v.ArtworkMode))
	v.LogoSize = strings.ToLower(strings.TrimSpace(v.LogoSize))
	v.Vignette = strings.ToLower(strings.TrimSpace(v.Vignette))
	v.RatingSourceFormat = strings.ToLower(strings.TrimSpace(v.RatingSourceFormat))
	v.RatingLayout = strings.ToLower(strings.TrimSpace(v.RatingLayout))
	v.RatingPalette = strings.ToLower(strings.TrimSpace(v.RatingPalette))
	v.RibbonShape = strings.ToLower(strings.TrimSpace(v.RibbonShape))
	v.RibbonFinish = strings.ToLower(strings.TrimSpace(v.RibbonFinish))
	v.RibbonContent = strings.ToLower(strings.TrimSpace(v.RibbonContent))
	v.RibbonTrigger = strings.ToLower(strings.TrimSpace(v.RibbonTrigger))
	v.RibbonText = sanitizeLabel(v.RibbonText)
	v.RibbonColor = strings.ToLower(strings.TrimSpace(v.RibbonColor))
	v.QualityStyle = strings.ToLower(strings.TrimSpace(v.QualityStyle))
	v.AgeRatingFormat, v.AgeStyle = normalizeAgeAppearance(v.AgeRatingFormat, v.AgeStyle)
	v.Canvas = normalizeCanvas(v.Canvas)
	v.Layers = normalizeDesignLayers(v.Layers)
	if len(v.Rules) > 0 {
		clean := make([]StyleRule, len(v.Rules))
		for i, r := range v.Rules {
			r.ID = strings.TrimSpace(r.ID)
			r.Name = strings.TrimSpace(r.Name)
			r.Library = strings.TrimSpace(r.Library)
			r.Client = strings.ToLower(strings.TrimSpace(r.Client))
			r.Preset = strings.ToLower(strings.TrimSpace(r.Preset))
			r.Override = normalizeStyleOverride(r.Override)
			clean[i] = r
		}
		v.Rules = clean
	} else {
		v.Rules = nil
	}
	if len(v.CustomPresets) > 0 {
		clean := make([]Preset, len(v.CustomPresets))
		for i, p := range v.CustomPresets {
			p.ID = strings.ToLower(strings.TrimSpace(p.ID))
			p.Name = strings.TrimSpace(p.Name)
			p.Description = strings.TrimSpace(p.Description)
			p.Override = normalizeStyleOverride(p.Override)
			clean[i] = p
		}
		v.CustomPresets = clean
	} else {
		v.CustomPresets = nil
	}
	if v.Canvas != nil {
		v.Enabled = v.hasDesign()
	}
	return v
}

func normalizeStyleOverride(ov StyleOverride) StyleOverride {
	ov.Style = strings.ToLower(strings.TrimSpace(ov.Style))
	ov.Position = strings.ToLower(strings.TrimSpace(ov.Position))
	ov.Size = strings.ToLower(strings.TrimSpace(ov.Size))
	ov.Accent = strings.ToLower(strings.TrimSpace(ov.Accent))
	ov.RatingStyle = strings.ToLower(strings.TrimSpace(ov.RatingStyle))
	ov.ArtworkMode = strings.ToLower(strings.TrimSpace(ov.ArtworkMode))
	ov.LogoSize = strings.ToLower(strings.TrimSpace(ov.LogoSize))
	ov.Vignette = strings.ToLower(strings.TrimSpace(ov.Vignette))
	ov.RatingSourceFormat = strings.ToLower(strings.TrimSpace(ov.RatingSourceFormat))
	ov.RatingLayout = strings.ToLower(strings.TrimSpace(ov.RatingLayout))
	ov.RatingPalette = strings.ToLower(strings.TrimSpace(ov.RatingPalette))
	ov.RibbonShape = strings.ToLower(strings.TrimSpace(ov.RibbonShape))
	ov.RibbonFinish = strings.ToLower(strings.TrimSpace(ov.RibbonFinish))
	ov.RibbonContent = strings.ToLower(strings.TrimSpace(ov.RibbonContent))
	ov.RibbonTrigger = strings.ToLower(strings.TrimSpace(ov.RibbonTrigger))
	ov.RibbonText = sanitizeLabel(ov.RibbonText)
	ov.RibbonColor = strings.ToLower(strings.TrimSpace(ov.RibbonColor))
	ov.QualityStyle = strings.ToLower(strings.TrimSpace(ov.QualityStyle))
	ov.AgeRatingFormat, ov.AgeStyle = normalizeAgeAppearance(ov.AgeRatingFormat, ov.AgeStyle)
	ov.Canvas = normalizeCanvas(ov.Canvas)
	ov.Layers = normalizeDesignLayers(ov.Layers)
	return ov
}

func validateStudioSettings(v Settings) error {
	if err := validateCanvas(v.Canvas); err != nil {
		return err
	}
	if err := validateDesignLayers(v.Layers); err != nil {
		return err
	}
	switch v.ArtworkMode {
	case "", ArtworkModeOriginal, ArtworkModeTextless, ArtworkModeTextlessOnly:
	default:
		return errors.New("artworkMode must be original, textless, or textless_only")
	}
	switch v.LogoSize {
	case "", "small", "medium", "large":
	default:
		return errors.New("logoSize must be small, medium, or large")
	}
	switch v.Vignette {
	case "", VignetteNone, VignetteDark, VignetteTinted:
	default:
		return errors.New("vignette must be none, dark, or tinted")
	}
	switch v.RatingSourceFormat {
	case "", RatingSourceIcon, RatingSourceText:
	default:
		return errors.New("Show the rating source as an icon or text")
	}
	switch v.RatingLayout {
	case "", RatingLayoutInfoStrip, RatingLayoutPills, RatingLayoutOutlined, RatingLayoutFrostedBar, RatingLayoutScoreBar, RatingLayoutMinimalist, RatingLayoutClean, RatingLayoutOff:
	default:
		return errors.New("ratingLayout must be pills, outlined_pills, frosted_bar, score_bar, minimalist, clean, or off")
	}
	switch v.RatingPalette {
	case "", RatingPaletteTiered, RatingPalettePoster, RatingPaletteAccent:
	default:
		return errors.New("ratingPalette must be tiered, poster, or accent")
	}
	switch v.RibbonShape {
	case "", RibbonShapePill, RibbonShapeNotch, RibbonShapeSash, RibbonShapeBanner, RibbonShapeTop, RibbonShapeBottom, RibbonShapeOff:
	default:
		return errors.New("ribbonShape must be pill, notch, sash, banner, top_strip, bottom_strip, or off")
	}
	switch v.RibbonFinish {
	case "", RibbonFinishFrosted, RibbonFinishFilled:
	default:
		return errors.New("ribbonFinish must be frosted or filled")
	}
	switch v.RibbonTrigger {
	case "", RibbonTriggerAutomatic, RibbonTriggerNew, RibbonTriggerLeaving, RibbonTriggerTopRated, RibbonTriggerQuality, RibbonTriggerCollection, RibbonTriggerCustom, RibbonTriggerStatus:
	default:
		return errors.New("ribbonTrigger must be automatic, new, leaving, top_rated, quality, collection, custom, or status")
	}
	switch v.RibbonContent {
	case "", RibbonContentText, RibbonContentNetwork, RibbonContentNetworkStatus:
	default:
		return errors.New("Choose text, the network logo, or both")
	}
	if utf8.RuneCountInString(v.RibbonText) > 40 {
		return errors.New("ribbonText must be 40 characters or fewer")
	}
	if v.RibbonColor != "" && v.RibbonColor != "artwork" && v.RibbonColor != "auto" && !validHexColor(v.RibbonColor) {
		return errors.New("ribbonColor must be artwork or a six-digit hex color")
	}
	switch v.QualityStyle {
	case "", QualityStylePills, QualityStyleBookmark, QualityStyleEdgePill, QualityStyleQualityAge, QualityStyleIconRow, QualityStyleMediaBadges, QualityStyleGlassStack, QualityStyleMinimalIcons, QualityStyleAgeOnly, QualityStyleOff:
	default:
		return errors.New("qualityStyle must be pills, bookmark, edge_pill, quality_age, icon_row, media_badges, glass_stack, minimal_icons, age_only, or off")
	}
	switch v.AgeRatingFormat {
	case "", AgeRatingBadge, AgeRatingText, AgeRatingNumber, AgeRatingCheck:
	default:
		return errors.New("invalid ageRatingFormat")
	}
	switch v.AgeStyle {
	case "", AgeStyleShield, AgeStylePill, AgeStyleMinimal:
	default:
		return errors.New("ageStyle must be shield, pill, or minimal")
	}
	if err := v.StatusFrame.validate(); err != nil {
		return err
	}
	if len(v.CustomPresets) > 32 {
		return errors.New("maximum 32 custom presets")
	}
	customPresetIDs := make(map[string]bool, len(v.CustomPresets))
	for i, p := range v.CustomPresets {
		if p.ID == "" {
			return fmt.Errorf("custom preset %d requires an id", i)
		}
		if p.Name == "" {
			return fmt.Errorf("custom preset %d requires a name", i)
		}
		if len(p.ID) > 64 || utf8.RuneCountInString(p.Name) > 80 || utf8.RuneCountInString(p.Description) > 200 {
			return fmt.Errorf("custom preset %d exceeds maximum length", i)
		}
		// These three names were available to custom designs before their
		// built-in counterparts shipped. Keep existing rules bound to them.
		if _, builtin := presetByID(p.ID); builtin && p.ID != "dark_matte" && p.ID != "logoless_clean" && p.ID != "logoless_border" {
			return fmt.Errorf("custom preset %q conflicts with a built-in preset", p.ID)
		}
		if customPresetIDs[p.ID] {
			return fmt.Errorf("duplicate custom preset id %q", p.ID)
		}
		customPresetIDs[p.ID] = true
		merged := ApplyOverride(Settings{}, p.Override)
		merged.Rules = nil
		merged.CustomPresets = nil
		if err := validateSettings(merged); err != nil {
			return fmt.Errorf("custom preset %d: %w", i, err)
		}
	}
	if len(v.Rules) > 32 {
		return errors.New("maximum 32 style rules")
	}
	seenIDs := make(map[string]bool, len(v.Rules))
	for i, r := range v.Rules {
		if len(r.ID) > 64 || len(r.Name) > 80 || len(r.Library) > 80 {
			return fmt.Errorf("style rule %d exceeds maximum length", i)
		}
		if r.ID != "" {
			if seenIDs[r.ID] {
				return fmt.Errorf("duplicate style rule id %q", r.ID)
			}
			seenIDs[r.ID] = true
		}
		if r.Library == "" && r.Client == "" {
			return fmt.Errorf("style rule %d must target a library or client", i)
		}
		switch r.Client {
		case "", "plex", "mediabrowser", "vela", "silo", "stremio":
		default:
			return fmt.Errorf("style rule %d has unknown client %q", i, r.Client)
		}
		if r.Preset != "" {
			if _, ok := presetByID(r.Preset); !ok && !customPresetIDs[r.Preset] {
				return fmt.Errorf("style rule %d references unknown preset %q", i, r.Preset)
			}
		}
		merged := ApplyOverride(Settings{}, r.Override)
		merged.Rules = nil
		merged.CustomPresets = nil
		if err := validateSettings(merged); err != nil {
			return fmt.Errorf("style rule %d: %w", i, err)
		}
	}
	return nil
}
