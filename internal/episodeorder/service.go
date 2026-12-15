// Package episodeorder provides TV presentation and independent release preferences. Canonical TMDB
// keys and season/episode identity never change, including during playback.
package episodeorder

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	store.Register("episodeorder", 1, `CREATE TABLE episodeorder_preferences(user_id INTEGER NOT NULL,show_key INTEGER NOT NULL,group_id TEXT NOT NULL,specials TEXT NOT NULL DEFAULT 'last',PRIMARY KEY(user_id,show_key)); CREATE TABLE episodeorder_groups(id TEXT PRIMARY KEY,body TEXT NOT NULL,updated_at INTEGER NOT NULL);`)
	store.Register("episodeorder", 2, `CREATE TABLE episodeorder_release_preferences(show_key INTEGER PRIMARY KEY,mode TEXT NOT NULL,group_id TEXT NOT NULL);`)
	store.Register("episodeorder", 3, `CREATE INDEX episodeorder_preferences_hidden ON episodeorder_preferences(user_id, show_key) WHERE specials='hidden';`)
}

type Source interface {
	EpisodeGroups(context.Context, int64) ([]tmdb.EpisodeGroupSummary, error)
	EpisodeGroup(context.Context, string) (*tmdb.EpisodeGroup, error)
}
type Preference struct {
	GroupID   string `json:"groupId"`
	Specials  string `json:"specials"` // first, last, hidden; included group specials retain their chosen position
	Inherited bool   `json:"inherited,omitempty"`
}
type cachedLayout struct {
	value   *layout
	expires time.Time
}
type Service struct {
	db          *sql.DB
	source      Source
	catalog     core.Catalog
	mu          sync.Mutex
	cache       map[string]cachedLayout
	groupsCache map[string]groupSnapshot
	generation  uint64 // changes whenever preferences or groups invalidate in-flight layouts

	invalMu sync.Mutex
	inval   *clusterbus.Invalidator // nil on a standalone server
}

// SetBus connects the cluster bus (nil disconnects): preference changes on
// any node and changed group bodies drop every node's cached episode layouts.
func (s *Service) SetBus(bus clusterbus.Bus) {
	iv := clusterbus.NewInvalidator(bus, "episodeorder", nil, func(context.Context, []string, bool) { s.invalidate() })
	s.invalMu.Lock()
	old := s.inval
	s.inval = iv
	s.invalMu.Unlock()
	old.Close()
}

// changed drops cached layouts here and on the other nodes.
func (s *Service) changed() {
	s.invalidate()
	s.invalMu.Lock()
	iv := s.inval
	s.invalMu.Unlock()
	iv.Notify("")
}

func New(db *sql.DB, source Source, catalog core.Catalog) *Service {
	return &Service{db: db, source: source, catalog: catalog, cache: map[string]cachedLayout{}}
}

func (s *Service) groupsConfigured() bool {
	if keyed, ok := s.source.(interface{ HasKey() bool }); ok {
		return keyed.HasKey()
	}
	return s.source != nil
}

func (s *Service) groups(ctx context.Context, key core.RatingKey) ([]tmdb.EpisodeGroupSummary, error) {
	if !s.groupsConfigured() {
		return nil, nil
	}
	title, err := s.catalog.Get(ctx, key)
	if errors.Is(err, core.ErrNotFound) || (err == nil && (title == nil || title.IDs.TMDB <= 0)) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	groups, err := s.source.EpisodeGroups(ctx, title.IDs.TMDB)
	if errors.Is(err, tmdb.ErrNoKey) {
		return nil, nil
	}
	return groups, err
}

func (s *Service) userPreferences(ctx context.Context, user int64) (map[core.RatingKey]Preference, error) {
	s.mu.Lock()
	gen := s.generation
	s.mu.Unlock()
	key := fmt.Sprintf("episodeorder:prefs:%p:%d:%d", s, gen, user)
	return reqmemo.Do(ctx, key, func() (map[core.RatingKey]Preference, error) {
		rows, err := s.db.QueryContext(ctx, `SELECT user_id,show_key,group_id,specials FROM episodeorder_preferences WHERE user_id IN (0,?) ORDER BY user_id ASC`, user)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[core.RatingKey]Preference{}
		for rows.Next() {
			var uid, show int64
			var p Preference
			if err := rows.Scan(&uid, &show, &p.GroupID, &p.Specials); err != nil {
				return nil, err
			}
			p.Inherited = user != 0 && uid == 0
			out[core.RatingKey(show)] = p
		}
		return out, rows.Err()
	})
}

func (s *Service) Preference(ctx context.Context, user int64, show core.RatingKey) (Preference, error) {
	p := Preference{Specials: "last"}
	// A list or detail page asks for many series' preferences; one indexed read
	// per request answers Preference and Grouped for every series.
	if reqmemo.Active(ctx) {
		prefs, err := s.userPreferences(ctx, user)
		if err != nil {
			return p, err
		}
		if got, ok := prefs[show]; ok {
			return got, nil
		}
		return p, nil
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id,group_id,specials FROM episodeorder_preferences WHERE show_key=? AND user_id IN (0,?) ORDER BY user_id DESC LIMIT 1`, int64(show), user).Scan(&id, &p.GroupID, &p.Specials)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	p.Inherited = user != 0 && id == 0
	return p, err
}

// Customized reports that the viewer's preferences, or the owner's
// defaults, change some series' episode set: an episode group, or hidden
// specials. Showing specials first or last only reorders them.
func (s *Service) Customized(ctx context.Context, u *core.User) (bool, error) {
	if !s.groupsConfigured() {
		return false, nil
	}
	uid := userID(u)
	if reqmemo.Active(ctx) {
		s.mu.Lock()
		gen := s.generation
		s.mu.Unlock()
		return reqmemo.Do(ctx, fmt.Sprintf("episodeorder:custom:%p:%d:%d", s, gen, uid), func() (bool, error) {
			var custom bool
			err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM episodeorder_preferences WHERE user_id IN (0,?) AND (group_id<>'' OR specials='hidden'))`, uid).Scan(&custom)
			return custom, err
		})
	}
	var custom bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM episodeorder_preferences WHERE user_id IN (0,?) AND (group_id<>'' OR specials='hidden'))`, uid).Scan(&custom)
	return custom, err
}

// HiddenSpecials returns the stored episodes removed by the effective specials
// preference. The preference rows drive the query, so an alternate layout on
// one show never forces a traversal of unrelated shows or episodes.
func (s *Service) HiddenSpecials(ctx context.Context, u *core.User) ([]core.RatingKey, error) {
	if !s.groupsConfigured() {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e.key, e.show_key
 FROM episodeorder_preferences p
 CROSS JOIN catalog_titles e
 LEFT JOIN catalog_episode_order o ON o.show_key=p.show_key
 WHERE p.user_id IN (0,?) AND p.specials='hidden'
 AND p.show_key<? AND e.key<?
 AND e.show_key=p.show_key AND e.type='episode' AND e.season=0
 AND (o.show_key IS NULL OR (o.provider='tmdb' AND o.order_kind='aired'))
 AND (p.user_id<>0 OR NOT EXISTS (
   SELECT 1 FROM episodeorder_preferences own WHERE own.user_id=? AND own.show_key=p.show_key AND own.user_id<>0
 ))`, userID(u), int64(core.ShowKey(0))+core.AllocatedTitleBase, core.AllocatedEpisodeBase, userID(u))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type special struct{ key, show core.RatingKey }
	var candidates []special
	for rows.Next() {
		var item special
		if err := rows.Scan(&item.key, &item.show); err != nil {
			return nil, err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	allowed := map[core.RatingKey]bool{}
	var keys []core.RatingKey
	for _, item := range candidates {
		hide, known := allowed[item.show]
		if !known {
			title, err := s.overlayShow(ctx, item.show)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return nil, err
			}
			hide = title != nil && allowsViewerOrder(*title)
			allowed[item.show] = hide
		}
		if hide {
			keys = append(keys, item.key)
		}
	}
	return keys, nil
}

// Grouped reports which of the shows present an alternate episode group to
// the viewer: their own preference, else the owner's default. A show without
// one keeps the canonical season tree, so a list can render it from the
// catalogue without loading its layout title by title.
func (s *Service) Grouped(ctx context.Context, u *core.User, shows []core.RatingKey) (map[core.RatingKey]bool, error) {
	grouped := map[core.RatingKey]bool{}
	if len(shows) == 0 || !s.groupsConfigured() {
		return grouped, nil
	}
	if reqmemo.Active(ctx) {
		prefs, err := s.userPreferences(ctx, userID(u))
		if err != nil {
			return nil, err
		}
		for _, k := range shows {
			sk := showKey(k)
			if prefs[sk].GroupID != "" {
				grouped[sk] = true
			}
		}
		return s.effectiveViewerGroups(ctx, grouped)
	}
	for len(shows) > 0 {
		n := min(len(shows), 500)
		args := []any{userID(u)}
		for _, k := range shows[:n] {
			args = append(args, int64(showKey(k)))
		}
		shows = shows[n:]
		// Ascending, so the viewer's own row replaces the owner's default.
		rows, e := s.db.QueryContext(ctx, `SELECT show_key,group_id FROM episodeorder_preferences WHERE user_id IN (0,?) AND show_key IN (?`+strings.Repeat(",?", n-1)+`) ORDER BY user_id ASC`, args...)
		if e != nil {
			return nil, e
		}
		for rows.Next() {
			var show int64
			var group string
			if e = rows.Scan(&show, &group); e != nil {
				rows.Close()
				return nil, e
			}
			grouped[core.RatingKey(show)] = group != ""
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return nil, e
		}
	}
	for k, ok := range grouped {
		if !ok {
			delete(grouped, k)
		}
	}
	return s.effectiveViewerGroups(ctx, grouped)
}

func (s *Service) effectiveViewerGroups(ctx context.Context, grouped map[core.RatingKey]bool) (map[core.RatingKey]bool, error) {
	if len(grouped) == 0 {
		return grouped, nil
	}
	cached, ok := s.catalog.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	})
	if !ok {
		return grouped, nil
	}
	keys := make([]core.RatingKey, 0, len(grouped))
	for key := range grouped {
		keys = append(keys, key)
	}
	shows, err := cached.CachedGetMany(ctx, keys)
	if err != nil {
		return nil, err
	}
	for key, title := range shows {
		if !allowsViewerOrder(title) {
			delete(grouped, key)
		}
	}
	return grouped, nil
}
func (s *Service) Save(ctx context.Context, user int64, show core.RatingKey, p Preference) error {
	if user < 0 || show.Kind() != core.KindShow {
		return fmt.Errorf("invalid viewer or show")
	}
	if p.Specials != "first" && p.Specials != "last" && p.Specials != "hidden" {
		return fmt.Errorf("specials must be first, last, or hidden")
	}
	if p.GroupID != "" {
		groups, e := s.groups(ctx, show)
		if e != nil {
			return e
		}
		valid := false
		for _, g := range groups {
			if g.ID == p.GroupID {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("episode group does not belong to show")
		}
		if _, e = s.group(ctx, p.GroupID, false); e != nil {
			return e
		}
	}
	defer s.changed()
	_, e := s.db.ExecContext(ctx, `INSERT INTO episodeorder_preferences(user_id,show_key,group_id,specials) VALUES(?,?,?,?) ON CONFLICT(user_id,show_key) DO UPDATE SET group_id=excluded.group_id,specials=excluded.specials`, user, int64(show), p.GroupID, p.Specials)
	return e
}
func (s *Service) Reset(ctx context.Context, user int64, show core.RatingKey) error {
	defer s.changed()
	_, e := s.db.ExecContext(ctx, `DELETE FROM episodeorder_preferences WHERE user_id=? AND show_key=?`, user, int64(show))
	return e
}

// MetadataGroup reads the shared group cache after verifying show ownership.
func (s *Service) MetadataGroup(ctx context.Context, id int64, groupID string) (*tmdb.EpisodeGroup, error) {
	g, err := s.metadataGroup(ctx, id, groupID)
	if err != nil {
		return nil, err
	}
	var raw tmdb.EpisodeGroup
	if err := json.Unmarshal([]byte(g.body), &raw); err != nil {
		return nil, err
	}
	return &raw, nil
}

func (s *Service) MetadataGroupMapping(ctx context.Context, id int64, groupID string) (*tmdb.GroupMapping, error) {
	g, err := s.metadataGroup(ctx, id, groupID)
	return g.mapping, err
}

func (s *Service) metadataGroup(ctx context.Context, id int64, groupID string) (groupSnapshot, error) {
	if s.source == nil || id <= 0 {
		return groupSnapshot{}, core.ErrUnsupported
	}
	groups, err := s.source.EpisodeGroups(ctx, id)
	if err != nil {
		return groupSnapshot{}, err
	}
	for _, group := range groups {
		if group.ID == groupID {
			return s.group(ctx, groupID, false)
		}
	}
	return groupSnapshot{}, core.ErrNotFound
}

type groupSnapshot struct {
	body    string
	mapping *tmdb.GroupMapping
}

// group reads the database before using the parsed cache, so a node always
// validates the body currently committed by any writer.
func (s *Service) group(ctx context.Context, id string, cachedOnly bool) (groupSnapshot, error) {
	var body string
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT body,updated_at FROM episodeorder_groups WHERE id=?`, id).Scan(&body, &at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return groupSnapshot{}, err
	}
	cached := s.decodeGroup(id, body)
	force := core.MetadataRefreshRequested(ctx)
	if cachedOnly || (cached.mapping != nil && !force && time.Since(time.Unix(at, 0)) < 24*time.Hour) {
		return cached, nil
	}
	raw, err := s.source.EpisodeGroup(ctx, id)
	if err != nil {
		if cached.mapping != nil {
			return cached, nil
		}
		return groupSnapshot{}, err
	}
	mapping, err := tmdb.NormalizeEpisodeGroup(raw)
	if err != nil {
		if cached.mapping != nil && !force {
			return cached, nil
		}
		return groupSnapshot{}, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return groupSnapshot{}, err
	}
	next := groupSnapshot{body: string(encoded), mapping: mapping}
	now := time.Now().Unix()
	// A concurrent writer may have replaced the body while we were fetching.
	// Keep its result rather than overwrite it with an older response.
	result, err := s.db.ExecContext(ctx, `INSERT INTO episodeorder_groups(id,body,updated_at) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET body=excluded.body,updated_at=excluded.updated_at WHERE episodeorder_groups.body=? AND episodeorder_groups.body<>excluded.body`, id, next.body, now, body)
	if err != nil {
		return groupSnapshot{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return groupSnapshot{}, err
	}
	if changed > 0 {
		s.changed()
	} else {
		err := s.db.QueryRowContext(ctx, `SELECT body FROM episodeorder_groups WHERE id=?`, id).Scan(&body)
		if err != nil {
			return groupSnapshot{}, err
		}
		if body != next.body {
			winner := s.decodeGroup(id, body)
			if winner.mapping == nil {
				return groupSnapshot{}, fmt.Errorf("invalid episode order")
			}
			return winner, nil
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE episodeorder_groups SET updated_at=? WHERE id=? AND body=?`, now, id, next.body); err != nil {
			return groupSnapshot{}, err
		}
	}
	s.rememberGroup(id, next)
	return next, nil
}

func (s *Service) decodeGroup(id, body string) groupSnapshot {
	if body == "" {
		return groupSnapshot{}
	}
	s.mu.Lock()
	cached := s.groupsCache[id]
	s.mu.Unlock()
	if cached.body == body {
		return cached
	}
	var raw tmdb.EpisodeGroup
	var mapping *tmdb.GroupMapping
	if json.Unmarshal([]byte(body), &raw) == nil {
		mapping, _ = tmdb.NormalizeEpisodeGroup(&raw)
	}
	g := groupSnapshot{body: body, mapping: mapping}
	s.rememberGroup(id, g)
	return g
}

func (s *Service) rememberGroup(id string, g groupSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groupsCache == nil || len(s.groupsCache) >= 64 {
		s.groupsCache = make(map[string]groupSnapshot)
	}
	s.groupsCache[id] = g
}

// Presentation seasons use a reserved range; no synthetic episode key is ever
// created. Unlisted canonical episodes remain in an explicit Other episodes row.
const virtualBase = 9000
const remainder = 9999

type position struct {
	season, episode int
	name            string
}
type layout struct {
	positions  map[core.RatingKey]position
	seasons    []core.Title
	preference Preference
}

func userID(u *core.User) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}
func showKey(k core.RatingKey) core.RatingKey {
	switch k.Kind() {
	case core.KindShow:
		return k
	case core.KindSeason:
		return k.Parent()
	case core.KindEpisode:
		return k.Parent().Parent()
	}
	return 0
}

func allowsViewerOrder(t core.Title) bool {
	return !t.Key.Allocated() && (t.EpisodeOrder.Source == "" ||
		t.EpisodeOrder.Source == core.MetadataTMDB && t.EpisodeOrder.Kind == core.OrderAired)
}

func (s *Service) overlayShow(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return reqmemo.Do(ctx, fmt.Sprintf("episodeorder:overlay-show:%p:%d", s, key), func() (*core.Title, error) {
		if local, ok := s.catalog.(interface {
			CachedGet(context.Context, core.RatingKey) (*core.Title, error)
		}); ok {
			return local.CachedGet(ctx, key)
		}
		return s.catalog.Get(ctx, key)
	})
}
func (s *Service) layout(ctx context.Context, u *core.User, k core.RatingKey) (*layout, error) {
	l, _, err := s.layoutWithPref(ctx, u, k, nil)
	return l, err
}
func (s *Service) layoutWithPref(ctx context.Context, u *core.User, k core.RatingKey, loadEpisodes func() ([]core.Title, error)) (*layout, Preference, error) {
	if k.Allocated() || !s.groupsConfigured() {
		return nil, Preference{Specials: "last"}, nil
	}
	show := showKey(k)
	if show == 0 || show.Allocated() {
		return nil, Preference{}, nil
	}
	cacheKey := fmt.Sprintf("%d:%d", userID(u), show)
	s.mu.Lock()
	cached, ok := s.cache[cacheKey]
	generation := s.generation
	s.mu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		st, err := s.overlayShow(ctx, show)
		if err != nil || st == nil || !allowsViewerOrder(*st) {
			return nil, Preference{}, err
		}
		return cached.value, cached.value.preference, nil
	}
	p, e := s.Preference(ctx, userID(u), show)
	if e != nil {
		return nil, p, e
	}
	if p.GroupID == "" {
		return nil, p, nil
	}
	st, e := s.overlayShow(ctx, show)
	if e != nil || st == nil || !allowsViewerOrder(*st) {
		return nil, Preference{}, e
	}
	g, e := s.group(ctx, p.GroupID, false)
	if errors.Is(e, tmdb.ErrNoKey) {
		return nil, p, nil
	}
	if e != nil {
		return nil, p, e
	}
	if loadEpisodes == nil {
		loadEpisodes = s.episodeLoader(ctx, show)
	}
	eps, e := loadEpisodes()
	if e != nil {
		return nil, p, e
	}
	out := &layout{positions: map[core.RatingKey]position{}, preference: p}
	byKey := map[core.RatingKey]core.Title{}
	byID := map[int64]core.Title{}
	for _, ep := range eps {
		byKey[ep.Key] = ep
		if ep.IDs.TMDB > 0 {
			byID[ep.IDs.TMDB] = ep
		}
	}
	addSeason := func(n int, name string, kids []core.Title) {
		if len(kids) == 0 {
			return
		}
		now := time.Now()
		var added time.Time
		for _, ep := range kids {
			if !ep.Released.After(now) && ep.Released.After(added) {
				added = ep.Released
			}
		}
		if added.IsZero() {
			added = st.DateAdded(now)
		}
		out.seasons = append(out.seasons, core.Title{Key: core.SeasonKey(show.TMDB(), n), Type: core.TypeSeason, ParentKey: show, ShowKey: show, ShowIDs: st.IDs, ShowTitle: st.Title, Title: name, SeasonTitle: name, Season: n, ChildCount: len(kids), LeafCount: len(kids), PosterPath: st.PosterPath, BackdropPath: st.BackdropPath, ContentRating: st.ContentRating, AddedAt: added})
	}
	season := virtualBase
	for group := range g.mapping.Seasons() {
		var kids []core.Title
		for ep := range group.Episodes() {
			t, ok := byID[ep.ID]
			if !ok {
				key := core.EpisodeKey(show.TMDB(), ep.Aired.Season, ep.Aired.Episode)
				t, ok = byKey[key]
				if !ok || (ep.ID > 0 && t.IDs.TMDB > 0 && ep.ID != t.IDs.TMDB) {
					continue
				}
			}
			if _, seen := out.positions[t.Key]; seen || (t.Season == 0 && p.Specials == "hidden") {
				continue
			}
			kids = append(kids, t)
			out.positions[t.Key] = position{season, len(kids), group.Name}
		}
		addSeason(season, group.Name, kids)
		season++
	}
	var specials, other []core.Title
	for _, ep := range eps {
		if _, seen := out.positions[ep.Key]; seen {
			continue
		}
		if ep.Season == 0 {
			if p.Specials != "hidden" {
				specials = append(specials, ep)
			}
		} else {
			other = append(other, ep)
		}
	}
	for i, ep := range other {
		out.positions[ep.Key] = position{remainder, i + 1, "Other episodes"}
	}
	addSeason(remainder, "Other episodes", other)
	for _, ep := range specials {
		out.positions[ep.Key] = position{0, ep.Episode, "Specials"}
	}
	if len(specials) > 0 {
		addSeason(0, "Specials", specials)
		if p.Specials == "first" {
			last := out.seasons[len(out.seasons)-1]
			out.seasons = append([]core.Title{last}, out.seasons[:len(out.seasons)-1]...)
		}
	}
	s.mu.Lock()
	if s.generation == generation {
		if len(s.cache) > 64 {
			s.cache = map[string]cachedLayout{}
		}
		s.cache[cacheKey] = cachedLayout{out, time.Now().Add(time.Minute)}
	}
	s.mu.Unlock()
	return out, p, nil
}
func (s *Service) invalidate() {
	s.mu.Lock()
	s.generation++
	s.cache = map[string]cachedLayout{}
	s.mu.Unlock()
}
func (s *Service) Get(ctx context.Context, u *core.User, k core.RatingKey) (*core.Title, error) {
	if k.Kind() == core.KindSeason && k.Season() >= virtualBase {
		l, e := s.layout(ctx, u, k)
		if e != nil {
			return nil, e
		}
		if l != nil {
			for _, t := range l.seasons {
				if t.Key == k {
					return &t, nil
				}
			}
		}
		return nil, core.ErrNotFound
	}
	return s.catalog.Get(ctx, k)
}

// CachedVirtualSeason returns only an already-computed, unexpired layout for
// this viewer. It never refreshes preferences, the catalogue, or TMDB.
func (s *Service) CachedVirtualSeason(ctx context.Context, u *core.User, k core.RatingKey) (*core.Title, error) {
	if u == nil || u.ID <= 0 || k.Kind() != core.KindSeason || k.Season() < virtualBase || !s.groupsConfigured() {
		return nil, core.ErrNotFound
	}
	if local, ok := s.catalog.(interface {
		CachedGet(context.Context, core.RatingKey) (*core.Title, error)
	}); ok {
		st, err := local.CachedGet(ctx, showKey(k))
		if err != nil || st == nil || !allowsViewerOrder(*st) {
			return nil, core.ErrNotFound
		}
	}
	cacheKey := fmt.Sprintf("%d:%d", u.ID, showKey(k))
	s.mu.Lock()
	defer s.mu.Unlock()
	cached, ok := s.cache[cacheKey]
	if !ok || cached.value == nil || !time.Now().Before(cached.expires) {
		return nil, core.ErrNotFound
	}
	for _, season := range cached.value.seasons {
		if season.Key == k {
			return &season, nil
		}
	}
	return nil, core.ErrNotFound
}

// The cold layout and its caller can share one read. A warm layout only
// supplies coordinates and season summaries, never cached episode titles.
func (s *Service) episodeLoader(ctx context.Context, show core.RatingKey) func() ([]core.Title, error) {
	return sync.OnceValues(func() ([]core.Title, error) {
		return s.catalog.Grandchildren(ctx, show)
	})
}

func (s *Service) Children(ctx context.Context, u *core.User, k core.RatingKey) ([]core.Title, error) {
	if k.Kind() != core.KindShow && k.Kind() != core.KindSeason {
		return s.catalog.Children(ctx, k)
	}
	load := s.episodeLoader(ctx, showKey(k))
	l, pref, err := s.layoutWithPref(ctx, u, k, load)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return s.canonicalChildren(ctx, k, pref)
	}
	if k.Kind() == core.KindShow {
		return slices.Clone(l.seasons), nil
	}
	items, err := load()
	if err != nil {
		return nil, err
	}
	var children []core.Title
	for _, ep := range items {
		if pos, ok := l.positions[ep.Key]; ok && pos.season == k.Season() {
			children = append(children, ep)
		}
	}
	return orderTitles(pref, children, l.positions), nil
}

func (s *Service) canonicalChildren(ctx context.Context, k core.RatingKey, p Preference) ([]core.Title, error) {
	items, err := s.catalog.Children(ctx, k)
	if err != nil {
		return nil, err
	}
	if k.Allocated() || (len(items) > 0 && !allowsViewerOrder(items[0])) {
		return items, nil
	}
	if k.Kind() == core.KindSeason && k.Season() == 0 && p.Specials == "hidden" {
		return nil, nil
	}
	if k.Kind() == core.KindShow {
		return orderTitles(p, items, nil), nil
	}
	return items, nil
}

func (s *Service) Grandchildren(ctx context.Context, u *core.User, k core.RatingKey) ([]core.Title, error) {
	load := s.episodeLoader(ctx, showKey(k))
	l, pref, err := s.layoutWithPref(ctx, u, k, load)
	if err != nil {
		return nil, err
	}
	if l == nil && k.Kind() != core.KindShow {
		load = s.episodeLoader(ctx, k)
	}
	items, err := load()
	if err != nil {
		return nil, err
	}
	return orderTitles(pref, items, l.episodePositions()), nil
}

// OrderStoredGrandchildren presents only the canonical episodes supplied by the caller.
func (s *Service) OrderStoredGrandchildren(ctx context.Context, u *core.User, k core.RatingKey, items []core.Title) ([]core.Title, error) {
	l, pref, err := s.layoutWithPref(ctx, u, k, nil)
	if err != nil {
		return nil, err
	}
	return orderTitles(pref, items, l.episodePositions()), nil
}

func (l *layout) episodePositions() map[core.RatingKey]position {
	if l == nil {
		return nil
	}
	return l.positions
}

// orderTitles preserves the source order for tied or unpositioned titles.
// Grouped specials retain their group placement unless hidden.
func orderTitles(p Preference, items []core.Title, positions map[core.RatingKey]position) []core.Title {
	out := slices.Clone(items)
	if len(items) == 0 || !allowsViewerOrder(items[0]) {
		return out
	}
	if p.Specials == "hidden" {
		out = slices.DeleteFunc(out, func(t core.Title) bool { return t.Season == 0 })
	}
	rank := func(t core.Title) (int, int) {
		if pos, ok := positions[t.Key]; ok && pos.season != 0 {
			return pos.season, pos.episode
		}
		if t.Season == 0 {
			if p.Specials == "first" {
				return -1, 0
			}
			return remainder + 1, 0
		}
		return remainder, 0
	}
	slices.SortStableFunc(out, func(a, b core.Title) int {
		aSeason, aEpisode := rank(a)
		bSeason, bEpisode := rank(b)
		if aSeason != bSeason {
			return cmp.Compare(aSeason, bSeason)
		}
		return cmp.Compare(aEpisode, bEpisode)
	})
	return out
}

// Position returns only presentation fields, leaving the catalogue title intact.
func (s *Service) Position(ctx context.Context, u *core.User, k core.RatingKey) (season, episode int, name string, ok bool) {
	if k.Kind() != core.KindEpisode {
		return
	}
	l, e := s.layout(ctx, u, k)
	if e != nil || l == nil {
		return
	}
	p, ok := l.positions[k]
	return p.season, p.episode, p.name, ok
}

// SearchNumbering reads only the independent owner release group.
func (s *Service) SearchNumbering(ctx context.Context, show core.RatingKey, season, episode int, cachedOnly bool) (int, int, error) {
	if show.Allocated() || !s.groupsConfigured() {
		return 0, 0, nil
	}
	p, err := s.ReleasePreference(ctx, show)
	if err != nil || p.Mode != "group" {
		return 0, 0, err
	}
	g, err := s.group(ctx, p.GroupID, cachedOnly)
	if err != nil || g.mapping == nil {
		return 0, 0, err
	}
	ep, ok := g.mapping.ByAired(core.EpisodeNumber{Season: season, Episode: episode})
	if !ok {
		return 0, 0, nil
	}
	return ep.Number.Season, ep.Number.Episode, nil
}

// Generation changes when episode layouts are invalidated.
func (s *Service) Generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}
