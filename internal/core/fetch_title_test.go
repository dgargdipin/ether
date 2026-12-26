package core

import (
	"context"
	"testing"
)

func TestFetchTitleNamesTheTitleAndItsShow(t *testing.T) {
	ep := &Title{Key: EpisodeKey(1399, 1, 2), Type: TypeEpisode}
	film := &Title{Key: MovieKey(603), Type: TypeMovie}
	for _, tc := range []struct {
		ctx         context.Context
		title, show RatingKey
	}{
		{context.Background(), 0, 0},
		{WithFetchTitle(context.Background(), nil), 0, 0},
		{WithFetchTitle(context.Background(), film), film.Key, 0},
		{WithFetchTitle(context.Background(), ep), ep.Key, ShowKey(1399)},
	} {
		if title, show := FetchTitle(tc.ctx); title != tc.title || show != tc.show {
			t.Fatalf("FetchTitle = %d,%d want %d,%d", title, show, tc.title, tc.show)
		}
	}
}
