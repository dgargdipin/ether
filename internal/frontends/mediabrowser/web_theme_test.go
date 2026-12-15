package mediabrowser

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/jellyfinweb"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func TestJellyfinThemeCSSSetsThePalette(t *testing.T) {
	for name := range webThemeSwatches {
		css := jellyfinThemeCSS(name)
		for _, v := range []string{"--jf-palette-background-default:", "--jf-palette-primary-main:", "--jf-palette-text-primary:", "--jf-palette-primary-contrastText:"} {
			if !strings.Contains(css, v) {
				t.Fatalf("%s: missing %s in\n%s", name, v, css)
			}
		}
		if !strings.Contains(css, "html:root, html[data-theme]") {
			t.Fatalf("%s: selector does not outrank Jellyfin's color schemes:\n%s", name, css)
		}
	}

	if css := jellyfinThemeCSS("nope"); css != "" {
		t.Fatalf("unknown theme gave CSS: %q", css)
	}
	if !strings.Contains(jellyfinThemeCSS("cinematic-doc"), "--jf-palette-primary-main: #6ee7df;") {
		t.Fatal("cinematic accent changed")
	}
}

func TestJellyfinThemeTextIsReadableOnTheAccent(t *testing.T) {
	for name := range webThemeSwatches {
		sw := webThemeSwatches[name]
		bg, accent := parseHex(sw[0]), parseHex(sw[2])
		on := rgb{255, 255, 255}
		if contrast(accent, bg) >= contrast(accent, on) {
			on = bg
		}
		if contrast(accent, on) < 4.5 {
			t.Errorf("%s: button text contrast %.2f", name, contrast(accent, on))
		}
	}
}

func TestBrandingCSSServesThemeThenOwnerCSS(t *testing.T) {
	cfg := frontend.Settings{"webTheme": "mochi", "customCss": ".skinHeader{opacity:.9}"}
	jf := &instance{protocol: "jellyfin", host: frontend.Host{Config: func() frontend.Settings { return cfg }}}
	css := jf.brandingCSS()
	theme := strings.Index(css, "Ether theme: mochi")
	own := strings.Index(css, ".skinHeader{opacity:.9}")
	if theme < 0 || own < theme {
		t.Fatalf("want theme then owner CSS, got\n%s", css)
	}
	emby := &instance{protocol: "emby", host: frontend.Host{Config: func() frontend.Settings { return cfg }}}
	if css := emby.brandingCSS(); css != "" {
		t.Fatalf("Emby got Jellyfin CSS: %q", css)
	}
	if css := (&instance{protocol: "jellyfin"}).brandingCSS(); css != "" {
		t.Fatalf("no config gave CSS: %q", css)
	}

	r := &route.Router{}
	if err := PublicRoutes(r, PublicInfo{ID: "1", ServerName: "Ether", Version: "12.4.0", ProductName: "Jellyfin Server", BrandingCSS: jf.brandingCSS}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/Branding/Css", "/Branding/Css.css"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") || w.Body.String() != css {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/Branding/Configuration", nil))
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got["CustomCss"] != css {
		t.Fatalf("configuration: %v %s", err, w.Body.String())
	}

	r = &route.Router{}
	if err := PublicRoutes(r, PublicInfo{ID: "1", ProductName: "Jellyfin Server"}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/Branding/Configuration", nil))
	if strings.Contains(w.Body.String(), "CustomCss") {
		t.Fatalf("no theme still sent CustomCss: %s", w.Body.String())
	}
}

func TestValidateLookSettings(t *testing.T) {
	for name, tc := range map[string]struct {
		in frontend.Settings
		ok bool
	}{
		"theme":         {frontend.Settings{"webTheme": "broadcast"}, true},
		"default look":  {frontend.Settings{"webTheme": ""}, true},
		"unknown theme": {frontend.Settings{"webTheme": "neon"}, false},
		"theme type":    {frontend.Settings{"webTheme": 1.0}, false},
		"css":           {frontend.Settings{"customCss": "body{}"}, true},
		"css too big":   {frontend.Settings{"customCss": strings.Repeat("a", jellyfinweb.MaxCustomCSS+1)}, false},
	} {
		err := validatePersonalSettings(tc.in, true)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err=%v, want ok=%v", name, err, tc.ok)
		}
	}
}

func TestJellyfinSeasonCSSMapsTheLayerOntoBody(t *testing.T) {
	if got := jellyfinSeasonCSS("  "); got != "" {
		t.Fatalf("empty season CSS = %q", got)
	}
	css := jellyfinSeasonCSS(".ether-season::before{color:red}\n.ether-season::after{opacity:.5}\n.ether-season-x{}\n.ether-season{display:none}")
	for _, want := range []string{
		"body::before{color:red}",
		"body::after{opacity:.5}",
		".ether-season-x{}",
		".ether-season{display:none}",
		"body:has(.videoPlayerContainer)::before",
		"pointer-events:none!important",
		"prefers-reduced-motion",
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("missing %q in\n%s", want, css)
		}
	}
	if strings.Contains(css, ".ether-season::") || strings.Contains(css, "body{display:none}") {
		t.Fatalf("unexpected selector mapping:\n%s", css)
	}
	if strings.Index(css, "body::before{color:red}") > strings.Index(css, "pointer-events:none!important") {
		t.Fatalf("safety overrides must come after plugin CSS:\n%s", css)
	}
}
