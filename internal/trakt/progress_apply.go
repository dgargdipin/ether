package trakt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
)

func (c *Client) resolveProgress(ctx context.Context, media string, item progressItem) (*core.Title, string, error) {
	ids, typ, label := item.Movie.IDs, core.TypeMovie, item.Movie.Title
	if media == "episodes" {
		ids, typ = item.Episode.IDs, core.TypeEpisode
		label = fmt.Sprintf("%s · S%02dE%02d", item.Show.Title, item.Episode.Season, item.Episode.Number)
	}
	if label == "" {
		label = fmt.Sprintf("#%d", ids.Trakt)
	}
	t, err := c.progressTitle(ctx, ids, typ)
	return t, label, err
}

func (c *Client) progressTitle(ctx context.Context, ids traktIDs, typ core.MediaType) (*core.Title, error) {
	key, err := c.matchProgressIDs(ctx, ids, typ)
	if err != nil || key == 0 {
		return nil, err
	}
	t, err := c.progressCatalog.StoredTitle(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil || t == nil {
		return nil, err
	}
	if t.Type != typ || ids.TMDB > 0 && t.IDs.TMDB > 0 && ids.TMDB != t.IDs.TMDB ||
		ids.TVDB > 0 && t.IDs.TVDB > 0 && ids.TVDB != t.IDs.TVDB ||
		ids.IMDB != "" && t.IDs.IMDB != "" && ids.IMDB != t.IDs.IMDB {
		return nil, nil
	}
	return t, nil
}

// Use the intersection of available provider matches. Conflicting provider
// IDs, or multiple keys left after matching, are ambiguous.
func (c *Client) matchProgressIDs(ctx context.Context, ids traktIDs, typ core.MediaType) (core.RatingKey, error) {
	providers := []struct{ name, id string }{
		{"tmdb", strconv.FormatInt(ids.TMDB, 10)}, {"imdb", ids.IMDB}, {"tvdb", strconv.FormatInt(ids.TVDB, 10)},
	}
	var sets [][]core.RatingKey
	for _, provider := range providers {
		if provider.id == "" || provider.id == "0" {
			continue
		}
		keys, err := c.progressCatalog.KeysByProviderID(ctx, provider.name, provider.id, []core.MediaType{typ})
		if err != nil {
			return 0, err
		}
		sets = append(sets, keys)
	}
	key, _ := core.IntersectProviderCandidates(sets...)
	return key, nil
}

const progressEchoTime = 90 * time.Second
const progressEchoPercent = 1.0

func (c *Client) recordProgressEcho(ctx context.Context, userID int64, key core.RatingKey, link string, playback bool, progress float64) {
	if c.progressState == nil {
		return
	}
	// Record admission, including ambiguous transport failures. Trakt can
	// apply a scrobble before Ether receives the response.
	_, err := c.db.ExecContext(ctx, `INSERT INTO trakt_progress_echo(user_id,rating_key,playback,sent_at,progress)
		SELECT user_id,?,?,?,? FROM trakt_tokens WHERE user_id=? AND link_id=? AND direction='both'
		ON CONFLICT(user_id,rating_key,playback) DO UPDATE SET sent_at=excluded.sent_at,progress=excluded.progress
		WHERE excluded.sent_at>=trakt_progress_echo.sent_at`, key, boolInt(playback), c.now().UnixNano(), progress, userID, link)
	if err != nil && ctx.Err() == nil {
		c.log.Debug("trakt progress echo record failed", "user", userID, "err", err)
	}
}

func (imp *progressImport) isProgressEcho(ctx context.Context, key core.RatingKey, playback bool, at time.Time, progress float64) (bool, error) {
	var sentAt int64
	var sentProgress float64
	err := imp.client.db.QueryRowContext(ctx, `SELECT sent_at,progress FROM trakt_progress_echo
		WHERE user_id=? AND rating_key=? AND playback=?`, imp.userID, key, boolInt(playback)).Scan(&sentAt, &sentProgress)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && at.Sub(time.Unix(0, sentAt)).Abs() <= progressEchoTime &&
		(!playback || math.Abs(progress-sentProgress) <= progressEchoPercent), err
}

type progressApplication uint8

const (
	progressUnchanged progressApplication = iota
	progressLocalNewer
	progressApplied
	progressDeferred
)

func (a progressApplication) count() int {
	return boolInt(a == progressApplied)
}

func progressResult(err error) (progressApplication, error) {
	if errors.Is(err, state.ErrLocalNewer) {
		return progressLocalNewer, nil
	}
	if err != nil {
		return progressUnchanged, err
	}
	return progressApplied, nil
}

func (imp *progressImport) applyItem(ctx context.Context, section progressSection, item progressItem, title *core.Title) (progressApplication, error) {
	s := imp.client.progressState
	ws, err := s.Get(ctx, imp.userID, title.Key)
	if err != nil {
		return progressUnchanged, err
	}
	if !item.eventTime(section.playback).After(imp.liveClock(ctx, title.Key)) {
		return progressLocalNewer, nil
	}
	if !section.playback {
		if ws.ViewCount > 0 && ws.ViewOffset == 0 && item.Watched.Sub(ws.LastViewedAt).Abs() <= progressEchoTime {
			return progressUnchanged, nil
		}
		if echo, err := imp.isProgressEcho(ctx, title.Key, false, item.Watched, 0); err != nil || echo {
			return progressUnchanged, err
		}
		watched := true
		return progressResult(s.ApplyRemote(ctx, imp.userID, title.Key, &watched, item.Watched, nil, time.Time{}))
	}
	duration := title.Runtime
	if duration <= 0 {
		duration = ws.Duration
	}
	if duration <= 0 && item.Progress > 0 {
		return progressDeferred, nil
	}
	duration = max(duration, 0)
	offset := time.Duration(float64(duration) * (item.Progress / 100))
	if ws.ViewOffset > 0 && item.Paused.Sub(ws.LastViewedAt).Abs() <= progressEchoTime &&
		math.Abs(float64(offset-ws.ViewOffset)/float64(duration)*100) <= progressEchoPercent {
		return progressUnchanged, nil
	}
	if echo, err := imp.isProgressEcho(ctx, title.Key, true, item.Paused, item.Progress); err != nil || echo {
		return progressUnchanged, err
	}
	return progressResult(s.ApplyRemotePlayback(ctx, imp.userID, title.Key, offset, duration, item.Paused, time.Time{}))
}

func (imp *progressImport) removeItem(ctx context.Context, section progressSection, key core.RatingKey, removedAt, previous time.Time) (int, error) {
	s := imp.client.progressState
	if imp.liveClock(ctx, key).After(previous) {
		return 0, nil
	}
	var result progressApplication
	var err error
	if section.playback {
		result, err = progressResult(s.ApplyRemotePlayback(ctx, imp.userID, key, 0, 0, removedAt, previous))
	} else {
		result, err = progressResult(s.RemoveRemoteWatch(ctx, imp.userID, key, removedAt, previous))
	}
	return result.count(), err
}
