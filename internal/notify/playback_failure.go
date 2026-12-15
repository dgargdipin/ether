package notify

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

const playbackRepeatWindow = 3 * time.Minute

func init() {
	store.Register("notify_playback_failure", 1, `
CREATE TABLE notify_playback_failure (
	viewer_id INTEGER NOT NULL, title_key TEXT NOT NULL, reason_key TEXT NOT NULL, expires_at INTEGER NOT NULL,
	PRIMARY KEY (viewer_id, title_key, reason_key)
);
CREATE INDEX notify_playback_failure_expiry ON notify_playback_failure(expires_at);
`)
	// Deduplication claims expire and belong to the viewer who made them.
	store.RegisterViewerTable("notify_playback_failure", "notify_playback_failure", "viewer_id", store.ViewerMergeDrop)
}

// PlaybackFailure is the structured detail carried by webhook and MQTT events.
type PlaybackFailure struct {
	ViewerID    int64  `json:"viewerId"`
	Viewer      string `json:"viewer"`
	Device      string `json:"device"`
	App         string `json:"app"`
	TitleKey    string `json:"titleKey"`
	Title       string `json:"title"`
	Season      *int   `json:"season,omitempty"`
	Episode     *int   `json:"episode,omitempty"`
	ReasonCode  string `json:"reasonCode"`
	Reason      string `json:"reason"`
	ReleaseDate string `json:"releaseDate,omitempty"`
}

func addPlaybackFailure(e *Event, p events.PlaybackSessionFailedPayload) {
	f := &PlaybackFailure{
		ViewerID:    p.Viewer.ID,
		Viewer:      clip(firstNonEmpty(p.Viewer.DisplayName, p.Viewer.Username, "A viewer"), 80),
		Device:      clip(firstNonEmpty(p.Client.Name, p.Client.Platform), 80),
		App:         clip(firstNonEmpty(p.Client.Product, p.Client.Protocol), 80),
		TitleKey:    p.TitleKey,
		Title:       clip(firstNonEmpty(p.TitleName, p.TitleKey, "this title"), 120),
		ReasonCode:  firstNonEmpty(p.ReasonCode, "playback_failed"),
		Reason:      clip(firstNonEmpty(p.Reason, p.Error, "playback stopped unexpectedly"), 450),
		ReleaseDate: p.ReleaseDate,
	}
	title := f.Title
	if p.MediaType == "episode" || p.Episode > 0 {
		f.Season, f.Episode = &p.Season, &p.Episode
		number := fmt.Sprintf("S%02dE%02d", p.Season, p.Episode)
		if p.ShowTitle != "" && p.ShowTitle != title {
			title = clip(p.ShowTitle, 80) + " " + number + " · " + title
		} else {
			title += " " + number
		}
	}
	device := firstNonEmpty(f.Device, f.App, "an unknown device")
	if f.Device != "" && f.App != "" && !strings.EqualFold(f.Device, f.App) {
		device += " (" + f.App + ")"
	}
	e.Title = "Playback failed"
	e.Message = fmt.Sprintf("%s couldn't play %s on %s: %s", f.Viewer, title, device, f.Reason)
	e.PlaybackFailure = f
	e.Fields = []EmbedField{
		{Name: "Viewer", Value: f.Viewer, Inline: true},
		{Name: "Title", Value: title, Inline: true},
		{Name: "Device / app", Value: device, Inline: true},
		{Name: "Why", Value: f.Reason},
	}
}

func claimPlaybackFailure(ctx context.Context, tx *sql.Tx, f *PlaybackFailure, now time.Time) (bool, error) {
	if f == nil || f.ViewerID == 0 || f.TitleKey == "" {
		return true, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM notify_playback_failure WHERE expires_at <= ?`, now.Unix()); err != nil {
		return false, err
	}
	reasonKey := f.ReasonCode
	switch f.ReasonCode {
	case "playback_failed", "release_unavailable":
		// These codes cover multiple causes. Keep distinct failures audible.
		reasonKey += fmt.Sprintf(":%x", sha256.Sum256([]byte(f.Reason)))
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO notify_playback_failure(viewer_id,title_key,reason_key,expires_at)
VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, f.ViewerID, f.TitleKey, reasonKey, now.Add(playbackRepeatWindow).Unix())
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

// pushMessage budgets room for the reason even when names are unusually long.
func pushMessage(e Event) string {
	if e.PlaybackFailure == nil || len([]rune(e.Message)) <= pushMessageLimit {
		return clip(e.Message, pushMessageLimit)
	}
	f := e.PlaybackFailure
	episode := ""
	if f.Season != nil && f.Episode != nil {
		episode = fmt.Sprintf(" S%02dE%02d", *f.Season, *f.Episode)
	}
	device := clip(firstNonEmpty(f.Device, f.App, "an unknown device"), 55)
	if f.Device != "" && f.App != "" && !strings.EqualFold(f.Device, f.App) {
		device += " (" + clip(f.App, 34) + ")"
	}
	summary := fmt.Sprintf("%s couldn't play %s%s on %s: ", clip(f.Viewer, 65), clip(f.Title, 100), episode, device)
	return summary + clip(f.Reason, pushMessageLimit-len([]rune(summary)))
}
