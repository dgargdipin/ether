package frontend

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/frontend/kit/jellyfinweb"
)

// SettingsSchema describes a frontend's owner-console settings so the Apps
// page renders them without per-protocol code (WS1d). It carries field keys
// and kinds only; the console owns the translated copy for each known field
// key, section key and note key, exactly as it owns page components for
// descriptor IDs.
type SettingsSchema struct {
	Sections []SettingsSection `json:"sections"`
	// AccountConnect means devices connect through the viewer account page
	// (an addon address, a files address or a playlist), not a server
	// address on this page.
	AccountConnect bool `json:"accountConnect,omitempty"`
	// SignInHelp shows the "how people sign in" section (Quick Connect and
	// app passwords).
	SignInHelp bool `json:"signInHelp,omitempty"`
}

// SettingsSection is one grouped block of fields. Key names the console
// copy: "find" (how apps find this server), "tv" (what the TV shows),
// "home" (personalized home rows) or "connect".
type SettingsSection struct {
	Key    string          `json:"key"`
	Fields []SettingsField `json:"fields"`
}

// SettingsField is one setting. Kind is one of: serverName (read-only name
// from General settings), port, bool, number, viewer (the DLNA browse-as
// picker), string, wordmark, or
// note (static text named by Key, for example "addon", "files" or "playlist").
type SettingsField struct {
	Key     string   `json:"key"`
	Kind    string   `json:"kind"`
	More    bool     `json:"more,omitempty"`
	Min     *int     `json:"min,omitempty"`
	Max     *int     `json:"max,omitempty"`
	Options []string `json:"options,omitempty"`
}

// Int returns a pointer to n for SettingsField Min/Max bounds.
func Int(n int) *int { return &n }

func intp(n int) *int { return &n }

// MediaBrowserSchema is the settings schema the Jellyfin and Emby frontends
// share; quickConnect adds Jellyfin's Quick Connect switch.
func MediaBrowserSchema(quickConnect bool) SettingsSchema {
	find := []SettingsField{
		{Key: "serverName", Kind: "serverName"},
		{Key: "port", Kind: "port", Min: intp(1), Max: intp(65535)},
		{Key: "discovery", Kind: "bool", More: true},
	}
	if quickConnect {
		find = append(find, SettingsField{Key: "quickConnect", Kind: "bool", More: true})
	}
	find = append(find, SettingsField{Key: "publicViewerPicker", Kind: "bool", More: true})
	sections := []SettingsSection{{Key: "find", Fields: find}}
	if quickConnect {
		// Jellyfin Web's look: a theme and the owner's own CSS, served
		// through Branding. The frontend checks the theme id.
		sections = append(sections, SettingsSection{Key: "look", Fields: []SettingsField{
			{Key: "webTheme", Kind: "string", Max: intp(40)},
			{Key: "customCss", Kind: "string", Max: intp(jellyfinweb.MaxCustomCSS)},
		}})
	}
	return SettingsSchema{SignInHelp: true, Sections: sections}
}

// NamedServerSchema is a server apps find by name and port, with discovery
// (Silo).
func NamedServerSchema() SettingsSchema {
	return SettingsSchema{
		SignInHelp: true,
		Sections: []SettingsSection{{Key: "find", Fields: []SettingsField{
			{Key: "serverName", Kind: "serverName"},
			{Key: "port", Kind: "port", Min: intp(1), Max: intp(65535)},
			{Key: "discovery", Kind: "bool", More: true},
		}}},
	}
}

// DLNASchema browses the library as one chosen viewer.
func DLNASchema() SettingsSchema {
	return SettingsSchema{Sections: []SettingsSection{{Key: "tv", Fields: []SettingsField{
		{Key: "serverName", Kind: "serverName"},
		{Key: "viewerId", Kind: "viewer"},
		{Key: "discovery", Kind: "bool", More: true},
	}}}}
}

// AccountSchema is a surface with no port of its own; viewers get its
// address from their account page. note names the console copy.
func AccountSchema(note string) SettingsSchema {
	return SettingsSchema{
		AccountConnect: true,
		Sections:       []SettingsSection{{Key: "connect", Fields: []SettingsField{{Key: note, Kind: "note"}}}},
	}
}

// PortSchema is a frontend whose only protocol setting is its port (Plex,
// whose console settings live on their own page).
func PortSchema() SettingsSchema {
	return SettingsSchema{Sections: []SettingsSection{{Key: "find", Fields: []SettingsField{
		{Key: "port", Kind: "port", Min: intp(1), Max: intp(65535)},
	}}}}
}

// schemaOf returns the descriptor's schema when it carries one of this
// package's schema values.
func schemaOf(d Descriptor) (SettingsSchema, bool) {
	s, ok := d.SettingsSchema.(SettingsSchema)
	return s, ok
}

// validateAgainstSchema checks keys and value shapes against the schema.
// Read-only kinds (serverName, note) are not settings and never stored.
func (s SettingsSchema) validate(settings Settings) error {
	fields := map[string]SettingsField{}
	for _, sec := range s.Sections {
		for _, f := range sec.Fields {
			if f.Kind == "serverName" || f.Kind == "note" {
				continue
			}
			fields[f.Key] = f
		}
	}
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		f, ok := fields[k]
		if !ok {
			return fmt.Errorf("unknown setting %s", k)
		}
		if err := f.validateValue(settings[k]); err != nil {
			return err
		}
	}
	return nil
}

func (f SettingsField) validateValue(v any) error {
	switch f.Kind {
	case "string":
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("invalid %s", f.Key)
		}
		trimmed := strings.TrimSpace(s)
		if f.Min != nil && utf8.RuneCountInString(trimmed) < *f.Min {
			return fmt.Errorf("invalid %s", f.Key)
		}
		if f.Max != nil && utf8.RuneCountInString(trimmed) > *f.Max {
			return fmt.Errorf("invalid %s", f.Key)
		}
		if len(f.Options) > 0 && !slices.Contains(f.Options, s) {
			return fmt.Errorf("invalid %s", f.Key)
		}
	case "wordmark":
		if v == nil {
			return nil
		}
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid %s", f.Key)
		}
		for k := range m {
			if k != "url" && k != "width" && k != "height" && k != "dark" {
				return fmt.Errorf("invalid %s", f.Key)
			}
		}
		urlVal, ok := m["url"].(string)
		if !ok || strings.TrimSpace(urlVal) == "" {
			return fmt.Errorf("invalid %s", f.Key)
		}
		w, okW := schemaInt(m["width"])
		h, okH := schemaInt(m["height"])
		if !okW || !okH || w < 1 || w > 1024 || h < 1 || h > 256 {
			return fmt.Errorf("invalid %s", f.Key)
		}
		if darkRaw, exists := m["dark"]; exists && darkRaw != nil {
			if _, ok := darkRaw.(string); !ok {
				return fmt.Errorf("invalid %s", f.Key)
			}
		}
	case "appIcon":
		if v == nil {
			return nil
		}
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid %s", f.Key)
		}
		for k := range m {
			if k != "url" && k != "width" && k != "height" {
				return fmt.Errorf("invalid %s", f.Key)
			}
		}
		urlVal, ok := m["url"].(string)
		if !ok || strings.TrimSpace(urlVal) == "" {
			return fmt.Errorf("invalid %s", f.Key)
		}
		w, okW := schemaInt(m["width"])
		h, okH := schemaInt(m["height"])
		if !okW || !okH || w < 1 || w > 1024 || h < 1 || h > 1024 || w != h {
			return fmt.Errorf("invalid %s", f.Key)
		}
	case "bool":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("invalid %s", f.Key)
		}
	case "port", "number", "viewer":
		n, ok := v.(float64)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return fmt.Errorf("invalid %s", f.Key)
		}
		if f.Key == "viewerId" && (n <= 0 || n > 9007199254740991) {
			return fmt.Errorf("invalid %s", f.Key)
		}
		if f.Min != nil && n < float64(*f.Min) {
			return fmt.Errorf("invalid %s", f.Key)
		}
		if f.Max != nil && n > float64(*f.Max) {
			return fmt.Errorf("invalid %s", f.Key)
		}
	}
	return nil
}

func schemaInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}
