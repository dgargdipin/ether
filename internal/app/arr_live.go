package app

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const arrWebhookRoute = "/ether/arr/webhook/"

func init() {
	const migration = `
CREATE TABLE arr_webhooks (
 connection_id TEXT PRIMARY KEY, secret TEXT NOT NULL, arr_url TEXT NOT NULL,
 notification_id BIGINT NOT NULL DEFAULT 0, callback TEXT NOT NULL DEFAULT '', last_event BIGINT NOT NULL DEFAULT 0,
 active BIGINT NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE arr_titles (
 source_id TEXT NOT NULL, arr_id BIGINT NOT NULL, key BIGINT NOT NULL, arr_url TEXT NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(source_id,arr_id)
);
CREATE INDEX arr_titles_key ON arr_titles(key);
`
	store.Register("arr_sync", 1, migration)
	store.RegisterDialect("arr_sync", 1, store.Postgres, migration)
}

type arrLiveStatus struct {
	Live      bool   `json:"live"`
	LastEvent int64  `json:"lastEvent,omitempty"`
	LiveError string `json:"liveError,omitempty"`
}

func (a *App) arrLiveStatus(ctx context.Context, row config.ArrIntegration) arrLiveStatus {
	var s arrLiveStatus
	var active int
	if row.Mode != "full" {
		return s
	}
	if a.db != nil {
		_ = a.db.QueryRowContext(ctx, `SELECT active,last_event,last_error FROM arr_webhooks WHERE connection_id=?`, row.ID).Scan(&active, &s.LastEvent, &s.LiveError)
	}
	s.Live = active == 1 && !row.Disabled
	if arrCallback(row) == "" {
		s.LiveError = "Set the Ether address for live updates"
	}
	return s
}

func arrCallback(row config.ArrIntegration) string {
	base := row.WebhookBaseURL
	if base == "" {
		base = config.EnvPublicURL()
	}
	if base == "" {
		return ""
	}
	return base + arrWebhookRoute + row.ID
}

// Webhook credentials live in the database so mounted connections can use
// the same registration on every restart.
func (a *App) registerArrWebhook(ctx context.Context, row config.ArrIntegration) {
	callback := arrCallback(row)
	if row.Mode != "full" || callback == "" || row.Disabled || a.db == nil {
		return
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return
	}
	_, err := a.db.ExecContext(ctx, `INSERT INTO arr_webhooks(connection_id,secret,arr_url) VALUES(?,?,?) ON CONFLICT DO NOTHING`, row.ID, hex.EncodeToString(random[:]), row.URL)
	if err != nil {
		return
	}
	var secret, previousCallback, arrURL string
	var id int
	if err := a.db.QueryRowContext(ctx, `SELECT secret,arr_url,notification_id,callback FROM arr_webhooks WHERE connection_id=?`, row.ID).Scan(&secret, &arrURL, &id, &previousCallback); err != nil {
		return
	}
	active, message := 0, "This connection still has a live update notification on its previous server"
	if row.URL == arrURL {
		savedID, err := collections.RegisterArrWebhook(ctx, row, callback, previousCallback, secret, id)
		if err != nil {
			message = err.Error()
		} else {
			active, message, id, previousCallback = 1, "", savedID, callback
		}
	}
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = a.db.ExecContext(storeCtx, `UPDATE arr_webhooks SET active=?,last_error=?,notification_id=?,callback=? WHERE connection_id=?`, active, message, id, previousCallback, row.ID)
}

func (a *App) removeArrWebhook(ctx context.Context, row config.ArrIntegration) error {
	if a.db == nil {
		return nil
	}
	var secret, callback, arrURL string
	var id int
	err := a.db.QueryRowContext(ctx, `SELECT secret,arr_url,notification_id,callback FROM arr_webhooks WHERE connection_id=?`, row.ID).Scan(&secret, &arrURL, &id, &callback)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if arrURL != row.URL {
		return errors.New("Restore the previous Arr address to remove its live update notification")
	}
	if err := collections.RemoveArrWebhook(ctx, row, callback, secret, id); err != nil {
		return err
	}
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err = a.db.ExecContext(storeCtx, `DELETE FROM arr_webhooks WHERE connection_id=?`, row.ID)
	return err
}

type arrEvent struct {
	Type  string `json:"eventType"`
	Movie struct {
		ID int `json:"id"`
	} `json:"movie"`
	Series struct {
		ID int `json:"id"`
	} `json:"series"`
}

func (a *App) receiveArrEvent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("connection")
	row, ok := a.arrConnection(id)
	if !ok || row.Mode != "full" {
		http.NotFound(w, r)
		return
	}
	username, secret, basic := r.BasicAuth()
	var expected string
	if !basic || username != "ether" || len(secret) != 64 ||
		a.db.QueryRowContext(ctx, `SELECT secret FROM arr_webhooks WHERE connection_id=?`, id).Scan(&expected) != nil ||
		subtle.ConstantTimeCompare([]byte(expected), []byte(secret)) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="Ether Arr"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var event arrEvent
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if event.Type == "Test" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	itemID := event.Movie.ID
	if row.Kind == "sonarr" {
		itemID = event.Series.ID
	}
	switch event.Type {
	case "Grab", "Download", "Rename", "MovieAdded", "MovieDelete", "MovieFileDelete", "SeriesAdd", "SeriesDelete", "EpisodeFileDelete":
	default:
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if itemID <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	pending := queuedArrEvent{connection: row, itemID: itemID, event: event.Type}
	if !a.arrMu.TryLock() {
		// An Arr can deliver a webhook while serving our Add request. Acknowledge
		// it without waiting on the lock held by that same request.
		select {
		case a.arrEvents <- pending:
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}
	defer a.arrMu.Unlock()
	w.WriteHeader(a.applyArrEvent(ctx, pending))
}

type queuedArrEvent struct {
	connection config.ArrIntegration
	itemID     int
	event      string
}

func (a *App) drainArrEvents(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case event := <-a.arrEvents:
			a.arrMu.Lock()
			if ctx.Err() == nil {
				a.applyArrEvent(ctx, event)
			}
			a.arrMu.Unlock()
		}
	}
}

// applyArrEvent runs with arrMu held, so overlapping events and snapshot
// commits cannot replace this title with stale membership.
func (a *App) applyArrEvent(parent context.Context, pending queuedArrEvent) int {
	row, itemID := pending.connection, pending.itemID
	current, ok := a.arrConnection(row.ID)
	if !ok || !reflect.DeepEqual(current, row) {
		return http.StatusNotFound
	}
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	var item collections.ArrItem
	var err error
	if pending.event != "MovieDelete" && pending.event != "SeriesDelete" {
		item, err = collections.ReadArrItem(ctx, row, itemID)
		if collections.ArrNotFound(err) {
			err = nil
		}
	}
	if err == nil {
		err = a.refreshArrItem(ctx, row, itemID, item, nil)
	}
	if err != nil {
		if a.log != nil {
			a.log.Warn("Arr live update failed", "connection", row.ID, "item", itemID, "err", err)
		}
		_, _ = a.db.ExecContext(parent, `UPDATE arr_webhooks SET last_error=? WHERE connection_id=?`, "Could not apply the last live update", row.ID)
		return http.StatusBadGateway
	}
	_, _ = a.db.ExecContext(ctx, `UPDATE arr_webhooks SET last_event=?,last_error='' WHERE connection_id=?`, time.Now().Unix(), row.ID)
	return http.StatusNoContent
}

func (a *App) refreshArrItem(ctx context.Context, row config.ArrIntegration, id int, item collections.ArrItem, title *core.Title) error {
	if a.catalog == nil || a.collections == nil {
		return errors.New("Catalogue unavailable")
	}
	if item.ID > 0 && title == nil {
		res, err := a.collections.ResolveArrItems(ctx, row, []collections.ArrItem{item})
		if err != nil {
			return err
		}
		if len(res.Titles) > 0 {
			title = &res.Titles[0]
		}
	}
	var data []byte
	if title != nil {
		filesCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		_ = collections.ReadArrFiles(filesCtx, row, &item)
		cancel()
		if err := a.catalog.UpsertCollectionTitles(ctx, []core.Title{*title}); err != nil {
			return err
		}
		var err error
		data, err = json.Marshal(item)
		if err != nil {
			return err
		}
	}
	key := core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix + row.ID)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previous int64
	err = tx.QueryRowContext(ctx, `SELECT key FROM arr_titles WHERE source_id=? AND arr_id=?`, key, id).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if item.ID > 0 && title == nil {
		return errors.New("Could not match the Arr title to the catalogue")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM arr_titles WHERE source_id=? AND arr_id=?`, key, id); err != nil {
		return err
	}
	var delta int64
	if title != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES(?,?,?,?,?)`, key, id, int64(title.Key), row.URL, string(data)); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?) ON CONFLICT DO NOTHING`, key, int64(title.Key))
		if err != nil {
			return err
		}
		delta, err = res.RowsAffected()
		if err != nil {
			return err
		}
	}
	if previous != 0 && (title == nil || previous != int64(title.Key)) {
		res, err := tx.ExecContext(ctx, `DELETE FROM libraries_catalogue_members WHERE source_id=? AND key=? AND NOT EXISTS (SELECT 1 FROM arr_titles WHERE source_id=? AND key=?)`, key, previous, key, previous)
		if err != nil {
			return err
		}
		deleted, err := res.RowsAffected()
		if err != nil {
			return err
		}
		delta -= deleted
	}
	if delta != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE libraries_catalogue_state SET item_count=item_count+? WHERE source_id=?`, delta, key); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if a.arrRevision == nil {
		a.arrRevision = make(map[string]uint64)
	}
	a.arrRevision[row.ID]++
	a.catalog.CatalogueSourcesChanged()
	if a.resolver != nil {
		a.resolver.InvalidateDetailVariants()
	}
	return nil
}

func replaceArrTitles(ctx context.Context, tx *sql.Tx, source, arrURL string, titles []core.Title, items []collections.ArrItem) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM arr_titles WHERE source_id=?`, source); err != nil {
		return err
	}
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
	for _, item := range items {
		key := tmdb[item.TMDB]
		if key == 0 {
			key = tvdb[item.TVDB]
		}
		if key == 0 {
			key = imdb[item.IMDB]
		}
		if key == 0 || item.ID <= 0 {
			continue
		}
		data, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES(?,?,?,?,?) ON CONFLICT(source_id,arr_id) DO UPDATE SET key=excluded.key,arr_url=excluded.arr_url,data=excluded.data`, source, item.ID, int64(key), arrURL, string(data)); err != nil {
			return err
		}
	}
	return nil
}

// The leader retries failed registrations after Ether's listener is up.
func (a *App) reconcileArrWebhooks(ctx context.Context, initial bool) {
	for _, row := range a.cfg.Read().ArrIntegrations {
		if ctx.Err() != nil {
			return
		}
		if row.Disabled {
			continue
		}
		a.arrMu.Lock()
		current, ok := a.arrConnection(row.ID)
		if ok && current.Mode == "full" && (initial || !a.arrLiveStatus(ctx, current).Live) {
			a.registerArrWebhook(ctx, current)
		}
		if ok && current.Mode == "readonly" && initial {
			if err := a.removeArrWebhook(ctx, current); err != nil && a.log != nil {
				a.log.Warn("could not remove the previous Arr webhook", "connection", row.ID, "err", err)
			}
		}
		a.arrMu.Unlock()
	}
}
