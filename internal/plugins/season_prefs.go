package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("season_prefs", 1, `
CREATE TABLE season_viewer_prefs (
	user_id INTEGER PRIMARY KEY,
	all_off INTEGER NOT NULL DEFAULT 0,
	off TEXT NOT NULL DEFAULT '[]',
	updated_at INTEGER NOT NULL
);
`)
	// A theme choice is a viewer's own taste; a merge keeps the account the
	// viewer is merged into as it was.
	store.RegisterViewerTable("season_prefs", "season_viewer_prefs", "user_id", store.ViewerMergeDrop)
}

// maxSeasonPrefsOff bounds how many occasions one viewer may switch off.
const maxSeasonPrefsOff = 500

// SeasonPrefs is what a viewer switched off for themselves. Off holds
// SeasonChoiceKey values. Only plugins whose reply sets viewerChoice honour
// it; the others keep the server's choice.
type SeasonPrefs struct {
	AllOff bool     `json:"allOff"`
	Off    []string `json:"off"`
}

// SeasonChoice is one occasion a viewer may switch off.
type SeasonChoice struct {
	Key      string `json:"key"`
	PluginID string `json:"pluginId"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Accent   string `json:"accent,omitempty"`
	// Active is true while the occasion's dates allow today.
	Active bool `json:"active"`
	// Locked occasions stay on; the viewer sees them but cannot switch them off.
	Locked bool `json:"locked,omitempty"`
}

// SeasonChoiceKey names one plugin's occasion in SeasonPrefs.Off.
func SeasonChoiceKey(pluginID, occasionID string) string { return pluginID + "/" + occasionID }

func (p SeasonPrefs) hides(pluginID, occasionID string) bool {
	return p.AllOff || slices.Contains(p.Off, SeasonChoiceKey(pluginID, occasionID))
}

// normalizeSeasonPrefs drops blank, malformed and repeated keys.
func normalizeSeasonPrefs(p SeasonPrefs) SeasonPrefs {
	out := SeasonPrefs{AllOff: p.AllOff, Off: []string{}}
	for _, k := range p.Off {
		k = strings.TrimSpace(k)
		plugin, occ, ok := strings.Cut(k, "/")
		if !ok || plugin == "" || len(k) > 200 || !seasonIDRe.MatchString(occ) || slices.Contains(out.Off, k) {
			continue
		}
		if len(out.Off) == maxSeasonPrefsOff {
			break
		}
		out.Off = append(out.Off, k)
	}
	slices.Sort(out.Off)
	return out
}

// SeasonPrefs returns what viewerID switched off (nothing by default).
func (m *Manager) SeasonPrefs(ctx context.Context, viewerID int64) (SeasonPrefs, error) {
	prefs := SeasonPrefs{Off: []string{}}
	if m == nil || m.store == nil || m.store.db == nil || viewerID <= 0 {
		return prefs, nil
	}
	var allOff int
	var off string
	err := m.store.db.QueryRowContext(ctx, `SELECT all_off, off FROM season_viewer_prefs WHERE user_id = ?`, viewerID).Scan(&allOff, &off)
	if errors.Is(err, sql.ErrNoRows) {
		return prefs, nil
	}
	if err != nil {
		return prefs, err
	}
	prefs.AllOff = allOff != 0
	_ = json.Unmarshal([]byte(off), &prefs.Off)
	return normalizeSeasonPrefs(prefs), nil
}

// SetSeasonPrefs stores what viewerID switched off and returns it as kept.
func (m *Manager) SetSeasonPrefs(ctx context.Context, viewerID int64, prefs SeasonPrefs) (SeasonPrefs, error) {
	prefs = normalizeSeasonPrefs(prefs)
	if m == nil || m.store == nil || m.store.db == nil || viewerID <= 0 {
		return prefs, errors.New("seasons: no viewer")
	}
	off, _ := json.Marshal(prefs.Off)
	allOff := 0
	if prefs.AllOff {
		allOff = 1
	}
	_, err := m.store.db.ExecContext(ctx, `INSERT INTO season_viewer_prefs(user_id, all_off, off, updated_at) VALUES(?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET all_off=excluded.all_off, off=excluded.off, updated_at=excluded.updated_at`,
		viewerID, allOff, string(off), time.Now().Unix())
	return prefs, err
}

// SeasonChoices lists the occasions viewerID may switch off: those of every
// plugin that lets viewers choose and that can reach this viewer on the
// portal or the console.
func (m *Manager) SeasonChoices(ctx context.Context, viewerID int64) []SeasonChoice {
	out := []SeasonChoice{}
	if m == nil || !m.HasSeasonPlugins(ctx) {
		return out
	}
	now := time.Now()
	m.seasons.mu.Lock()
	if m.seasons.now != nil {
		now = m.seasons.now()
	}
	m.seasons.mu.Unlock()
	return seasonChoices(m.seasonReplies(ctx), viewerID, now)
}

func seasonChoices(replies map[string]SeasonsReply, viewerID int64, now time.Time) []SeasonChoice {
	ids := make([]string, 0, len(replies))
	for id := range replies {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := []SeasonChoice{}
	for _, id := range ids {
		reply := replies[id]
		if !reply.ViewerChoice {
			continue
		}
		if reply.Surfaces != nil && !slices.Contains(reply.Surfaces, SeasonSurfacePortal) && !slices.Contains(reply.Surfaces, SeasonSurfaceConsole) {
			continue
		}
		for _, o := range reply.Occasions {
			if len(o.Viewers) > 0 && !slices.Contains(o.Viewers, viewerID) {
				continue
			}
			out = append(out, SeasonChoice{
				Key: SeasonChoiceKey(id, o.ID), PluginID: id, ID: o.ID, Name: o.Name,
				Accent: o.Accent, Active: o.When.Allows(now), Locked: o.Locked,
			})
		}
	}
	return out
}
