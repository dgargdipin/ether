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
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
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
	local   bool
}
type Service struct {
	db          *sql.DB
	source      Source
	catalog     core.Catalog
	mu          sync.Mutex
	cache       map[string]cachedLayout
	groupsCache map[string]groupSnapshot
	groupWrites *store.Outbox[string, groupWrite]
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

func (s *Service) preferenceMemoPrefix(user int64) string {
	s.mu.Lock()
	gen := s.generation
	s.mu.Unlock()
	return fmt.Sprintf("episodeorder:prefs:%p:%d:%d:", s, gen, user)
}

func (s *Service) Preference(ctx context.Context, user int64, show core.RatingKey) (Preference, error) {
	return reqmemo.Do(ctx, s.preferenceMemoPrefix(user)+show.String(), func() (Preference, error) {
		p := Preference{Specials: "last"}
		var id int64
		err := store.ScanRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT user_id,group_id,specials FROM episodeorder_preferences WHERE show_key=? AND user_id IN (0,?) ORDER BY user_id DESC LIMIT 1`, []any{int64(show), user}, &id, &p.GroupID, &p.Specials)
		if errors.Is(err, sql.ErrNoRows) {
			return p, nil
		}
		p.Inherited = user != 0 && id == 0
		return p, err
	})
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
			err := store.ScanRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT EXISTS (SELECT 1 FROM episodeorder_preferences WHERE user_id IN (0,?) AND (group_id<>'' OR specials='hidden'))`, []any{uid}, &custom)
			return custom, err
		})
	}
	var custom bool
	err := store.ScanRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT EXISTS (SELECT 1 FROM episodeorder_preferences WHERE user_id IN (0,?) AND (group_id<>'' OR specials='hidden'))`, []any{uid}, &custom)
	return custom, err
}

// HiddenSpecials returns the stored episodes removed by the effective specials
// preference. The preference rows drive the query, so an alternate layout on
// one show never forces a traversal of unrelated shows or episodes.
func (s *Service) HiddenSpecials(ctx context.Context, u *core.User) ([]core.RatingKey, error) {
	if !s.groupsConfigured() {
		return nil, nil
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT e.key, e.show_key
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
type homeOrderReadKey struct{}

func (s *Service) HomeGrouped(ctx context.Context, u *core.User, shows []core.RatingKey) (map[core.RatingKey]bool, error) {
	return s.Grouped(context.WithValue(ctx, homeOrderReadKey{}, true), u, shows)
}

func (s *Service) Grouped(ctx context.Context, u *core.User, shows []core.RatingKey) (map[core.RatingKey]bool, error) {
	grouped := map[core.RatingKey]bool{}
	if len(shows) == 0 || !s.groupsConfigured() {
		return grouped, nil
	}
	user := userID(u)
	prefix := s.preferenceMemoPrefix(user)
	unique := make(map[core.RatingKey]bool, len(shows))
	keys := make([]core.RatingKey, 0, len(shows))
	for _, key := range shows {
		show := showKey(key)
		if unique[show] {
			continue
		}
		unique[show] = true
		if p, ok := reqmemo.Lookup[Preference](ctx, prefix+show.String()); ok {
			if p.GroupID != "" {
				grouped[show] = true
			}
			continue
		}
		keys = append(keys, show)
	}
	// One indexed point read per requested show and preference owner. The
	// viewer's row overrides the owner's row even if its group is empty.
	requested := `SELECT DISTINCT CAST(value AS BIGINT) FROM json_each(?)`
	join := ` LEFT JOIN episodeorder_preferences own ON own.show_key=k.show_key AND own.user_id=?
 LEFT JOIN episodeorder_preferences def ON def.show_key=k.show_key AND def.user_id=0`
	if store.DialectOf(s.db) == store.Postgres {
		requested = `SELECT DISTINCT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
		join = ` LEFT JOIN LATERAL (SELECT * FROM episodeorder_preferences WHERE show_key=k.show_key AND user_id=? LIMIT 1) own ON true
 LEFT JOIN LATERAL (SELECT * FROM episodeorder_preferences WHERE show_key=k.show_key AND user_id=0 LIMIT 1) def ON true`
	}
	if len(keys) > 0 {
		encoded, err := json.Marshal(keys)
		if err != nil {
			return s.cachedGrouped(user, shows), err
		}
		query := `WITH requested(show_key) AS (` + requested + `)
 SELECT k.show_key,COALESCE(own.group_id,def.group_id,''),COALESCE(own.specials,def.specials,'last'),
 own.show_key IS NULL AND def.show_key IS NOT NULL
 FROM requested k` + join
		rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), query, string(encoded), user)
		if err != nil {
			return s.cachedGrouped(user, shows), err
		}
		prefs := make(map[core.RatingKey]Preference, len(keys))
		for rows.Next() {
			var show core.RatingKey
			var p Preference
			if err := rows.Scan(&show, &p.GroupID, &p.Specials, &p.Inherited); err != nil {
				rows.Close()
				return s.cachedGrouped(user, shows), err
			}
			prefs[show] = p
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return s.cachedGrouped(user, shows), err
		}
		for show, p := range prefs {
			saved, _ := reqmemo.Do(ctx, prefix+show.String(), func() (Preference, error) { return p, nil })
			if saved.GroupID != "" {
				grouped[show] = true
			}
		}
	}
	effective, err := s.effectiveViewerGroups(ctx, grouped)
	if err != nil {
		return s.cachedGrouped(user, shows), err
	}
	if reqmemo.PageSnapshot(ctx) && ctx.Value(homeOrderReadKey{}) == nil {
		s.preloadGroupLayouts(ctx, user, effective)
	}
	return effective, nil
}

// cachedGrouped uses only layouts already resolved for this viewer. Preference
// changes invalidate these layouts along with their positions.
func (s *Service) cachedGrouped(user int64, shows []core.RatingKey) map[core.RatingKey]bool {
	out := make(map[core.RatingKey]bool)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, key := range shows {
		show := showKey(key)
		cached := s.cache[fmt.Sprintf("%d:%d", user, show)]
		if cached.value != nil && now.Before(cached.expires) {
			out[show] = true
		}
	}
	return out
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
	if ctx.Value(homeOrderReadKey{}) != nil {
		for _, key := range keys {
			if _, found := shows[key]; !found {
				delete(grouped, key)
			}
		}
	}
	for key, title := range shows {
		if reqmemo.PageSnapshot(ctx) {
			_, _ = reqmemo.Do(ctx, s.overlayShowMemoKey(key), func() (*core.Title, error) {
				return &title, nil
			})
		}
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

type groupBody struct {
	body string
	at   int64
}

func (s *Service) groupBodyMemoKey(id string) string {
	return fmt.Sprintf("episodeorder:group-body:%p:%s", s, id)
}

func (s *Service) groupEpisodesMemoKey(show core.RatingKey) string {
	return fmt.Sprintf("episodeorder:group-episodes:%p:%d", s, show)
}

func (s *Service) preloadGroupLayouts(ctx context.Context, user int64, grouped map[core.RatingKey]bool) {
	var shows []core.RatingKey
	s.mu.Lock()
	for show := range grouped {
		cached, ok := s.cache[fmt.Sprintf("%d:%d", user, show)]
		if !ok || !time.Now().Before(cached.expires) {
			shows = append(shows, show)
		}
	}
	s.mu.Unlock()
	if len(shows) == 0 {
		return
	}
	prefix := s.preferenceMemoPrefix(user)
	var groups []string
	seen := make(map[string]bool)
	for _, show := range shows {
		if pref, ok := reqmemo.Lookup[Preference](ctx, prefix+show.String()); ok && pref.GroupID != "" && !seen[pref.GroupID] {
			groups = append(groups, pref.GroupID)
			seen[pref.GroupID] = true
		}
	}
	s.preloadGroupBodies(ctx, groups)
	if catalog, ok := s.catalog.(interface {
		StoredGrandchildren(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, error)
	}); ok {
		if stored, err := catalog.StoredGrandchildren(ctx, shows); err == nil {
			for show, episodes := range stored {
				_, _ = reqmemo.Do(ctx, s.groupEpisodesMemoKey(show), func() ([]core.Title, error) {
					return episodes, nil
				})
			}
		}
	}
}

func (s *Service) preloadGroupBodies(ctx context.Context, groups []string) error {
	if len(groups) == 0 {
		return nil
	}
	encoded, _ := json.Marshal(groups)
	keys := `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		keys = `SELECT value FROM json_array_elements_text(CAST(? AS JSON))`
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db),
		`SELECT id,body,updated_at FROM episodeorder_groups WHERE id IN (`+keys+`)`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	found := make(map[string]groupBody)
	for rows.Next() {
		var id string
		var body groupBody
		if err := rows.Scan(&id, &body.body, &body.at); err != nil {
			return err
		}
		found[id] = body
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range groups {
		_, _ = reqmemo.Do(ctx, s.groupBodyMemoKey(id), func() (groupBody, error) {
			return found[id], nil
		})
	}
	return nil
}

// group reads the database before using the parsed cache, so a node always
// validates the body currently committed by any writer.
func (s *Service) group(ctx context.Context, id string, cachedOnly bool) (groupSnapshot, error) {
	row, preloaded := reqmemo.Lookup[groupBody](ctx, s.groupBodyMemoKey(id))
	if !preloaded {
		err := store.ScanRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT body,updated_at FROM episodeorder_groups WHERE id=?`, []any{id}, &row.body, &row.at)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return groupSnapshot{}, err
		}
	}
	body, at := row.body, row.at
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
	if s.groupWrites != nil && core.LocalResponse(ctx) {
		// A browse can use the fetched mapping immediately. Its publication
		// is independent of the request and checks the previously read body.
		s.groupWrites.Enqueue(id, groupWrite{body: next.body, previous: body, at: now})
		return next, nil
	}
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
	partial    bool
}

type episodeSnapshot struct {
	items   []core.Title
	partial bool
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

func (s *Service) overlayShowMemoKey(key core.RatingKey) string {
	return fmt.Sprintf("episodeorder:overlay-show:%p:%d", s, key)
}

func (s *Service) overlayShow(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return reqmemo.Do(ctx, s.overlayShowMemoKey(key), func() (*core.Title, error) {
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
func (s *Service) layoutWithPref(ctx context.Context, u *core.User, k core.RatingKey, loadEpisodes func() (episodeSnapshot, error)) (*layout, Preference, error) {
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
	local := core.LocalResponse(ctx)
	if ctx.Value(homeOrderReadKey{}) == nil && ok && cached.value != nil && !cached.value.partial &&
		time.Now().Before(cached.expires) && (!cached.local || local || !core.ColdDetail(ctx, show)) {
		st, err := s.overlayShow(ctx, show)
		if err != nil && store.CatalogueRead(ctx) &&
			(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			// The layout was already validated and is invalidated on preference changes.
			return cached.value, cached.value.preference, nil
		}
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
	g, e := s.group(ctx, p.GroupID, ctx.Value(homeOrderReadKey{}) != nil)
	if errors.Is(e, tmdb.ErrNoKey) {
		return nil, p, nil
	}
	if e != nil || g.mapping == nil {
		return nil, p, e
	}
	if loadEpisodes == nil {
		loadEpisodes = s.episodeLoader(ctx, show)
	}
	snapshot, e := loadEpisodes()
	if e != nil {
		return nil, p, e
	}
	eps := snapshot.items
	out := &layout{positions: map[core.RatingKey]position{}, preference: p, partial: snapshot.partial}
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
	if s.generation == generation && len(out.seasons) != 0 && ctx.Value(homeOrderReadKey{}) == nil && !out.partial {
		if len(s.cache) > 64 {
			s.cache = map[string]cachedLayout{}
		}
		s.cache[cacheKey] = cachedLayout{value: out, expires: time.Now().Add(time.Minute), local: local}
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
func (s *Service) episodeLoader(ctx context.Context, show core.RatingKey) func() (episodeSnapshot, error) {
	return sync.OnceValues(func() (episodeSnapshot, error) {
		if !core.CompleteEpisodeList(ctx, show) && !core.ColdDetail(ctx, show) {
			if titles, found := reqmemo.Lookup[[]core.Title](ctx, s.groupEpisodesMemoKey(show)); found {
				// A batch preload supplies stored rows without checking publication.
				core.ReportPendingEpisodeList(ctx, show)
				return episodeSnapshot{items: slices.Clone(titles), partial: true}, nil
			}
		}
		readCtx, pending := core.TrackEpisodeList(ctx, show)
		items, err := s.catalog.Grandchildren(readCtx, show)
		return episodeSnapshot{items: items, partial: pending()}, err
	})
}

func (s *Service) Children(ctx context.Context, u *core.User, k core.RatingKey) ([]core.Title, error) {
	if k.Kind() != core.KindShow && k.Kind() != core.KindSeason {
		return s.catalog.Children(ctx, k)
	}
	load := s.episodeLoader(ctx, showKey(k))
	l, pref, err := s.layoutWithPref(ctx, u, k, load)
	coldShow := k.Kind() == core.KindShow && core.ColdDetail(ctx, k)
	if err != nil {
		if coldShow && ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, core.ErrDetailPending) || errors.Is(err, core.ErrNotAvailable)) {
			return s.canonicalChildren(ctx, k, pref)
		}
		return nil, err
	}
	if l == nil || (coldShow && len(l.seasons) == 0) {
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
	for _, ep := range items.items {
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

// HomeGroups presents the stored episode groups for one candidate set.
func (s *Service) HomeGroups(ctx context.Context, u *core.User, shows []core.RatingKey) (map[core.RatingKey]frontend.HomeEpisodeGroup, error) {
	catalog, ok := s.catalog.(interface {
		HomeGroupEpisodes(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, error)
	})
	if !ok {
		return nil, core.ErrUnsupported
	}
	out := make(map[core.RatingKey]frontend.HomeEpisodeGroup, len(shows))
	memoKey := func(show core.RatingKey) string {
		return fmt.Sprintf("episodeorder:home-group:%p:%d:%d", s, userID(u), show)
	}
	var missing []core.RatingKey
	for _, show := range shows {
		if group, ok := reqmemo.Lookup[frontend.HomeEpisodeGroup](ctx, memoKey(show)); ok {
			out[show] = group
		} else {
			missing = append(missing, show)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	episodes, err := catalog.HomeGroupEpisodes(ctx, missing)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, homeOrderReadKey{}, true)
	prefix := s.preferenceMemoPrefix(userID(u))
	var groups []string
	for _, show := range missing {
		if p, ok := reqmemo.Lookup[Preference](ctx, prefix+show.String()); ok && p.GroupID != "" {
			groups = append(groups, p.GroupID)
		}
	}
	if err := s.preloadGroupBodies(ctx, groups); err != nil {
		return nil, err
	}
	for _, show := range missing {
		items := episodes[show]
		l, pref, err := s.layoutWithPref(ctx, u, show, func() (episodeSnapshot, error) {
			return episodeSnapshot{items: items, partial: true}, nil
		})
		if err != nil {
			continue
		}
		group := frontend.HomeEpisodeGroup{Episodes: orderTitles(pref, items, l.episodePositions())}
		if l != nil {
			group.Seasons = slices.Clone(l.seasons)
			group.Positions = make(map[core.RatingKey]frontend.HomeEpisodePosition, len(l.positions))
			for key, pos := range l.positions {
				group.Positions[key] = frontend.HomeEpisodePosition{Season: pos.season, Episode: pos.episode, Name: pos.name}
			}
		}
		out[show], _ = reqmemo.Do(ctx, memoKey(show), func() (frontend.HomeEpisodeGroup, error) { return group, nil })
	}
	return out, nil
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
	return orderTitles(pref, items.items, l.episodePositions()), nil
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
