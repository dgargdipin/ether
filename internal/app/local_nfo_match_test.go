package app

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestLocalNFOMatchPrecedence(t *testing.T) {
	const movie = `<movie>
		<uniqueid type="tvdb" default="true">42</uniqueid>
		<uniqueid type="imdb"> tt0123456 </uniqueid>
		<uniqueid type="tmdb">101</uniqueid>
		<uniqueid type="tmdb" default="true">no</uniqueid>
		<uniqueid type="tmdb" default="true">202</uniqueid>
	</movie>`
	nfo, err := parseManualNFO(strings.NewReader(movie))
	if err != nil {
		t.Fatal(err)
	}
	want := []localNFOID{{"tmdb", "202"}, {"imdb", "tt0123456"}, {"tvdb", "42"}}
	if got := localNFOIDs(nfo); !slices.Equal(got, want) {
		t.Fatalf("lookup order = %v, want %v", got, want)
	}

	a := &App{}
	if match, err := a.localNFOMatch(context.Background(), strings.NewReader(movie), "show", 0); match != nil || err != nil {
		t.Fatalf("movie NFO used for show: %v, %v", match, err)
	}
}
