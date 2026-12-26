package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stremio"
)

const tvdbCatalogueLimit = 100

func materializedCatalogueSource(id string) bool {
	return id == "tvdb" || core.IsArrCatalogueSource(id) || core.IsIPTVCatalogueSource(id) || strings.HasPrefix(id, "stremio:") || strings.HasPrefix(id, core.ListCatalogueSourcePrefix)
}

type forceCatalogueSyncKey struct{}

func withForceCatalogueSync(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceCatalogueSyncKey{}, true)
}

func isForceCatalogueSync(ctx context.Context) bool {
	v, _ := ctx.Value(forceCatalogueSyncKey{}).(bool)
	return v
}

func (a *App) catalogueSourceType(ctx context.Context, id string) (string, error) {
	ref, err := a.resolveCatalogueSource(ctx, id)
	return ref.typ, err
}

// catalogueSourceRef is what a catalogue source id resolves to: its media
// type and, for a plugin list, the list-source kind it syncs through and
// the name the owner knows it by.
type catalogueSourceRef struct {
	arr          config.ArrIntegration
	iptvProvider string
	parameters   *core.CollectionSource
	typ          string
	kind         string
	label        string
	// limit is how many titles one sync reads: the list's grant in the
	// plugin's limits.
	limit int
}

func (r catalogueSourceRef) supportsMediaType(mt core.MediaType) bool {
	if strings.HasPrefix(r.typ, "plugin:") {
		return false
	}
	if mt == "" {
		return true
	}
	if r.iptvProvider != "" {
		return mt == core.TypeMovie || mt == core.TypeShow
	}
	return r.typ == string(mt)
}

// resolveCatalogueSource resolves a catalogue source id. A plugin list
// ("stremio:<plugin>:<catalog key>") resolves through the plugin's
// CatalogueLists, the same list the console offers, so a source the owner
// can attach always syncs through a list-source kind the plugin registers.
// Errors name the source and say why it can't be used.
func (a *App) resolveCatalogueSource(ctx context.Context, id string) (catalogueSourceRef, error) {
	if id == string(core.MetadataManual) || id == "tmdb-movies" {
		return catalogueSourceRef{typ: "movie"}, nil
	}
	if id == "tmdb-tv" {
		return catalogueSourceRef{typ: "show"}, nil
	}
	if id == "tvdb" {
		return catalogueSourceRef{typ: "show", limit: tvdbCatalogueLimit}, nil
	}
	if strings.HasPrefix(id, core.ListCatalogueSourcePrefix) {
		media, source, err := decodeLibrarySource(id)
		if err != nil {
			return catalogueSourceRef{}, err
		}
		return catalogueSourceRef{typ: media, parameters: &source, limit: collections.LibrarySourceLimit}, nil
	}
	if core.IsArrCatalogueSource(id) {
		if connection, ok := a.arrConnection(id); ok {
			return catalogueSourceRef{typ: connection.MediaType(), arr: connection}, nil
		}
		return catalogueSourceRef{}, errors.New("This connection no longer exists")
	}
	if providerID, ok := core.IPTVCatalogueProviderID(id); ok {
		src, found, err := a.iptvVODSource(ctx, providerID)
		if err != nil {
			return catalogueSourceRef{}, fmt.Errorf("could not check IPTV provider: %w", err)
		}
		if !found {
			return catalogueSourceRef{}, errors.New("This IPTV provider no longer exists")
		}
		if src.Disabled {
			return catalogueSourceRef{}, errors.New("This IPTV provider is turned off")
		}
		if !src.VOD {
			return catalogueSourceRef{}, errors.New("Turn on Use for movies & shows for this IPTV provider")
		}
		return catalogueSourceRef{iptvProvider: providerID, label: src.Name}, nil
	}
	parts := strings.SplitN(id, ":", 3)
	if len(parts) != 3 || (parts[0] != "plugin" && parts[0] != "stremio") {
		return catalogueSourceRef{}, fmt.Errorf("unknown catalogue source %q", id)
	}
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return catalogueSourceRef{}, fmt.Errorf("catalogue source %q can't be used because plugins are not running on this server", id)
	}
	rec, err := a.pluginsRT.mgr.Get(ctx, parts[1])
	if errors.Is(err, plugins.ErrNotFound) {
		return catalogueSourceRef{}, fmt.Errorf("the plugin %q that provided this catalogue source is not installed", parts[1])
	}
	if err != nil {
		return catalogueSourceRef{}, fmt.Errorf("couldn't read the plugin %q: %w", parts[1], err)
	}
	if !rec.Enabled {
		return catalogueSourceRef{}, fmt.Errorf("%s is turned off; turn it on in Plugins to use its catalogue sources", rec.Name)
	}
	if parts[0] == "plugin" {
		kind, service, named := strings.Cut(parts[2], ":")
		if e := rec.Manifest.EffectiveEther(); e != nil {
			for _, k := range e.Contributes.MediaKinds {
				if k.Key != kind {
					continue
				}
				if !named && k.Library.CatalogueField == "" {
					return catalogueSourceRef{typ: "plugin:" + id}, nil
				}
				if named && k.Library.CatalogueField != "" && slices.ContainsFunc(e.Contributes.Integrations, func(d plugins.ContentIntegration) bool {
					return d.Key == service && d.Role == "catalog" && slices.Contains(d.MediaKinds, kind)
				}) {
					return catalogueSourceRef{typ: "plugin:" + id}, nil
				}
			}
		}
		return catalogueSourceRef{}, fmt.Errorf("%s no longer offers the catalogue source %q", rec.Name, parts[2])
	}
	cl, ok := rec.Manifest.CatalogueList(parts[2])
	if !ok {
		return catalogueSourceRef{}, fmt.Errorf("%s no longer offers this list; it may have changed in an update", rec.Name)
	}
	typ := "movie"
	if cl.Catalog.Type == stremio.TypeSeries {
		typ = "show"
	}
	name := cl.Catalog.Name
	if name == "" {
		name = cl.Label
		if key, ok := strings.CutPrefix(name, "$t:"); ok {
			name, _ = a.pluginsRT.mgr.ResolveText(ctx, rec.ID, key, "en")
		}
	}
	label := rec.Name
	if name = strings.TrimSpace(name); name != "" {
		label = fmt.Sprintf("%s (%s)", name, rec.Name)
	}
	ref := catalogueSourceRef{typ: typ, kind: extend.PluginID(rec.ID, cl.List), label: label}
	if ls, ok := rec.Manifest.ListSource(cl.List); ok {
		ref.limit = a.pluginsRT.mgr.GrantedListItems(rec.ID, ls)
	}
	return ref, nil
}
func (a *App) validateCatalogueSources(ctx context.Context, lib core.Library, ids []string) error {
	if (len(ids) == 0 && lib.Source != core.LibraryCatalog) || len(ids) > 32 {
		return fmt.Errorf("choose between one and 32 catalogue sources")
	}
	if lib.Source == core.LibraryCollection {
		return fmt.Errorf("change the collection source from library settings")
	}
	if lib.Source == core.LibraryBuiltin {
		fixed := libraries.TMDBMoviesSource
		if lib.ID == core.LibraryShows {
			fixed = libraries.TMDBShowsSource
		}
		if !slices.Contains(ids, fixed) {
			return fmt.Errorf("keep the built-in catalogue source")
		}
	}
	typ := lib.MediaType
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return fmt.Errorf("duplicate catalogue source")
		}
		seen[id] = true
		if core.IsFolderSource(id) {
			if lib.IsPluginBacked() || !slices.Contains(lib.Sources, id) {
				return fmt.Errorf("choose a folder in this library")
			}
			continue
		}
		ref, err := a.resolveCatalogueSource(ctx, id)
		if err != nil {
			return err
		}
		if lib.Source == core.LibraryPlugin {
			_, named := core.PluginCatalogueSourceKey(id, lib.PluginID, lib.KindKey)
			if !named && (len(ids) != 1 || id != "plugin:"+lib.PluginID+":"+lib.KindKey) {
				return fmt.Errorf("choose catalogue sources from this library's content kind")
			}
		} else if !ref.supportsMediaType(typ) {
			return fmt.Errorf("choose sources with the same media type")
		}
	}
	return nil
}

// catalogueSyncSlots is how many catalogue lists sync at once, so one big
// list never holds up its siblings.
const catalogueSyncSlots = 2

// catalogueSyncTimeout bounds one list sync: 30 seconds per 500 titles
// it may read, so a list granted 2,000 titles gets the time to page
// through them and a small list still fails fast.
func catalogueSyncTimeout(limit int) time.Duration {
	n := (limit + plugins.DefaultListItems - 1) / plugins.DefaultListItems
	return time.Duration(max(n, 1)) * 30 * time.Second
}

// One loader per App. A list never synced (or whose last sync failed)
// loads on first use; a list synced before serves its stored titles and
// refreshes in the background once stale (an hour old, or its granted
// size changed), so no viewer request waits on a remote list. Lists sync
// independently, at most catalogueSyncSlots at a time, each under a
// timeout that grows with its granted size, so one failing or huge list
// never blocks sibling lists in the same library. How many titles a list
// reads is its grant in the plugin's limits.
func (a *App) wireCatalogueSources() {
	if a.collections == nil {
		a.wireCatalogueSourcesWithArr(arrCatalogueOptions{})
		return
	}
	a.wireCatalogueSourcesWithArr(arrCatalogueOptions{
		deadline: context.WithTimeout,
		resolve:  a.collections.ResolveArrCatalogueBatch,
	})
}

func (a *App) wireCatalogueSourcesWithArr(arrOptions arrCatalogueOptions) {
	a.catalogueWake = make(chan struct{}, 1)
	if a.catalog == nil {
		return
	}
	appCtx, stopSyncs := context.WithCancel(context.Background())
	slots := make(chan struct{}, catalogueSyncSlots)
	type sourceFailure struct {
		at  time.Time
		err error
	}
	var mu sync.Mutex
	var background backgroundGroup
	startSync := func(run func()) bool {
		mu.Lock()
		defer mu.Unlock()
		if appCtx.Err() != nil {
			return false
		}
		background.start(run)
		return true
	}
	a.arrEvents = make(chan queuedArrEvent, 64)
	background.start(func() { a.drainArrEvents(appCtx) })
	a.closers = append(a.closers, func() {
		mu.Lock()
		stopSyncs()
		mu.Unlock()
		background.Wait()
	})
	failures := map[string]sourceFailure{}
	type sourceSync struct {
		done chan struct{}
		err  error
	}
	inflight := map[string]*sourceSync{}
	arrPasses := map[string]*arrCataloguePass{}
	recentFailure := func(id string) error {
		mu.Lock()
		defer mu.Unlock()
		if f, ok := failures[id]; ok && time.Since(f.at) < time.Minute {
			return f.err
		}
		return nil
	}
	storeError := func(parent context.Context, id string, err error, firstLoad bool) {
		errCtx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		key := core.CatalogueSourceStorageKey(id)
		if core.IsArrCatalogueSource(id) {
			reason := err.Error()
			if errors.Is(err, errArrCatalogueSave) {
				reason = errArrCatalogueSave.Error()
				if a.log != nil {
					a.log.Warn("could not save Arr catalogue", "source", id, "err", err)
				}
			}
			_, _ = a.db.ExecContext(errCtx, `INSERT INTO libraries_catalogue_state(source_id,refreshed,item_count,last_error) VALUES(?,0,0,?)
				ON CONFLICT(source_id) DO UPDATE SET refreshed=0,last_error=excluded.last_error,
				item_count=(SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id=excluded.source_id)`, key, reason)
			return
		}
		if firstLoad {
			_, _ = a.db.ExecContext(errCtx, `INSERT INTO libraries_catalogue_state(source_id,refreshed,item_count,last_error) VALUES(?,0,0,?) ON CONFLICT(source_id) DO UPDATE SET refreshed=0,last_error=excluded.last_error`, key, err.Error())
			return
		}
		_, _ = a.db.ExecContext(errCtx, `INSERT INTO libraries_catalogue_state(source_id,refreshed,item_count,last_error) VALUES(?,0,0,?) ON CONFLICT(source_id) DO UPDATE SET last_error=excluded.last_error`, key, err.Error())
	}
	// recordError keeps the error for the owner. A first load clears
	// refreshed so the next use retries; a background refresh leaves the
	// stored titles serving and retries in the background.
	//
	// No viewer waits on the error: when a library open found it, it is
	// stored detached, as a background turn, after the open returns.
	recordError := func(parent context.Context, id string, err error, firstLoad bool) {
		if !core.ReadRequest(parent) && store.QueryStatsFrom(parent) == nil {
			storeError(context.WithoutCancel(parent), id, err, firstLoad)
			return
		}
		detached := store.MaintenanceWrite(store.DetachQueryStats(context.WithoutCancel(parent)))
		startSync(func() { storeError(detached, id, err, firstLoad) })
	}
	readState := func(ctx context.Context, id string) (refreshed int64, limit int) {
		_ = a.db.QueryRowContext(ctx, `SELECT refreshed,item_limit FROM libraries_catalogue_state WHERE source_id=?`, core.CatalogueSourceStorageKey(id)).Scan(&refreshed, &limit)
		return refreshed, limit
	}
	fresh := func(refreshed int64, limit int, ref catalogueSourceRef) bool {
		return refreshed > 0 && time.Since(time.Unix(refreshed, 0)) < time.Hour && (ref.limit == 0 || limit == ref.limit)
	}
	write := func(ctx context.Context, id string, ref catalogueSourceRef, res collections.CatalogueSync) error {
		unique := make([]core.Title, 0, len(res.Titles))
		seen := map[core.RatingKey]bool{}
		for _, title := range res.Titles {
			if title.Type == core.MediaType(ref.typ) && title.Key != 0 && (ref.parameters != nil || id == string(core.MetadataTVDB) || title.IDs.TMDB > 0) && !seen[title.Key] {
				seen[title.Key] = true
				unique = append(unique, title)
			}
		}
		writeCtx, writeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer writeCancel()
		if err := a.catalog.UpsertCollectionTitles(writeCtx, unique); err != nil {
			return err
		}
		tx, err := a.db.BeginTx(writeCtx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		key := core.CatalogueSourceStorageKey(id)
		err = replaceCatalogueMembers(writeCtx, tx, store.DialectOf(a.db), key, unique)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(writeCtx, `INSERT INTO libraries_catalogue_state(source_id,refreshed,item_count,last_error,listed,item_limit) VALUES(?,?,?,'',?,?) ON CONFLICT(source_id) DO UPDATE SET refreshed=excluded.refreshed,item_count=excluded.item_count,last_error='',listed=excluded.listed,item_limit=excluded.item_limit`, key, time.Now().Unix(), len(unique), res.Listed, ref.limit); err != nil {
			return err
		}
		if err = tx.Commit(); err == nil {
			a.catalog.CatalogueSourcesChanged()
		}
		return err
	}
	runSync := func(ctx context.Context, id string, ref catalogueSourceRef, force, firstLoad bool) error {
		if !force {
			if err := recentFailure(id); err != nil {
				return err
			}
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		defer func() { <-slots }()
		if !force {
			if refreshed, limit := readState(ctx, id); fresh(refreshed, limit, ref) {
				return nil
			}
		}
		var err error
		arr := core.IsArrCatalogueSource(id)
		if arr {
			mu.Lock()
			pass := arrPasses[id]
			delete(arrPasses, id)
			mu.Unlock()
			pass, err = a.syncArrCatalogue(ctx, id, ref.arr, pass, arrOptions)
			if pass != nil {
				mu.Lock()
				arrPasses[id] = pass
				mu.Unlock()
				a.wakeCatalogueSync()
			}
		} else if core.IsIPTVCatalogueSource(id) {
			err = a.syncIPTVCatalogue(ctx, id, ref.iptvProvider)
		} else {
			itemCtx, cancel := context.WithTimeout(ctx, catalogueSyncTimeout(ref.limit))
			defer cancel()
			var res collections.CatalogueSync
			switch {
			case id == string(core.MetadataTVDB):
				res.Titles, res.Listed, err = a.catalog.TVDBSourceTitles(itemCtx, ref.limit)
			case ref.parameters != nil && a.collections != nil:
				res, err = a.collections.GatherLibrarySource(itemCtx, *ref.parameters, ref.typ)
			case a.collections != nil:
				res, err = a.collections.GatherCatalogueSource(itemCtx, ref.kind, ref.label, ref.typ)
			default:
				err = fmt.Errorf("catalogue sources unavailable")
			}
			if err == nil {
				err = write(ctx, id, ref, res)
			}
		}
		mu.Lock()
		if err != nil {
			failures[id] = sourceFailure{at: time.Now(), err: err}
		} else {
			delete(failures, id)
		}
		mu.Unlock()
		if err != nil && appCtx.Err() == nil && (!arr || ctx.Err() == nil) {
			recordError(ctx, id, err, firstLoad)
		}
		return err
	}
	// Every viewer, including the one that starts a first load, can
	// stop waiting without cancelling the shared work.
	syncSource := func(ctx context.Context, id string, ref catalogueSourceRef, force, firstLoad bool) error {
		for {
			mu.Lock()
			op, busy := inflight[id]
			if !busy {
				op = &sourceSync{done: make(chan struct{})}
				inflight[id] = op
			}
			mu.Unlock()
			if !busy {
				run := func(syncCtx context.Context) {
					op.err = runSync(syncCtx, id, ref, force, firstLoad)
					mu.Lock()
					delete(inflight, id)
					close(op.done)
					mu.Unlock()
				}
				if firstLoad && !force {
					if !startSync(func() {
						syncCtx, cancel := context.WithTimeout(appCtx, 10*time.Minute)
						defer cancel()
						run(syncCtx)
					}) {
						mu.Lock()
						op.err = appCtx.Err()
						delete(inflight, id)
						close(op.done)
						mu.Unlock()
					}
				} else {
					run(ctx)
					return op.err
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-op.done:
				if !force {
					return op.err
				}
			}
		}
	}
	var queuedRefreshes sync.Map
	var loadSources func(context.Context, []string) error
	loadSources = func(ctx context.Context, ids []string) error {
		force := isForceCatalogueSync(ctx)
		var (
			wg        sync.WaitGroup
			resMu     sync.Mutex
			succeeded int
			firstErr  error
		)
		result := func(err error) {
			resMu.Lock()
			defer resMu.Unlock()
			if err == nil {
				succeeded++
			} else if firstErr == nil {
				firstErr = err
			}
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				break
			}
			if !materializedCatalogueSource(id) {
				result(nil)
				continue
			}
			if !force && scheduledCatalogueSource(id) {
				// The leader refreshes these even when nobody browses. Both
				// initial load and refresh serve the stored snapshot here.
				result(nil)
				continue
			}
			if !force && (core.PublishedAvailability(ctx) || store.CatalogueRead(ctx)) {
				// Browse the committed membership while the existing source
				// loader refreshes it on the service's lifetime.
				if _, queued := queuedRefreshes.LoadOrStore(id, struct{}{}); !queued {
					if !startSync(func() {
						defer queuedRefreshes.Delete(id)
						bg, cancel := context.WithTimeout(appCtx, 10*time.Minute)
						defer cancel()
						_ = loadSources(bg, []string{id})
					}) {
						queuedRefreshes.Delete(id)
					}
				}
				result(nil)
				continue
			}
			resolveCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			ref, err := a.resolveCatalogueSource(resolveCtx, id)
			var refreshed int64
			var limit int
			if err == nil {
				refreshed, limit = readState(resolveCtx, id)
			}
			cancel()
			if ctx.Err() != nil {
				break
			}
			if err != nil {
				recordError(ctx, id, err, true)
				result(err)
				continue
			}
			if !force && fresh(refreshed, limit, ref) {
				result(nil)
				continue
			}
			if !force && refreshed > 0 && id != string(core.MetadataTVDB) {
				// Stale but synced before: serve what is stored and refresh
				// in the background.
				startSync(func() {
					bg, bgCancel := context.WithTimeout(appCtx, 10*time.Minute)
					defer bgCancel()
					_ = syncSource(bg, id, ref, false, false)
				})
				result(nil)
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				// TheTVDB is refreshed in this open library's context only.
				// Keep the recorded membership if a refresh fails.
				if id == string(core.MetadataTVDB) && !force && refreshed > 0 {
					if core.ReadRequest(ctx) {
						// Opening a library never writes: the refresh
						// runs detached while the stored titles serve.
						startSync(func() {
							bg, bgCancel := context.WithTimeout(appCtx, 10*time.Minute)
							defer bgCancel()
							_ = syncSource(bg, id, ref, false, false)
						})
					} else {
						_ = syncSource(ctx, id, ref, false, false)
					}
					result(nil)
					return
				}
				result(syncSource(ctx, id, ref, force, !scheduledCatalogueSource(id)))
			}()
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return err
		}
		if firstErr != nil && succeeded == 0 {
			return firstErr
		}
		return nil
	}
	a.catalog.SetCatalogueSourceLoader(loadSources)
}

func replaceCatalogueMembers(ctx context.Context, tx *sql.Tx, dialect store.Dialect, id string, titles []core.Title) error {
	if err := store.LockKey(ctx, dialect, tx, "catalogue-members:"+id); err != nil {
		return err
	}
	wanted := make(map[core.RatingKey]bool, len(titles))
	for _, title := range titles {
		wanted[title.Key] = true
	}
	rows, err := tx.QueryContext(ctx, "SELECT key FROM libraries_catalogue_members WHERE source_id=?", id)
	if err != nil {
		return err
	}
	var removed []int64
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		if wanted[key] {
			delete(wanted, key)
		} else {
			removed = append(removed, int64(key))
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	added := make([]int64, 0, len(wanted))
	for _, title := range titles {
		if wanted[title.Key] {
			added = append(added, int64(title.Key))
			delete(wanted, title.Key)
		}
	}
	if len(added)+len(removed) == 0 {
		return nil
	}

	keys := "SELECT q.value AS key FROM json_each(?) q"
	if dialect == store.Postgres {
		keys = "SELECT CAST(q.value AS BIGINT) AS key FROM json_array_elements_text(CAST(? AS JSON)) q(value)"
	}
	apply := func() error {
		if len(removed) != 0 {
			payload, err := json.Marshal(removed)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM libraries_catalogue_members WHERE source_id=? AND key IN ("+keys+")", id, string(payload)); err != nil {
				return err
			}
		}
		if len(added) != 0 {
			payload, err := json.Marshal(added)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) SELECT CAST(? AS TEXT),k.key FROM ("+keys+") AS k WHERE true ORDER BY k.key ON CONFLICT DO NOTHING", id, string(payload))
			return err
		}
		return nil
	}
	if dialect != store.SQLite {
		return apply()
	}
	if len(added)+len(removed) >= 16 {
		return networkindex.BatchCatalogueMembershipChanges(ctx, tx, "source:"+id, added, removed, apply)
	}
	if err := networkindex.BeginSQLitePresenceBatch(ctx, tx); err != nil {
		return err
	}
	if err := apply(); err != nil {
		return err
	}
	return networkindex.EndSQLitePresenceBatch(ctx, tx)
}
