package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SeasonsMeta names the plugin route Ether reads seasonal occasions from.
// The route answers GET with a SeasonsReply; Ether passes the server's
// install date as the installedAt query value (YYYY-MM-DD).
type SeasonsMeta struct {
	Route string `json:"route"`
}

// Season surfaces a plugin can switch on. An empty list means all of them.
const (
	SeasonSurfaceConsole  = "console"
	SeasonSurfacePortal   = "portal"
	SeasonSurfaceJellyfin = "jellyfin"
	SeasonSurfaceVela     = "vela"
	SeasonSurfaceSilo     = "silo"
)

const (
	maxSeasonOccasions  = 200
	maxSeasonCSS        = 64 << 10
	maxSeasonText       = 200
	maxCalendarArgBytes = 16 << 10
	maxCalendarItems    = 64
	seasonsTTL          = time.Hour
	seasonsRetry        = 5 * time.Minute
	seasonsCallTimeout  = 5 * time.Second
)

var (
	seasonIDRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	seasonColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

// SeasonOccasion is one occasion a seasons route declares. Ether picks the
// highest priority occasion whose When allows now and whose Viewers (when
// set) include the viewer.
type SeasonOccasion struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	When     core.Schedule `json:"when"`
	Priority int           `json:"priority,omitempty"`
	// Accent is a #rrggbb colour surfaces may tint with.
	Accent string `json:"accent,omitempty"`
	// CSS styles .ether-season::before and ::after; Ether owns the layer.
	CSS string `json:"css,omitempty"`
	// Greeting may use {years} and {ordinal}, counted from Since.
	Greeting string  `json:"greeting,omitempty"`
	Since    int     `json:"since,omitempty"`
	Viewers  []int64 `json:"viewers,omitempty"`
	// Locked keeps the occasion on for every viewer: it is listed on
	// /ether/me but cannot be switched off there.
	Locked bool `json:"locked,omitempty"`
}

// SeasonsReply is the body a seasons route returns.
type SeasonsReply struct {
	Occasions []SeasonOccasion `json:"occasions"`
	Surfaces  []string         `json:"surfaces,omitempty"`
	// ViewerChoice lets each viewer switch this plugin's occasions off for
	// themselves (see SeasonPrefs). Shared surfaces ignore it.
	ViewerChoice bool `json:"viewerChoice,omitempty"`
}

// ActiveSeason is the occasion a surface should show right now.
type ActiveSeason struct {
	PluginID string `json:"pluginId"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Accent   string `json:"accent,omitempty"`
	CSS      string `json:"css,omitempty"`
	Greeting string `json:"greeting,omitempty"`
	// Key changes whenever the occasion or its look changes, so clients can
	// greet once per occasion and day.
	Key string `json:"key"`
}

type seasonsEntry struct {
	reply   SeasonsReply
	fetched time.Time
	ok      bool
}

type seasonsState struct {
	mu        sync.Mutex
	loaded    bool
	plugins   map[string]string // pluginID -> seasons route
	entries   map[string]seasonsEntry
	installed func(context.Context) time.Time
	now       func() time.Time
}

// SetSeasonInstallDate tells the season engine when this server was first
// set up; seasons routes receive it as installedAt.
func (m *Manager) SetSeasonInstallDate(fn func(context.Context) time.Time) {
	if m == nil {
		return
	}
	m.seasons.mu.Lock()
	m.seasons.installed = fn
	m.seasons.mu.Unlock()
}

func (m *Manager) seasonPluginRoute(ctx context.Context, r Record) string {
	r = m.effectiveRecord(r)
	if !r.Enabled || r.Shadow {
		return ""
	}
	man := r.Manifest
	man.Ether = man.EffectiveEther()
	if man.Ether == nil || man.Ether.Contributes.Seasons == nil || !man.HasCapability(CapUI) {
		return ""
	}
	if m.store != nil {
		if g, err := m.store.grants(ctx, r.ID); err == nil && g.revoked(string(CapUI)) {
			return ""
		}
	}
	return man.Ether.Contributes.Seasons.Route
}

// syncSeasons updates the in-memory index of active seasons plugins and
// drops any cached occasions for r.ID.
func (m *Manager) syncSeasons(ctx context.Context, r Record) {
	route := m.seasonPluginRoute(ctx, r)
	m.seasons.mu.Lock()
	if m.seasons.plugins == nil {
		m.seasons.plugins = map[string]string{}
	}
	if route == "" {
		delete(m.seasons.plugins, r.ID)
	} else {
		m.seasons.plugins[r.ID] = route
	}
	delete(m.seasons.entries, r.ID)
	m.seasons.mu.Unlock()
}

// forgetSeasons drops a plugin's cached occasions after a settings save.
func (m *Manager) forgetSeasons(id string) {
	m.seasons.mu.Lock()
	delete(m.seasons.entries, id)
	m.seasons.mu.Unlock()
}

// forgetAllSeasons clears cached seasons state on cluster invalidations.
func (m *Manager) forgetAllSeasons() {
	m.seasons.mu.Lock()
	m.seasons.loaded = false
	m.seasons.plugins = nil
	m.seasons.entries = nil
	m.seasons.mu.Unlock()
}

func (m *Manager) activeSeasonPlugins(ctx context.Context) map[string]string {
	if m == nil || m.store == nil {
		return nil
	}
	m.seasons.mu.Lock()
	loaded := m.seasons.loaded
	m.seasons.mu.Unlock()
	if !loaded {
		if recs, err := m.store.list(ctx); err == nil {
			built := make(map[string]string)
			for _, r := range recs {
				if route := m.seasonPluginRoute(ctx, r); route != "" {
					built[r.ID] = route
				}
			}
			m.seasons.mu.Lock()
			m.seasons.plugins = built
			m.seasons.loaded = true
			m.seasons.mu.Unlock()
		}
	}
	m.seasons.mu.Lock()
	defer m.seasons.mu.Unlock()
	if len(m.seasons.plugins) == 0 {
		return nil
	}
	out := make(map[string]string, len(m.seasons.plugins))
	for id, route := range m.seasons.plugins {
		out[id] = route
	}
	return out
}

// HasSeasonPlugins reports whether any currently enabled, non-shadow plugin
// with the ui capability contributes seasonal occasions. Without one, Ether
// makes no extra requests, database queries, DOM nodes or CSS rules.
func (m *Manager) HasSeasonPlugins(ctx context.Context) bool {
	return len(m.activeSeasonPlugins(ctx)) > 0
}

// ParseSeasonsReply decodes and checks a seasons route body. Bad occasions
// are dropped one by one so a single mistake never hides the rest.
func ParseSeasonsReply(body []byte) (SeasonsReply, error) {
	var raw struct {
		Occasions    []json.RawMessage `json:"occasions"`
		Surfaces     []string          `json:"surfaces"`
		ViewerChoice bool              `json:"viewerChoice"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return SeasonsReply{}, fmt.Errorf("seasons: %w", err)
	}
	out := SeasonsReply{ViewerChoice: raw.ViewerChoice}
	for _, s := range raw.Surfaces {
		switch s {
		case SeasonSurfaceConsole, SeasonSurfacePortal, SeasonSurfaceJellyfin, SeasonSurfaceVela, SeasonSurfaceSilo:
			if !slices.Contains(out.Surfaces, s) {
				out.Surfaces = append(out.Surfaces, s)
			}
		}
	}
	if raw.Surfaces != nil && out.Surfaces == nil {
		out.Surfaces = []string{}
	}
	seen := map[string]bool{}
	for _, msg := range raw.Occasions {
		if len(out.Occasions) == maxSeasonOccasions {
			break
		}
		var o SeasonOccasion
		if json.Unmarshal(msg, &o) != nil || !seasonIDRe.MatchString(o.ID) || seen[o.ID] {
			continue
		}
		if o.When.Validate() != nil || len(o.CSS) > maxSeasonCSS {
			continue
		}
		o.CSS = sanitizeSeasonCSS(o.CSS)
		if o.Accent != "" && !seasonColorRe.MatchString(o.Accent) {
			o.Accent = ""
		}
		o.Name = clipSeasonText(o.Name)
		o.Greeting = clipSeasonText(o.Greeting)
		if o.Name == "" {
			o.Name = o.ID
		}
		seen[o.ID] = true
		out.Occasions = append(out.Occasions, o)
	}
	return out, nil
}

func clipSeasonText(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s))
	if len(s) <= maxSeasonText {
		return s
	}
	cut := maxSeasonText
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// seasonReplies returns every enabled seasons plugin's reply, fetching ones
// that are missing or stale.
func (m *Manager) seasonReplies(ctx context.Context) map[string]SeasonsReply {
	plugins := m.activeSeasonPlugins(ctx)
	if len(plugins) == 0 {
		return nil
	}
	m.seasons.mu.Lock()
	installed := m.seasons.installed
	now := time.Now
	if m.seasons.now != nil {
		now = m.seasons.now
	}
	m.seasons.mu.Unlock()
	out := map[string]SeasonsReply{}
	for id, route := range plugins {
		m.seasons.mu.Lock()
		e, cached := m.seasons.entries[id]
		m.seasons.mu.Unlock()
		cur := now()
		fresh := cached && ((e.ok && cur.Sub(e.fetched) < seasonsTTL) || (!e.ok && cur.Sub(e.fetched) < seasonsRetry)) &&
			e.fetched.Year() == cur.Year() && e.fetched.YearDay() == cur.YearDay()
		if !fresh {
			e = seasonsEntry{fetched: cur}
			query := map[string]string{}
			if installed != nil {
				if at := installed(ctx); !at.IsZero() {
					query["installedAt"] = at.In(time.Local).Format("2006-01-02")
				}
			}
			cctx, cancel := context.WithTimeout(ctx, seasonsCallTimeout)
			resp, err := m.Call(cctx, id, Request{Method: "GET", Path: route, Query: query})
			cancel()
			if err == nil && resp.Status < 300 {
				if reply, perr := ParseSeasonsReply(resp.Body); perr == nil {
					e.reply, e.ok = reply, true
				}
			}
			if ctx.Err() != nil {
				continue // the caller went away; keep the old entry
			}
			m.seasons.mu.Lock()
			if m.seasons.entries == nil {
				m.seasons.entries = map[string]seasonsEntry{}
			}
			m.seasons.entries[id] = e
			m.seasons.mu.Unlock()
		}
		if e.ok {
			out[id] = e.reply
		}
	}
	return out
}

// ActiveSeason returns the occasion to show on surface for viewer (0 for a
// server-wide surface, which only shows occasions meant for everyone), or
// nil when none applies. A viewer's own SeasonPrefs hide the occasions of
// plugins that let viewers choose; the next one in line shows instead.
func (m *Manager) ActiveSeason(ctx context.Context, viewerID int64, surface string) *ActiveSeason {
	if m == nil || !m.HasSeasonPlugins(ctx) {
		return nil
	}
	now := time.Now()
	m.seasons.mu.Lock()
	if m.seasons.now != nil {
		now = m.seasons.now()
	}
	m.seasons.mu.Unlock()
	replies := m.seasonReplies(ctx)
	if len(replies) == 0 {
		return nil
	}
	var prefs SeasonPrefs
	if viewerID > 0 {
		prefs, _ = m.SeasonPrefs(ctx, viewerID)
	}
	return pickSeason(replies, viewerID, surface, now, prefs)
}

// pickSeason resolves the occasion for a viewer and surface at now.
func pickSeason(replies map[string]SeasonsReply, viewerID int64, surface string, now time.Time, prefs SeasonPrefs) *ActiveSeason {
	ids := make([]string, 0, len(replies))
	for id := range replies {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var best *SeasonOccasion
	bestPlugin := ""
	for _, id := range ids {
		reply := replies[id]
		if reply.Surfaces != nil && !slices.Contains(reply.Surfaces, surface) {
			continue
		}
		for i := range reply.Occasions {
			o := &reply.Occasions[i]
			if len(o.Viewers) > 0 && (viewerID == 0 || !slices.Contains(o.Viewers, viewerID)) {
				continue
			}
			if viewerID > 0 && reply.ViewerChoice && !o.Locked && prefs.hides(id, o.ID) {
				continue
			}
			if !o.When.Allows(now) {
				continue
			}
			if best == nil || o.Priority > best.Priority {
				best, bestPlugin = o, id
			}
		}
	}
	if best == nil {
		return nil
	}
	greeting := best.Greeting
	if best.Since > 0 && now.Year() > best.Since {
		years := now.Year() - best.Since
		greeting = strings.ReplaceAll(greeting, "{years}", strconv.Itoa(years))
		greeting = strings.ReplaceAll(greeting, "{ordinal}", ordinal(years))
	} else if strings.Contains(greeting, "{years}") || strings.Contains(greeting, "{ordinal}") {
		greeting = ""
	}
	key := fmt.Sprintf("%s:%s:%s:%x", bestPlugin, best.ID, now.Format("2006-01-02"), fnv32(best.CSS+best.Accent+greeting))
	return &ActiveSeason{
		PluginID: bestPlugin, ID: best.ID, Name: best.Name, Accent: best.Accent,
		CSS: best.CSS, Greeting: greeting, Key: key,
	}
}

func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

func fnv32(s string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// CalendarActive answers the calendar.active host call: whether a schedule
// (the same "when" pages and seasons use) allows the server's local now.
func CalendarActive(raw json.RawMessage, now time.Time) (bool, error) {
	if len(raw) > maxCalendarArgBytes {
		return false, fmt.Errorf("calendar.active: schedule is too large")
	}
	var args []json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || len(args) == 0 {
		return false, fmt.Errorf("calendar.active takes (when)")
	}
	var s core.Schedule
	if err := json.Unmarshal(args[0], &s); err != nil {
		return false, fmt.Errorf("calendar.active: %w", err)
	}
	if len(s.Dates) > maxCalendarItems || len(s.Holidays) > maxCalendarItems {
		return false, fmt.Errorf("calendar.active: too many schedule entries")
	}
	if err := s.Validate(); err != nil {
		return false, fmt.Errorf("calendar.active: %w", err)
	}
	return s.Allows(now), nil
}
