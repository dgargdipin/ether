package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var manualAired = core.EpisodeOrder{Source: core.MetadataManual, Kind: core.OrderAired}

const MaxManualEpisodes = 500

type ManualSeasonInput struct {
	Number   int                  `json:"number"`
	Title    string               `json:"title"`
	Episodes []ManualEpisodeInput `json:"episodes"`
}

type ManualEpisodeInput struct {
	Number         int                     `json:"number"`
	Title          string                  `json:"title"`
	AirDate        string                  `json:"airDate"`
	Summary        string                  `json:"summary"`
	RuntimeMinutes int                     `json:"runtimeMinutes"`
	IDs            core.IDs                `json:"ids,omitempty"`
	Source         *core.ManualTitleSource `json:"source,omitempty"`
}

// Manual schedules can carry a precise source instant as well as a date.
func manualEpisodeAirDate(raw string) time.Time {
	if stamp, err := time.Parse(time.RFC3339, raw); err == nil {
		return stamp.UTC()
	}
	return metadataDate(raw)
}

func (in ManualTitleInput) validateSeasons(t *core.Title) error {
	if in.Type != "show" && len(in.Seasons) != 0 || len(in.Seasons) > 100 {
		return core.ErrUnsupported
	}
	t.ChildCount = len(in.Seasons)
	seasons := map[int]bool{}
	for _, season := range in.Seasons {
		if season.Number < 0 || season.Number > 999 || seasons[season.Number] || len(season.Title) > 300 {
			return core.ErrUnsupported
		}
		seasons[season.Number] = true
		t.LeafCount += len(season.Episodes)
		if t.LeafCount > MaxManualEpisodes {
			return core.ErrUnsupported
		}
		numbers := map[int]bool{}
		for _, episode := range season.Episodes {
			date := manualEpisodeAirDate(episode.AirDate)
			if episode.Number < 1 || episode.Number > 99999 || numbers[episode.Number] ||
				strings.TrimSpace(episode.Title) == "" || len(episode.Title) > 300 || len(episode.Summary) > 16000 ||
				episode.IDs.TMDB < 0 || episode.IDs.TVDB < 0 || episode.IDs.IMDB != "" && !validProviderIMDbID(episode.IDs.IMDB) ||
				episode.RuntimeMinutes < 0 || episode.RuntimeMinutes > 14400 ||
				(episode.AirDate != "" && (date.IsZero() || date.Year() < 1800 || date.Year() > 2200)) {
				return core.ErrUnsupported
			}
			numbers[episode.Number] = true
		}
	}
	return nil
}

func writeManualShow(ctx context.Context, tx *sql.Tx, show *core.Title, seasons []ManualSeasonInput, now int64, postgres bool) error {
	manifest := make([]core.SeasonSummary, 0, len(seasons))
	for _, season := range seasons {
		manifest = append(manifest, core.SeasonSummary{Season: season.Number, Title: strings.TrimSpace(season.Title), EpisodeCount: len(season.Episodes)})
	}
	if err := writeOrderManifest(ctx, tx, show, manualAired, manifest, now, postgres); err != nil {
		return err
	}
	for _, season := range seasons {
		var parent core.RatingKey
		if err := tx.QueryRowContext(ctx, `SELECT season_key FROM catalog_order_seasons WHERE show_key=? AND provider=? AND order_kind=? AND season=?`,
			show.Key, manualAired.Source, manualAired.Kind, season.Number).Scan(&parent); err != nil {
			return err
		}
		if err := markManualChild(ctx, tx, parent, "season"); err != nil {
			return err
		}
		for _, episode := range season.Episodes {
			id := fmt.Sprintf("%s:%d:%d", show.Key, season.Number, episode.Number)
			key, err := putSourceIdentity(ctx, tx, core.KindEpisode, core.MetadataManual, id, 0, now)
			if err != nil {
				return err
			}
			row := core.EpisodeDetail{Season: season.Number, Episode: episode.Number, Title: strings.TrimSpace(episode.Title), AirDate: episode.AirDate, Summary: episode.Summary, RuntimeMinutes: episode.RuntimeMinutes}
			t := core.Title{Key: key, Type: core.TypeEpisode, ManualType: "episode", IDs: episode.IDs, ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: show.Title,
				SeasonTitle: season.Title, Season: row.Season, Episode: row.Episode, Title: row.Title, Summary: row.Summary, Released: manualEpisodeAirDate(row.AirDate),
				Runtime: time.Duration(row.RuntimeMinutes) * time.Minute}
			if err := upsertOne(ctx, tx, t, upsertOpts{detail: true, ownerWrite: true, postgres: postgres}, now); err != nil {
				return err
			}
			if err := markManualChild(ctx, tx, key, "episode"); err != nil {
				return err
			}
			if err := saveAllocatedAncestry(ctx, tx, key, show.Key, parent, row.Season, row.Episode); err != nil {
				return err
			}
			if err := insertOrderEpisode(ctx, tx, show.Key, manualAired, key, row); err != nil {
				return err
			}
			if episode.Source != nil {
				if err := attachManualSource(ctx, tx, key, *episode.Source); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_order_seasons SET fetched_at=? WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, now, show.Key, manualAired.Source, manualAired.Kind, season.Number); err != nil {
			return err
		}
	}
	return nil
}

func markManualChild(ctx context.Context, tx *sql.Tx, key core.RatingKey, kind string) error {
	_, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET manual_type=? WHERE key=?`, kind, key)
	return err
}

type ManualSidecarSelection struct {
	Plugin    string
	Root      string
	Path      string // relative to the exact grant
	Directory bool
}

type ManualNFO struct {
	Fields  ManualTitleInput  `json:"fields"`
	Artwork []string          `json:"artwork,omitempty"`
	Match   *core.ProviderRef `json:"match,omitempty"`
}

type ManualEpisodeProposal struct {
	ManualEpisodeInput
	Season int `json:"season"`
}

// updateManualCoordinate keeps the stored row and the active order in sync
// while leaving the identity and its watch state attached to the same key.
func updateManualCoordinate(ctx context.Context, tx *sql.Tx, key core.RatingKey, postgres bool) error {
	var show, parent core.RatingKey
	var season, episode, before int
	if err := tx.QueryRowContext(ctx, `SELECT show_key,season,episode FROM catalog_titles WHERE key=?`, key).Scan(&show, &season, &episode); err != nil {
		return err
	}
	if _, _, err := lockTitleRow(ctx, tx, show, postgres); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT season FROM catalog_order_episodes WHERE show_key=? AND provider=? AND order_kind=? AND episode_key=?`,
		show, manualAired.Source, manualAired.Kind, key).Scan(&before); err != nil {
		return err
	}
	err := tx.QueryRowContext(ctx, `SELECT season_key FROM catalog_order_seasons WHERE show_key=? AND provider=? AND order_kind=? AND season=?`,
		show, manualAired.Source, manualAired.Kind, season).Scan(&parent)
	if err == sql.ErrNoRows {
		return core.ErrUnsupported
	}
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE catalog_order_episodes SET season=?,episode=?
 WHERE show_key=? AND provider=? AND order_kind=? AND episode_key=? AND NOT EXISTS (
 SELECT 1 FROM catalog_order_episodes WHERE show_key=? AND provider=? AND order_kind=? AND season=? AND episode=? AND episode_key<>?)`,
		season, episode, show, manualAired.Source, manualAired.Kind, key, show, manualAired.Source, manualAired.Kind, season, episode, key)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return core.ErrUnsupported
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_allocated_child SET parent_key=?,season=?,episode=? WHERE key=?`, parent, season, episode, key); err != nil {
		return err
	}
	if before == season {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE catalog_order_seasons SET episode_count=episode_count+CASE WHEN season=? THEN 1 ELSE -1 END
 WHERE show_key=? AND provider=? AND order_kind=? AND season IN (?,?)`, season, show, manualAired.Source, manualAired.Kind, before, season)
	return err
}
