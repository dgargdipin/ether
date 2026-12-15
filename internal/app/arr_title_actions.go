package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func (c *librariesConsole) arrOptions(w http.ResponseWriter, r *http.Request) {
	var draft config.ArrIntegration
	if !decodeLibBody(w, r, &draft) {
		return
	}
	id := draft.ID
	if id == "" {
		id = "options"
	}
	row, err := arrDraft(c.app.cfg.Read(), id, draft)
	if err != nil {
		libError(w, http.StatusBadRequest, err.Error())
		return
	}
	options, err := collections.ReadArrOptions(r.Context(), row)
	if err != nil {
		libError(w, http.StatusBadGateway, err.Error())
		return
	}
	libJSON(w, http.StatusOK, options)
}

type arrTitleRequest struct {
	TitleKey   string `json:"titleKey"`
	Connection string `json:"connection"`
	Season     *int   `json:"season,omitempty"`
	Episode    *int   `json:"episode,omitempty"`
	Monitored  *bool  `json:"monitored,omitempty"`
}

type arrTitleFact struct {
	Connection string                   `json:"connection"`
	Name       string                   `json:"name"`
	Kind       string                   `json:"kind"`
	Writable   bool                     `json:"writable"`
	CanAdd     bool                     `json:"canAdd"`
	Member     bool                     `json:"member"`
	Monitored  bool                     `json:"monitored"`
	FileIssue  string                   `json:"fileIssue,omitempty"`
	Libraries  []string                 `json:"libraries,omitempty"`
	Downloaded bool                     `json:"downloaded"`
	Profile    string                   `json:"profile,omitempty"`
	Tags       []string                 `json:"tags,omitempty"`
	Seasons    []collections.ArrSeason  `json:"seasons,omitempty"`
	Episodes   []collections.ArrEpisode `json:"episodes,omitempty"`
}

func (a *App) arrTitle(ctx context.Context, key string) (*core.Title, error) {
	parsed, err := core.ParseRatingKey(key)
	if err != nil || a.catalog == nil {
		return nil, core.ErrNotFound
	}
	title, err := a.catalog.Get(ctx, parsed)
	if errors.Is(err, core.ErrNotFound) {
		title, err = a.catalog.StoredTitle(ctx, parsed)
	}
	if err != nil {
		return nil, err
	}
	if title == nil || (title.Type != core.TypeMovie && title.Type != core.TypeShow) {
		return nil, core.ErrNotFound
	}
	return title, nil
}

func (a *App) storedArrItem(ctx context.Context, row config.ArrIntegration, key core.RatingKey) (collections.ArrItem, error) {
	var item collections.ArrItem
	var data string
	err := a.db.QueryRowContext(ctx, `SELECT data FROM arr_titles WHERE source_id=? AND key=? AND arr_url=? ORDER BY arr_id LIMIT 1`,
		core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix+row.ID), int64(key), row.URL).Scan(&data)
	if err != nil {
		return item, err
	}
	err = json.Unmarshal([]byte(data), &item)
	return item, err
}

func (a *App) getArrTitleFacts(ctx context.Context, key string) ([]arrTitleFact, error) {
	title, err := a.arrTitle(ctx, key)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	libraryNames := map[string][]string{}
	if a.libraries != nil {
		libraries, err := a.libraries.ListCurrent(ctx)
		if err != nil {
			return nil, err
		}
		for _, library := range libraries {
			if library.ArrBacked() {
				source := library.Sources[0]
				libraryNames[source] = append(libraryNames[source], library.Name)
			}
		}
	}
	out := []arrTitleFact{}
	for _, row := range a.cfg.Read().ArrIntegrations {
		if row.Disabled || row.MediaType() != string(title.Type) {
			continue
		}
		fact := arrTitleFact{Connection: row.ID, Name: row.Name, Kind: row.Kind, Writable: row.Mode == "full", Libraries: libraryNames[core.ArrCatalogueSourcePrefix+row.ID]}
		item, err := a.storedArrItem(ctx, row, title.Key)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			fact.CanAdd = fact.Writable && row.RootFolder != "" && row.QualityProfileID > 0 &&
				(row.Kind == "radarr" && title.IDs.TMDB > 0 || row.Kind == "sonarr" && title.IDs.TVDB > 0)
		case err != nil:
			return nil, err
		default:
			fact.Member = true
			fact.Monitored = item.Monitored
			fact.Downloaded = item.HasFile || item.Statistics.EpisodeFileCount > 0
			if fact.Downloaded {
				fact.FileIssue = a.localTitleFileIssue(ctx, row, title)
			}
			fact.Seasons = item.Seasons
			if row.Kind == "sonarr" && fact.Writable {
				fact.Episodes, _ = collections.ReadArrEpisodes(ctx, row, item.ID)
			}
			fact.Profile, fact.Tags = collections.ArrItemLabels(ctx, row, item)
		}
		out = append(out, fact)
	}
	return out, nil
}

func (c *librariesConsole) arrTitleFacts(w http.ResponseWriter, r *http.Request) {
	var body arrTitleRequest
	if !decodeLibBody(w, r, &body) {
		return
	}
	facts, err := c.app.getArrTitleFacts(r.Context(), body.TitleKey)
	if err != nil {
		libError(w, http.StatusBadRequest, err.Error())
		return
	}
	libJSON(w, http.StatusOK, facts)
}

func (a *App) applyArrTitleAction(ctx context.Context, body arrTitleRequest) error {
	a.arrMu.Lock()
	defer a.arrMu.Unlock()
	row, ok := a.arrConnection(body.Connection)
	if !ok {
		return errors.New("This connection no longer exists")
	}
	if row.Mode != "full" {
		return errors.New("This connection is read only")
	}
	title, err := a.arrTitle(ctx, body.TitleKey)
	if err != nil {
		return err
	}
	if row.MediaType() != string(title.Type) {
		return errors.New("This connection does not support this title type")
	}
	item, err := a.storedArrItem(ctx, row, title.Key)
	if body.Season == nil && body.Episode == nil {
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		item, err = collections.AddArrTitle(ctx, row, *title)
	} else {
		if err != nil {
			return err
		}
		if row.Kind != "sonarr" || body.Monitored == nil || body.Season == nil || *body.Season < 0 {
			return errors.New("Choose a Sonarr season and monitoring state")
		}
		item, err = collections.ReadArrItem(ctx, row, item.ID)
		if err != nil {
			return err
		}
		if body.Episode == nil {
			err = collections.SetArrSeason(ctx, row, item, *body.Season, *body.Monitored)
		} else {
			err = setArrEpisodeMonitoring(ctx, row, item.ID, *body.Season, *body.Episode, *body.Monitored)
		}
		if errors.Is(err, collections.ErrArrSeasonEpisodes) {
			refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			updated, refreshErr := collections.ReadArrItem(refreshCtx, row, item.ID)
			if refreshErr == nil {
				refreshErr = a.refreshArrItem(refreshCtx, row, item.ID, updated, title)
			}
			if refreshErr != nil {
				return errors.Join(err, errors.New("Ether could not refresh the series"))
			}
			return err
		}
		if err != nil {
			return err
		}
		item, err = collections.ReadArrItem(ctx, row, item.ID)
	}
	if err != nil {
		return err
	}
	return a.refreshArrItem(ctx, row, item.ID, item, title)
}

func setArrEpisodeMonitoring(ctx context.Context, row config.ArrIntegration, id, season, number int, monitored bool) error {
	episodes, err := collections.ReadArrEpisodes(ctx, row, id)
	if err != nil {
		return err
	}
	for _, episode := range episodes {
		if episode.Season == season && episode.Number == number {
			return collections.SetArrEpisode(ctx, row, episode.ID, monitored)
		}
	}
	return errors.New("Sonarr could not find this episode")
}

func (c *librariesConsole) arrTitleAction(w http.ResponseWriter, r *http.Request) {
	if access, ok := admin.RequestAccess(r.Context()); !ok || !access.Owner {
		libError(w, http.StatusForbidden, "Owner access required")
		return
	}
	var body arrTitleRequest
	if !decodeLibBody(w, r, &body) {
		return
	}
	if err := c.app.applyArrTitleAction(r.Context(), body); err != nil {
		libError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
