package app

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/store"
)

type markerRequests chan struct{}

func (m markerRequests) RoundTrip(r *http.Request) (*http.Response, error) {
	m <- struct{}{}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
}

// An opened title page asks for the skip markers as soon as it knows its
// file, so Play finds them stored.
func TestTitlePageFetchesSkipMarkers(t *testing.T) {
	db := store.OpenTest(t)
	asked := make(markerRequests, 1)
	svc := markers.New(markers.Options{DB: db, Enabled: true, HTTPClient: &http.Client{Transport: asked}})
	defer svc.Close()
	a := &App{markers: svc}
	a.prepareDetailTracks(&core.Title{Key: core.MovieKey(42), Type: core.TypeMovie}, &core.User{ID: 1}, core.ClientCaps{}, core.Release{}, core.MediaInfo{Duration: time.Hour})
	<-asked
}
