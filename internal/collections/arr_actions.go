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

func decodeArrList[T any](data []byte, invalid error) ([]T, error) {
	var out []T
	if err := json.Unmarshal(data, &out); err != nil || out == nil {
		return nil, invalid
	}
	return out, nil
}

func readArrList[T any](ctx context.Context, a config.ArrIntegration, resource string, limit int64) ([]T, error) {
	data, err := arrRequest(ctx, a, http.MethodGet, a.URL+"/api/v3/"+resource, nil, limit)
	if err != nil {
		return nil, err
	}
	return decodeArrList[T](data, fmt.Errorf("%s returned an invalid response", a.Brand()))
}

type ArrFile struct {
	ID           int               `json:"id"`
	Path         string            `json:"path"`
	RelativePath string            `json:"relativePath"`
	PreviousPath string            `json:"etherPreviousPath,omitempty"`
	Size         int64             `json:"size"`
	Languages    *[]ArrLanguage    `json:"languages,omitempty"`
	Quality      *ArrFileQuality   `json:"quality,omitempty"`
	MediaInfo    *ArrFileMediaInfo `json:"mediaInfo,omitempty"`
}

type ArrLanguage struct {
	Name string `json:"name"`
}

type ArrFileQuality struct {
	Quality struct {
		Resolution int `json:"resolution"`
	} `json:"quality"`
}

type ArrFileMediaInfo struct {
	VideoDynamicRange     string `json:"videoDynamicRange,omitempty"`
	VideoDynamicRangeType string `json:"videoDynamicRangeType,omitempty"`
	VideoBitDepth         int    `json:"videoBitDepth,omitempty"`

	Resolution        string          `json:"resolution,omitempty"`
	Width             int             `json:"width,omitempty"`
	Height            int             `json:"height,omitempty"`
	VideoCodec        string          `json:"videoCodec,omitempty"`
	AudioCodec        string          `json:"audioCodec,omitempty"`
	AudioCodecs       json.RawMessage `json:"audioCodecs,omitempty"`
	AudioLanguages    json.RawMessage `json:"audioLanguages,omitempty"`
	Subtitles         json.RawMessage `json:"subtitles,omitempty"`
	SubtitleLanguages json.RawMessage `json:"subtitleLanguages,omitempty"`
	RunTime           json.RawMessage `json:"runTime,omitempty"`
	AudioChannels     float64         `json:"audioChannels,omitempty"`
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
	Runtime   int   `json:"runtime,omitempty"` // minutes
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
	return readArrList[ArrEpisode](ctx, a, "episode?seriesId="+strconv.Itoa(series), arrDetailLimit)
}

func ReadArrEpisodeFiles(ctx context.Context, a config.ArrIntegration, series int) ([]ArrFile, error) {
	return readArrList[ArrFile](ctx, a, "episodefile?seriesId="+strconv.Itoa(series), arrDetailLimit)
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

// ArrRootFolder is one root folder an Arr manages media under.
type ArrRootFolder struct {
	ID   int    `json:"id"`
	Path string `json:"path"`
}

// ReadArrRootFolders reads the connection's root folders (/api/v3/rootfolder).
func ReadArrRootFolders(ctx context.Context, a config.ArrIntegration) ([]ArrRootFolder, error) {
	out, err := readArrList[ArrRootFolder](ctx, a, "rootfolder", arrDetailLimit)
	if err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, r := range out {
		if r.Path != "" {
			kept = append(kept, r)
		}
	}
	return kept, nil
}

// ArrKnownFile is one file an Arr says it manages, with the size it
// recorded, used to check candidate path mappings against real files.
type ArrKnownFile struct {
	Path string
	Size int64
}

// KnownFiles lists the files this item carries, in Arr path terms.
func (item ArrItem) KnownFiles() []ArrKnownFile {
	var out []ArrKnownFile
	if item.HasFile {
		if p := ArrFilePath(item.Path, item.MovieFile); p != "" {
			out = append(out, ArrKnownFile{Path: p, Size: item.MovieFile.Size})
		}
	}
	for _, ep := range item.EpisodePaths {
		if ep.Path != "" {
			out = append(out, ArrKnownFile{Path: ep.Path, Size: ep.Size})
		}
	}
	return out
}

func ReadArrOptions(ctx context.Context, a config.ArrIntegration) (ArrOptions, error) {
	var out ArrOptions
	for _, resource := range []struct {
		name string
		dst  *[]ArrOption
	}{{"rootfolder", &out.Roots}, {"qualityprofile", &out.Profiles}, {"tag", &out.Tags}} {
		options, err := readArrList[ArrOption](ctx, a, resource.name, arrDetailLimit)
		if err != nil {
			return out, err
		}
		*resource.dst = options
	}
	return out, nil
}

func arrEtherTag(ctx context.Context, a config.ArrIntegration) (int, error) {
	tags, err := readArrList[ArrOption](ctx, a, "tag", arrDetailLimit)
	if err != nil {
		return 0, err
	}
	for _, tag := range tags {
		if tag.Label == "ether" && tag.ID > 0 {
			return tag.ID, nil
		}
	}
	var tag ArrOption
	err = arrJSON(ctx, a, http.MethodPost, "tag", map[string]string{"label": "ether"}, &tag)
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
	candidates, err := readArrList[json.RawMessage](ctx, a, a.Resource()+"/lookup?term="+url.QueryEscape(term), arrDetailLimit)
	if err != nil {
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

// ErrArrSeasonEpisodes means Sonarr accepted the season change but the
// episode change could not be confirmed.
var ErrArrSeasonEpisodes = errors.New("Sonarr changed the season but could not update its episodes")

func SetArrSeason(ctx context.Context, a config.ArrIntegration, item ArrItem, season int, monitored bool) error {
	if !slices.ContainsFunc(item.Seasons, func(s ArrSeason) bool { return s.Number == season }) {
		return errors.New("Sonarr could not find this season")
	}
	episodes, err := ReadArrEpisodes(ctx, a, item.ID)
	if err != nil {
		return err
	}
	// Season Pass changes just the season flag. Apply the same flag to
	// its existing episodes in a single request.
	var ids []int
	for _, ep := range episodes {
		if ep.ID <= 0 {
			return errors.New("Sonarr returned an invalid episode list")
		}
		if ep.Season == season && ep.Monitored != monitored {
			ids = append(ids, ep.ID)
		}
	}
	if err := arrJSON(ctx, a, http.MethodPost, "seasonpass", map[string]any{
		"series": []any{map[string]any{"id": item.ID, "seasons": []ArrSeason{{Number: season, Monitored: monitored}}}},
	}, nil); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	if err := setArrEpisodes(ctx, a, ids, monitored); err != nil {
		return fmt.Errorf("%w: %v", ErrArrSeasonEpisodes, err)
	}
	return nil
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
	notifications, err := readArrList[arrNotification](ctx, a, "notification", arrDetailLimit)
	if err != nil {
		return 0, err
	}
	var id int
	for _, n := range notifications {
		if n.ID <= 0 || n.Implementation == "" {
			return 0, fmt.Errorf("%s returned an invalid notification list", a.Brand())
		}
		if n.Implementation != "Webhook" {
			continue
		}
		// Match the saved ID and old callback to allow a rename without
		// confusing this notification with an ID that Arr has reused.
		matchesCallback := n.ID == registeredID && callback != "" &&
			slices.ContainsFunc(n.Fields, func(field arrNotificationField) bool { return field.Name == "url" && field.Value == callback })
		if n.Name == name || matchesCallback {
			if id != 0 {
				return 0, errors.New("Arr returned more than one matching live update notification")
			}
			id = n.ID
		}
	}
	return id, nil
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
		profiles, _ = readArrList[ArrOption](ctx, a, "qualityprofile", arrDetailLimit)
	}
	if len(item.Tags) != 0 {
		tags, _ = readArrList[ArrOption](ctx, a, "tag", arrDetailLimit)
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
	TVDB         int64             `json:"tvdbId,omitempty"`
	Season       int               `json:"season"`
	Episode      int               `json:"episode"`
	Path         string            `json:"path"`
	PreviousPath string            `json:"etherPreviousPath,omitempty"`
	Size         int64             `json:"size,omitempty"`
	Languages    *[]ArrLanguage    `json:"languages,omitempty"`
	FileID       int               `json:"fileId,omitempty"`
	Runtime      int               `json:"runtime,omitempty"` // minutes
	Quality      *ArrFileQuality   `json:"quality,omitempty"`
	MediaInfo    *ArrFileMediaInfo `json:"mediaInfo,omitempty"`
}

// ReadArrFiles joins the Sonarr file IDs to their episodes on refresh.
func ReadArrFiles(ctx context.Context, a config.ArrIntegration, item *ArrItem) error {
	if a.Kind != "sonarr" || item.ID <= 0 || item.Statistics.EpisodeFileCount == 0 {
		item.EpisodePaths = nil
		return nil
	}
	// An import can replace a file between these requests. Publish only
	// a complete join, and retry both reads if an episode's file is missing.
	item.EpisodePaths = nil
	for range 2 {
		episodes, err := ReadArrEpisodes(ctx, a, item.ID)
		if err != nil {
			return err
		}
		if episodes == nil {
			return fmt.Errorf("%s returned an invalid response", a.Brand())
		}
		var coordinates []ArrEpisodePath
		for _, ep := range episodes {
			if ep.FileID > 0 {
				coordinates = append(coordinates, ArrEpisodePath{TVDB: ep.TVDB, Season: ep.Season, Episode: ep.Number})
			}
		}
		// Keep coordinates for catalogue membership if file discovery fails.
		item.EpisodePaths = coordinates
		files, err := ReadArrEpisodeFiles(ctx, a, item.ID)
		if err != nil {
			return err
		}
		if files == nil {
			return fmt.Errorf("%s returned an invalid response", a.Brand())
		}
		paths := make(map[int]ArrFile, len(files))
		for _, file := range files {
			paths[file.ID] = file
		}
		var joined []ArrEpisodePath
		for _, ep := range episodes {
			if ep.FileID <= 0 {
				continue
			}
			file, ok := paths[ep.FileID]
			path := ArrFilePath(item.Path, file)
			if !ok || path == "" {
				break
			}
			joined = append(joined, ArrEpisodePath{
				TVDB: ep.TVDB, Season: ep.Season, Episode: ep.Number, Path: path, Size: file.Size,
				FileID: file.ID, Runtime: ep.Runtime, Languages: file.Languages, Quality: file.Quality, MediaInfo: file.MediaInfo,
			})
		}
		if len(joined) == len(coordinates) {
			item.EpisodePaths = joined
			return nil
		}
	}
	return fmt.Errorf("%s could not confirm the episode files", a.Brand())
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
