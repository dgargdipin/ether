package migrate

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type pmsIdentityCatalog struct {
	catalogFake
	show core.RatingKey
}

func (c pmsIdentityCatalog) ByExternalID(_ context.Context, source, id string) (*core.Title, error) {
	switch {
	case source == "tvdb" && id == "123":
		return &core.Title{Key: c.show, Type: core.TypeShow}, nil
	case source == "tvdb" && id == "456":
		key, _ := core.AllocatedKey(core.KindEpisode, 1)
		return &core.Title{Key: key, Type: core.TypeEpisode}, nil
	}
	return nil, core.ErrNotFound
}

func TestPMSEpisodeFallsBackFromNonTMDBShow(t *testing.T) {
	allocated, _ := core.AllocatedKey(core.KindShow, 1)
	want, _ := core.AllocatedKey(core.KindEpisode, 1)
	for _, parent := range []core.RatingKey{allocated, core.LocalKey(42), core.ShowKey(100_000_000)} {
		s := &Service{catalog: pmsIdentityCatalog{show: parent}}
		item := media{Type: "episode", GUID: "tvdb://123/2/3", Season: 2, Episode: 3}
		if key, err := s.mapMediaGUIDs(context.Background(), item); key != 0 || !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("parent %v mapped to %v, %v", parent, key, err)
		}
		item.Grandparent = "7"
		item.GUID = "tvdb://456"
		mapper := &sourceMapper{service: s, parents: map[string]core.RatingKey{"7": parent}}
		if key, err := mapper.resolveBody(context.Background(), item, true); key != want || err != nil {
			t.Fatalf("parent %v with direct ID mapped to %v, %v, want %v", parent, key, err, want)
		}
	}
}

type mismatchedPMSCatalog struct{ catalogFake }

func (mismatchedPMSCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if key == core.MovieKey(123) {
		return catalogFake{}.Get(ctx, core.MovieKey(11))
	}
	return catalogFake{}.Get(ctx, key)
}

func TestPMSRejectsOversizedOrMismatchedTMDBIdentity(t *testing.T) {
	for _, item := range []media{
		{Type: "movie", GUID: "tmdb://8000000000000042"},
		{Type: "episode", GUID: "tmdb://100000000/2/3"},
		{Type: "movie", GUID: "tmdb://123"}, // fake returns the wrong external ID
	} {
		s := &Service{catalog: mismatchedPMSCatalog{}}
		if key, err := s.mapMediaGUIDs(context.Background(), item); key != 0 || !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("%s mapped to %v, %v", item.GUID, key, err)
		}
	}
}
