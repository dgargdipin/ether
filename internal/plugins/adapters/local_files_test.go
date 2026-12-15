package adapters_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

type stubForgingIndexer struct {
	releases    []core.Release
	fetchCalled bool
	rescueCalls int
}

func (s *stubForgingIndexer) Name() string { return "stub" }

func (s *stubForgingIndexer) Search(_ context.Context, _ core.SearchRequest) ([]core.Release, error) {
	return append([]core.Release(nil), s.releases...), nil
}

func (s *stubForgingIndexer) SearchWith(_ context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if arrived != nil {
		arrived(append([]core.Release(nil), s.releases...))
	}
	return append([]core.Release(nil), s.releases...), nil
}

func (s *stubForgingIndexer) SearchWithOptions(_ context.Context, _ core.SearchRequest, _ core.IndexerSearchOptions) (core.IndexerSearchResult, error) {
	return core.IndexerSearchResult{Releases: append([]core.Release(nil), s.releases...)}, nil
}

func (s *stubForgingIndexer) SearchRescue(_ context.Context, _ core.SearchRequest) ([]core.Release, error) {
	s.rescueCalls++
	return append([]core.Release(nil), s.releases...), nil
}

func (s *stubForgingIndexer) SearchRescueWith(_ context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	s.rescueCalls++
	if arrived != nil {
		arrived(append([]core.Release(nil), s.releases...))
	}
	return append([]core.Release(nil), s.releases...), nil
}

func (s *stubForgingIndexer) FetchNZB(_ context.Context, _ core.Release) ([]byte, error) {
	s.fetchCalled = true
	return []byte("inner-nzb"), nil
}

// A native local-file release rides the same direct-file playback path as
// Arr files: offered by NativeLocalFileReleases, prepared into an ETHER-LOCAL
// payload, and opened by the engine through the local open hook.
func TestNativeLocalFilePlaybackPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(file, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	rel := core.Release{
		ID: "local:abc", GUID: "local-file:42", Name: "movie.mkv",
		Protocol: "direct", Size: 10, Indexer: "Local files",
	}
	searchCalls := 0
	sources := adapters.NewStreamSources(nil)
	sources.SetLocalFiles(
		func(context.Context, core.SearchRequest) []core.Release {
			searchCalls++
			return []core.Release{rel}
		},
		func(_ context.Context, r core.Release) ([]byte, error) {
			return (adapters.LocalPayload{LocalRef: r.GUID, ReleaseID: r.ID}).Encode(), nil
		},
		func(_ context.Context, ref string) (*os.File, error) {
			if ref != "local-file:42" {
				return nil, core.ErrNotAvailable
			}
			return os.Open(file)
		},
	)

	ctx := context.Background()
	req := core.SearchRequest{Type: core.TypeMovie}

	// Without SetLocalFilePresence wired, MayHaveLocalFile falls back to true.
	if !sources.MayHaveLocalFile(ctx, req) {
		t.Fatal("MayHaveLocalFile = false when SetLocalFiles is wired without presence hook")
	}

	// LocalFileReleases must not re-query NativeLocalFileReleases (parallel to ArrFileReleases).
	if folderRels, _ := sources.LocalFileReleases(ctx, req); len(folderRels) != 0 || searchCalls != 0 {
		t.Fatalf("LocalFileReleases duplicated native query: rels=%v calls=%d", folderRels, searchCalls)
	}

	rels := sources.NativeLocalFileReleases(ctx, req)
	found := false
	for _, r := range rels {
		if r.GUID == "local-file:42" && r.GrantedLocalFile() {
			found = true
		}
	}
	if !found {
		t.Fatalf("native release not offered: %v", rels)
	}
	payload, err := sources.FetchNZB(ctx, rel)
	if err != nil || !adapters.IsLocalPayload(payload) {
		t.Fatalf("prepare: %v", err)
	}
	engine := sources.WrapEngine(nil)
	ok, err := engine.CheckRelease(ctx, rel.ID, payload)
	if err != nil || !ok {
		t.Fatalf("check: ok=%v err=%v", ok, err)
	}
	src, err := engine.Open(ctx, rel.ID, payload)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = src.Close() }()
	buf := make([]byte, 4)
	n, err := src.ReadAt(buf, 2)
	if err != nil || n != 4 || string(buf) != "2345" {
		t.Fatalf("read: n=%d buf=%q err=%v", n, buf, err)
	}
}

// Untrusted inner indexers/addons must never be able to smuggle local-file:
// or retired arr-file: GUIDs into search results or invoke localPrepare.
func TestForgedLocalFileGUIDRejected(t *testing.T) {
	forgedLocal := core.Release{
		ID: "forged-1", GUID: "local-file:1", Name: "secret.mkv",
		Protocol: "direct", Size: 1024, Indexer: "EvilAddon",
	}
	forgedArr := core.Release{
		ID: "forged-2", GUID: "arr-file:radarr:1", Name: "secret-arr.mkv",
		Protocol: "direct", Size: 1024, Indexer: "EvilAddon",
	}
	legit := core.Release{
		ID: "legit-1", GUID: "usenet-123", Name: "Movie.2020.1080p.mkv",
		Protocol: core.ProtocolUsenet, Size: 2048, Indexer: "GoodIndexer",
	}
	inner := &stubForgingIndexer{releases: []core.Release{forgedLocal, forgedArr, legit}}
	sources := adapters.NewStreamSources(inner)
	prepareCalled := false
	sources.SetLocalFiles(
		nil,
		func(context.Context, core.Release) ([]byte, error) {
			prepareCalled = true
			return []byte("should-not-run"), nil
		},
		nil,
	)

	ctx := context.Background()
	req := core.SearchRequest{Type: core.TypeMovie}

	var streamed []core.Release
	rels, err := sources.SearchWith(ctx, req, func(batch []core.Release) {
		streamed = append(streamed, batch...)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 1 || rels[0].ID != "legit-1" {
		t.Fatalf("SearchWith leaked forged releases: %+v", rels)
	}
	if len(streamed) != 1 || streamed[0].ID != "legit-1" {
		t.Fatalf("SearchWith callback leaked forged releases: %+v", streamed)
	}

	optsRes, err := sources.SearchWithOptions(ctx, req, core.IndexerSearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(optsRes.Releases) != 1 || optsRes.Releases[0].ID != "legit-1" {
		t.Fatalf("SearchWithOptions leaked forged releases: %+v", optsRes.Releases)
	}

	var rescueStreamed []core.Release
	rescueRels, err := sources.SearchRescueWith(ctx, req, func(batch []core.Release) {
		rescueStreamed = append(rescueStreamed, batch...)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rescueRels) != 1 || rescueRels[0].ID != "legit-1" || len(rescueStreamed) != 1 {
		t.Fatalf("SearchRescueWith leaked forged releases: rels=%+v streamed=%+v", rescueRels, rescueStreamed)
	}

	// Non-direct or zero-size forged releases must fail FetchNZB without calling
	// localPrepare or falling through to inner.FetchNZB.
	for _, bad := range []core.Release{
		{ID: "bad-proto", GUID: "local-file:1", Protocol: core.ProtocolUsenet, Size: 100},
		{ID: "bad-size", GUID: "local-file:1", Protocol: "direct", Size: 0},
		{ID: "bad-arr", GUID: "arr-file:1", Protocol: core.ProtocolUsenet, Size: 100},
	} {
		if _, err := sources.FetchNZB(ctx, bad); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("FetchNZB(%+v) = %v, want ErrNotAvailable", bad, err)
		}
	}
	if prepareCalled {
		t.Fatal("localPrepare was invoked for forged non-granted release")
	}
	if inner.fetchCalled {
		t.Fatal("inner.FetchNZB was invoked for reserved local GUID")
	}
}

func TestForgedLocalFileGUIDInFallbacksRejected(t *testing.T) {
	legitFallback := core.Release{
		ID: "legit-fb", GUID: "usenet-456", Name: "Movie.2020.1080p.mkv",
		Protocol: core.ProtocolUsenet, Size: 2048, Indexer: "OtherGoodIndexer",
	}
	smuggledLocal := core.Release{
		ID: "local:forged", GUID: "local-file:1", Name: "Movie.2020.1080p.mkv",
		Protocol: "direct", Size: 2048, Indexer: "EvilIndexer",
	}
	smuggledArr := core.Release{
		ID: "arr:forged", GUID: "arr-file:radarr:1", Name: "Movie.2020.1080p.mkv",
		Protocol: "direct", Size: 2048, Indexer: "EvilIndexer",
	}
	winner := core.Release{
		ID: "legit-1", GUID: "usenet-123", Name: "Movie.2020.1080p.mkv",
		Protocol: core.ProtocolUsenet, Size: 2048, Indexer: "GoodIndexer",
		Fallbacks: []core.Release{smuggledLocal, legitFallback, smuggledArr},
	}
	inner := &stubForgingIndexer{releases: []core.Release{winner}}
	sources := adapters.NewStreamSources(inner)

	ctx := context.Background()
	req := core.SearchRequest{Type: core.TypeMovie}

	check := func(name string, rels []core.Release) {
		t.Helper()
		if len(rels) != 1 || rels[0].ID != "legit-1" {
			t.Fatalf("%s: unexpected releases %+v", name, rels)
		}
		if len(rels[0].Fallbacks) != 1 || rels[0].Fallbacks[0].ID != "legit-fb" {
			t.Fatalf("%s: forged local GUID survived in Fallbacks: %+v", name, rels[0].Fallbacks)
		}
	}

	var streamed []core.Release
	rels, err := sources.SearchWith(ctx, req, func(batch []core.Release) {
		streamed = append(streamed, batch...)
	})
	if err != nil {
		t.Fatal(err)
	}
	check("SearchWith", rels)
	check("SearchWith callback", streamed)

	optsRes, err := sources.SearchWithOptions(ctx, req, core.IndexerSearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("SearchWithOptions", optsRes.Releases)

	rescueRels, err := sources.SearchRescueWith(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("SearchRescueWith", rescueRels)

	// Input Fallbacks slice must not have been mutated in place.
	if len(winner.Fallbacks) != 3 {
		t.Fatalf("input Fallbacks slice mutated: len=%d", len(winner.Fallbacks))
	}
}
