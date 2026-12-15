package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// This timestamp marks a queued or active pass in the shared catalogue state.
// It remains due if the leader changes before the pass completes.
const arrCatalogueSyncing = -1

var errArrCatalogueSave = errors.New("Could not save changes")

func arrCatalogueTimeout(count int) time.Duration {
	return min(30*time.Minute, 5*time.Minute+time.Duration(count)*250*time.Millisecond)
}

type arrCatalogueOptions struct {
	deadline func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	resolve  func(context.Context, config.ArrIntegration, []collections.ArrItem) (collections.CatalogueSync, error)
}

type arrCataloguePass struct {
	connection config.ArrIntegration
	items      []collections.ArrItem
	next       int
	keys       map[core.RatingKey]bool
	arrIDs     map[int]bool
	liveItems  map[int]core.RatingKey // zero for a removal, guarded by arrMu
}

func (a *App) syncArrCatalogue(ctx context.Context, id string, row config.ArrIntegration, pass *arrCataloguePass, opts arrCatalogueOptions) (continuation *arrCataloguePass, err error) {
	key := core.CatalogueSourceStorageKey(id)
	newPass := pass == nil || !reflect.DeepEqual(pass.connection, row)
	if newPass {
		pass = &arrCataloguePass{connection: row, keys: map[core.RatingKey]bool{}, arrIDs: map[int]bool{}, liveItems: map[int]core.RatingKey{}}
		a.arrMu.Lock()
		if a.arrSweeps == nil {
			a.arrSweeps = make(map[string]*arrCataloguePass)
		}
		a.arrSweeps[row.ID] = pass
		a.arrMu.Unlock()
	}
	defer func() {
		if continuation == nil {
			a.arrMu.Lock()
			delete(a.arrSweeps, row.ID)
			a.arrMu.Unlock()
		}
	}()
	if newPass {
		if _, err := a.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_state(source_id,refreshed,item_count) VALUES(?,?,0)
			ON CONFLICT(source_id) DO UPDATE SET refreshed=excluded.refreshed,listed=0,last_error=''`, key, arrCatalogueSyncing); err != nil {
			return nil, fmt.Errorf("%w: %w", errArrCatalogueSave, err)
		}
		items, err := collections.ReadArrCatalogue(ctx, row)
		if err != nil {
			return nil, err
		}
		pass.items = items
		if _, err := a.db.ExecContext(ctx, `UPDATE libraries_catalogue_state SET listed=?,item_count=0 WHERE source_id=?`, len(items), key); err != nil {
			return nil, fmt.Errorf("%w: %w", errArrCatalogueSave, err)
		}
	}

	work, cancel := opts.deadline(ctx, arrCatalogueTimeout(len(pass.items)))
	defer cancel()
	for {
		end := min(pass.next+collections.ArrCatalogueBatchSize, len(pass.items))
		var res collections.CatalogueSync
		err := work.Err()
		if err == nil && end > pass.next {
			res, err = opts.resolve(work, row, pass.items[pass.next:end])
		}
		timedOut := errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
		if err != nil && !timedOut {
			return nil, err
		}
		complete := !timedOut && end == len(pass.items)
		current, err := a.saveArrCatalogueBatch(ctx, id, key, pass, res, timedOut, complete)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errArrCatalogueSave, err)
		}
		if !current || complete {
			if current && complete {
				// The fresh snapshot is the evidence folder
				// discovery checks known files against.
				if _, derr := a.discoverArrLocalRoots(ctx, row); derr != nil && a.log != nil {
					a.log.Warn("could not check the Arr folders yet", "connection", row.ID, "err", derr)
				}
			}
			return nil, nil
		}
		if timedOut {
			return pass, nil
		}
		pass.next = end
	}
}

func (a *App) saveArrCatalogueBatch(ctx context.Context, id, key string, pass *arrCataloguePass, res collections.CatalogueSync, partial, complete bool) (bool, error) {
	titles := slices.DeleteFunc(res.Titles, func(t core.Title) bool {
		return t.Key == 0 || string(t.Type) != pass.connection.MediaType()
	})
	tmdb, tvdb, imdb := map[int64]core.RatingKey{}, map[int64]core.RatingKey{}, map[string]core.RatingKey{}
	for _, t := range titles {
		if t.IDs.TMDB > 0 {
			tmdb[t.IDs.TMDB] = t.Key
		}
		if t.IDs.TVDB > 0 {
			tvdb[t.IDs.TVDB] = t.Key
		}
		if t.IDs.IMDB != "" {
			imdb[t.IDs.IMDB] = t.Key
		}
	}
	// Live updates and snapshot commits are serialized. Keep the webhook's
	// newer state for its item while continuing to work through the list.
	a.arrMu.Lock()
	defer a.arrMu.Unlock()
	if current, ok := a.arrConnection(id); !ok || !reflect.DeepEqual(current, pass.connection) {
		return false, nil
	}
	var members, mappings, incompleteMappings [][]any
	snapshotKeys := make(map[core.RatingKey]bool)
	for _, item := range res.ArrItems {
		title := tmdb[item.TMDB]
		if title == 0 {
			title = tvdb[item.TVDB]
		}
		if title == 0 {
			title = imdb[strings.TrimSpace(item.IMDB)]
		}
		if title == 0 || item.ID <= 0 {
			continue
		}
		_, live := pass.liveItems[item.ID]
		// Another Arr item can still support the same catalogue title.
		snapshotKeys[title] = snapshotKeys[title] || !live
		if live {
			continue
		}
		if pass.arrIDs[item.ID] {
			continue
		}
		data, err := json.Marshal(item)
		if err != nil {
			return false, err
		}
		if !partial {
			pass.arrIDs[item.ID] = true
		}
		mapping := []any{key, item.ID, int64(title), pass.connection.URL, string(data)}
		if item.EpisodeReadFailed && !partial {
			incompleteMappings = append(incompleteMappings, mapping)
		} else {
			mappings = append(mappings, mapping)
		}
	}
	matched := len(pass.keys)
	for _, t := range titles {
		if current, mapped := snapshotKeys[t.Key]; mapped && !current {
			continue
		}
		if !pass.keys[t.Key] {
			matched++
			members = append(members, []any{key, int64(t.Key)})
		}
		if !partial {
			pass.keys[t.Key] = true
		}
	}
	writeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := a.catalog.UpsertCollectionTitles(writeCtx, titles); err != nil {
		return false, err
	}
	tx, err := a.db.BeginTx(writeCtx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := insertArrBatch(writeCtx, tx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES `, ` ON CONFLICT DO NOTHING`, members); err != nil {
		return false, err
	}
	mappingConflict := arrMappingConflict(a.db, false)
	if partial {
		// This batch will be retried. Keep any existing Sonarr file
		// information while the interrupted file lookups are incomplete.
		mappingConflict = ` ON CONFLICT DO NOTHING`
	}
	if err := insertArrBatch(writeCtx, tx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES `, mappingConflict, mappings); err != nil {
		return false, err
	}
	if err := insertArrBatch(writeCtx, tx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES `, arrMappingConflict(a.db, true), incompleteMappings); err != nil {
		return false, err
	}
	refreshed := int64(arrCatalogueSyncing)
	if complete {
		for arrID, title := range pass.liveItems {
			pass.arrIDs[arrID] = true
			if title != 0 {
				pass.keys[title] = true
			}
		}
		if err := pruneArrCatalogue(writeCtx, tx, "libraries_catalogue_members", "key", key, pass.keys); err != nil {
			return false, err
		}
		if err := pruneArrCatalogue(writeCtx, tx, "arr_titles", "arr_id", key, pass.arrIDs); err != nil {
			return false, err
		}
		if err := tx.QueryRowContext(writeCtx, `SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id=?`, key).Scan(&matched); err != nil {
			return false, err
		}
		refreshed = time.Now().Unix()
	}
	if _, err := tx.ExecContext(writeCtx, `UPDATE libraries_catalogue_state SET refreshed=?,item_count=?,listed=?,last_error='' WHERE source_id=?`, refreshed, matched, len(pass.items), key); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if len(members) > 0 || len(mappings) > 0 || len(incompleteMappings) > 0 || complete {
		a.catalog.QueueLibraryMembershipRefresh(key)
	}
	return true, nil
}

func arrMappingConflict(db *sql.DB, preserveEpisodePaths bool) string {
	data := "excluded.data"
	if preserveEpisodePaths {
		// Keep the file snapshot for this title on this server while still saving fresh
		// series metadata. With no saved paths, use the incoming data.
		var saved, merged string
		if store.DialectOf(db) == store.Postgres {
			saved = "arr_titles.data::jsonb->'etherEpisodePaths'"
			merged = "jsonb_set(excluded.data::jsonb,'{etherEpisodePaths}'," + saved + ")::text"
		} else {
			saved = "json_extract(arr_titles.data,'$.etherEpisodePaths')"
			merged = "json_set(excluded.data,'$.etherEpisodePaths'," + saved + ")"
		}
		data = "CASE WHEN arr_titles.arr_url=excluded.arr_url AND arr_titles.key=excluded.key AND " + saved + " IS NOT NULL THEN " + merged + " ELSE excluded.data END"
	}
	return " ON CONFLICT(source_id,arr_id) DO UPDATE SET key=excluded.key,arr_url=excluded.arr_url,data=" + data
}

func insertArrBatch(ctx context.Context, tx *sql.Tx, prefix, suffix string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	groups := make([]string, 0, len(rows))
	args := make([]any, 0, len(rows)*len(rows[0]))
	group := "(" + store.Placeholders(len(rows[0])) + ")"
	for _, row := range rows {
		groups = append(groups, group)
		args = append(args, row...)
	}
	_, err := tx.ExecContext(ctx, prefix+strings.Join(groups, ",")+suffix, args...)
	return err
}

func pruneArrCatalogue[K ~int | ~int64](ctx context.Context, tx *sql.Tx, table, column, source string, keep map[K]bool) error {
	rows, err := tx.QueryContext(ctx, "SELECT "+column+" FROM "+table+" WHERE source_id=?", source)
	if err != nil {
		return err
	}
	defer rows.Close()
	var stale []any
	for rows.Next() {
		var id K
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if !keep[id] {
			stale = append(stale, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for batch := range slices.Chunk(stale, 250) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE source_id=? AND "+column+" IN ("+store.Placeholders(len(batch))+")", append([]any{source}, batch...)...); err != nil {
			return err
		}
	}
	return nil
}
