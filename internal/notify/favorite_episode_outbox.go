package notify

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("favorite_episode_outbox", 1, `
CREATE TABLE favorite_episode_outbox (
	event_id TEXT PRIMARY KEY,
	episode_key INTEGER NOT NULL,
	show_key INTEGER NOT NULL,
	show_title TEXT NOT NULL,
	episode_title TEXT NOT NULL,
	season INTEGER NOT NULL,
	episode INTEGER NOT NULL,
	air_date TEXT NOT NULL,
	followers INTEGER NOT NULL,
	sealed INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX favorite_episode_outbox_open ON favorite_episode_outbox(episode_key) WHERE sealed=0;
`)
}

func recordEpisodeContribution(ctx context.Context, tx *sql.Tx, ep core.Title) error {
	showKey := ep.ShowKey
	if showKey == 0 && ep.Key.Kind() == core.KindEpisode {
		showKey = core.ShowKey(ep.Key.TMDB())
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO favorite_episode_outbox(event_id,episode_key,show_key,show_title,episode_title,season,episode,air_date,followers)
VALUES(?,?,?,?,?,?,?,?,1)
ON CONFLICT(episode_key) WHERE sealed=0 DO UPDATE SET followers=favorite_episode_outbox.followers+1`,
		events.NewID(), ep.Key, showKey, ep.ShowTitle, ep.Title, ep.Season, ep.Episode, ep.Released.UTC().Format("2006-01-02"))
	return err
}

func (d *FavoriteEpisodeDetector) drainEpisodeEvents(ctx context.Context) error {
	db := d.Preferences.DB
	// An empty outbox, the idle case, takes no writer turn.
	if found, err := store.HasWork(ctx, db, `SELECT 1 FROM favorite_episode_outbox`); err != nil || !found {
		return err
	}
	ctx = store.MaintenanceWrite(ctx)
	// Freeze the published payload under its stable ID. Contributions from
	// a later scan can only be added to a new, open row.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE favorite_episode_outbox SET sealed=1 WHERE sealed=0`); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `
SELECT event_id,episode_key,show_key,show_title,episode_title,season,episode,air_date,followers
FROM favorite_episode_outbox WHERE sealed=1 ORDER BY event_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var batch []DetectedEpisode
	for rows.Next() {
		var ep DetectedEpisode
		if err := rows.Scan(&ep.EventID, &ep.EpisodeKey, &ep.ShowKey, &ep.ShowTitle, &ep.EpisodeTitle, &ep.Season, &ep.Episode, &ep.AirDate, &ep.FollowerCount); err != nil {
			return err
		}
		batch = append(batch, ep)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil || len(batch) == 0 {
		return err
	}
	d.OnDetected(batch)
	for _, ep := range batch {
		if _, err := db.ExecContext(ctx, `DELETE FROM favorite_episode_outbox WHERE event_id=?`, ep.EventID); err != nil {
			return err
		}
	}
	return nil
}
