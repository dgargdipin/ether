package adapters

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/store"
)

// The playback layer excludes a rejected release by Release.ID. The resolver
// must skip the saved source and open the next persisted candidate while
// retaining the complete menu.
func TestOpenItemByteSourceExcludingSkipsSavedResolution(t *testing.T) {
	ctx := t.Context()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.ServeContent(w, req, "t.flac", time.Time{}, bytes.NewReader(make([]byte, 4096)))
	}))
	t.Cleanup(server.Close)
	db := store.OpenTest(t)
	items, err := pluginitems.New(ctx, db, pluginitems.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(items.Close)
	r := NewKindResolver(KindResolverDeps{Items: items})
	t.Cleanup(r.Close)

	item := core.KindItem{Ref: core.NewItemRef("plugin.one", "music", "track1"), Title: "Track"}
	srcA := core.PlayableSource{ID: "src-a", Pattern: kindstream.PatternDirect, URL: server.URL + "/a.flac", MIME: "audio/flac"}
	srcB := core.PlayableSource{ID: "src-b", Pattern: kindstream.PatternDirect, URL: server.URL + "/b.flac", MIME: "audio/flac"}
	if err := items.SavePartResolution(ctx, item.Ref, nil, srcA); err != nil {
		t.Fatal(err)
	}
	if err := items.SavePartCandidates(ctx, item.Ref, nil, []core.PlayableSource{srcA, srcB}, nil); err != nil {
		t.Fatal(err)
	}

	// Without an exclusion the saved copy reopens.
	bs, winner, err := r.openItemByteSourceExcluding(ctx, pluginitems.KindRecord{}, core.Library{}, item, nil, nil, nil)
	if err != nil {
		t.Fatalf("open without exclusion: %v", err)
	}
	_ = bs.Close()
	if winner.ID != "src-a" {
		t.Fatalf("winner without exclusion = %q, want src-a", winner.ID)
	}

	// The id playback excludes is playableSourceRelease(saved).ID.
	excluded := playableSourceRelease(srcA, item.Title).ID
	bs, winner, err = r.openItemByteSourceExcluding(ctx, pluginitems.KindRecord{}, core.Library{}, item, nil, nil, []string{excluded})
	if err != nil {
		t.Fatalf("open with %q excluded: %v", excluded, err)
	}
	_ = bs.Close()
	if winner.ID != "src-b" {
		t.Fatalf("winner with saved copy excluded = %q, want src-b", winner.ID)
	}
	saved, ok, _, err := items.GetPartResolutionForOpen(ctx, item.Ref, nil)
	if err != nil || !ok || saved.ID != "src-b" {
		t.Fatalf("saved resolution = %+v ok=%v err=%v, want src-b", saved, ok, err)
	}
	menu, ok, err := items.GetPartCandidates(ctx, item.Ref, nil)
	if err != nil || !ok || len(menu) != 2 || menu[0].ID != "src-a" || menu[1].ID != "src-b" {
		t.Fatalf("version list = %+v ok=%v err=%v, want both sources", menu, ok, err)
	}
}
