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
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const arrWebhookRoute = "/ether/arr/webhook/"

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
	return a.removeArrWebhookAt(ctx, row, row)
}

func (a *App) removeArrWebhookAt(ctx context.Context, row, destination config.ArrIntegration) error {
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
	if destination.URL != row.URL {
		id = 0
	}
	if err := collections.RemoveArrWebhook(ctx, destination, callback, secret, id); err != nil {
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
		ID         int    `json:"id"`
		FolderPath string `json:"folderPath"`
	} `json:"movie"`
	Series struct {
		ID   int    `json:"id"`
		Path string `json:"path"`
	} `json:"series"`
	MovieFile     arrEventFile   `json:"movieFile"`
	EpisodeFile   arrEventFile   `json:"episodeFile"`
	Renamed       []arrEventFile `json:"renamedEpisodeFiles"`
	RenamedMovies []arrEventFile `json:"renamedMovieFiles"`
	DeletedFiles  []arrEventFile `json:"deletedFiles"`
}

type arrEventFile struct {
	Path                 string `json:"path"`
	PreviousPath         string `json:"previousPath"`
	RelativePath         string `json:"relativePath"`
	PreviousRelativePath string `json:"previousRelativePath"`
}

type arrFileMove struct{ from, to string }

func arrEventPath(folder, path, relativePath string) string {
	if path != "" {
		return slashArrPath(path)
	}
	if folder != "" && relativePath != "" {
		return strings.TrimRight(slashArrPath(folder), "/") + "/" + slashArrPath(relativePath)
	}
	return ""
}

func (e arrEvent) fileMoves() []arrFileMove {
	var moves []arrFileMove
	add := func(folder string, file arrEventFile) {
		from := arrEventPath(folder, file.PreviousPath, file.PreviousRelativePath)
		to := arrEventPath(folder, file.Path, file.RelativePath)
		if from != "" && to != "" && from != to {
			moves = append(moves, arrFileMove{from: from, to: to})
		}
	}
	for _, file := range e.Renamed {
		add(e.Series.Path, file)
	}
	for _, file := range e.RenamedMovies {
		add(e.Movie.FolderPath, file)
	}
	if e.Type == "Download" {
		folder, file := e.Movie.FolderPath, e.MovieFile
		if e.Series.ID > 0 {
			folder, file = e.Series.Path, e.EpisodeFile
		}
		if file.PreviousPath == "" && file.PreviousRelativePath == "" && len(e.DeletedFiles) == 1 {
			file.PreviousPath = arrEventPath(folder, e.DeletedFiles[0].Path, e.DeletedFiles[0].RelativePath)
		}
		add(folder, file)
	}
	return moves
}

// filePaths lists the Arr paths an event touched, so the local
// scanner can rescan just those folders. Import and upgrade both
// arrive as "Download"; rename and the delete events name the same
// files. A delete only starts the scanner's missing/two-strike
// path: the webhook alone never removes anything.
func (e arrEvent) filePaths() []string {
	var out []string
	add := func(p string) {
		if p != "" {
			out = append(out, p)
		}
	}
	join := func(folder, rel string) string {
		if folder == "" || rel == "" {
			return ""
		}
		return strings.TrimRight(slashArrPath(folder), "/") + "/" + slashArrPath(rel)
	}
	add(e.MovieFile.Path)
	add(join(e.Movie.FolderPath, e.MovieFile.RelativePath))
	add(e.EpisodeFile.Path)
	add(join(e.Series.Path, e.EpisodeFile.RelativePath))
	for _, f := range e.Renamed {
		add(f.Path)
		add(f.PreviousPath)
		add(join(e.Series.Path, f.RelativePath))
		add(join(e.Series.Path, f.PreviousRelativePath))
	}
	for _, f := range e.RenamedMovies {
		add(f.Path)
		add(f.PreviousPath)
		add(join(e.Movie.FolderPath, f.RelativePath))
		add(join(e.Movie.FolderPath, f.PreviousRelativePath))
	}
	if len(out) == 0 {
		add(e.Movie.FolderPath)
		add(e.Series.Path)
	}
	return out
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
	pending := queuedArrEvent{connection: row, itemID: itemID, event: event.Type, paths: event.filePaths(), moves: event.fileMoves()}
	for _, move := range pending.moves {
		pending.paths = append(pending.paths, move.from, move.to)
	}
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
	paths      []string
	moves      []arrFileMove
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
		err = a.refreshArrItemWithMoves(ctx, row, itemID, item, nil, pending.moves)
	}
	if err != nil {
		if a.log != nil {
			a.log.Warn("Arr live update failed", "connection", row.ID, "item", itemID, "err", err)
		}
		_, _ = a.db.ExecContext(parent, `UPDATE arr_webhooks SET last_error=? WHERE connection_id=?`, "Could not apply the last live update", row.ID)
		return http.StatusBadGateway
	}
	_, _ = a.db.ExecContext(ctx, `UPDATE arr_webhooks SET last_event=?,last_error='' WHERE connection_id=?`, time.Now().Unix(), row.ID)
	a.rescanArrEventFolders(parent, row, pending.paths)
	return http.StatusNoContent
}

func (a *App) refreshArrItem(ctx context.Context, row config.ArrIntegration, id int, item collections.ArrItem, title *core.Title) error {
	return a.refreshArrItemWithMoves(ctx, row, id, item, title, nil)
}

func (a *App) refreshArrItemWithMoves(ctx context.Context, row config.ArrIntegration, id int, item collections.ArrItem, title *core.Title, moves []arrFileMove) error {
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
		item.EpisodeReadFailed = collections.ReadArrFiles(filesCtx, row, &item) != nil
		cancel()
		for _, move := range moves {
			if sameArrPath(move.to, collections.ArrFilePath(item.Path, item.MovieFile)) && item.HasFile {
				item.MovieFile.PreviousPath = move.from
			}
			for i := range item.EpisodePaths {
				if sameArrPath(move.to, item.EpisodePaths[i].Path) {
					item.EpisodePaths[i].PreviousPath = move.from
				}
			}
		}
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
	var delta int64
	var titleKey core.RatingKey
	if title != nil {
		titleKey = title.Key
		if _, err := tx.ExecContext(ctx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES(?,?,?,?,?)`+
			arrMappingConflict(a.db, item.EpisodeReadFailed), key, id, int64(titleKey), row.URL, string(data)); err != nil {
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
	} else if _, err := tx.ExecContext(ctx, `DELETE FROM arr_titles WHERE source_id=? AND arr_id=?`, key, id); err != nil {
		return err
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
		if _, err := tx.ExecContext(ctx, `UPDATE libraries_catalogue_state SET item_count=item_count+? WHERE source_id=? AND refreshed<>?`, delta, key, arrCatalogueSyncing); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if pass := a.arrSweeps[row.ID]; pass != nil && reflect.DeepEqual(pass.connection, row) {
		pass.liveItems[id] = titleKey
	}
	a.catalog.QueueLibraryMembershipRefresh(key)
	if a.resolver != nil {
		a.resolver.InvalidateDetailVariants()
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
