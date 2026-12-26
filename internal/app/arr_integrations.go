package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/google/uuid"
)

func (c *librariesConsole) arrIntegrationsHandler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("GET /{$}", c.listArrIntegrations)
	mux.HandleFunc("POST /{$}", c.saveArrIntegration)
	mux.HandleFunc("POST /test", c.testArrIntegration)
	mux.HandleFunc("POST /options", c.arrOptions)
	mux.HandleFunc("POST /title", c.arrTitleAction)
	mux.HandleFunc("POST /title/state", c.arrTitleFacts)
	mux.HandleFunc("PUT /kind/{kind}", c.setArrKindEnabled)
	mux.HandleFunc("PUT /{connection}", c.saveArrIntegration)
	mux.HandleFunc("POST /{connection}/remove", c.deleteArrIntegration)
	mux.HandleFunc("DELETE /{connection}", c.deleteArrIntegration)
	return mux
}

func (a *App) arrConnection(source string) (config.ArrIntegration, bool) {
	id := strings.TrimPrefix(source, core.ArrCatalogueSourcePrefix)
	for _, row := range a.cfg.Read().ArrIntegrations {
		if row.ID == id && !row.Disabled {
			return row, true
		}
	}
	return config.ArrIntegration{}, false
}

type arrIntegrationDTO struct {
	config.ArrIntegration
	arrLiveStatus
	FolderError            string             `json:"folderError,omitempty"`
	ReadOnly               bool               `json:"readOnly,omitempty"`
	DownloadStatus         arrdownload.Status `json:"downloadStatus"`
	ManagedBy              string             `json:"managedBy,omitempty"`
	DefaultCompletedFolder string             `json:"defaultCompletedFolder,omitempty"`
}

func maskedArr(cfg config.Config, row config.ArrIntegration) arrIntegrationDTO {
	row.APIKey = admin.RedactedSecret
	locks := cfg.SourceFileLocks()
	dto := arrIntegrationDTO{ArrIntegration: row, ReadOnly: slices.Contains(locks.ArrIntegrations, row.ID)}
	if dto.ReadOnly {
		dto.ManagedBy = config.SourcesFileEnv
	}
	if slices.Contains(locks.ArrEnvironment, row.ID) {
		dto.ManagedBy = config.ArrIntegrationsEnv
	}
	return dto
}

func (a *App) arrDTO(ctx context.Context, cfg config.Config, row config.ArrIntegration) arrIntegrationDTO {
	dto := maskedArr(cfg, row)
	dto.arrLiveStatus = a.arrLiveStatus(ctx, row)
	dto.FolderError = a.arrFolderError(ctx, row)
	if a.arrDownloads != nil {
		dto.DownloadStatus = a.arrDownloads.Status(ctx, row.ID)
		dto.DefaultCompletedFolder = a.defaultArrCompletedFolder()
	}
	return dto
}

func (c *librariesConsole) listArrIntegrations(w http.ResponseWriter, r *http.Request) {
	cfg := c.app.cfg.Read()
	out := make([]arrIntegrationDTO, 0, len(cfg.ArrIntegrations))
	for _, row := range cfg.ArrIntegrations {
		out = append(out, c.app.arrDTO(r.Context(), cfg, row))
	}
	libJSON(w, http.StatusOK, out)
}

// arrDraft keeps an existing credential only when the destination stays put.
func arrDraft(cfg config.Config, id string, row config.ArrIntegration) (config.ArrIntegration, error) {
	row.ID = id
	for _, saved := range cfg.ArrIntegrations {
		if saved.ID != id {
			continue
		}
		if row.Mode == "" {
			// Older console clients do not include the integration settings.
			row.Mode = saved.Mode
			row.ArrSyncSettings = saved.ArrSyncSettings
			row.HandleDownloads = saved.HandleDownloads
			row.DownloadClient = saved.DownloadClient
		}
		if row.Kind != saved.Kind {
			return row, errors.New("The connection type cannot be changed")
		}
		if row.APIKey == "" || row.APIKey == admin.RedactedSecret {
			if strings.TrimRight(strings.TrimSpace(row.URL), "/") == saved.URL {
				row.APIKey = saved.APIKey
			}
		}
		break
	}
	err := row.Normalize()
	return row, err
}

func (c *librariesConsole) testArrIntegration(w http.ResponseWriter, r *http.Request) {
	var row config.ArrIntegration
	if !decodeLibBody(w, r, &row) {
		return
	}
	id := row.ID
	if id == "" {
		id = "test"
	}
	row, err := arrDraft(c.app.cfg.Read(), id, row)
	if err != nil {
		libError(w, http.StatusBadRequest, err.Error())
		return
	}
	count, err := collections.TestArr(r.Context(), row)
	if err != nil {
		libError(w, http.StatusBadGateway, err.Error())
		return
	}
	// Testing also checks which of the Arr's folders Ether can see.
	// Nothing is stored or created for a connection that may never
	// be saved; unseen folders are reported in plain words.
	out := map[string]any{"count": count}
	if disc, derr := c.app.computeArrDiscovery(r.Context(), row); derr == nil && len(disc.Unseen) > 0 {
		out["folderError"] = "Ether can't see " + row.Brand() + "'s folder " + strings.Join(disc.Unseen, ", ")
	}
	libJSON(w, http.StatusOK, out)
}

type arrEditError struct{ message string }

func (e arrEditError) Error() string { return e.message }

func (c *librariesConsole) saveArrIntegration(w http.ResponseWriter, r *http.Request) {
	c.changeArrIntegration(w, r, false)
}

func (c *librariesConsole) deleteArrIntegration(w http.ResponseWriter, r *http.Request) {
	c.changeArrIntegration(w, r, true)
}

func (c *librariesConsole) changeArrIntegration(w http.ResponseWriter, r *http.Request, deleting bool) {
	var draft config.ArrIntegration
	if !deleting && !decodeLibBody(w, r, &draft) {
		return
	}
	a := c.app
	id := r.PathValue("connection")
	creating := !deleting && r.Method == http.MethodPost
	if creating {
		id = uuid.NewString()
	}
	a.arrMu.Lock()
	locked := true
	unlockArr := func() {
		if locked {
			locked = false
			a.arrMu.Unlock()
		}
	}
	defer unlockArr()
	var saved, deleted config.ArrIntegration
	var registrations arrDeleteRegistrations
	edit := func(cfg *config.Config) error {
		if slices.Contains(cfg.SourceFileLocks().ArrIntegrations, id) {
			return arrEditError{"This connection is managed by the server configuration"}
		}
		i := slices.IndexFunc(cfg.ArrIntegrations, func(row config.ArrIntegration) bool { return row.ID == id })
		if !creating && i < 0 {
			return arrEditError{"This connection no longer exists"}
		}
		if deleting {
			cfg.ArrIntegrations = slices.Delete(cfg.ArrIntegrations, i, i+1)
			return nil
		}
		if creating {
			cfg.ArrIntegrations = append(cfg.ArrIntegrations, saved)
		} else {
			cfg.ArrIntegrations[i] = saved
		}
		return nil
	}
	ctx := r.Context()
	dialect := store.DialectOf(a.db)
	err := a.updateArrSettings(ctx, edit, func(tx *sql.Tx) error {
		if err := lockArrLibrarySources(ctx, tx); err != nil {
			return err
		}
		cfg := a.cfg.Read()
		if slices.Contains(cfg.SourceFileLocks().ArrIntegrations, id) {
			return nil // The settings edit reports the locked connection.
		}
		current := cfg.ArrIntegrations
		i := slices.IndexFunc(current, func(row config.ArrIntegration) bool { return row.ID == id })
		if !creating && i < 0 {
			return nil // The settings edit reports the missing connection.
		}
		if !deleting {
			var err error
			saved, err = arrDraft(cfg, id, draft)
			if err != nil {
				return arrEditError{err.Error()}
			}
			saved.Disabled = !creating && current[i].Disabled
			if err := recordArrServer(ctx, tx, saved); err != nil {
				return err
			}
			if creating {
				return nil
			}
		}
		if !deleting {
			if current[i].URL != saved.URL {
				if _, err := tx.ExecContext(ctx, `DELETE FROM arr_webhooks WHERE connection_id=? AND arr_url<>?`, id, saved.URL); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `DELETE FROM arr_node_roots WHERE connection_id=? AND arr_url=''`, id)
				return err
			}
			return nil
		}
		deleted = current[i]
		registrations = arrDeleteRegistrations{}
		if err := registrations.take(ctx, tx, id); err != nil {
			return err
		}
		replacement := replacementArrSource(arrServerAt(deleted.Kind, deleted.URL), slices.Delete(slices.Clone(current), i, i+1))
		if err := rewriteArrLibrarySources(ctx, tx, dialect, func(source string) (string, error) {
			if source == core.ArrCatalogueSourcePrefix+id {
				return replacement, nil
			}
			return source, nil
		}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM arr_reported_roots WHERE connection_id=?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM arr_node_roots WHERE connection_id=?`, id)
		return err
	})
	if deleting {
		unlockArr()
	}

	var invalid arrEditError
	switch {
	case errors.As(err, &invalid):
		libError(w, http.StatusBadRequest, invalid.Error())
	case err != nil:
		libError(w, http.StatusInternalServerError, "Could not save the connection")
	case deleting:
		if a.libraries != nil {
			a.libraries.SourcesChanged()
		}
		if a.catalog != nil {
			a.catalog.CatalogueSourcesChanged()
		}
		a.publishLibrarySections()
		a.wakeCatalogueSync()
		libJSON(w, http.StatusOK, a.cleanDeletedArr(ctx, deleted, registrations))
	default:
		if a.arrDownloads != nil {
			if _, err := a.db.ExecContext(ctx, `UPDATE arr_download_connections SET registration_at=0 WHERE connection_id=?`, id); err != nil && a.log != nil {
				a.log.Warn("could not schedule Arr download setup", "err", err)
			}
		}
		a.wakeCatalogueSync()
		if !saved.Disabled {
			if err := a.queueCatalogueSync(r.Context(), core.ArrCatalogueSourcePrefix+id); err != nil {
				a.log.Warn("could not schedule Arr connection refresh", "err", err)
			}
		}
		a.registerArrWebhook(r.Context(), saved)
		libJSON(w, http.StatusOK, a.arrDTO(r.Context(), a.cfg.Read(), saved))
	}
}

// Reapply the owner's edit against the winning version. The transaction
// callback only writes local state. Remote cleanup runs after it commits.
func (a *App) updateArrSettings(ctx context.Context, edit func(*config.Config) error, mutate func(*sql.Tx) error) error {
	const attempts = 8
	for attempt := 1; ; attempt++ {
		if a.clustered() {
			if err := a.cfg.RefreshShared(ctx); err != nil {
				return err
			}
		}
		committed, err := a.cfg.UpdateInTransaction(ctx, a.db, edit, mutate)
		if committed || !errors.Is(err, config.ErrSharedConflict) || attempt == attempts {
			return err
		}
	}
}

// setArrKindEnabled pauses or resumes all saved instances without changing
// credentials, membership, or the IDs stored in libraries.
func (c *librariesConsole) setArrKindEnabled(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if kind != "radarr" && kind != "sonarr" {
		libError(w, http.StatusBadRequest, "Choose Radarr or Sonarr")
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeLibBody(w, r, &body) {
		return
	}
	if body.Enabled == nil {
		libError(w, http.StatusBadRequest, "Choose whether to enable the integration")
		return
	}
	a := c.app
	a.arrMu.Lock()
	defer a.arrMu.Unlock()
	var resumed []string
	err := a.cfg.Update(func(cfg *config.Config) error {
		resumed = nil
		locks := cfg.SourceFileLocks().ArrIntegrations
		found := false
		for i := range cfg.ArrIntegrations {
			row := &cfg.ArrIntegrations[i]
			if row.Kind != kind {
				continue
			}
			found = true
			if slices.Contains(locks, row.ID) {
				return arrEditError{"This connection is managed by the server configuration"}
			}
			if row.Disabled && *body.Enabled {
				resumed = append(resumed, row.ID)
			}
			row.Disabled = !*body.Enabled
		}
		if !found {
			return arrEditError{"This connection no longer exists"}
		}
		return nil
	})
	var invalid arrEditError
	switch {
	case errors.As(err, &invalid):
		libError(w, http.StatusBadRequest, invalid.Error())
	case err != nil:
		libError(w, http.StatusInternalServerError, "Could not save the connection")
	default:
		a.wakeCatalogueSync()
		for _, id := range resumed {
			if err := a.queueCatalogueSync(r.Context(), core.ArrCatalogueSourcePrefix+id); err != nil {
				a.log.Warn("could not schedule Arr connection refresh", "err", err)
			}
		}
		c.listArrIntegrations(w, r)
	}
}

func (a *App) requestArrSync(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := a.arrConnection(id); !ok {
		libError(w, http.StatusConflict, "This connection no longer exists")
		return
	}
	if err := a.queueCatalogueSync(r.Context(), id); err != nil {
		libError(w, http.StatusInternalServerError, "Could not schedule a refresh")
		return
	}
	libJSON(w, http.StatusAccepted, map[string]bool{"running": true})
}
