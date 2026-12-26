package frontend

import "testing"

func TestMergeSearchTitleIdentitiesKeepsBestRowsAndLeadingCount(t *testing.T) {
	leading := []Title{
		{Key: MovieKey(1), Type: TypeMovie, IDs: IDs{TMDB: 1}, SearchScore: 0.7},
		{Key: MovieKey(1), Type: TypeMovie, IDs: IDs{TMDB: 1}, SearchScore: 0.8},
	}
	rest := []Title{
		{Key: MovieKey(2), Type: TypeMovie, IDs: IDs{TMDB: 1}, SearchScore: 1},
		{Key: MovieKey(3), Type: TypeMovie, IDs: IDs{IMDB: "tt123"}, SearchScore: 0.4},
		{Key: MovieKey(4), Type: TypeMovie, IDs: IDs{IMDB: "tt123"}, SearchScore: 0.9},
		{Key: ShowKey(4), Type: TypeShow, IDs: IDs{IMDB: "tt123"}, SearchScore: 0.9},
	}
	got, prefix := MergeSearchTitleIdentities(leading, rest)
	if prefix != 1 || len(got) != 3 {
		t.Fatalf("got %d hits with %d leading, want 3 with 1 leading", len(got), prefix)
	}
	if got[0].Key != MovieKey(1) || got[0].SearchScore != 0.8 || got[1].Key != MovieKey(4) || got[2].Key != ShowKey(4) {
		t.Fatalf("unexpected winners: %v, %v, %v", got[0].Key, got[1].Key, got[2].Key)
	}
}
