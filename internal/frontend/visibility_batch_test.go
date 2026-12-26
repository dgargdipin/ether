package frontend

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

// A request that prepared its movies reads local admission once per library
// scope, whatever order its titles are then checked in and under whichever
// scopes: never once per title.
func TestLocalMovieAdmissionReadsOncePerScope(t *testing.T) {
	viewer := &core.User{ID: 7}
	var titles []core.Title
	admitted := map[core.MediaType]map[core.RatingKey]bool{}
	scopes := []core.Filter{{}, {Type: core.TypeMovie, LocalOnly: true}, {Type: core.TypeShow}}
	for _, scope := range scopes {
		admitted[scope.Type] = map[core.RatingKey]bool{}
	}
	for i := range int64(40) {
		key := core.MovieKey(1000 + i)
		titles = append(titles, core.Title{Key: key, Type: core.TypeMovie})
		admitted[scopes[i%3].Type][key] = true
	}
	var mu sync.Mutex
	var reads [][]core.RatingKey
	v := Visibility{LocalMovies: func(ctx context.Context, _ *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		mu.Lock()
		reads = append(reads, slices.Clone(keys))
		mu.Unlock()
		scope, _ := core.LibraryVisibilityScope(ctx)
		out := map[core.RatingKey]core.Title{}
		for _, key := range keys {
			if admitted[scope.Type][key] {
				out[key] = core.Title{Key: key}
			}
		}
		return out, nil
	}}

	ctx := v.PrepareTitles(context.Background(), viewer, titles)
	for round := range 2 {
		for i, title := range titles {
			scope := scopes[(i+round)%3]
			check := ctx
			if scope.Type != "" {
				check = core.WithLibraryVisibilityScope(ctx, scope)
			}
			if got, want := v.LocalMovieAllowed(check, viewer, title.Key), admitted[scope.Type][title.Key]; got != want {
				t.Fatalf("round %d: %v under %+v admitted=%v, want %v", round, title.Key, scope, got, want)
			}
		}
	}
	if len(reads) != len(scopes) {
		t.Fatalf("local admission read %d times, want once per scope (%d): %v", len(reads), len(scopes), reads)
	}
	for _, keys := range reads {
		if len(keys) != len(titles) {
			t.Fatalf("a scope read %d keys, want every prepared movie (%d)", len(keys), len(titles))
		}
	}
}

// Every context of a GET shares its admission: a list prepared in one branch
// of the request answers point checks and point reads made from another.
func TestLocalMovieAdmissionIsSharedByTheRequest(t *testing.T) {
	viewer := &core.User{ID: 7}
	var titles []core.Title
	for i := range int64(25) {
		titles = append(titles, core.Title{Key: core.MovieKey(2000 + i), Type: core.TypeMovie})
	}
	reads := 0
	read := func(_ context.Context, _ *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		reads++
		out := map[core.RatingKey]core.Title{}
		for _, key := range keys {
			if key%2 == 0 {
				out[key] = core.Title{Key: key}
			}
		}
		return out, nil
	}
	v := Visibility{LocalMovies: read}
	request := reqmemo.With(context.Background())
	_ = v.PrepareLocalMovies(context.WithValue(request, struct{ branch int }{1}, true), viewer, titles)
	// The same viewer, resolved again by another layer of the request.
	again := &core.User{ID: viewer.ID}
	for _, title := range titles {
		want := title.Key%2 == 0
		if got := v.LocalMovieAllowed(request, again, title.Key); got != want {
			t.Fatalf("%v admitted=%v, want %v", title.Key, got, want)
		}
		local, err := ReadLocalMovieAdmission(request, viewer, []core.RatingKey{title.Key}, read)
		if _, got := local[title.Key]; err != nil || got != want {
			t.Fatalf("%v point read admitted=%v err=%v, want %v", title.Key, got, err, want)
		}
	}
	if reads != 1 {
		t.Fatalf("local admission read %d times for one prepared list, want 1", reads)
	}
}
