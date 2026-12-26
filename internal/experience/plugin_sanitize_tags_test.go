package experience

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type presentationOnlyPlugins struct {
	PluginLibraries
}

func (presentationOnlyPlugins) Presentation(context.Context, core.Library) (PluginPresentation, bool) {
	return PluginPresentation{}, true
}

func (presentationOnlyPlugins) FacetBuckets(context.Context, core.Library, string) ([]frontend.FacetBucket, error) {
	return nil, nil
}

func (presentationOnlyPlugins) FacetCollections(context.Context, core.Library, string, string, string, int, int) (frontend.FacetCollectionPage, error) {
	return frontend.FacetCollectionPage{}, nil
}

func (presentationOnlyPlugins) FacetPeople(context.Context, core.Library, string, string, string, int, int) (PluginFacetPeoplePage, error) {
	return PluginFacetPeoplePage{}, nil
}

// A tag link must narrow plugin libraries too: a plugin declares no "tag"
// facet, and dropping the filter listed its whole catalogue under the tag.
func TestSanitizePluginLibraryQueryKeepsTags(t *testing.T) {
	s := &Service{d: ServiceDeps{PluginLibraries: presentationOnlyPlugins{}}}
	q := frontend.ItemQuery{Filter: core.Filter{TagNames: []string{"action comedy"}, Tags: []string{"owner-tag"}, MinRating: 7}}
	got := s.sanitizePluginLibraryQuery(context.Background(), core.Library{}, q)
	if !slices.Equal(got.Filter.TagNames, []string{"action comedy"}) || !slices.Equal(got.Filter.Tags, []string{"owner-tag"}) {
		t.Fatalf("tags dropped: %+v", got.Filter)
	}
	if got.Filter.MinRating != 0 {
		t.Fatalf("undeclared filter kept: %+v", got.Filter)
	}
}
