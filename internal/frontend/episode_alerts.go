package frontend

import (
	"context"
	"time"
)

// EpisodeAlert is an existing viewer alert after current catalog and viewer
// policy have been checked. An item of zero requests a bounded recent snapshot.
type EpisodeAlert struct {
	Episode   Title
	CreatedAt time.Time
}

type EpisodeAlerts func(ctx context.Context, viewer *Viewer, item RatingKey) ([]EpisodeAlert, error)

const EventEpisodeAlert = "EpisodeAlert"
