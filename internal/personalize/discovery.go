package personalize

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("personalize_discovery", 1, `CREATE TABLE personalize_discovery_hidden(user_id INTEGER NOT NULL,item_key INTEGER NOT NULL,hidden_at INTEGER NOT NULL,PRIMARY KEY(user_id,item_key));`)
}

// Discovery adds viewer-owned utility rows without changing Designer layout.
type Discovery struct {
	db      *sql.DB
	catalog core.Catalog
	state   core.State
	allowed func(context.Context, *core.User, *core.Title) bool
	now     func() time.Time
	// PreparePolicy reads what allowed checks of a batch of titles at once
	// (safety.Service.PrepareVisibilityEvidence), so a row checks its
	// candidates against one read of evidence rather than one per title.
	PreparePolicy func(context.Context, *core.User, []core.Title) context.Context
	// NotInterested applies only to recommendation rows, never Continue.
	NotInterested func(context.Context, *core.User) ([]NotInterestedSignal, error)
	// AllowedFacts is what allowed reads of a title beyond its row for a
	// viewer (safety.Service.TitleFacts). A light read loads only those;
	// without it, every visibility fact.
	AllowedFacts func(*core.User) core.TitleFacts
	// LibraryAllowed checks a restricted viewer’s title window against published libraries and title policy.
	LibraryAllowed func(context.Context, *core.User, []core.Title) map[core.RatingKey]bool
	HomeLayout     *Engine
}

func NewDiscovery(db *sql.DB, cat core.Catalog, st core.State, allowed func(context.Context, *core.User, *core.Title) bool) *Discovery {
	return &Discovery{db: db, catalog: cat, state: st, allowed: allowed, now: time.Now}
}
func discoveryIdentity(t *core.Title) core.RatingKey {
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
		return core.ShowKey(t.Key.TMDB())
	}
	return t.Key
}
func (d *Discovery) libraryRestricted(u *core.User) bool {
	return u != nil && !u.IsOwner && len(u.AllowedLibraries) > 0
}

func (d *Discovery) visible(ctx context.Context, u *core.User, t *core.Title, libraries map[core.RatingKey]bool) bool {
	if u == nil || t == nil {
		return false
	}
	if d.libraryRestricted(u) {
		if d.LibraryAllowed != nil {
			return libraries[t.Key] && !t.Adult && !contentrating.Exceeds(t.ContentRating, u.MaxContentRating)
		}
		section := core.LibraryShows
		if t.Type == core.TypeMovie {
			section = core.LibraryMovies
		}
		if !u.AllowsLibrary(section) {
			return false
		}
	}
	return d.policyAllowed(ctx, u, t)
}

// prepareLibraryWindow resolves both the history key and the title that
// represents it in a hub, including shows with allocated keys, and reads the
// window's policy evidence once for the checks of its titles.
func (d *Discovery) prepareLibraryWindow(ctx context.Context, u *core.User, keys []core.RatingKey, load func(core.RatingKey) (*core.Title, error)) (context.Context, func(core.RatingKey) (*core.Title, error), map[core.RatingKey]bool) {
	libraries := d.LibraryAllowed != nil && d.libraryRestricted(u)
	policy := d.preparesPolicy(u)
	if !libraries && !policy {
		return ctx, load, nil
	}
	found := make(map[core.RatingKey]*core.Title, len(keys))
	var candidates []core.Title
	add := func(k core.RatingKey) *core.Title {
		if t, ok := found[k]; ok {
			return t
		}
		t, err := load(k)
		if err != nil {
			t = nil
		}
		found[k] = t
		if t != nil {
			candidates = append(candidates, *t)
		}
		return t
	}
	for _, key := range keys {
		if t := add(key); t != nil {
			add(discoveryIdentity(t))
		}
	}
	if policy {
		ctx = d.PreparePolicy(ctx, u, candidates)
	}
	var allowed map[core.RatingKey]bool
	if libraries {
		allowed = d.LibraryAllowed(ctx, u, candidates)
	}
	return ctx, func(k core.RatingKey) (*core.Title, error) {
		if t := found[k]; t != nil {
			return t, nil
		}
		return nil, core.ErrNotFound
	}, allowed
}

// preparesPolicy reports whether u's checks read policy evidence that a
// batch can read first. An owner's never do.
func (d *Discovery) preparesPolicy(u *core.User) bool {
	return d.PreparePolicy != nil && d.allowed != nil && u != nil && !u.IsOwner
}

// policyAllowed checks rating and safety policy without library access. A title
// can belong to a custom library, so its type alone does not name its library.
func (d *Discovery) policyAllowed(ctx context.Context, u *core.User, t *core.Title) bool {
	if u == nil || t == nil || t.Adult || contentrating.Exceeds(t.ContentRating, u.MaxContentRating) {
		return false
	}
	return d.allowed == nil || d.allowed(ctx, u, t)
}

// RemoveContinue stores a sticky show-level dismissal, so the next episode or
// a repeated timeline cannot immediately put a dismissed show back on Home.
func (d *Discovery) RemoveContinue(ctx context.Context, uid int64, key core.RatingKey) error {
	t, e := d.catalog.Get(ctx, key)
	if e != nil {
		return e
	}
	_, e = d.db.ExecContext(ctx, `INSERT INTO personalize_discovery_hidden(user_id,item_key,hidden_at) VALUES(?,?,?) ON CONFLICT(user_id,item_key) DO UPDATE SET hidden_at=excluded.hidden_at`, uid, discoveryIdentity(t), d.now().Unix())
	return e
}
func (d *Discovery) RestoreContinue(ctx context.Context, uid int64, key core.RatingKey) error {
	t, e := d.catalog.Get(ctx, key)
	if e != nil {
		return e
	}
	_, e = d.db.ExecContext(ctx, `DELETE FROM personalize_discovery_hidden WHERE user_id=? AND item_key=?`, uid, discoveryIdentity(t))
	return e
}
func (d *Discovery) ContinueAllowed(ctx context.Context, uid int64, t *core.Title) bool {
	if t == nil {
		return false
	}
	var n int
	e := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personalize_discovery_hidden WHERE user_id=? AND item_key=?`, uid, discoveryIdentity(t)).Scan(&n)
	return e == nil && n == 0
}

// FilterContinue deduplicates episodes by their parent show's TMDB identity and
// drops dismissed and disallowed titles. Callers have already checked that the
// viewer can open a library holding each title.
func (d *Discovery) FilterContinue(ctx context.Context, u *core.User, titles []core.Title) []core.Title {
	return d.filterContinue(ctx, u, titles, false)
}

// FilterContinueScoped applies personal dismissals after a surface has
// checked title policy inside the library that admitted each candidate.
func (d *Discovery) FilterContinueScoped(ctx context.Context, u *core.User, titles []core.Title) []core.Title {
	return d.filterContinue(ctx, u, titles, true)
}

func (d *Discovery) filterContinue(ctx context.Context, u *core.User, titles []core.Title, scoped bool) []core.Title {
	out := []core.Title{}
	if u == nil {
		return out
	}
	// Episodes of the same show share a dismissal, even across batches.
	hidden := map[core.RatingKey]bool{}
	ids := make([]core.RatingKey, 0, len(titles))
	seen := make(map[core.RatingKey]bool, len(titles))
	for i := range titles {
		key := discoveryIdentity(&titles[i])
		if !seen[key] {
			ids = append(ids, key)
			seen[key] = true
		}
	}
	dialect := store.DialectOf(d.db)
	for part := range store.Chunks(ids, 400) {
		source, arg := store.IntegerKeyRows(dialect, part)
		query := `SELECT item_key FROM personalize_discovery_hidden WHERE user_id=? AND item_key IN (` + source + `)`
		if dialect == store.SQLite {
			// Start with one indexed viewer row. An empty dismissal list never
			// expands the candidate keys, and a populated list probes only those keys.
			query = store.SQLiteOnly + `SELECT hidden.item_key
				FROM (SELECT user_id FROM personalize_discovery_hidden WHERE user_id=? LIMIT 1) AS viewer
				CROSS JOIN json_each(?) AS wanted
				CROSS JOIN personalize_discovery_hidden AS hidden
				WHERE hidden.user_id=viewer.user_id AND hidden.item_key=wanted.value`
		}
		rows, e := d.db.QueryContext(ctx, query, u.ID, arg)
		if e != nil {
			return []core.Title{}
		}
		for rows.Next() {
			var k int64
			if rows.Scan(&k) == nil {
				hidden[core.RatingKey(k)] = true
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return []core.Title{}
		}
	}
	if !scoped && d.preparesPolicy(u) {
		ctx = d.PreparePolicy(ctx, u, titles)
	}
	clear(seen)
	for _, t := range titles {
		k := discoveryIdentity(&t)
		if seen[k] || hidden[k] || t.Adult || contentrating.Exceeds(t.ContentRating, u.MaxContentRating) || (!scoped && d.allowed != nil && !d.allowed(ctx, u, &t)) {
			continue
		}
		seen[k] = true
		out = append(out, t)
	}
	return out
}
func (d *Discovery) YearInReview(ctx context.Context, u *core.User, year, limit int) (core.Hub, error) {
	return d.yearInReview(ctx, u, year, limit, false, "", 0)
}

// reviewPage is how many completed keys a Year in Review build reads at a
// time; a build stops reading once it holds limit titles.
const reviewPage = 256

// reviewKinds are the key kinds that can become a title of want ("" is
// every kind); plugin keys only tell their type once hydrated.
func reviewKinds(want core.MediaType) []core.KeyKind {
	switch want {
	case core.TypeMovie:
		return []core.KeyKind{core.KindMovie, core.KindLocal}
	case core.TypeShow:
		return []core.KeyKind{core.KindShow, core.KindSeason, core.KindEpisode, core.KindLocal}
	}
	return nil
}

func reviewTitle(year int) string {
	return fmt.Sprintf("Your %d in Review", year)
}

// yearInReview applies exclusions only when this history is suggested as a
// discovery row; direct collection access continues to show viewing history.
// want limits it to films or shows ("" is both). maxKeys > 0 stops the build
// after that many completed keys even if it holds fewer than limit titles
// (a listing's card reads only the latest few).
func (d *Discovery) yearInReview(ctx context.Context, u *core.User, year, limit int, recommendation bool, want core.MediaType, maxKeys int) (core.Hub, error) {
	hub := core.Hub{ID: fmt.Sprintf("discovery.review.%d", year), Title: reviewTitle(year), TitleMessage: rowtext.Template("Your {year} in Review", "year", fmt.Sprint(year)), Context: "hub.home.yearinreview", Promoted: true}
	if u == nil || d.state == nil {
		return hub, nil
	}
	if year < 1900 || year > d.now().Year() {
		return hub, fmt.Errorf("invalid review year")
	}
	if limit <= 0 {
		limit = 20
	}
	var excluded excludedTitles
	if recommendation {
		var err error
		excluded, _, err = loadExclusions(ctx, u, d.NotInterested)
		if err != nil {
			return hub, err
		}
	}
	// The year is the server's calendar year (d.now's zone), not UTC's: a
	// film finished on New Year's Eve evening belongs to that year.
	start := time.Date(year, 1, 1, 0, 0, 0, 0, d.now().Location())
	end := start.AddDate(1, 0, 0)
	// One entry per key completed inside the year, from an aggregate over
	// only this viewer's completed rows in it. A newest-first history page
	// (capped at 500 rows) dropped the start of the year, or all of it, for
	// active viewers once later and started-only rows filled the page (#799).
	completed, ok := d.state.(core.CompletedHistoryStore)
	if !ok {
		return hub, nil
	}
	if recommendation && maxKeys <= 0 {
		maxKeys = 512
	}
	seen := map[core.RatingKey]bool{}
	// Read the year a page at a time and hydrate a window at a time. The
	// build stops at limit, so the rest of a long year is neither read nor
	// loaded onto a Home or listing request.
	kinds := reviewKinds(want)
	for offset := 0; len(hub.Items) < limit && (maxKeys <= 0 || offset < maxKeys); offset += reviewPage {
		size := reviewPage
		if recommendation {
			size = maxKeys
		}
		if maxKeys > 0 {
			size = min(size, maxKeys-offset)
		}
		key := fmt.Sprintf("discovery:review:%d:%d:%v:%d:%d", u.ID, start.Unix(), kinds, offset, size)
		page, e := reqmemo.Do(ctx, key, func() ([]core.HistoryEntry, error) {
			return completed.CompletedBetween(ctx, u.ID, start, end, kinds, offset, size)
		})
		if e != nil {
			return hub, e
		}
		if err := d.reviewWindows(ctx, u, page, limit, want, maxKeys > 0, excluded, seen, &hub); err != nil {
			return hub, err
		}
		if len(page) < size {
			break
		}
	}
	return hub, nil
}

// reviewWindows hydrates entries a window at a time (64, or fewer for a
// small build such as a listing's card) into hub until it holds limit
// titles of want. A light build (a listing's card) reads only the stored
// rows a visibility decision needs, never credits or trailers, and skips a
// key the catalogue does not hold instead of fetching it.
func (d *Discovery) reviewWindows(ctx context.Context, u *core.User, entries []core.HistoryEntry, limit int, want core.MediaType, light bool, excluded excludedTitles, seen map[core.RatingKey]bool, hub *core.Hub) error {
	size := min(64, max(8, limit))
	if light {
		size = max(1, len(entries))
	}
	for startAt := 0; startAt < len(entries) && len(hub.Items) < limit; startAt += size {
		window := entries[startAt:min(startAt+size, len(entries))]
		keys := make([]core.RatingKey, 0, len(window)*2)
		for _, h := range window {
			if !seen[tasteKey(h.Key)] {
				keys = append(keys, h.Key, tasteKey(h.Key))
			}
		}
		var cached map[core.RatingKey]core.Title
		rows, lightRead := d.catalog.(visibilityRowSource)
		lightRead = light && lightRead
		if lightRead {
			var err error
			facts := core.VisibilityFacts
			if d.AllowedFacts != nil {
				facts = d.AllowedFacts(u)
			}
			if cached, err = rows.CachedVisibilityRows(ctx, keys, facts); err != nil {
				return err
			}
		} else {
			cached = d.reviewTitles(ctx, u.ID, keys)
		}
		title := func(k core.RatingKey) (*core.Title, error) {
			if lightRead {
				if t, ok := cached[k]; ok {
					return &t, nil
				}
				return nil, core.ErrNotFound
			}
			return historyTitle(ctx, d.catalog, cached, k)
		}
		windowCtx, title, libraries := d.prepareLibraryWindow(ctx, u, keys, title)
		for _, h := range window {
			// Episode keys already identify their show. Once that show is in the
			// row, do not hydrate every remaining watched episode just to discard it.
			if seen[tasteKey(h.Key)] {
				continue
			}
			t, e := title(h.Key)
			if e != nil || !d.visible(windowCtx, u, t, libraries) || excluded.contains(t) {
				continue
			}
			k := discoveryIdentity(t)
			if seen[k] {
				continue
			}
			if k != t.Key {
				t, e = title(k)
				if e != nil || !d.visible(windowCtx, u, t, libraries) || excluded.contains(t) {
					continue
				}
			}
			if want != "" && t.Type != want {
				continue
			}
			seen[k] = true
			hub.Items = append(hub.Items, *t)
			if len(hub.Items) >= limit {
				break
			}
		}
	}
	return nil
}

type reviewProjectionKey struct{}

// WithReviewProjection requests card and policy facts for a Home projection
// whose wire format does not display full credits or trailers.
func WithReviewProjection(ctx context.Context, projection core.ListRows) context.Context {
	return context.WithValue(ctx, reviewProjectionKey{}, projection)
}

func (d *Discovery) loadReviewTitles(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]core.Title {
	if projection, ok := ctx.Value(reviewProjectionKey{}).(core.ListRows); ok {
		if cat, ok := d.catalog.(interface {
			CachedReviewTitles(context.Context, []core.RatingKey, core.ListRows) ([]core.Title, error)
		}); ok {
			titles, err := cat.CachedReviewTitles(ctx, keys, projection)
			if err == nil {
				out := make(map[core.RatingKey]core.Title, len(titles))
				for _, title := range titles {
					out[title.Key] = title
				}
				return out
			}
		}
	}
	return mirroredTitles(ctx, d.catalog, keys)
}

type reviewTitleMemo struct {
	mu     sync.Mutex
	titles map[core.RatingKey]core.Title
}

// reviewTitles keeps hydrated history candidates across successive widening
// passes. The windows can overlap even when their exact key lists differ.
func (d *Discovery) reviewTitles(ctx context.Context, viewerID int64, keys []core.RatingKey) map[core.RatingKey]core.Title {
	if !reqmemo.Active(ctx) {
		return d.loadReviewTitles(ctx, keys)
	}
	memo, _ := reqmemo.Do(ctx, fmt.Sprintf("discovery:review-titles:%p:%d", d, viewerID), func() (*reviewTitleMemo, error) {
		return &reviewTitleMemo{titles: make(map[core.RatingKey]core.Title)}, nil
	})
	memo.mu.Lock()
	defer memo.mu.Unlock()
	out := make(map[core.RatingKey]core.Title, len(keys))
	var missing []core.RatingKey
	for _, k := range keys {
		if title, ok := memo.titles[k]; ok {
			out[k] = title
		} else {
			missing = append(missing, k)
		}
	}
	for key, title := range d.loadReviewTitles(ctx, missing) {
		out[key] = title
		if len(memo.titles) < 4096 {
			memo.titles[key] = title
		}
	}
	return out
}

// visibilityRowSource is the catalogue's batched read of the stored rows a
// visibility decision needs (catalog.CachedVisibilityRows).
type visibilityRowSource interface {
	CachedVisibilityRows(context.Context, []core.RatingKey, core.TitleFacts) (map[core.RatingKey]core.Title, error)
}

func (d *Discovery) Rediscover(ctx context.Context, u *core.User, limit int) (core.Hub, error) {
	hub := core.Hub{ID: "discovery.rediscover", Title: "Rediscover", TitleMessage: rowtext.Label("Rediscover"), Context: "hub.home.rediscover", Promoted: true}
	if u == nil || d.state == nil {
		return hub, nil
	}
	if limit <= 0 {
		limit = 12
	}
	excluded, _, err := loadExclusions(ctx, u, d.NotInterested)
	if err != nil {
		return hub, err
	}
	entries, e := d.state.InProgress(ctx, u.ID, 200)
	if e != nil {
		return hub, e
	}
	seen := map[core.RatingKey]bool{}
	// Match review rows: hydrate eligible history in bounded windows, including
	// parent shows, so a cold mirror does not issue a detail read per title.
	for start := 0; start < len(entries) && len(hub.Items) < limit; start += 64 {
		window := entries[start:min(start+64, len(entries))]
		keys := make([]core.RatingKey, 0, len(window)*2)
		for _, st := range window {
			if !st.LastViewedAt.IsZero() && d.now().Sub(st.LastViewedAt) >= 30*24*time.Hour && st.ViewCount <= 0 && !seen[tasteKey(st.Key)] {
				keys = append(keys, st.Key, tasteKey(st.Key))
			}
		}
		cached := mirroredTitles(ctx, d.catalog, keys)
		windowCtx, title, libraries := d.prepareLibraryWindow(ctx, u, keys, func(k core.RatingKey) (*core.Title, error) {
			return historyTitle(ctx, d.catalog, cached, k)
		})
		for _, st := range window {
			if st.LastViewedAt.IsZero() || d.now().Sub(st.LastViewedAt) < 30*24*time.Hour || st.ViewCount > 0 {
				continue
			}
			if seen[tasteKey(st.Key)] {
				continue
			}
			t, e := title(st.Key)
			if e != nil || !d.visible(windowCtx, u, t, libraries) || excluded.contains(t) {
				continue
			}
			k := discoveryIdentity(t)
			if seen[k] {
				continue
			}
			if k != t.Key {
				t, e = title(k)
				if e != nil || !d.visible(windowCtx, u, t, libraries) || excluded.contains(t) {
					continue
				}
			}
			seen[k] = true
			hub.Items = append(hub.Items, *t)
			if len(hub.Items) >= limit {
				break
			}
		}
	}
	return hub, nil
}
func (d *Discovery) Hubs(ctx context.Context, u *core.User, limit int) ([]core.Hub, error) {
	year := d.now().Year()
	if d.now().Month() < time.December {
		year--
	}
	rediscover, err := d.homeHubs(ctx, u, KindRediscover, limit, d.Rediscover)
	if err != nil {
		return nil, err
	}
	review, err := d.homeHubs(ctx, u, KindYearReview, limit, func(ctx context.Context, u *core.User, limit int) (core.Hub, error) {
		return d.yearInReview(ctx, u, year, limit, true, "", 0)
	})
	return append(rediscover, review...), err
}

func (d *Discovery) homeHubs(ctx context.Context, viewer *core.User, kind string, limit int, load func(context.Context, *core.User, int) (core.Hub, error)) ([]core.Hub, error) {
	var rules []*rule
	fetch := limit
	if d.HomeLayout != nil {
		pl := d.HomeLayout.planFor(core.WithCatalogViewer(ctx, viewer), userID(viewer), surfHome)
		for _, rule := range pl.rules {
			if rule.Source != kind || rule.Gate == "audience" {
				continue
			}
			rules = append(rules, rule)
			if row := rule.row; row.Scope.PerLibrary || len(row.Scope.Libraries) != 0 {
				fetch = max(fetch, pageRowListLen)
			}
		}
	}
	base, err := load(ctx, viewer, fetch)
	if err != nil || len(base.Items) == 0 {
		return nil, err
	}
	if limit <= 0 {
		limit = 12
		if kind == KindYearReview {
			limit = 20
		}
	}
	if len(rules) == 0 {
		return []core.Hub{base}, nil
	}
	var out []core.Hub
	for i, rule := range rules {
		for _, scope := range d.HomeLayout.HomeTitleScopes(ctx, viewer, *rule.row) {
			hub := base
			if i != 0 || scope.Filter != nil {
				hub.ID += "." + rule.RowID
			}
			if scope.Library != 0 {
				hub.ID += fmt.Sprintf("@%d", scope.Library)
			}
			if scope.Filter != nil {
				hub.Items = scope.Filter(base.Items)
			}
			if len(hub.Items) > 0 {
				hub.More = len(hub.Items) > limit
				if hub.More && core.LiveApp(ctx) == "plex" {
					hub.PublishedItems = hub.Items
				}
				hub.Items = hub.Items[:min(len(hub.Items), limit)]
				out = append(out, hub)
			}
		}
	}
	return out, nil
}
