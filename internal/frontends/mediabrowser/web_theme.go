package mediabrowser

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/jellyfinweb"
)

// webThemeSwatches are the looks the owner can give the Jellyfin Web app
// Ether serves, for every viewer: Vela's skins (background, text, accent),
// so Jellyfin Web, Vela and the viewer portal can wear the same one. The
// table follows internal/frontends/vela builtinSkinDocuments.
var webThemeSwatches = map[string][3]string{
	"cinematic-doc": {"#0b0f17", "#eef4fb", "#6ee7df"},
	"mochi":         {"#1b1524", "#f9eefb", "#f49ac2"},
	"marquee":       {"#130e0a", "#f8f0e5", "#f0b44c"},
	"jellytwin":     {"#101022", "#eef0fa", "#a855f7"},
	"index":         {"#0e1216", "#e5e9ef", "#94a3b8"},
	"lounge":        {"#171311", "#f4ece6", "#e08e6d"},
	"latenight":     {"#07090f", "#dce6f7", "#60a5fa"},
	"kids":          {"#132038", "#ffffff", "#fbbf24"},
	"broadcast":     {"#0c141d", "#e8f0f8", "#38bdf8"},
}

type rgb [3]float64

func parseHex(s string) rgb {
	var c rgb
	var r, g, b int
	if _, err := fmt.Sscanf(strings.TrimPrefix(s, "#"), "%02x%02x%02x", &r, &g, &b); err == nil {
		c = rgb{float64(r), float64(g), float64(b)}
	}
	return c
}

func (c rgb) mix(o rgb, t float64) rgb {
	return rgb{c[0] + (o[0]-c[0])*t, c[1] + (o[1]-c[1])*t, c[2] + (o[2]-c[2])*t}
}

func (c rgb) hex() string {
	return fmt.Sprintf("#%02x%02x%02x", int(math.Round(c[0])), int(math.Round(c[1])), int(math.Round(c[2])))
}

func (c rgb) channel() string {
	return fmt.Sprintf("%d %d %d", int(math.Round(c[0])), int(math.Round(c[1])), int(math.Round(c[2])))
}

func (c rgb) luminance() float64 {
	lin := func(v float64) float64 {
		v /= 255
		if v <= 0.03928 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c[0]) + 0.7152*lin(c[1]) + 0.0722*lin(c[2])
}

func contrast(a, b rgb) float64 {
	la, lb := a.luminance(), b.luminance()
	return (math.Max(la, lb) + 0.05) / (math.Min(la, lb) + 0.05)
}

// jellyfinThemeCSS sets Jellyfin Web's palette variables. Jellyfin Web draws
// its newer MUI pages from these variables. Jellyfin Web 10.10 hard-codes
// colors in its legacy theme stylesheets, so it also needs the fallback
// rules below. Newer pages carry a data-theme attribute on the root.
func jellyfinThemeCSS(name string) string {
	sw, ok := webThemeSwatches[name]
	if !ok {
		return ""
	}
	bg, fg, accent := parseHex(sw[0]), parseHex(sw[1]), parseHex(sw[2])
	white, black := rgb{255, 255, 255}, rgb{0, 0, 0}
	onAccent := white
	if contrast(accent, bg) >= contrast(accent, white) {
		onAccent = bg
	}
	paper := bg.mix(fg, 0.06)
	vars := [][2]string{
		{"--jf-palette-background-default", bg.hex()},
		{"--jf-palette-background-defaultChannel", bg.channel()},
		{"--jf-palette-background-paper", paper.hex()},
		{"--jf-palette-background-paperChannel", paper.channel()},
		{"--jf-palette-text-primary", fg.hex()},
		{"--jf-palette-text-secondary", fg.mix(bg, 0.3).hex()},
		{"--jf-palette-divider", fg.mix(bg, 0.85).hex()},
		{"--jf-palette-primary-main", accent.hex()},
		{"--jf-palette-primary-mainChannel", accent.channel()},
		{"--jf-palette-primary-dark", accent.mix(black, 0.2).hex()},
		{"--jf-palette-primary-light", accent.mix(white, 0.2).hex()},
		{"--jf-palette-primary-contrastText", onAccent.hex()},
		{"--jf-palette-secondary-main", accent.hex()},
		{"--jf-palette-secondary-contrastText", onAccent.hex()},
		{"--jf-palette-AppBar-defaultBg", bg.mix(fg, 0.04).hex()},
		{"--jf-palette-FilledInput-bg", bg.mix(fg, 0.09).hex()},
		{"--jf-palette-action-hover", "rgb(" + fg.channel() + " / 0.08)"},
		{"--jf-palette-action-focus", "rgb(" + fg.channel() + " / 0.12)"},
	}
	var b strings.Builder
	fmt.Fprintf(&b, "/* Ether theme: %s */\nhtml:root, html[data-theme] {\n", name)
	for _, v := range vars {
		fmt.Fprintf(&b, "  %s: %s;\n", v[0], v[1])
	}
	b.WriteString(`}
/* Jellyfin Web 10.10 has no palette variables or data-theme on the root. */
html:root:not([data-theme]),
html:not([data-theme]) :is(.backgroundContainer:not(.withBackdrop), .dialog) {
  background-color: var(--jf-palette-background-default);
  color: var(--jf-palette-text-primary);
}
html:not([data-theme]) :is(.skinHeader-withBackground, .paperList, .visualCardBox) {
  background-color: var(--jf-palette-background-paper);
  color: var(--jf-palette-text-primary);
}
html:not([data-theme]) .button-submit {
  background-color: var(--jf-palette-primary-main);
  color: var(--jf-palette-primary-contrastText);
}
html:not([data-theme]) .button-submit:focus {
  background-color: var(--jf-palette-primary-light);
}
`)
	return b.String()
}

// Jellyfin Web uses the same user views for its My Media cards and Latest
// rows and renders the cards without consulting MyMediaExcludes.
func homeRowTileCSS() string {
	selectors := make([]string, 0, 16)
	for n := int64(0); n < 4; n++ {
		id, _ := ids.GUID(ids.View, ids.PersonalViewBit|n<<60)
		compact := id[:17]
		dashed := id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:17]
		for _, prefix := range []string{compact, dashed} {
			selectors = append(selectors,
				fmt.Sprintf(`.homeSectionsContainer .card[data-type="CollectionFolder"][data-id^="%s"]`, prefix),
				fmt.Sprintf(`.homeSectionsContainer .homeLibraryButton[href*="%s"]`, prefix))
		}
	}
	return strings.Join(selectors, ",\n") + " { display: none; }"
}

// brandingCSS is the server's custom CSS, which Jellyfin Web loads for every
// viewer: the chosen theme, then the owner's own CSS, so the owner's rules
// win. Only Jellyfin Web, which Ether serves, reads it.
func (i *instance) brandingCSS() string {
	if i.host.Config == nil || i.protocol != "jellyfin" {
		return ""
	}
	cfg := i.host.Config()
	parts := []string{homeRowTileCSS()}
	if name, _ := cfg["webTheme"].(string); name != "" {
		if css := jellyfinThemeCSS(name); css != "" {
			parts = append(parts, css)
		}
	}
	if css, _ := cfg["customCss"].(string); len(css) <= jellyfinweb.MaxCustomCSS && strings.TrimSpace(css) != "" {
		parts = append(parts, css)
	}
	if i.host.Season != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		season := i.host.Season(ctx, 0, "jellyfin")
		cancel()
		if season != nil {
			if css := jellyfinSeasonCSS(season.CSS); css != "" {
				// Before the owner's CSS so it can still adjust the decoration.
				parts = append([]string{css}, parts...)
			}
		}
	}
	return strings.Join(parts, "\n")
}

var seasonPseudoSelector = regexp.MustCompile(`\.ether-season(:{1,2}(?:before|after))\b`)

// jellyfinSeasonCSS maps a season's .ether-season pseudo-elements onto
// Jellyfin Web's body pseudo-elements: never clickable, hidden while a video
// plays, still when the viewer asks for reduced motion, hung below the header.
// Bare .ether-season selectors are never mapped onto body itself, and safety
// overrides come last so plugin rules cannot supersede them.
func jellyfinSeasonCSS(css string) string {
	if strings.TrimSpace(css) == "" {
		return ""
	}
	return "/* Ether season */\n" +
		"body{--season-top:3.25em}\n" +
		seasonPseudoSelector.ReplaceAllString(css, "body$1") + "\n" +
		"body::before,body::after{pointer-events:none!important;z-index:5!important}\n" +
		"body:has(.videoPlayerContainer)::before,body:has(.videoPlayerContainer)::after{display:none!important}\n" +
		"@media (prefers-reduced-motion:reduce){body::before,body::after{animation:none!important}}\n"
}

func writeBrandingCSS(w http.ResponseWriter, css string) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(css))
}
