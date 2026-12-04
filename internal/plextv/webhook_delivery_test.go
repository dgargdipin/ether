package plextv

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
)

func TestPlaybackWebhookDelivery(t *testing.T) {
	var mu sync.Mutex
	var received []string
	var attempts atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("X-Plex-Token") != "" {
			t.Errorf("unexpected receiver request: %s", r.Method)
		}
		form, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		part, err := form.NextPart()
		if err != nil || part.FormName() != "payload" {
			t.Errorf("expected payload part, got %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var payload struct {
			Event string `json:"event"`
		}
		if err := json.NewDecoder(part).Decode(&payload); err != nil {
			t.Error(err)
		}
		if _, err := form.NextPart(); err != io.EOF {
			t.Errorf("expected end of multipart form, got %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		received = append(received, payload.Event)
	}))
	defer receiver.Close()

	var lookups atomic.Int32
	var denied atomic.Bool
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/user/webhooks" || r.Header.Get("X-Plex-Token") != "fake-owner" {
			t.Errorf("unexpected account request: %s %s", r.Method, r.URL.Path)
		}
		if denied.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `<MediaContainer><webhook url="`+receiver.URL+`"/><webhook url="`+receiver.URL+`"/></MediaContainer>`)
	}))
	defer account.Close()
	client, err := New(Options{BaseURL: account.URL, HTTPClient: account.Client()})
	if err != nil {
		t.Fatal(err)
	}
	settings := WebhookSettings{Enabled: true, Token: "fake-owner"}
	d := NewWebhookDelivery(client, func() WebhookSettings { return settings },
		func(_ context.Context, event string, _ events.PlaybackSessionContext) any {
			return map[string]string{"event": event}
		}, slog.Default())
	d.http = receiver.Client()

	event := events.Envelope{Payload: json.RawMessage(`{"titleKey":"movie:603","mediaType":"movie","playId":"play1"}`)}
	for _, typ := range []string{
		events.EventPlaybackSessionStarted, events.EventPlaybackSessionPaused,
		events.EventPlaybackSessionResumed, events.EventPlaybackSessionCompleted,
		events.EventPlaybackSessionCompleted, events.EventPlaybackSessionStopped,
	} {
		event.Type = typ
		d.deliver(t.Context(), event)
	}
	want := []string{"media.play", "media.pause", "media.resume", "media.scrobble", "media.stop"}
	func() {
		mu.Lock()
		defer mu.Unlock()
		if !reflect.DeepEqual(received, want) || lookups.Load() != 1 || attempts.Load() != 6 || d.Status() != WebhooksReady {
			t.Fatalf("delivery = %v, lookups = %d, attempts = %d, status = %s", received, lookups.Load(), attempts.Load(), d.Status())
		}
	}()

	settings.Enabled = false
	d.deliver(t.Context(), event)
	if attempts.Load() != 6 || d.Status() != WebhooksDisabled {
		t.Fatal("disabled webhooks attempted delivery")
	}

	// Advance the cache clock explicitly to exercise a failed refresh.
	settings.Enabled = true
	denied.Store(true)
	d.destinations(t.Context(), settings.Token, time.Now().Add(webhookRefresh))
	d.deliver(t.Context(), event)
	if attempts.Load() != 6 || lookups.Load() != 2 || d.Status() != WebhooksUnavailable {
		t.Fatal("failed refresh should discard old URLs and cache the error")
	}
}

func TestPlaybackWebhookSubscriberBoundsQueue(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		_, _ = io.WriteString(w, "[]")
	}))
	defer account.Close()
	defer close(release)
	client, err := New(Options{BaseURL: account.URL, HTTPClient: account.Client()})
	if err != nil {
		t.Fatal(err)
	}
	bus := events.NewBus(events.BusOptions{})
	defer bus.Close()
	d := NewWebhookDelivery(client, func() WebhookSettings {
		return WebhookSettings{Enabled: true, Token: "fake-owner"}
	}, nil, slog.Default())
	stop := d.Start(bus)
	defer stop()
	event := events.Envelope{
		Type:    events.EventPlaybackSessionStarted,
		Payload: json.RawMessage(`{"titleKey":"movie:603","mediaType":"movie","playId":"play1"}`),
	}
	bus.Publish(event)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("webhook subscriber did not receive playback event")
	}
	for range 65 {
		bus.Publish(event)
	}
	sub := bus.Stats().Subscribers[0]
	if sub.Queued != 64 || sub.Dropped != 1 {
		t.Fatalf("unexpected queue stats: %+v", sub)
	}
}
