package personalize

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// Recommendations pages (core.RowPage): one stored document per page, so saving
// Movies never rewrites Home. A page never saved serves its seeded default.

// pagesBackupMeta holds the pre-pages Home layout document for the one-time
// migration (rows-pages-v1, internal/app); migration 5 moved it there.
const pagesBackupMeta = "rows-pages-v1-backup"

func init() {
	// 2 and 4 are the pre-pages Home layout table and the meta table;
	// migration 6 retires the former.
	store.Register("personalize", 2, `CREATE TABLE personalize_home_layout (id INTEGER PRIMARY KEY CHECK(id=1), document TEXT NOT NULL);`)
	store.Register("personalize", 4, `CREATE TABLE personalize_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL DEFAULT '');`)
	store.Register("personalize", 5, `CREATE TABLE personalize_pages (page TEXT PRIMARY KEY, document TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 1);`)
	// The Home layout document becomes Recommendations pages: keep it for
	// the one-time rows-pages-v1 migration, then drop its table.
	store.Register("personalize", 6, `
INSERT INTO personalize_meta(k, v) SELECT 'rows-pages-v1-backup', document FROM personalize_home_layout WHERE id = 1;
DROP TABLE personalize_home_layout;`)
	store.Register("personalize", 9, `SELECT 1;`)
	store.RegisterApply("personalize", 9, migrateAvailabilityRows)
	store.RegisterAfter("personalize", "libraries")
	store.Register("personalize", 11, `SELECT 1;`)
	store.RegisterApply("personalize", 11, migratePagePlacement)
	store.Register("personalize", 12, `SELECT 1;`)
	store.RegisterApply("personalize", 12, migratePagePinOrder)
	store.Register("personalize", 13, `SELECT 1;`)
	store.RegisterApply("personalize", 13, migrateFeaturedBanner)
	store.Register("personalize", 14, `SELECT 1;`)
	store.RegisterApply("personalize", 14, migratePageSlots)
	store.Register("personalize", 15, `SELECT 1;`)
	store.RegisterApply("personalize", 15, migratePageRepeats)
}

// Both old keepWhole values now allow repeats. Rewriting the page drops the
// retired field from shared rows and viewer overrides in the same transaction.
func migratePageRepeats(ctx context.Context, tx *sql.Tx) error {
	return migratePageDocuments(ctx, tx, func(_ context.Context, _ *sql.Tx, _ *core.RowPage, document string) (bool, error) {
		return strings.Contains(document, `"keepWhole"`), nil
	})
}

// MigrationState reads a one-time migration's state ("" not run).
func (e *Engine) MigrationState(ctx context.Context, key string) (string, error) {
	var v string
	err := e.store.db.QueryRowContext(ctx, `SELECT v FROM personalize_meta WHERE k=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetMigrationState records a one-time migration's state.
func (e *Engine) SetMigrationState(ctx context.Context, key, value string) error {
	_, err := e.store.db.ExecContext(ctx, `INSERT INTO personalize_meta(k, v) VALUES(?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, value)
	return err
}

// ErrPageConflict reports a save over a newer revision.
var ErrPageConflict = errors.New("personalize: page changed since it was loaded")

func (s *sqlStore) loadPages(ctx context.Context) (map[core.PageKey]core.RowPage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT page, document, revision FROM personalize_pages`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[core.PageKey]core.RowPage{}
	for rows.Next() {
		var key, doc string
		var rev int64
		if err := rows.Scan(&key, &doc, &rev); err != nil {
			return nil, err
		}
		var p core.RowPage
		if err := json.Unmarshal([]byte(doc), &p); err != nil {
			return nil, fmt.Errorf("personalize: page %s: %w", key, err)
		}
		p.Key, p.Revision = core.PageKey(key), rev
		if !p.Key.Valid() {
			continue
		}
		p, _ = splitAvailabilityRows(p)
		if len(p.ScopeRevisions) == 0 {
			p.NormalizePins()
		}
		out[p.Key] = p
	}
	return out, rows.Err()
}

func (s *sqlStore) savePage(ctx context.Context, p core.RowPage) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO personalize_pages(page, document, revision) VALUES(?,?,?)
ON CONFLICT(page) DO UPDATE SET document=excluded.document, revision=excluded.revision`, string(p.Key), string(b), p.Revision)
	return err
}

func (s *sqlStore) savePageAtRevision(ctx context.Context, p core.RowPage, previous int64) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	var res sql.Result
	if previous == 0 {
		res, err = s.db.ExecContext(ctx, `INSERT INTO personalize_pages(page, document, revision) VALUES(?,?,?) ON CONFLICT(page) DO NOTHING`, string(p.Key), string(b), p.Revision)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE personalize_pages SET document=?, revision=? WHERE page=? AND revision=?`, string(b), p.Revision, string(p.Key), previous)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrPageConflict
	}
	return err
}

func (s *sqlStore) deletePage(ctx context.Context, key core.PageKey) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM personalize_pages WHERE page=?`, string(key))
	return err
}

// LegacyLayoutBackup returns the pre-pages Home layout document (raw JSON)
// for the one-time rows-pages-v1 migration, or "" when there is none.
func (e *Engine) LegacyLayoutBackup(ctx context.Context) (string, error) {
	var v string
	err := e.store.db.QueryRowContext(ctx, `SELECT v FROM personalize_meta WHERE k=?`, pagesBackupMeta).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// NewRowID returns a fresh row id ("r" + 8 base-32 characters).
func NewRowID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	var b [8]byte
	_, _ = rand.Read(b[:])
	out := make([]byte, 9)
	out[0] = 'r'
	for i, v := range b {
		out[i+1] = alphabet[int(v)%len(alphabet)]
	}
	return string(out)
}

// DefaultPage starts unsaved pages with suggested rows.
func DefaultPage(key core.PageKey) core.RowPage {
	p := core.RowPage{Key: key, ListOrder: true, Rows: []core.Row{}}
	if key == core.PageHome {
		p.Rows = defaultListRows(key, homeTemplate)
	}
	return p
}

// Pages returns every saved page.
func (e *Engine) Pages(ctx context.Context) []core.RowPage {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]core.RowPage, 0, len(e.pages))
	for _, p := range e.pages {
		out = append(out, clonePage(p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Page returns the saved page, or (default, false) when none is saved.
func (e *Engine) Page(ctx context.Context, key core.PageKey) (core.RowPage, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.pages[key]
	e.mu.Unlock()
	if ok {
		e.mu.Lock()
		return clonePage(p), true
	}
	d := e.defaultPage(ctx, key)
	e.mu.Lock()
	return d, false
}

// SavePage validates and stores a page. Rows without an id get one. The
// page's Revision must match the saved one (0 for a page never saved);
// otherwise ErrPageConflict.
func (e *Engine) SavePage(ctx context.Context, p core.RowPage) (core.RowPage, error) {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	return e.savePage(ctx, p, nil)
}

// SavePageVariant merges one edit scope under the same lock as whole-page saves.
func (e *Engine) SavePageVariant(ctx context.Context, p core.RowPage, viewer int64) (core.RowPage, error) {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	return e.savePage(ctx, p, &viewer)
}

func (e *Engine) savePage(ctx context.Context, p core.RowPage, scope *int64) (core.RowPage, error) {
	cur, saved := e.Page(ctx, p.Key)
	if cur.ListOrder && !p.ListOrder && p.Revision == cur.Revision {
		convertPageSlots(&p)
	}
	if scope == nil {
		if cur.Revision != p.Revision {
			return p, ErrPageConflict
		}
		p.ScopeRevisions = nil
		p.ScopeBaseRevision = cur.Revision + 1
	} else {
		if !saved {
			cur = e.editableDefaultPage(ctx, cur)
		}
		var err error
		p, err = mergePageVariant(cur, p, *scope)
		if err != nil {
			return p, err
		}
	}
	hideNewSharedRows(cur, &p)
	p, err := e.NormalizePage(ctx, p)
	if err != nil {
		return p, err
	}
	if scope != nil && *scope > 0 {
		oldRows := make(map[string]core.RowPlacement, len(cur.Rows))
		for _, row := range cur.Rows {
			if pageRowScope(row) != *scope {
				oldRows[row.ID] = row.Placement
			}
		}
		for i := range p.Rows {
			if placement, ok := oldRows[p.Rows[i].ID]; ok {
				p.Rows[i].Placement = placement
			}
		}
	}
	for _, row := range p.Rows {
		if row.Source.Kind == SourceCollection {
			if _, supported := e.opts.Collections.(interface {
				GetSpec(context.Context, string) (*core.CollectionSpec, error)
			}); supported && e.collectionSpec(ctx, row.Source.Param("collection", "")) == nil {
				return p, &ValidationError{Problems: []Problem{{"rows.source", "This collection no longer exists"}}}
			}
		}
	}
	if err := e.rebindEtherOptionEdits(ctx, &p, cur, false); err != nil {
		return p, err
	}
	if _, err := e.bindEtherCollections(reqmemo.With(ctx), &p); err != nil {
		return p, err
	}
	p.Revision = cur.Revision + 1
	p.UpdatedAt = e.now()
	if err := e.store.savePageAtRevision(ctx, p, cur.Revision); err != nil {
		return p, err
	}
	e.mu.Lock()
	e.pages[p.Key] = clonePage(p)
	e.layoutVer++
	e.mu.Unlock()
	e.notify("layout")
	return clonePage(p), nil
}

// hideNewSharedRows records an ordinary viewer override so the owner can
// explicitly add the row later, including after turning automatic rows back on.
func hideNewSharedRows(previous core.RowPage, next *core.RowPage) {
	if next.Key != core.PageHome {
		return
	}
	next.Rows = slices.Clone(next.Rows)
	next.Variants = slices.Clone(next.Variants)
	for i := range next.Variants {
		v := &next.Variants[i]
		if v.OnlyFixed == nil || !*v.OnlyFixed {
			continue
		}
		v.Rows = slices.Clone(v.Rows)
		for j := range next.Rows {
			row := &next.Rows[j]
			if !newSharedRow(previous, *row) || row.Placement.Mode == core.PlacementHide {
				continue
			}
			if row.ID == "" {
				row.ID = NewRowID()
			}
			i := slices.IndexFunc(v.Rows, func(o core.RowOverride) bool { return o.Row == row.ID })
			if i < 0 {
				v.Rows = append(v.Rows, core.RowOverride{Row: row.ID})
				i = len(v.Rows) - 1
			}
			if v.Rows[i].Placement == nil {
				v.Rows[i].Placement = &core.RowPlacement{Mode: core.PlacementHide}
			}
		}
	}
}

func newSharedRow(previous core.RowPage, row core.Row) bool {
	if mode := row.Placement.Audience.Mode; mode != "" && mode != core.AudienceEveryone {
		return false
	}
	old := previous.RowByID(row.ID)
	return old == nil || (old.Placement.Audience.Mode != "" && old.Placement.Audience.Mode != core.AudienceEveryone)
}

// Rows added in the viewer editor carry an audience of exactly that viewer.
func pageRowScope(r core.Row) int64 {
	a := r.Placement.Audience
	if a.Mode == core.AudienceOnly && len(a.Viewers) == 1 {
		return a.Viewers[0]
	}
	return 0
}

func mergePageVariant(cur, draft core.RowPage, viewer int64) (core.RowPage, error) {
	base := cur.ScopeBaseRevision
	latest := base
	for _, revision := range cur.ScopeRevisions {
		latest = max(latest, revision)
	}
	if latest != cur.Revision {
		base = cur.Revision // Legacy documents and writes outside the scoped API.
	}
	match := draft.Revision
	if match > cur.Revision || match < max(base, cur.ScopeRevisions[viewer]) {
		return draft, ErrPageConflict
	}
	revisions := maps.Clone(cur.ScopeRevisions)
	if revisions == nil {
		revisions = make(map[int64]int64)
	}
	revisions[viewer] = cur.Revision + 1

	p := cur
	if viewer == 0 {
		p.Tuning, p.SkipHome, p.OnlyFixed = draft.Tuning, draft.SkipHome, draft.OnlyFixed
	}
	p.ExcludedPicks = slices.DeleteFunc(slices.Clone(cur.ExcludedPicks), func(pick core.PagePickExclusion) bool { return pick.Viewer == viewer })
	for _, pick := range draft.ExcludedPicks {
		if pick.Viewer == viewer {
			p.ExcludedPicks = append(p.ExcludedPicks, pick)
		}
	}
	p.Rows = make([]core.Row, 0, len(cur.Rows)+len(draft.Rows))
	incoming := make(map[string]core.Row, len(draft.Rows))
	for _, row := range draft.Rows {
		if row.ID != "" {
			incoming[row.ID] = row
		}
	}
	current := make(map[string]core.Row, len(cur.Rows))
	for _, row := range cur.Rows {
		current[row.ID] = row
	}
	if viewer > 0 && p.ListOrder {
		// Insert viewer-only rows relative to their shared neighbours. If a
		// concurrent shared edit moved an anchor, retain its current position.
		for _, row := range cur.Rows {
			if pageRowScope(row) != viewer {
				p.Rows = append(p.Rows, row)
			}
		}
		for i := len(draft.Rows) - 1; i >= 0; i-- {
			row := draft.Rows[i]
			old, exists := current[row.ID]
			if pageRowScope(row) != viewer || exists && pageRowScope(old) != viewer {
				continue
			}
			at := len(p.Rows)
			for _, following := range draft.Rows[i+1:] {
				if j := slices.IndexFunc(p.Rows, func(r core.Row) bool { return r.ID == following.ID }); j >= 0 {
					at = j
					break
				}
			}
			p.Rows = slices.Insert(p.Rows, at, row)
		}
	} else if viewer > 0 {
		for _, row := range draft.Rows {
			if pageRowScope(row) != viewer {
				continue
			}
			if old, found := current[row.ID]; found && pageRowScope(old) != viewer {
				continue
			}
			p.Rows = append(p.Rows, row)
		}
		for _, row := range cur.Rows {
			if pageRowScope(row) != viewer {
				p.Rows = append(p.Rows, row)
			}
		}
	} else {
		for _, row := range draft.Rows {
			to := pageRowScope(row)
			from := pageRowScope(current[row.ID])
			if cur.ScopeRevisions[to] > match || cur.ScopeRevisions[from] > match {
				continue
			}
			p.Rows = append(p.Rows, row)
			if !reflect.DeepEqual(current[row.ID], row) {
				revisions[to], revisions[from] = cur.Revision+1, cur.Revision+1
			}
		}
		for _, row := range cur.Rows {
			from := pageRowScope(row)
			to := pageRowScope(incoming[row.ID])
			if cur.ScopeRevisions[from] > match || cur.ScopeRevisions[to] > match {
				p.Rows = append(p.Rows, row)
			} else if _, found := incoming[row.ID]; !found {
				revisions[from] = cur.Revision + 1
			}
		}
	}
	p.Variants = slices.DeleteFunc(slices.Clone(cur.Variants), func(v core.PageVariant) bool { return viewer > 0 && v.Viewer == viewer })
	if v := draft.VariantFor(viewer); v != nil {
		merged := *v
		if prior := cur.VariantFor(viewer); prior != nil {
			merged.Rows = slices.Clone(v.Rows)
			for _, o := range prior.Rows {
				_, inDraft := incoming[o.Row]
				if o.Row != "" && !inDraft && current[o.Row].ID != "" {
					merged.Rows = append(merged.Rows, o)
				}
			}
		}
		p.Variants = append(p.Variants, merged)
	}
	// A concurrent shared edit can remove a row referenced by a viewer draft.
	// Preserve every override that still has a row (or binds to a runtime hub).
	rowIDs := make(map[string]bool, len(p.Rows))
	for _, row := range p.Rows {
		rowIDs[row.ID] = true
	}
	for i := range p.Variants {
		v := &p.Variants[i]
		v.Rows = slices.DeleteFunc(slices.Clone(v.Rows), func(o core.RowOverride) bool {
			_, known := incoming[o.Row]
			_, existed := current[o.Row]
			return o.Row != "" && !rowIDs[o.Row] && (known || existed)
		})
	}
	p.ScopeRevisions, p.ScopeBaseRevision = revisions, base
	return p, nil
}

// ResetPage deletes a saved page; the seeded default applies again.
func (e *Engine) ResetPage(ctx context.Context, key core.PageKey) error {
	return e.resetPage(ctx, key, nil)
}

// ResetPageAt only clears the revision the owner reviewed.
func (e *Engine) ResetPageAt(ctx context.Context, key core.PageKey, revision int64) error {
	return e.resetPage(ctx, key, &revision)
}

func (e *Engine) resetPage(ctx context.Context, key core.PageKey, revision *int64) error {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	if revision != nil {
		page, _ := e.Page(ctx, key)
		if page.Revision != *revision {
			return ErrPageConflict
		}
	}
	if err := e.store.deletePage(ctx, key); err != nil {
		return err
	}
	e.mu.Lock()
	delete(e.pages, key)
	e.layoutVer++
	e.mu.Unlock()
	e.notify("layout")
	return nil
}

// ImportPages stores migrated pages without revision checks (rows-pages-v1).
func (e *Engine) ImportPages(ctx context.Context, pages []core.RowPage) error {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	for _, p := range pages {
		p, err := e.NormalizePage(ctx, p)
		if err != nil {
			return fmt.Errorf("personalize: migrate page %s: %w", p.Key, err)
		}
		p.Revision = 1
		p.UpdatedAt = e.now()
		if err := e.store.savePage(ctx, p); err != nil {
			return err
		}
		e.mu.Lock()
		e.pages[p.Key] = clonePage(p)
		e.mu.Unlock()
	}
	e.mu.Lock()
	e.layoutVer++
	e.mu.Unlock()
	e.notify("layout")
	return nil
}

// OfferOnce adds a plugin row to a page the first time its source becomes
// available (a plugin's Home-row surface, a new plugin library's shelves),
// recording it in Page.Offered so an owner's later removal sticks.
// It returns whether the page changed. Pages never saved get it from their
// default at read time, so they are left alone.
func (e *Engine) OfferOnce(ctx context.Context, key core.PageKey, offerID string, row core.Row) (bool, error) {
	e.mu.Lock()
	p, ok := e.pages[key]
	e.mu.Unlock()
	if !ok || slices.Contains(p.Offered, offerID) {
		return false, nil
	}
	p = clonePage(p)
	p.Offered = append(p.Offered, offerID)
	if row.ID == "" {
		row.ID = NewRowID()
	}
	if row.Placement.Mode == core.PlacementPinned {
		for _, r := range p.Rows {
			if r.Placement.Mode == core.PlacementPinned && r.Placement.Position == row.Placement.Position {
				row.Placement.Mode, row.Placement.Position = core.PlacementAuto, 0
				break
			}
		}
	}
	p.Rows = append(p.Rows, row)
	_, err := e.SavePage(ctx, p)
	return err == nil, err
}

// PreparePageDraft validates the same viewer scope the console will save,
// without saving rows or binding collections.
func (e *Engine) PreparePageDraft(ctx context.Context, p core.RowPage, viewer int64) (core.RowPage, error) {
	current, saved := e.Page(ctx, p.Key)
	if viewer > 0 {
		if !saved {
			current = e.editableDefaultPage(ctx, current)
		}
		var err error
		p, err = mergePageVariant(current, p, viewer)
		if err != nil {
			return p, err
		}
	}
	hideNewSharedRows(current, &p)
	return e.NormalizePage(ctx, p)
}

// NormalizePage validates a page against the row sources and assigns ids.
func (e *Engine) NormalizePage(ctx context.Context, p core.RowPage) (core.RowPage, error) {
	p = clonePage(p)
	for i := range p.Rows {
		if p.Rows[i].Source.Kind == core.RowSourceSeasonal && p.Rows[i].Source.Seasonal == nil {
			p.Rows[i].Source.Seasonal = core.DefaultSeasonal(e.catalogRegion())
		}
		if p.Rows[i].ID == "" {
			p.Rows[i].ID = NewRowID()
		}
		if p.Rows[i].Placement.Audience.Mode == "" {
			p.Rows[i].Placement.Audience.Mode = core.AudienceEveryone
		}
	}
	if p.Rows == nil {
		p.Rows = []core.Row{}
	}
	for i := range p.ExcludedPicks {
		p.ExcludedPicks[i].Hub = core.RowPlacementHub(p.ExcludedPicks[i].Hub)
	}
	// No two rows that show together share a pinned position, however the
	// page arrived (a stale draft, an import, an app over MCP).
	p, _ = splitAvailabilityRows(p)
	if p.ListOrder {
		for i := range p.Rows {
			clearPosition(&p.Rows[i].Placement)
		}
		for i := range p.Variants {
			for j := range p.Variants[i].Rows {
				if placement := p.Variants[i].Rows[j].Placement; placement != nil {
					normalizeViewerListPlacement(placement)
				}
			}
		}
	} else {
		p.NormalizePins()
	}
	if err := p.ValidateStructure(); err != nil {
		return p, &ValidationError{Problems: []Problem{{"page", err.Error()}}}
	}
	resolved := e.resolveEtherOptions(ctx, p)
	for i, r := range p.Rows {
		if err := normalizeCollectionPage(p.Key, &p.Rows[i]); err != nil {
			return p, &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].collectionPage", i), err.Error()}}}
		}
		// Automatic plugin facets are placed by their exact producer ID.
		// They are not a standalone source in the row picker.
		if r.Source.Kind == KindPluginFacet && pluginFacetHub(r.PickedHub) &&
			len(r.Source.Params) == 0 && len(r.Scope.Libraries) == 0 && !r.Scope.PerLibrary {
			continue
		}
		src, ok := e.sourceInfo(r.Source.Kind)
		if !ok && strings.HasPrefix(r.Source.Kind, "plugin:") {
			// A plugin's list that isn't loaded (or was uninstalled): kept on
			// the page, served again when the plugin is back.
			continue
		}
		if !ok {
			return p, &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].source", i), fmt.Sprintf("%q is not a row source", r.Source.Kind)}}}
		}
		if err := src.ValidateParams(resolved.Rows[i].Source.Params); err != nil {
			return p, &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].source", i), err.Error()}}}
		}
		if r.Scope.PerLibrary && !src.Split {
			return p, &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].scope", i), "this row can't be shown as one row per library"}}}
		}
		if id, _, library := p.Key.Library(); library && tvLibrarySource(src.Kind) {
			lib, found := e.pageLibraryFor(ctx, id)
			if !found {
				lib.MediaType, _ = e.sectionMediaType(ctx, int(id))
			}
			if lib.Plugin != "" || lib.MediaType != core.TypeShow {
				return p, &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].source", i), "this row fits Home and TV libraries"}}}
			}
		}
		if src.HomeOnly && p.Key != core.PageHome {
			return p, &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].source", i), "this row only fits Home"}}}
		}
		if err := e.listenLook(ctx, p.Key, r); err != nil {
			return p, &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].look", i), err.Error()}}}
		}
		if p.Key != core.PageHome && len(r.Scope.Libraries) > 0 {
			return p, &ValidationError{Problems: []Problem{{fmt.Sprintf("rows[%d].scope", i), "a library page's rows draw from that library"}}}
		}
	}
	return p, nil
}

func clonePage(p core.RowPage) core.RowPage {
	b, _ := json.Marshal(p)
	var out core.RowPage
	_ = json.Unmarshal(b, &out)
	out.Key, out.Revision, out.UpdatedAt = p.Key, p.Revision, p.UpdatedAt
	if out.Rows == nil {
		out.Rows = []core.Row{}
	}
	return out
}

// pageKeyFor resolves an engine section name into a page key: "home", a
// full "library:<id>/<tab>", or "library:<id>" (the library's first rows
// tab, which Plex, Jellyfin and Emby read as its Recommended page).
func (e *Engine) pageKeyFor(ctx context.Context, section string) core.PageKey {
	if section == "" || section == surfHome {
		return core.PageHome
	}
	if k := core.PageKey(section); k.Valid() {
		return k
	}
	if id, ok := parseLibrarySection(section); ok {
		tab := "recommended"
		if e.opts.LibraryRowsTab != nil {
			if t := e.opts.LibraryRowsTab(ctx, core.LibraryID(id)); t != "" {
				tab = t
			}
		}
		return core.LibraryPage(core.LibraryID(id), tab)
	}
	return core.PageHome
}

// parseLibrarySection parses "library:<id>" (an app's library request).
func parseLibrarySection(s string) (int, bool) {
	raw, ok := strings.CutPrefix(s, "library:")
	if !ok || raw == "" || strings.Contains(raw, "/") {
		return 0, false
	}
	id, err := strconv.Atoi(raw)
	if err != nil || id <= 0 || strconv.Itoa(id) != raw {
		return 0, false
	}
	return id, true
}

func librarySectionName(id int) string {
	if id <= 0 {
		return ""
	}
	return "library:" + strconv.Itoa(id)
}
