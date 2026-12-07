package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"net/url"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// HomeHub is the Live source's row ("live", the id every app serves) for
// the owner's preview. Apps draw their own channel/tune metadata for it;
// these synthetic keys are never sent to catalogue playback.
func (s *Service) HomeHub(ctx context.Context, u *core.User, limit int) (core.Hub, error) {
	return s.HomeHubAt(ctx, u, s.o.Now(), limit)
}

// HomeHubAt previews programme cards for the chosen moment.
func (s *Service) HomeHubAt(ctx context.Context, u *core.User, at time.Time, limit int) (core.Hub, error) {
	hub := core.Hub{ID: "live", Title: "On Now", Context: "hub.livetv.onnow", Style: "shelf", Promoted: true, Items: []core.Title{}}
	if !s.enabled(ctx) {
		return hub, nil
	}
	if limit <= 0 {
		limit = 24
	}
	cs, ps, err := s.OnNowN(ctx, u, at, at.Add(time.Second), limit+1)
	if err != nil {
		return hub, err
	}
	byChannel := map[string]Programme{}
	for _, p := range ps {
		if !p.Start.After(at) && p.End.After(at) {
			byChannel[p.ChannelID] = p
		}
	}
	for _, c := range cs {
		t := core.Title{Key: PreviewChannelKey(c.ID), Type: "clip", Title: c.Name, Summary: "Live channel: " + c.Name, ContentRating: c.Rating}
		if p, ok := byChannel[c.ID]; ok {
			t.Title = p.Item.Title
			t.Summary = c.Name + " · " + p.Item.Summary
			t.ContentRating = p.Item.Rating
			t.EnforcementRating = p.Item.EnforcementRating
			t.Runtime = p.End.Sub(p.Start)
			t.Type = "live"
			t.PosterPath = PreviewProgrammeArtPath(u, c.ID, p.ID)
		} else if t.ContentRating == "" && u.MaxContentRating != "" {
			t.ContentRating = s.channelContentRating(ctx, c, nil)
		}
		hub.Items = append(hub.Items, t)
		if len(hub.Items) >= limit {
			hub.More = len(cs) > limit
			break
		}
	}
	return hub, nil
}

// PreviewChannelKey gives a stable console card identity to a live channel.
func PreviewChannelKey(id string) core.RatingKey {
	h := sha256.Sum256([]byte(id))
	return core.LocalKey(int64(binary.BigEndian.Uint64(h[:8]) % 1_000_000_000_000))
}

// PreviewProgrammeArtPath links to the owner-only guide image read.
func PreviewProgrammeArtPath(viewer *core.User, channel, programme string) string {
	path := "/ether/api/livetv/channels/" + url.PathEscape(channel) + "/programme-art/" + url.PathEscape(programme)
	if viewer != nil && viewer.ID > 0 {
		path += "?viewer=" + strconv.FormatInt(viewer.ID, 10)
	}
	return path
}
