package app

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/google/uuid"
)

func (c *librariesConsole) arrIntegrationsHandler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("GET /{$}", c.listArrIntegrations)
	mux.HandleFunc("POST /{$}", c.saveArrIntegration)
	mux.HandleFunc("POST /test", c.testArrIntegration)
	mux.HandleFunc("PUT /{connection}", c.saveArrIntegration)
	mux.HandleFunc("DELETE /{connection}", c.saveArrIntegration)
	return mux
}

func (a *App) arrConnection(source string) (config.ArrIntegration, bool) {
	id := strings.TrimPrefix(source, core.ArrCatalogueSourcePrefix)
	for _, row := range a.cfg.Read().ArrIntegrations {
		if row.ID == id {
			return row, true
		}
	}
	return config.ArrIntegration{}, false
}

type arrIntegrationDTO struct {
	config.ArrIntegration
	ReadOnly bool `json:"readOnly,omitempty"`
}

func maskedArr(cfg config.Config, row config.ArrIntegration) arrIntegrationDTO {
	row.APIKey = admin.RedactedSecret
	return arrIntegrationDTO{ArrIntegration: row, ReadOnly: slices.Contains(cfg.SourceFileLocks().ArrIntegrations, row.ID)}
}

func (c *librariesConsole) listArrIntegrations(w http.ResponseWriter, _ *http.Request) {
	cfg := c.app.cfg.Read()
	out := make([]arrIntegrationDTO, 0, len(cfg.ArrIntegrations))
	for _, row := range cfg.ArrIntegrations {
		out = append(out, maskedArr(cfg, row))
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
	libJSON(w, http.StatusOK, map[string]int{"count": count})
}

type arrEditError struct{ message string }

func (e arrEditError) Error() string { return e.message }

func (c *librariesConsole) saveArrIntegration(w http.ResponseWriter, r *http.Request) {
	var draft config.ArrIntegration
	if r.Method != http.MethodDelete && !decodeLibBody(w, r, &draft) {
		return
	}
	a := c.app
	id := r.PathValue("connection")
	creating := r.Method == http.MethodPost
	if creating {
		id = uuid.NewString()
	}
	a.arrMu.Lock()
	defer a.arrMu.Unlock()
	var saved config.ArrIntegration
	err := a.cfg.Update(func(cfg *config.Config) error {
		if slices.Contains(cfg.SourceFileLocks().ArrIntegrations, id) {
			return arrEditError{"This connection is managed by the server configuration"}
		}
		i := slices.IndexFunc(cfg.ArrIntegrations, func(row config.ArrIntegration) bool { return row.ID == id })
		if !creating && i < 0 {
			return arrEditError{"This connection no longer exists"}
		}
		if r.Method == http.MethodDelete {
			cfg.ArrIntegrations = slices.Delete(cfg.ArrIntegrations, i, i+1)
			return nil
		}
		var err error
		saved, err = arrDraft(*cfg, id, draft)
		if err != nil {
			return arrEditError{err.Error()}
		}
		if creating {
			cfg.ArrIntegrations = append(cfg.ArrIntegrations, saved)
		} else {
			cfg.ArrIntegrations[i] = saved
		}
		return nil
	})
	var invalid arrEditError
	switch {
	case errors.As(err, &invalid):
		libError(w, http.StatusBadRequest, invalid.Error())
	case err != nil:
		libError(w, http.StatusInternalServerError, "Could not save the connection")
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		if err := a.queueCatalogueSync(r.Context(), core.ArrCatalogueSourcePrefix+id); err != nil {
			a.log.Warn("could not schedule Arr connection refresh", "err", err)
		}
		libJSON(w, http.StatusOK, maskedArr(a.cfg.Read(), saved))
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
