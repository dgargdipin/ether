package markers

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// heldTransport answers only when told, as a marker service that is down.
type heldTransport struct {
	asked  chan struct{}
	answer chan struct{}
}

func (h *heldTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.asked <- struct{}{}
	select {
	case <-h.answer:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
		Body: io.NopCloser(strings.NewReader(`{"credits":[{"start_ms":500000,"end_ms":590000}]}`))}, nil
}

// A start never waits for a marker service that does not answer. The request
// goes on, and its markers are there for the next question.
func TestPlaybackMarkersDoNotWaitForASilentService(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	held := &heldTransport{asked: make(chan struct{}, 4), answer: make(chan struct{})}
	s := New(Options{DB: db, Enabled: true, HTTPClient: &http.Client{Transport: held}})
	defer s.Close()
	key := core.EpisodeKey(42, 1, 2)
	info := core.MediaInfo{Duration: 10 * time.Minute, Chapters: []core.Chapter{{Title: "Intro", Start: time.Second, End: 20 * time.Second}}}
	for range 2 { // one answer asks twice
		got, err := s.PlaybackMarkers(t.Context(), key, info)
		if err != nil || len(got) != 1 || got[0].Type != "intro" {
			t.Fatalf("without an answer: %+v, %v, want the file's own intro", got, err)
		}
	}
	<-held.asked
	if s.o.Now().UnixNano() >= s.unansweredUntil.Load() {
		t.Fatal("the next start waits for the silent service again")
	}
	if n := len(held.asked); n != 0 {
		t.Fatalf("%d more requests for one title", n)
	}
	fetched := s.Warm(key, info) // joins the running request
	close(held.answer)
	<-fetched
	got, err := s.PlaybackMarkers(t.Context(), key, info)
	if err != nil || len(got) != 2 || got[1].Type != "credits" {
		t.Fatalf("after the answer: %+v, %v, want intro and credits", got, err)
	}
}

// Markers that are stored already are given out at once and without a request.
func TestPlaybackMarkersUseStoredOnes(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	transport := &markerCountingTransport{}
	s := New(Options{DB: db, Enabled: true, HTTPClient: &http.Client{Transport: transport}})
	defer s.Close()
	key := core.EpisodeKey(42, 1, 2)
	info := core.MediaInfo{Duration: 10 * time.Minute}
	if err := s.Put(context.Background(), key, info.Duration, []Marker{{Type: "credits", StartMS: 500000, EndMS: 590000}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.PlaybackMarkers(t.Context(), key, info)
	if err != nil || len(got) != 1 || got[0].Type != "credits" || transport.calls != 0 {
		t.Fatalf("stored markers: %+v, %v, %d requests", got, err, transport.calls)
	}
}

// Background warms that never get an answer cannot keep a viewer's request
// from being sent, and both share one request for the same file.
func TestPlaybackMarkersAskWhileBackgroundWarmsHang(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	held := &heldTransport{asked: make(chan struct{}, 2*maxConcurrentWarms), answer: make(chan struct{})}
	s := New(Options{DB: db, Enabled: true, HTTPClient: &http.Client{Transport: held}})
	defer s.Close()
	info := core.MediaInfo{Duration: 10 * time.Minute}
	for episode := range maxConcurrentWarms {
		s.Warm(core.EpisodeKey(42, 1, episode+1), info)
	}
	for range maxConcurrentWarms {
		<-held.asked
	}
	if _, err := s.PlaybackMarkers(t.Context(), core.EpisodeKey(42, 1, 1), info); err != nil {
		t.Fatal(err)
	}
	if n := len(held.asked); n != 0 {
		t.Fatalf("%d more requests for a file already asked about", n)
	}
	if _, err := s.PlaybackMarkers(t.Context(), core.EpisodeKey(42, 2, 1), info); err != nil {
		t.Fatal(err)
	}
	<-held.asked
}
