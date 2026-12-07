package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func arrPlaybackPath(item collections.ArrItem, season, episode int) string {
	if episode == 0 && item.HasFile {
		return collections.ArrFilePath(item.Path, item.MovieFile)
	}
	for _, file := range item.EpisodePaths {
		if file.Season == season && file.Episode == episode {
			return file.Path
		}
	}
	return ""
}

// Sonarr indexes TVDB's order, which can differ from the active catalogue
// order. Prefer the episode's provider ID when Ether has one.
func arrPlaybackCoordinates(item collections.ArrItem, req core.SearchRequest) (season, episode int) {
	if req.ArrEpisodeTVDB > 0 {
		for _, file := range item.EpisodePaths {
			if file.TVDB == req.ArrEpisodeTVDB {
				return file.Season, file.Episode
			}
		}
		for _, file := range item.EpisodePaths {
			if file.Season == req.Season && file.Episode == req.Episode && file.TVDB > 0 {
				return -1, -1 // same numbers, different episode ID
			}
		}
	}
	return req.Season, req.Episode
}

func arrFileGUID(row config.ArrIntegration, key core.RatingKey, season, episode int, raw string) string {
	return fmt.Sprintf("arr-file:%s:%s:%d:%d:%x", row.ID, key, season, episode,
		sha256.Sum256([]byte(arrMappingKey(row)+"\x00"+raw)))
}

func (a *App) arrFileByGUID(ctx context.Context, guid string) (config.ArrIntegration, string, error) {
	fields := strings.Split(guid, ":")
	if len(fields) != 6 || fields[0] != "arr-file" {
		return config.ArrIntegration{}, "", core.ErrNotAvailable
	}
	row, ok := a.arrConnection(fields[1])
	key, err := core.ParseRatingKey(fields[2])
	season, seasonErr := strconv.Atoi(fields[3])
	episode, episodeErr := strconv.Atoi(fields[4])
	if !ok || err != nil || seasonErr != nil || episodeErr != nil {
		return config.ArrIntegration{}, "", core.ErrNotAvailable
	}
	item, err := a.storedArrItem(ctx, row, key)
	if err != nil {
		return config.ArrIntegration{}, "", core.ErrNotAvailable
	}
	raw := arrPlaybackPath(item, season, episode)
	if arrFileGUID(row, key, season, episode, raw) != guid {
		return config.ArrIntegration{}, "", core.ErrNotAvailable
	}
	return row, raw, nil
}

func (a *App) openArrFile(ctx context.Context, guid string) (*os.File, error) {
	row, raw, err := a.arrFileByGUID(ctx, guid)
	if err != nil {
		return nil, err
	}
	f, err := a.checkArrFile(row, raw)
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	if arrStreamLink(raw) || arrStreamLink(f.Name()) {
		_ = f.Close()
		return nil, core.ErrNotAvailable
	}
	return f, nil
}

func (a *App) arrLocalReleases(ctx context.Context, req core.SearchRequest) []core.Release {
	if req.ArrTitleKey == 0 || req.ReleaseAliasesOnly || core.IsBackgroundCheck(ctx) || core.SpeculativeIndexerWork(ctx) {
		return nil
	}
	var out []core.Release
	for _, row := range a.cfg.Read().ArrIntegrations {
		if row.Disabled || row.ArrPath == "" {
			continue
		}
		item, err := a.storedArrItem(ctx, row, req.ArrTitleKey)
		if err != nil {
			continue
		}
		season, episode := arrPlaybackCoordinates(item, req)
		raw := arrPlaybackPath(item, season, episode)
		f, err := a.checkArrFile(row, raw)
		if err != nil {
			continue
		}
		fi, err := f.Stat()
		_ = f.Close()
		if err != nil {
			continue
		}
		name, size := filepath.Base(f.Name()), fi.Size()
		if arrStreamLink(raw) || arrStreamLink(name) {
			if size > maxArrSTRMBytes {
				a.arrFileChecks.record(row, raw, unreachableArrFile{path: f.Name()})
				continue
			}
			name = strings.TrimSuffix(name, filepath.Ext(name))
			size = 0
		}
		info := releaseparse.Parse(name)
		info.Title, info.Year = req.Title, req.Year
		if info.Height == 0 {
			info.Height = 2160
		}
		if info.Source == core.SourceUnknown {
			info.Source = core.SourceRemux
		}
		category := 2000
		if req.Type == core.TypeEpisode {
			info.Seasons, info.Episodes = []int{req.Season}, []int{req.Episode}
			info.AirDate = ""
			category = 5000
		}
		guid := arrFileGUID(row, req.ArrTitleKey, season, episode, raw)
		out = append(out, core.Release{ID: fmt.Sprintf("arr:%x", sha256.Sum256([]byte(guid))), GUID: guid,
			Name: name, Indexer: row.Name, Protocol: "direct", Size: size, Info: info, Category: category,
			TitleIDs: req.IDs, TitleIDsEchoed: true, PubDate: time.Now(), Grabs: 1_000_000,
		})
	}
	return out
}
