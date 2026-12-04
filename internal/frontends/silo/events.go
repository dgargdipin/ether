package silo

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/coder/websocket"
)

const (
	eventsProtocol      = "silo.events.v2"
	notificationChannel = "notifications"
	eventSubscribeGrace = 5 * time.Second
	eventMaxChannels    = 16
)

var eventChannels = []string{"user_state", "catalog", notificationChannel}

func (i *instance) eventsCapabilities(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	channels := eventChannels
	allowed := i.host.Events != nil && i.host.Tickets != nil
	state := "available"
	if !allowed {
		state, channels = "not_configured", []string{}
	}
	reply(w, http.StatusOK, map[string]any{"revision": "ether-events-v2", "state": state, "allowed": allowed,
		"schema_version": 2, "subscribe_frame": true, "declared_channels": true,
		"subscribe_grace_period_seconds": int(eventSubscribeGrace / time.Second),
		"max_requested_channels":         eventMaxChannels, "channels": channels})
}

type episodeNotification struct {
	ID            string          `json:"id"`
	Type          string          `json:"type"`
	ProfileID     string          `json:"profile_id"`
	SeriesID      string          `json:"series_id"`
	EpisodeID     string          `json:"episode_id"`
	SeriesTitle   string          `json:"series_title,omitempty"`
	EpisodeTitle  string          `json:"episode_title,omitempty"`
	SeasonNumber  int             `json:"season_number"`
	EpisodeNumber int             `json:"episode_number"`
	ReasonFlags   map[string]bool `json:"reason_flags"`
	CreatedAt     time.Time       `json:"created_at"`
	ReadAt        *time.Time      `json:"read_at"`
}

func (i *instance) episodeNotifications(ctx context.Context, viewer *frontend.Viewer, item frontend.RatingKey) ([]episodeNotification, error) {
	out := []episodeNotification{}
	if i.host.EpisodeAlerts == nil {
		return out, nil
	}
	rows, err := i.host.EpisodeAlerts(ctx, viewer, item)
	if err != nil {
		return out, err
	}
	profile := i.viewerWireID(ctx, viewer.ID)
	for _, row := range rows {
		ep := row.Episode
		episode, series := ids.RatingKeyGUID(ep.Key), ids.RatingKeyGUID(ep.ShowKey)
		out = append(out, episodeNotification{
			ID: profile + ":" + episode, Type: "episode.aired", ProfileID: profile,
			EpisodeID: episode, SeriesID: series, SeriesTitle: ep.ShowTitle, EpisodeTitle: ep.Title,
			SeasonNumber: ep.Season, EpisodeNumber: ep.Episode, ReasonFlags: map[string]bool{"favorite": true}, CreatedAt: row.CreatedAt,
		})
	}
	return out, nil
}

func (i *instance) eventTicket(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Tickets == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	ticket, err := i.host.Tickets.Issue(r.Context(), token, device(r), "events-ws")
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	reply(w, 200, map[string]any{"ticket": ticket, "protocol": eventsProtocol, "expires_in": 30, "max_connection_seconds": 300})
}
func (i *instance) eventsSocket(w http.ResponseWriter, r *http.Request) {
	if i.host.Tickets == nil || i.host.Events == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var token string
	protocol := false
	for _, header := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, part := range strings.Split(header, ",") {
			p := strings.TrimSpace(part)
			if p == eventsProtocol {
				protocol = true
			}
			if strings.HasPrefix(p, "silo.ticket.") {
				if token != "" {
					http.Error(w, "Forbidden", 403)
					return
				}
				token = strings.TrimPrefix(p, "silo.ticket.")
			}
		}
	}
	if !protocol || token == "" {
		http.Error(w, "Forbidden", 403)
		return
	}
	ticket, err := i.host.Tickets.Consume(r.Context(), token, "events-ws")
	if err != nil || ticket.Viewer == nil {
		http.Error(w, "Forbidden", 403)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	events, err := i.host.Events.Subscribe(ctx, frontend.EventScope{Viewer: ticket.Viewer, Protocol: "silo"})
	if err != nil {
		http.Error(w, "Forbidden", 403)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{eventsProtocol}})
	if err != nil {
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	ws.SetReadLimit(16 * 1024)
	write := func(x any) error {
		body, e := json.Marshal(x)
		if e != nil {
			return e
		}
		c, done := context.WithTimeout(ctx, 5*time.Second)
		defer done()
		return ws.Write(c, websocket.MessageText, body)
	}
	if write(map[string]any{"type": "hello", "schema_version": 2, "connection_id": "", "available_channels": eventChannels, "required_action": "subscribe"}) != nil {
		return
	}
	c, done := context.WithTimeout(ctx, eventSubscribeGrace)
	_, body, err := ws.Read(c)
	done()
	if err != nil {
		return
	}
	type subscription struct {
		Type      string   `json:"type"`
		RequestID string   `json:"request_id"`
		Channels  []string `json:"channels"`
	}
	var req subscription
	if json.Unmarshal(body, &req) != nil || req.Type != "subscribe" {
		return
	}
	var userState, catalog, notifications bool
	snapshotIDs := map[string]struct{}{}
	subscribe := func(req subscription) bool {
		allowed := []string{}
		rejected := []any{}
		for _, channel := range req.Channels {
			if slices.Contains(eventChannels, channel) {
				if !slices.Contains(allowed, channel) {
					allowed = append(allowed, channel)
				}
			} else if len(rejected) < eventMaxChannels {
				rejected = append(rejected, map[string]any{"channel": channel, "code": "unsupported", "message": "Unsupported channel"})
			}
		}
		if write(map[string]any{"type": "subscribed", "request_id": req.RequestID, "channels": allowed, "rejected": rejected}) != nil {
			return false
		}
		userState = slices.Contains(allowed, "user_state")
		catalog = slices.Contains(allowed, "catalog")
		initial := !notifications
		notifications = slices.Contains(allowed, notificationChannel)
		if !notifications || !initial {
			return true
		}
		if ok, e := i.host.Tickets.Active(ctx, ticket); e != nil || !ok {
			return false
		}
		rows, err := i.episodeNotifications(ctx, ticket.Viewer, 0)
		if err != nil && i.host.Log != nil {
			i.host.Log.Warn("read notification snapshot", "err", err)
		}
		if write(map[string]any{"type": "snapshot", "channel": notificationChannel, "timestamp": time.Now().UTC(), "data": rows}) != nil {
			return false
		}
		clear(snapshotIDs)
		for _, row := range rows {
			snapshotIDs[row.ID] = struct{}{}
		}
		return true
	}
	if !subscribe(req) {
		return
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	requests := make(chan subscription)
	go func() {
		defer close(requests)
		for {
			_, body, err := ws.Read(ctx)
			if err != nil {
				return
			}
			var req subscription
			if json.Unmarshal(body, &req) != nil || req.Type != "subscribe" {
				continue
			}
			select {
			case requests <- req:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ok, e := i.host.Tickets.Active(ctx, ticket); e != nil || !ok {
				_ = write(map[string]any{"type": "access_changed"})
				ws.Close(websocket.StatusCode(4001), "access changed")
				return
			}
		case req, ok := <-requests:
			if !ok || !subscribe(req) {
				return
			}
		case event, ok := <-events:
			if !ok {
				return
			}
			if event.Type == frontend.EventEpisodeAlert {
				if !notifications || event.ViewerID != ticket.Viewer.ID || event.Item == 0 {
					continue
				}
				if ok, e := i.host.Tickets.Active(ctx, ticket); e != nil || !ok {
					return
				}
				rows, err := i.episodeNotifications(ctx, ticket.Viewer, event.Item)
				if err != nil && i.host.Log != nil {
					i.host.Log.Warn("read episode notification", "err", err)
				}
				for _, row := range rows {
					if _, inSnapshot := snapshotIDs[row.ID]; inSnapshot {
						continue
					}
					if write(map[string]any{"type": "event", "channel": notificationChannel, "event": "notification.created", "timestamp": time.Now().UTC(), "data": row}) != nil {
						return
					}
				}
				continue
			}
			profileID := i.viewerWireID(ctx, ticket.Viewer.ID)
			if profileID == "" {
				return
			}
			if catalog && event.Type == "LibraryChanged" && event.Item != 0 {
				payload := map[string]any{"profile_id": profileID, "content_id": ids.RatingKeyGUID(event.Item), "change": "available"}
				if write(map[string]any{"type": "event", "channel": "catalog", "event": "catalog.changed", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "data": payload}) != nil {
					return
				}
				continue
			}
			if !userState || (event.Type != "UserDataChanged" && event.Type != "WatchStateChanged") || event.Item == 0 {
				continue
			}
			if ok, e := i.host.Tickets.Active(ctx, ticket); e != nil || !ok {
				return
			}
			if i.host.Experience == nil {
				continue
			}
			if _, err := i.host.Experience.Item(ctx, frontend.ItemRequest{Viewer: ticket.Viewer, Device: ticket.Device, Key: event.Item}); err != nil {
				continue
			}
			payload := map[string]any{"profile_id": profileID, "content_id": ids.RatingKeyGUID(event.Item), "change": "progress"}
			if event.Type == "WatchStateChanged" {
				payload["change"] = "watched"
			}
			if write(map[string]any{"type": "event", "channel": "user_state", "event": "user_state.changed", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "data": payload}) != nil {
				return
			}
		}
	}
}
func (i *instance) eventRoutes() error {
	if err := i.router.Handle("GET", "/api/v2/events/capabilities", http.HandlerFunc(i.eventsCapabilities)); err != nil {
		return err
	}
	if err := i.router.Handle("POST", "/api/v2/events/ws-ticket", http.HandlerFunc(i.eventTicket)); err != nil {
		return err
	}
	return i.router.Handle("GET", "/api/v2/events/ws", http.HandlerFunc(i.eventsSocket))
}
