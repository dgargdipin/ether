package app

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexWebhookFromSharedPlaybackCompletion(t *testing.T) {
	ctx := t.Context()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Plex.Claimed = true
		c.Plex.Token = "test-owner-token"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	type payload struct {
		Event    string
		Metadata struct {
			Title string
			GUID  string                `json:"guid"`
			Guid  []struct{ ID string } `json:"Guid"`
		}
	}
	received := make(chan payload, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(64 << 10); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body payload
		if err := json.Unmarshal([]byte(r.FormValue("payload")), &body); err != nil {
			t.Error(err)
		}
		select {
		case received <- body:
		default:
			t.Error("duplicate webhook")
		}
	}))
	defer receiver.Close()
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/user/webhooks" || r.Header.Get("X-Plex-Token") != "test-owner-token" {
			t.Errorf("unexpected Plex account request: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `[{"url":"`+receiver.URL+`"}]`)
	}))
	defer account.Close()
	client, err := plextv.New(plextv.Options{BaseURL: account.URL, HTTPClient: account.Client()})
	if err != nil {
		t.Fatal(err)
	}
	a := &App{
		cfg: cfg, db: db, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		state: state.New(db, state.Options{}), plextv: client,
	}
	a.catalog, err = catalog.New(db, nil, cfg.Read().Catalog, a.log)
	if err != nil {
		t.Fatal(err)
	}
	a.initEventBus()
	a.initMediaEventBridges()
	a.wirePlexWebhooks()
	defer a.Close()
	if got := a.plexWebhookStatus(); got != string(plextv.WebhooksWaiting) {
		t.Fatalf("before playback, status = %q", got)
	}

	key := core.MovieKey(603)
	if err := a.catalog.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: "The Matrix",
		IDs: core.IDs{TMDB: 603, IMDB: "tt0133093"}}, true); err != nil {
		t.Fatal(err)
	}
	watch := state.WithOrigin(ctx, state.Origin{Surface: core.Protocol("vela"), SessionID: "fake-play", ClientID: "fake-player"})
	if err := a.state.Progress(watch, 1, key, 95*time.Minute, 100*time.Minute, "playing"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if got.Event != "media.scrobble" || got.Metadata.Title != "The Matrix" || got.Metadata.GUID != "com.plexapp.agents.themoviedb://603?lang=en" ||
			len(got.Metadata.Guid) != 2 || got.Metadata.Guid[0].ID != "imdb://tt0133093" ||
			got.Metadata.Guid[1].ID != "tmdb://603" {
			t.Fatalf("unexpected webhook: %+v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no scrobble webhook after playback crossed the watched threshold")
	}
}
