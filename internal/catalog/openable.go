package catalog

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SetPlaybackPins installs the owner pin lookup used by release visibility.
func (c *Catalog) SetPlaybackPins(pins func(core.RatingKey) bool) {
	c.playbackPins.Store(&pins)
	c.InvalidatePlaybackPinVisibility()
}

// InvalidatePlaybackPinVisibility refreshes cached browse pages and totals.
func (c *Catalog) InvalidatePlaybackPinVisibility() {
	c.pinGen.Add(1)
	c.writeGen.Add(1)
}

func (c *Catalog) PlaybackPinGeneration() uint64 { return c.pinGen.Load() }

func (c *Catalog) HasPlaybackPin(key core.RatingKey) bool {
	pins := c.playbackPins.Load()
	return pins != nil && (*pins)(key)
}

// pinVisibility is the small set of pinned titles, with the shows and
// seasons that hold a pinned episode. Owners pin a handful of titles, so
// browse predicates name them directly instead of joining resolver_pins for
// every row, which scanned the catalogue once per show.
type pinVisibility struct {
	gen     uint64
	at      time.Time
	keys    []int64
	shows   []int64
	seasons [][2]int64
}

func (c *Catalog) pinSnapshot(ctx context.Context) *pinVisibility {
	gen := c.pinGen.Load()
	// The age bound covers pins changed on another cluster node.
	if p := c.pinVisibility.Load(); p != nil && p.gen == gen && time.Since(p.at) < 30*time.Second {
		return p
	}
	c.pinLoad.Lock()
	defer c.pinLoad.Unlock()
	gen = c.pinGen.Load()
	if p := c.pinVisibility.Load(); p != nil && p.gen == gen && time.Since(p.at) < 30*time.Second {
		return p
	}
	rows, err := c.db.QueryContext(ctx, `SELECT rp.rating_key, COALESCE(ct.type,''), COALESCE(ct.show_key,0), COALESCE(ct.season,0), COALESCE(ct.adult,0)
		FROM resolver_pins rp LEFT JOIN catalog_titles ct ON ct.key=rp.rating_key`)
	if err != nil {
		return &pinVisibility{gen: gen}
	}
	defer rows.Close()
	p := &pinVisibility{gen: gen, at: time.Now()}
	shows, seasons := map[int64]bool{}, map[[2]int64]bool{}
	for rows.Next() {
		var key, show, season int64
		var typ string
		var adult bool
		if rows.Scan(&key, &typ, &show, &season, &adult) != nil {
			continue
		}
		p.keys = append(p.keys, key)
		if typ == string(core.TypeEpisode) && !adult && show != 0 {
			if !shows[show] {
				shows[show] = true
				p.shows = append(p.shows, show)
			}
			if pair := [2]int64{show, season}; !seasons[pair] {
				seasons[pair] = true
				p.seasons = append(p.seasons, pair)
			}
		}
	}
	if rows.Err() == nil && c.pinGen.Load() == gen {
		c.pinVisibility.Store(p)
	}
	return p
}

// orPlaybackPin wraps a release-only predicate. Access and library rules
// must remain outside it.
func (c *Catalog) orPlaybackPin(ctx context.Context, alias, predicate string) string {
	if c.playbackPins.Load() == nil {
		return predicate
	}
	p := c.pinSnapshot(ctx)
	if len(p.keys) == 0 {
		return predicate
	}
	parts := []string{predicate, alias + ".key IN (" + joinInts(p.keys) + ")"}
	if len(p.shows) > 0 {
		parts = append(parts, "("+alias+".type='show' AND "+alias+".key IN ("+joinInts(p.shows)+"))")
	}
	if len(p.seasons) > 0 {
		pairs := make([]string, len(p.seasons))
		for i, s := range p.seasons {
			pairs[i] = "(" + alias + ".show_key=" + strconv.FormatInt(s[0], 10) + " AND " + alias + ".season=" + strconv.FormatInt(s[1], 10) + ")"
		}
		parts = append(parts, "("+alias+".type='season' AND ("+strings.Join(pairs, " OR ")+"))")
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

func joinInts(values []int64) string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strconv.FormatInt(v, 10)
	}
	return strings.Join(out, ",")
}

// hasPinnedChild keeps a pinned episode reachable through its show and season.
func (c *Catalog) hasPinnedChild(ctx context.Context, t *core.Title) bool {
	if c.playbackPins.Load() == nil || t.Adult {
		return false
	}
	query := `SELECT EXISTS (SELECT 1 FROM catalog_titles ep JOIN resolver_pins rp ON rp.rating_key=ep.key WHERE ep.type='episode' AND ep.adult=0 AND ep.show_key=?`
	args := []any{int64(t.Key)}
	switch t.Type {
	case core.TypeSeason:
		query += " AND ep.season=?"
		args = []any{int64(t.ShowKey), t.Season}
	case core.TypeShow:
	default:
		return false
	}
	var found bool
	return c.db.QueryRowContext(ctx, query+")", args...).Scan(&found) == nil && found
}

// TitleOpenable is the admission predicate over loaded catalogue facts.
func (c *Catalog) TitleOpenable(t *core.Title) bool {
	if t == nil {
		return false
	}
	// Virtual episode-order containers are owned by the episode-order adapter.
	if t.Type != core.TypeMovie && t.Type != core.TypeShow {
		return !t.Adult && (!t.IsFutureRelease(c.now()) || c.HasPlaybackPin(t.Key))
	}
	return c.visibleTitle(t) && (!t.IsFutureRelease(c.now()) || c.HasPlaybackPin(t.Key))
}
