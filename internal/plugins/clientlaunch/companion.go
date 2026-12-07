package clientlaunch

import (
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const companionPrefix = "companion/"
const companionIndex = "index.html"

var companionName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var menuActionID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

type CompanionSpec struct {
	FirstSlot     int             `json:"firstSlot"`
	LastSlot      int             `json:"lastSlot"`
	Dir           string          `json:"dir"`
	Assets        []string        `json:"assets"`
	Configuration json.RawMessage `json:"configuration,omitempty"`
}

type companionDescriptor struct {
	FirstSlot     int             `json:"firstSlot"`
	LastSlot      int             `json:"lastSlot"`
	PageURL       string          `json:"pageUrl"`
	Assets        []string        `json:"assets"`
	Configuration json.RawMessage `json:"configuration,omitempty"`
}

type MenuAction struct {
	ID           string         `json:"id"`
	Label        string         `json:"label"`
	SuccessLabel string         `json:"successLabel,omitempty"`
	Parameter    *MenuParameter `json:"parameter,omitempty"`
}

type MenuParameter struct {
	Label   string `json:"label"`
	Min     int32  `json:"min"`
	Max     int32  `json:"max"`
	Default *int32 `json:"default"`
}

func (p Plan) validateClientOptions() error {
	if c := p.Companion; c != nil {
		if c.FirstSlot < 2 || c.LastSlot > 8 || c.FirstSlot > c.LastSlot || !validName(c.Dir) ||
			len(c.Assets) > 16 || len(c.Configuration) > 8192 ||
			len(c.Configuration) > 0 && !json.Valid(c.Configuration) {
			return errors.New("invalid companion declaration")
		}
		seen := make(map[string]bool, len(c.Assets))
		for _, name := range c.Assets {
			if !companionName.MatchString(name) || companionAssetMIME(name) == "" || seen[name] {
				return errors.New("invalid companion asset")
			}
			seen[name] = true
		}
	}
	if len(p.MenuActions) > 16 {
		return errors.New("too many launch menu actions")
	}
	seen := make(map[string]bool, len(p.MenuActions))
	for _, action := range p.MenuActions {
		if !menuActionID.MatchString(action.ID) || seen[action.ID] || !validMenuLabel(action.Label) ||
			action.SuccessLabel != "" && !validMenuLabel(action.SuccessLabel) {
			return errors.New("invalid launch menu action")
		}
		if param := action.Parameter; param != nil {
			if !validMenuLabel(param.Label) || param.Default == nil || param.Min > *param.Default ||
				*param.Default > param.Max || int64(param.Max)-int64(param.Min) > 1000 {
				return errors.New("invalid launch menu parameter")
			}
		}
		seen[action.ID] = true
	}
	return nil
}

func validMenuLabel(label string) bool {
	return len(label) <= 480 && strings.TrimSpace(label) != "" && strings.IndexFunc(label, unicode.IsControl) == -1
}

func (c *CompanionSpec) descriptor(ticketURL string) *companionDescriptor {
	assets := append([]string{}, c.Assets...)
	return &companionDescriptor{
		FirstSlot: c.FirstSlot, LastSlot: c.LastSlot, PageURL: ticketURL + companionPrefix + companionIndex,
		Assets: assets, Configuration: c.Configuration,
	}
}

func companionAssetMIME(name string) string {
	switch path.Ext(name) {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	default:
		return ""
	}
}

func (s *Service) serveCompanion(w http.ResponseWriter, r *http.Request, grant ticket, access Access, name string) {
	c := grant.plan.Companion
	if c == nil || name != companionIndex && !slices.Contains(c.Assets, name) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	file, err := s.Open(r.Context(), access, grant.plan, companionPrefix+name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Reader.Close()

	if grant.parent != "" && r.Header.Get("Origin") == grant.parent {
		w.Header().Set("Access-Control-Allow-Origin", grant.parent)
	}
	mime := "text/html; charset=utf-8"
	if name != companionIndex {
		mime = companionAssetMIME(name)
	}
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'none'")
	if name == companionIndex {
		w.Header().Set("Content-Type", mime)
		http.ServeContent(w, r, name, time.Time{}, file.Reader)
		return
	}
	file.Name, file.MIME = name, mime
	s.serveAsset(w, r, file)
}
