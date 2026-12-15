package plextv

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"mime/multipart"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/events"
)

var playbackWebhooks = map[string]string{
	events.EventPlaybackSessionStarted:   "media.play",
	events.EventPlaybackSessionPaused:    "media.pause",
	events.EventPlaybackSessionResumed:   "media.resume",
	events.EventPlaybackSessionStopped:   "media.stop",
	events.EventPlaybackSessionCompleted: "media.scrobble",
}

const webhookRefresh = time.Hour

type WebhookStatus string

const (
	WebhooksDisabled    WebhookStatus = "disabled"
	WebhooksUnclaimed   WebhookStatus = "unclaimed"
	WebhooksWaiting     WebhookStatus = "waiting"
	WebhooksUnavailable WebhookStatus = "unavailable"
	WebhooksEmpty       WebhookStatus = "empty"
	WebhooksReady       WebhookStatus = "ready"
)

type WebhookSettings struct {
	Enabled bool
	Token   string // empty when the server has no claimed owner
}

type webhookCache struct {
	token  string
	until  time.Time
	urls   []string
	status WebhookStatus
}

// WebhookDelivery consumes the local playback bus with a single ordered,
// bounded subscriber. It performs no network work until playback arrives.
type WebhookDelivery struct {
	account  *Client
	http     *http.Client
	settings func() WebhookSettings
	payload  func(context.Context, string, events.PlaybackSessionContext) any
	log      *slog.Logger

	mu    sync.RWMutex
	cache webhookCache

	// Recent completed plays guard against repeated threshold crossings if
	// a viewer seeks back. Only the delivery worker writes this ring.
	completed     [1024]string
	nextCompleted int
}

func NewWebhookDelivery(
	account *Client,
	settings func() WebhookSettings,
	payload func(context.Context, string, events.PlaybackSessionContext) any,
	log *slog.Logger,
) *WebhookDelivery {
	if log == nil {
		log = slog.Default()
	}
	hc := egress.Client(egress.CapDirect, 5*time.Second)
	// Account destinations can be on the owner's LAN. Deliver only to the
	// URLs the owner saved, even if a receiver answers with a redirect.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &WebhookDelivery{account: account, http: hc, settings: settings, payload: payload, log: log}
}

// Start subscribes before returning. The returned closer cancels requests and
// retry waits, and joins the worker before its dependencies are closed.
func (d *WebhookDelivery) Start(bus *events.Bus) func() {
	ctx, cancel := context.WithCancel(context.Background())
	patterns := make([]string, 0, len(playbackWebhooks))
	for typ := range playbackWebhooks {
		patterns = append(patterns, typ)
	}
	sub := bus.Subscribe(events.SubscriptionOptions{
		Name: "plex-webhooks", Buffer: 64, Patterns: patterns,
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer sub.Unsubscribe()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-sub.C():
				if !ok || ctx.Err() != nil {
					return
				}
				d.deliver(ctx, ev)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (d *WebhookDelivery) Status() WebhookStatus {
	settings := d.settings()
	switch {
	case !settings.Enabled:
		return WebhooksDisabled
	case settings.Token == "":
		return WebhooksUnclaimed
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.cache.token != settings.Token {
		return WebhooksWaiting
	}
	return d.cache.status
}

func (d *WebhookDelivery) destinations(ctx context.Context, token string, now time.Time) []string {
	d.mu.RLock()
	cache := d.cache
	d.mu.RUnlock()
	if cache.token == token && now.Before(cache.until) {
		return cache.urls
	}

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	urls, err := d.account.WebhookURLs(ctx, token)
	status := WebhooksReady
	ttl := webhookRefresh
	switch {
	case err != nil:
		status = WebhooksUnavailable
		ttl = time.Minute
		urls = nil
		d.log.Debug("Plex webhook list unavailable")
	case len(urls) == 0:
		status = WebhooksEmpty
	}
	d.mu.Lock()
	d.cache = webhookCache{token: token, until: now.Add(ttl), urls: urls, status: status}
	d.mu.Unlock()
	return urls
}

func (d *WebhookDelivery) deliver(ctx context.Context, ev events.Envelope) {
	settings := d.settings()
	event := playbackWebhooks[ev.Type]
	if !settings.Enabled || settings.Token == "" || event == "" {
		return
	}
	var session struct {
		events.PlaybackSessionContext
		PlayID string `json:"playId"`
	}
	if err := json.Unmarshal(ev.Payload, &session); err != nil || session.TitleKey == "" {
		return
	}
	if event == "media.scrobble" {
		// Offline imports and manual watch-state changes are not live plays.
		if session.PlayID == "" {
			return
		}
		for _, id := range d.completed {
			if id == session.PlayID {
				return
			}
		}
		d.completed[d.nextCompleted] = session.PlayID
		d.nextCompleted = (d.nextCompleted + 1) % len(d.completed)
	}
	if session.MediaType != "movie" && session.MediaType != "episode" {
		return
	}

	urls := d.destinations(ctx, settings.Token, time.Now())
	if len(urls) == 0 || d.settings() != settings {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	payload := d.payload(ctx, event, session.PlaybackSessionContext)
	if payload == nil {
		return
	}
	body, contentType, err := webhookForm(payload)
	if err != nil {
		return
	}
	d.post(ctx, settings, urls, contentType, body)
}

func webhookForm(payload any) ([]byte, string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormField("payload")
	if err != nil {
		return nil, "", err
	}
	if err := json.NewEncoder(part).Encode(payload); err != nil {
		return nil, "", err
	}
	if err := form.Close(); err != nil {
		return nil, "", err
	}
	return body.Bytes(), form.FormDataContentType(), nil
}

// Retry only failed destinations, giving each receiver its first attempt
// before waiting for any retry. The caller caps the total time for an event.
func (d *WebhookDelivery) post(ctx context.Context, settings WebhookSettings, urls []string, contentType string, body []byte) {
	pending := append([]string(nil), urls...)
	for attempt := range 3 {
		retry := pending[:0]
		for _, target := range pending {
			if ctx.Err() != nil || d.settings() != settings {
				return
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
			if err != nil {
				continue
			}
			req.Header.Set("Content-Type", contentType)
			resp, err := d.http.Do(req)
			if err != nil {
				retry = append(retry, target)
				continue
			}
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
				retry = append(retry, target)
			} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				d.log.Debug("Plex webhook delivery rejected", "status", resp.StatusCode)
			}
		}
		pending = retry
		if len(pending) == 0 {
			return
		}
		if attempt < 2 && !waitWebhookRetry(ctx, time.Second<<attempt) {
			return
		}
	}
	d.log.Debug("Plex webhook delivery exhausted retries", "receivers", len(pending))
}

func waitWebhookRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
