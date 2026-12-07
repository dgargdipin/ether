package collections

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const arrDetailLimit = 8 << 20

type ArrHTTPError struct {
	Brand  string
	Status int
}

func (e ArrHTTPError) Error() string {
	return fmt.Sprintf("%s returned HTTP %d", e.Brand, e.Status)
}

func ArrNotFound(err error) bool {
	var status ArrHTTPError
	return errors.As(err, &status) && status.Status == http.StatusNotFound
}

func arrJSON(ctx context.Context, a config.ArrIntegration, method, resource string, body, target any) error {
	data, err := arrRequest(ctx, a, method, a.URL+"/api/v3/"+resource, body, arrDetailLimit)
	if err != nil || target == nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("%s returned an invalid response", a.Brand())
	}
	return nil
}

type ArrFile struct {
	ID           int    `json:"id"`
	Path         string `json:"path"`
	RelativePath string `json:"relativePath"`
}

type ArrSeason struct {
	Number    int  `json:"seasonNumber"`
	Monitored bool `json:"monitored"`
}

type ArrEpisode struct {
	TVDB      int64 `json:"tvdbId,omitempty"`
	ID        int   `json:"id"`
	Season    int   `json:"seasonNumber"`
	Number    int   `json:"episodeNumber"`
	FileID    int   `json:"episodeFileId"`
	Monitored bool  `json:"monitored"`
}

func ReadArrItem(ctx context.Context, a config.ArrIntegration, id int) (ArrItem, error) {
	var item ArrItem
	err := arrJSON(ctx, a, http.MethodGet, a.Resource()+"/"+strconv.Itoa(id), nil, &item)
	if err == nil && item.ID != id {
		err = fmt.Errorf("%s returned an unexpected title", a.Brand())
	}
	return item, err
}

func ReadArrEpisodes(ctx context.Context, a config.ArrIntegration, series int) ([]ArrEpisode, error) {
	var out []ArrEpisode
	err := arrJSON(ctx, a, http.MethodGet, "episode?seriesId="+strconv.Itoa(series), nil, &out)
	return out, err
}

func ReadArrEpisodeFiles(ctx context.Context, a config.ArrIntegration, series int) ([]ArrFile, error) {
	var out []ArrFile
	err := arrJSON(ctx, a, http.MethodGet, "episodefile?seriesId="+strconv.Itoa(series), nil, &out)
	return out, err
}

type ArrOption struct {
	ID    int    `json:"id"`
	Name  string `json:"name,omitempty"`
	Label string `json:"label,omitempty"`
	Path  string `json:"path,omitempty"`
}

type ArrOptions struct {
	Roots    []ArrOption `json:"roots"`
	Profiles []ArrOption `json:"profiles"`
	Tags     []ArrOption `json:"tags"`
}

func ReadArrOptions(ctx context.Context, a config.ArrIntegration) (ArrOptions, error) {
	var out ArrOptions
	for _, resource := range []struct {
		name string
		dst  *[]ArrOption
	}{{"rootfolder", &out.Roots}, {"qualityprofile", &out.Profiles}, {"tag", &out.Tags}} {
		if err := arrJSON(ctx, a, http.MethodGet, resource.name, nil, resource.dst); err != nil {
			return out, err
		}
	}
	return out, nil
}

func arrEtherTag(ctx context.Context, a config.ArrIntegration) (int, error) {
	var tags []ArrOption
	if err := arrJSON(ctx, a, http.MethodGet, "tag", nil, &tags); err != nil {
		return 0, err
	}
	for _, tag := range tags {
		if tag.Label == "ether" && tag.ID > 0 {
			return tag.ID, nil
		}
	}
	var tag ArrOption
	err := arrJSON(ctx, a, http.MethodPost, "tag", map[string]string{"label": "ether"}, &tag)
	if err == nil && tag.ID <= 0 {
		err = errors.New("Could not create the Ether tag")
	}
	return tag.ID, err
}

func AddArrTitle(ctx context.Context, a config.ArrIntegration, title core.Title) (ArrItem, error) {
	if a.RootFolder == "" || a.QualityProfileID <= 0 {
		return ArrItem{}, errors.New("Set a root folder and quality profile for this connection")
	}
	if title.Type != core.MediaType(a.MediaType()) {
		return ArrItem{}, errors.New("This connection does not support this title type")
	}
	term := "tmdb:" + strconv.FormatInt(title.IDs.TMDB, 10)
	if a.Kind == "sonarr" {
		if title.IDs.TVDB <= 0 {
			return ArrItem{}, errors.New("This show has no TVDB ID")
		}
		term = "tvdb:" + strconv.FormatInt(title.IDs.TVDB, 10)
	} else if title.IDs.TMDB <= 0 {
		return ArrItem{}, errors.New("This movie has no TMDB ID")
	}
	var candidates []json.RawMessage
	if err := arrJSON(ctx, a, http.MethodGet, a.Resource()+"/lookup?term="+url.QueryEscape(term), nil, &candidates); err != nil {
		return ArrItem{}, err
	}
	for _, candidate := range candidates {
		var item ArrItem
		if json.Unmarshal(candidate, &item) != nil ||
			(a.Kind == "sonarr" && item.TVDB != title.IDs.TVDB) ||
			(a.Kind == "radarr" && item.TMDB != title.IDs.TMDB) {
			continue
		}
		if item.ID > 0 {
			return ReadArrItem(ctx, a, item.ID)
		}
		tag, err := arrEtherTag(ctx, a)
		if err != nil {
			return ArrItem{}, err
		}
		var body map[string]any
		if err := json.Unmarshal(candidate, &body); err != nil {
			return ArrItem{}, err
		}
		delete(body, "id")
		delete(body, "path")
		body["qualityProfileId"] = a.QualityProfileID
		body["rootFolderPath"] = a.RootFolder
		tags := slices.Clone(a.TagIDs)
		if !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
		body["tags"] = tags
		body["monitored"] = true
		if a.Kind == "sonarr" {
			monitor := a.Monitor
			if monitor == "" {
				monitor = "all"
			}
			body["seasonFolder"] = a.SeasonFolder
			body["addOptions"] = map[string]any{"monitor": monitor, "searchForMissingEpisodes": true}
		} else {
			body["addOptions"] = map[string]bool{"searchForMovie": true}
		}
		err = arrJSON(ctx, a, http.MethodPost, a.Resource(), body, &item)
		if err == nil && item.ID <= 0 {
			err = errors.New("The added title had no Arr ID")
		}
		return item, err
	}
	return ArrItem{}, fmt.Errorf("%s could not find this title", a.Brand())
}

func SetArrSeason(ctx context.Context, a config.ArrIntegration, item ArrItem, season int, monitored bool) error {
	if !slices.ContainsFunc(item.Seasons, func(s ArrSeason) bool { return s.Number == season }) {
		return errors.New("Sonarr could not find this season")
	}
	episodes, err := ReadArrEpisodes(ctx, a, item.ID)
	if err != nil {
		return err
	}
	if err := arrJSON(ctx, a, http.MethodPost, "seasonpass", map[string]any{
		"series": []any{map[string]any{"id": item.ID, "seasons": []ArrSeason{{Number: season, Monitored: monitored}}}},
	}, nil); err != nil {
		return err
	}
	// Season Pass without a series-wide monitor option changes just the season
	// flag. Apply the same flag to its existing episodes in a single request.
	var ids []int
	for _, ep := range episodes {
		if ep.Season == season && ep.Monitored != monitored {
			ids = append(ids, ep.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return setArrEpisodes(ctx, a, ids, monitored)
}

func SetArrEpisode(ctx context.Context, a config.ArrIntegration, episode int, monitored bool) error {
	return setArrEpisodes(ctx, a, []int{episode}, monitored)
}

func setArrEpisodes(ctx context.Context, a config.ArrIntegration, ids []int, monitored bool) error {
	return arrJSON(ctx, a, http.MethodPut, "episode/monitor", map[string]any{
		"episodeIds": ids, "monitored": monitored,
	}, nil)
}

type arrNotification struct {
	ID                  int                    `json:"id"`
	Name                string                 `json:"name"`
	Implementation      string                 `json:"implementation"`
	ConfigContract      string                 `json:"configContract"`
	Fields              []arrNotificationField `json:"fields"`
	OnGrab              bool                   `json:"onGrab"`
	OnDownload          bool                   `json:"onDownload"`
	OnUpgrade           bool                   `json:"onUpgrade"`
	OnRename            bool                   `json:"onRename"`
	OnMovieAdded        bool                   `json:"onMovieAdded,omitempty"`
	OnMovieDelete       bool                   `json:"onMovieDelete,omitempty"`
	OnMovieFileDelete   bool                   `json:"onMovieFileDelete,omitempty"`
	OnSeriesAdd         bool                   `json:"onSeriesAdd,omitempty"`
	OnSeriesDelete      bool                   `json:"onSeriesDelete,omitempty"`
	OnEpisodeFileDelete bool                   `json:"onEpisodeFileDelete,omitempty"`
}

type arrNotificationField struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

func arrWebhookName(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return fmt.Sprintf("Ether (%x)", digest[:8])
}

func RegisterArrWebhook(ctx context.Context, a config.ArrIntegration, callback, previousCallback, secret string, registeredID int) (int, error) {
	name := arrWebhookName(secret)
	existing, err := findArrWebhook(ctx, a, name, previousCallback, registeredID)
	if err != nil {
		return 0, err
	}
	n := arrNotification{ID: existing, Name: name, Implementation: "Webhook", ConfigContract: "WebhookSettings",
		OnGrab: true, OnDownload: true, OnUpgrade: true, OnRename: true,
		Fields: []arrNotificationField{{"url", callback}, {"method", 1}, {"username", "ether"}, {"password", secret}},
	}
	if a.Kind == "sonarr" {
		n.OnSeriesAdd, n.OnSeriesDelete, n.OnEpisodeFileDelete = true, true, true
	} else {
		n.OnMovieAdded, n.OnMovieDelete, n.OnMovieFileDelete = true, true, true
	}
	if n.ID > 0 {
		return n.ID, arrJSON(ctx, a, http.MethodPut, "notification/"+strconv.Itoa(n.ID), n, nil)
	}
	var created arrNotification
	err = arrJSON(ctx, a, http.MethodPost, "notification", n, &created)
	if err == nil && created.ID <= 0 {
		err = errors.New("The live update notification had no Arr ID")
	}
	return created.ID, err
}

func findArrWebhook(ctx context.Context, a config.ArrIntegration, name, callback string, registeredID int) (int, error) {
	var notifications []arrNotification
	if err := arrJSON(ctx, a, http.MethodGet, "notification", nil, &notifications); err != nil {
		return 0, err
	}
	for _, n := range notifications {
		if n.Implementation != "Webhook" || n.ID <= 0 {
			continue
		}
		if n.Name == name {
			return n.ID, nil
		}
		// Allow the owner to rename the notification. Match the saved ID and
		// its old callback to guard against an ID that the Arr has since reused.
		if n.ID == registeredID && callback != "" &&
			slices.ContainsFunc(n.Fields, func(field arrNotificationField) bool { return field.Name == "url" && field.Value == callback }) {
			return n.ID, nil
		}
	}
	return 0, nil
}

func RemoveArrWebhook(ctx context.Context, a config.ArrIntegration, callback, secret string, registeredID int) error {
	id, err := findArrWebhook(ctx, a, arrWebhookName(secret), callback, registeredID)
	if err != nil || id <= 0 {
		return err
	}
	err = arrJSON(ctx, a, http.MethodDelete, "notification/"+strconv.Itoa(id), nil, nil)
	if ArrNotFound(err) {
		return nil
	}
	return err
}

// ArrItemLabels uses the server's labels when reachable and retains IDs when
// its options cannot be read.
func ArrItemLabels(ctx context.Context, a config.ArrIntegration, item ArrItem) (string, []string) {
	var profiles, tags []ArrOption
	if item.QualityProfileID > 0 {
		_ = arrJSON(ctx, a, http.MethodGet, "qualityprofile", nil, &profiles)
	}
	if len(item.Tags) != 0 {
		_ = arrJSON(ctx, a, http.MethodGet, "tag", nil, &tags)
	}
	label := func(options []ArrOption, id int) string {
		for _, option := range options {
			if option.ID == id {
				return option.Name + option.Label
			}
		}
		return strconv.Itoa(id)
	}
	profile := ""
	if item.QualityProfileID > 0 {
		profile = label(profiles, item.QualityProfileID)
	}
	out := make([]string, 0, len(item.Tags))
	for _, id := range item.Tags {
		out = append(out, label(tags, id))
	}
	return profile, out
}

type ArrEpisodePath struct {
	TVDB    int64  `json:"tvdbId,omitempty"`
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
	Path    string `json:"path"`
}

// ReadArrFiles joins the Sonarr file IDs to their episodes on refresh.
func ReadArrFiles(ctx context.Context, a config.ArrIntegration, item *ArrItem) error {
	item.EpisodePaths = nil
	if a.ArrPath == "" || a.Kind != "sonarr" || item.ID <= 0 || item.Statistics.EpisodeFileCount == 0 {
		return nil
	}
	files, err := ReadArrEpisodeFiles(ctx, a, item.ID)
	if err != nil {
		return err
	}
	episodes, err := ReadArrEpisodes(ctx, a, item.ID)
	if err != nil {
		return err
	}
	paths := make(map[int]string, len(files))
	for _, file := range files {
		paths[file.ID] = ArrFilePath(item.Path, file)
	}
	for _, episode := range episodes {
		if p := paths[episode.FileID]; episode.FileID > 0 && p != "" {
			item.EpisodePaths = append(item.EpisodePaths, ArrEpisodePath{TVDB: episode.TVDB, Season: episode.Season, Episode: episode.Number, Path: p})
		}
	}
	return nil
}

func ArrFilePath(folder string, file ArrFile) string {
	if file.Path != "" {
		return file.Path
	}
	if folder == "" || file.RelativePath == "" {
		return ""
	}
	return folder + "/" + file.RelativePath
}
