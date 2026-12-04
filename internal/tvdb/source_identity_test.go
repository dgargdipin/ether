package tvdb

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestShowExternalIDsOnlyFetchesSeriesRecord(t *testing.T) {
	c := NewSource("", func() (string, string) { return "fixture-key", "en" })
	tr := newTransport()
	var requests []string
	tr.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.URL.Path)
		const links = `{"status":"success","data":{"id":335985,"remoteIds":[{"sourceName":"IMDB","id":"tt7826108"},{"sourceName":"TMDB","id":"93392"}]}}`
		body := links
		if r.URL.Path == "/v4/login" {
			body = `{"status":"success","data":{"token":"fixture-token"}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	c.transport = tr
	got, err := c.ShowExternalIDs(t.Context(), 335985)
	want := core.IDs{TVDB: 335985, IMDB: "tt7826108", TMDB: 93392}
	if err != nil || got != want {
		t.Fatalf("IDs = %+v, %v, want %+v", got, err, want)
	}
	if strings.Join(requests, ",") != "/v4/login,/v4/series/335985/extended" {
		t.Fatalf("unexpected request sequence %v", requests)
	}
}
