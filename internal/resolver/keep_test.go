package resolver

import (
	"context"

	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/lane"
)

type keepIndex struct {
	*fakeIndexer
	t        *testing.T
	finished bool
}

func (i *keepIndex) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	if lane.Of(ctx).Lane != lane.BackgroundKept || core.IndexerPurpose(ctx) != core.IndexerPurposeKeep {
		i.t.Fatal("wrong priority")
	}
	return i.fakeIndexer.Search(ctx, q)
}
func (i *keepIndex) FetchNZB(context.Context, core.Release) ([]byte, error) { panic("unexpected grab") }
func (i *keepIndex) FinishSearch(ctx context.Context, _ core.SearchRequest, _ []core.Release, _ *core.SearchGather) {
	ask, charged := core.CacheHintSearchPurpose(ctx)
	if ask || charged || lane.Decide(lane.Of(ctx), lane.SearchHints, lane.PluginProvider) != lane.No {
		i.t.Fatal("Keep allowed to reserve Play hints")
	}
	i.finished = true
}
func TestKeepSearch(t *testing.T) {
	releases := consoleReleases()
	for i, r := range releases {
		releases[i] = torrent(r)
		releases[i].InfoHash = fmt.Sprintf("%040x", i+1)
	}
	releases = append(releases, rel("nzb", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000))
	idx := &keepIndex{fakeIndexer: &fakeIndexer{releases: releases}, t: t}
	s := New(idx, nil, nil, testCfg(), Options{})
	defer s.Close()
	ctx := t.Context()
	for _, tc := range []struct {
		profile, id string
		ok          bool
	}{
		{"1080p", "hd", true}, {"1080p", "uhd", false}, {"4K", "uhd", true}, {"4K", "sd720", false}, {"1080p", "cam", false}, {"1080p", "nzb", false},
	} {
		rows, err := s.SearchForKeep(ctx, matrixTitle(), tc.profile)
		if err != nil || !idx.finished || slices.ContainsFunc(rows, func(r core.Release) bool { return r.ID == tc.id }) != tc.ok {
			t.Errorf("%+v: %v %v", tc, err, idsForKeep(rows))
		}
	}
	if _, err := s.SearchForKeep(ctx, matrixTitle(), "deleted"); err == nil {
		t.Fatal("missing profile")
	}
	if _, err := s.Block(ctx, BlockRequest{ReleaseID: "hd", Name: "blocked"}, ""); err != nil {
		t.Fatal(err)
	}
	rows, err := s.SearchForKeep(ctx, matrixTitle(), "1080p")
	if err != nil || slices.Contains(idsForKeep(rows), "hd") {
		t.Fatal(err, idsForKeep(rows))
	}
}
func idsForKeep(rs []core.Release) []string {
	var ids []string
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestKeepSearchEpisode(t *testing.T) {
	wanted := torrent(rel("pack", "Boundary.Bay.S01.720p.BluRay.x264-GRP", 10000))
	wanted.InfoHash = "bcde0123456789abcdef0123456789abcdef0123"
	wrong := torrent(rel("other", "Boundary.Bay.S02.720p.BluRay.x264-GRP", 10000))
	hidden := torrent(rel("private", "Boundary.Bay.S01.1080p.BluRay.x264-X", 12000))
	hidden.Private = true
	hidden.InfoHash = "bbbc0123456789abcdef0123456789abcdef0123"
	idx := &keepIndex{fakeIndexer: &fakeIndexer{releases: []core.Release{wrong, hidden, wanted}}, t: t}
	// No playback service: the search must never enter cache probing or acquisition.
	s := New(debrid.NewIndexer(idx, nil), nil, nil, testCfg(), Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
	defer s.Close()
	rows, err := s.SearchForKeep(t.Context(), episodeTitle(), "1080p")
	// A private torrent ranks as it does for Play; its privacy is recorded.
	if err != nil || len(rows) != 2 || !rows[0].Private || rows[0].Target == nil || rows[0].Target.Episode != 3 || rows[0].Target.PackID != "private" ||
		rows[1].Target == nil || rows[1].Target.Episode != 3 || rows[1].Target.PackID != "pack" || !core.PrivateHashSeen(hidden.InfoHash) {
		t.Fatal(err, idsForKeep(rows))
	}
}
