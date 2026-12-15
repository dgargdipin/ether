package plex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/releasehealth"
)

// A release skipped by the owner's Real-Debrid name list reads, to every
// classifier of debrid errors, like one Real-Debrid already declined: the
// raw single-account Acquire and QueueDownload errors go straight to the
// classifiers. Only the error text (the console history line) differs.
func TestRealDebridNameSkipSameViewerReason(t *testing.T) {
	declined, skipped := strings.Repeat("d1", 20), strings.Repeat("e2", 20)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /torrents/addMagnet", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(451)
		fmt.Fprint(w, `{"error":"infringing_file","error_code":35}`)
	})
	mux.HandleFunc("GET /torrents", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[]`) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := config.Debrid{CachedOnly: true, RealDebridSkipAddNames: []string{"web-dl"}, Providers: []config.DebridProvider{
		{ID: "rd", Name: "Real-Debrid", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}}
	newService := func() *debrid.Service {
		return debrid.NewService(cfg, debrid.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			ProviderOptions: debrid.ProviderOptions{BaseURL: srv.URL, HTTPClient: srv.Client()}})
	}
	svc := newService()

	acquire := func(id, name, hash string) error {
		t.Helper()
		_, err := svc.Acquire(t.Context(), core.Release{ID: id, Name: name, Protocol: core.ProtocolTorrent, InfoHash: hash})
		if err == nil {
			t.Fatalf("%s: played", id)
		}
		return err
	}
	declineName, skipName := "Movie.2024.1080p.BluRay.x265-GRP", "Movie.2024.1080p.WEB-DL-GRP"
	first := acquire("declined", declineName, declined)
	remembered := acquire("remembered", declineName, declined)
	skip := acquire("skipped", skipName, skipped)
	if got := playbackMessage(first); got != msgPlayFailed {
		t.Fatalf("declined: %q", got)
	}

	classifiers := map[string]func(error) any{
		"plex playbackMessage":      func(err error) any { return playbackMessage(err) },
		"plex onlyNotCached":        func(err error) any { return onlyNotCached(err) },
		"source problem text":       func(err error) any { return frontend.PlaybackSourceProblemText(err) },
		"Is ErrNotCached":           func(err error) any { return errors.Is(err, core.ErrNotCached) },
		"Is debrid.ErrBlocked":      func(err error) any { return errors.Is(err, debrid.ErrBlocked) },
		"Is debrid.ErrBlockedHash":  func(err error) any { return errors.Is(err, debrid.ErrBlockedHash) },
		"Is debrid.ErrBlockedFile":  func(err error) any { return errors.Is(err, debrid.ErrBlockedFile) },
		"Is debrid.ErrAddRefused":   func(err error) any { return errors.Is(err, debrid.ErrAddRefused) },
		"Is ErrDownloadRefused":     func(err error) any { return errors.Is(err, core.ErrDownloadRefused) },
		"Is ErrDownloadLimit":       func(err error) any { return errors.Is(err, core.ErrDownloadLimit) },
		"Is ErrDownloadPaused":      func(err error) any { return errors.Is(err, core.ErrDownloadPaused) },
		"Is ErrDebridThrottled":     func(err error) any { return errors.Is(err, core.ErrDebridThrottled) },
		"Is ErrReleaseRejected":     func(err error) any { return errors.Is(err, core.ErrReleaseRejected) },
		"Is ErrNoSources":           func(err error) any { return errors.Is(err, core.ErrNoSources) },
		"Is ErrNotAvailable":        func(err error) any { return errors.Is(err, core.ErrNotAvailable) },
		"Is releasehealth.ErrBlock": func(err error) any { return errors.Is(err, releasehealth.ErrBlocked) },
		"Is ErrSourceUnavailable":   func(err error) any { return errors.Is(err, core.ErrSourceUnavailable) },
		"Is context.Canceled":       func(err error) any { return errors.Is(err, context.Canceled) },
		"As UncachedError":          func(err error) any { return errors.As(err, new(*frontend.UncachedError)) },
	}
	for name, classify := range classifiers {
		if got, want := classify(skip), classify(remembered); got != want {
			t.Errorf("%s: name skip %v, remembered decline %v", name, got, want)
		}
	}
	if !strings.Contains(skip.Error(), "skipped by your Real-Debrid name list") {
		t.Errorf("skip text %q", skip.Error())
	}

	// With cached-only off, a skip is refused like a decline Real-Debrid
	// gives to a new download request. A hash already remembered as
	// declined is turned away earlier with debrid.ErrAddRefused; no caller
	// outside the debrid package tells those two apart. A new service, so
	// one real decline is made and no pause starts.
	cfg.CachedOnly = false
	svc = newService()
	queue := func(id, name, hash string) error {
		t.Helper()
		_, err := svc.QueueDownload(t.Context(), core.Release{ID: id, Name: name, Protocol: core.ProtocolTorrent, InfoHash: hash})
		if err == nil {
			t.Fatalf("%s: queued", id)
		}
		return err
	}
	queueFresh := queue("q-new", declineName, declined)
	queueRemembered := queue("q-remembered", declineName, declined)
	queueSkip := queue("q-skipped", skipName, skipped)
	for name, classify := range classifiers {
		if got, want := classify(queueSkip), classify(queueFresh); got != want {
			t.Errorf("QueueDownload %s: name skip %v, new decline %v", name, got, want)
		}
		if strings.HasPrefix(name, "Is debrid.") {
			continue
		}
		if got, want := classify(queueSkip), classify(queueRemembered); got != want {
			t.Errorf("QueueDownload %s: name skip %v, remembered decline %v", name, got, want)
		}
	}
	if got := playbackMessage(queueSkip); got != msgPlayFailed {
		t.Errorf("QueueDownload skip: %q", got)
	}
}
