package experience

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type previewCollections struct {
	core.Collections
	members     map[core.RatingKey][]core.RatingKey
	headerReads int
}

func (p *previewCollections) PersonalCollectionKeysAfter(context.Context, *core.Viewer, int64, int) ([]core.RatingKey, error) {
	return nil, nil
}

func (p *previewCollections) CollectionReadHeaders(_ context.Context, _ *core.Viewer, keys []core.RatingKey, _ bool) (map[core.RatingKey]*core.Collection, error) {
	p.headerReads++
	out := map[core.RatingKey]*core.Collection{}
	for _, key := range keys {
		out[key] = &core.Collection{Key: key, Type: core.TypeMovie}
	}
	// Someone else's personal list never feeds a shared row.
	if c := out[core.SmartKey(3)]; c != nil {
		c.OwnerUserID = 99
	}
	return out, nil
}

func (p *previewCollections) CollectionReadPage(_ context.Context, _ *core.Viewer, key core.RatingKey, _ int64, _, limit int) ([]core.CollectionCardMember, string, error) {
	var out []core.CollectionCardMember
	for n, member := range p.members[key] {
		if n < limit {
			out = append(out, core.CollectionCardMember{Position: int64(n), Key: member})
		}
	}
	return out, "r1", nil
}

type hidesTitles map[core.RatingKey]bool

func (h hidesTitles) Allowed(_ *core.User, t *core.Title) bool { return !h[t.Key] }

func TestCollectionPreviewTitlesKeepToWhatTheViewerMayOpen(t *testing.T) {
	hidden, shown := core.MovieKey(1), core.MovieKey(2)
	mixed, restricted, private := core.SmartKey(1), core.SmartKey(2), core.SmartKey(3)
	src := &previewCollections{members: map[core.RatingKey][]core.RatingKey{
		mixed: {hidden, shown}, restricted: {hidden}, private: {shown},
	}}
	titleReads := 0
	viewer := &core.User{ID: 7}
	s := NewDirectService(ServiceDeps{
		Active:      func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Collections: src,
		CachedGetMany: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			titleReads++
			out := map[core.RatingKey]core.Title{}
			for _, key := range keys {
				out[key] = core.Title{Key: key, Type: core.TypeMovie, Title: "Movie"}
			}
			return out, nil
		},
		NoProviderWait: func(ctx context.Context) context.Context { return ctx },
		Visibility: Visibility{
			Policy:     hidesTitles{hidden: true},
			SectionFor: func(core.MediaType) (int, bool) { return 1, true },
		},
	})
	got, err := s.CollectionPreviewTitles(context.Background(), viewer, []core.RatingKey{mixed, restricted, private, mixed}, 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(got[mixed]) != 1 || got[mixed][0].Key != shown {
		t.Errorf("mixed collection previews %+v, want only the title the viewer may open", got[mixed])
	}
	if len(got[restricted]) != 0 || len(got[private]) != 0 {
		t.Errorf("previews leaked: restricted %+v, private %+v", got[restricted], got[private])
	}
	if src.headerReads != 1 || titleReads != 1 {
		t.Errorf("%d header reads and %d title reads for one row, want one each", src.headerReads, titleReads)
	}
}
