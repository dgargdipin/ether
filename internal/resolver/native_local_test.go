package resolver

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type nativeLocalTestIndexer struct {
	localLib core.LibraryID
	localRel core.Release
	remote   core.Release
}

func (i *nativeLocalTestIndexer) Name() string { return "native-local-test" }

func (i *nativeLocalTestIndexer) allowed(ctx context.Context) bool {
	allowed, restricted := core.CatalogViewerAllowedLibraries(ctx)
	return !restricted || slices.Contains(allowed, i.localLib)
}

func (i *nativeLocalTestIndexer) MayHaveLocalFile(ctx context.Context, _ core.SearchRequest) bool {
	return i.allowed(ctx)
}

func (i *nativeLocalTestIndexer) NativeLocalFileReleases(ctx context.Context, _ core.SearchRequest) []core.Release {
	if !i.allowed(ctx) {
		return nil
	}
	return []core.Release{i.localRel}
}

func (i *nativeLocalTestIndexer) Search(_ context.Context, _ core.SearchRequest) ([]core.Release, error) {
	return []core.Release{i.remote}, nil
}

func (i *nativeLocalTestIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte("payload:" + r.ID), nil
}

func TestNativeLocalPreferAndViewerLibraryScope(t *testing.T) {
	localRel := withParsed(rel("local:deadbeef", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP.mkv", 4000))
	localRel.Protocol = "direct"
	localRel.GUID = "local-file:42"
	localRel.Indexer = "Local files"
	localRel.TitleIDs = matrixTitle().IDs
	localRel.TitleIDsEchoed = true

	remoteRel := withParsed(rel("remote:1", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4500))
	remoteRel.TitleIDs = matrixTitle().IDs
	remoteRel.TitleIDsEchoed = true

	idx := &nativeLocalTestIndexer{
		localLib: 7,
		localRel: localRel,
		remote:   remoteRel,
	}
	cfg := testCfg()
	s := New(idx, fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })

	owner := &core.User{ID: 1, IsOwner: true}
	restricted := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{1}}
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)

	// MayHaveLocalFile propagates req.User library permissions.
	if !s.MayHaveLocalFile(ctx, core.ResolveRequest{Title: matrixTitle(), User: owner}) {
		t.Fatal("owner MayHaveLocalFile = false, want true")
	}
	if s.MayHaveLocalFile(ctx, core.ResolveRequest{Title: matrixTitle(), User: restricted}) {
		t.Fatal("restricted viewer MayHaveLocalFile = true for disallowed library 7")
	}

	// Explicit Prefer: "local:..." with PreferredOnly: true must query native local files.
	res, err := s.Resolve(ctx, core.ResolveRequest{
		Title:         matrixTitle(),
		Client:        webCaps(),
		User:          owner,
		Prefer:        localRel.ID,
		PreferredOnly: true,
	})
	if err != nil {
		t.Fatalf("Resolve(Prefer=local:..., PreferredOnly=true): %v", err)
	}
	if res.Release.ID != localRel.ID {
		t.Fatalf("Resolve(Prefer=local:...) picked %q, want %q", res.Release.ID, localRel.ID)
	}

	// Owner's Auto resolution picks the native local file (and caches releases).
	autoOwner, err := s.Resolve(ctx, core.ResolveRequest{
		Title:  matrixTitle(),
		Client: webCaps(),
		User:   owner,
	})
	if err != nil || autoOwner.Release.ID != localRel.ID {
		t.Fatalf("owner Auto Resolve = %+v, err=%v; want %q", autoOwner, err, localRel.ID)
	}

	// Restricted viewer must NOT inherit the owner's cached local-file: release.
	autoRestricted, err := s.Resolve(ctx, core.ResolveRequest{
		Title:  matrixTitle(),
		Client: webCaps(),
		User:   restricted,
	})
	if err != nil {
		t.Fatalf("restricted viewer Auto Resolve: %v", err)
	}
	if autoRestricted.Release.ID != remoteRel.ID {
		t.Fatalf("restricted viewer got %q (leaked disallowed local file), want %q", autoRestricted.Release.ID, remoteRel.ID)
	}
}

// A complete short film can be smaller than the heuristic for search results.
func TestNativeLocalSmallFullLengthWinsAuto(t *testing.T) {
	title := &core.Title{Key: core.MovieKey(45745), Type: core.TypeMovie, Title: "Sintel", Year: 2010,
		IDs: core.IDs{TMDB: 45745}, Runtime: 14 * time.Minute}
	local := withParsed(rel("local:sintel", "Sintel.2010.1080p.BluRay.x264.mkv", 4))
	local.Protocol, local.GUID, local.Indexer = "direct", "local-file:4", "Local files"
	local.TitleIDs, local.TitleIDsEchoed = title.IDs, true
	remote := withParsed(rel("remote:sintel", "Sintel.2010.1080p.WEB.H264-CLASSiCALHD", 550))
	idx := &nativeLocalTestIndexer{localLib: 40, localRel: local, remote: remote}
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })

	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	res, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps(),
		User: &core.User{AllowedLibraries: []core.LibraryID{40}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Release.ID != local.ID {
		t.Fatalf("Auto picked %q, want %q", res.Release.ID, local.ID)
	}
	if res.SelectionDetail != localFilePreferred {
		t.Fatalf("selection reason = %q, want %q", res.SelectionDetail, localFilePreferred)
	}
}

type detachedLeakStreamingIndexer struct {
	nativeLocalTestIndexer
	mu         sync.Mutex
	fetchCalls []string
}

func (i *detachedLeakStreamingIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return i.SearchWith(ctx, req, nil)
}

func (i *detachedLeakStreamingIndexer) SearchWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	// Mimic StreamSources.SearchWith when called from searchLive with a detached
	// background context lacking CatalogViewer: attached local files are emitted
	// before remote results arrive.
	rels := append(i.NativeLocalFileReleases(ctx, req), i.remote)
	if arrived != nil {
		arrived(rels)
	}
	return rels, nil
}

func (i *detachedLeakStreamingIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	i.mu.Lock()
	i.fetchCalls = append(i.fetchCalls, r.ID)
	i.mu.Unlock()
	if r.GrantedLocalFile() && !i.allowed(ctx) {
		return nil, core.ErrSourceUnavailable
	}
	return []byte("payload:" + r.ID), nil
}

func TestSearchLiveDoesNotLeakViewerScopedNativeLocalFiles(t *testing.T) {
	localRel := withParsed(rel("local:deadbeef", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP.mkv", 4000))
	localRel.Protocol = "direct"
	localRel.GUID = "local-file:42"
	localRel.Indexer = "Local files"
	localRel.TitleIDs = matrixTitle().IDs
	localRel.TitleIDsEchoed = true

	remoteRel := withParsed(rel("remote:1", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4500))
	remoteRel.TitleIDs = matrixTitle().IDs
	remoteRel.TitleIDsEchoed = true

	idx := &detachedLeakStreamingIndexer{
		nativeLocalTestIndexer: nativeLocalTestIndexer{
			localLib: 7,
			localRel: localRel,
			remote:   remoteRel,
		},
	}
	cfg := testCfg()
	s := New(idx, fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })

	restricted := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{1}}
	owner := &core.User{ID: 1, IsOwner: true}
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)

	res, err := s.Resolve(ctx, core.ResolveRequest{
		Title:  matrixTitle(),
		Client: webCaps(),
		User:   restricted,
	})
	if err != nil {
		t.Fatalf("restricted Resolve: %v", err)
	}
	if res.Release.ID != remoteRel.ID {
		t.Fatalf("restricted viewer resolved %q, want %q", res.Release.ID, remoteRel.ID)
	}
	idx.mu.Lock()
	fetched := slices.Clone(idx.fetchCalls)
	idx.mu.Unlock()
	if slices.Contains(fetched, localRel.ID) {
		t.Fatalf("restricted viewer attempted disallowed local release: fetchCalls=%v", fetched)
	}
	if traces := s.Traces(); len(traces) > 0 {
		for _, c := range traces[0].Candidates {
			if c.ReleaseID == localRel.ID {
				t.Fatalf("trace leaked disallowed local release: %+v", c)
			}
		}
	}

	// Owner can still resolve the local file via resolveLocalFileFirst even though
	// searchCache stripped local-file: entries during the restricted search.
	ownerRes, err := s.Resolve(ctx, core.ResolveRequest{
		Title:  matrixTitle(),
		Client: webCaps(),
		User:   owner,
	})
	if err != nil || ownerRes.Release.ID != localRel.ID {
		t.Fatalf("owner Resolve = %+v, err=%v; want %q", ownerRes, err, localRel.ID)
	}

	// Variants must show localRel to owner and hide it from restricted viewer.
	ownerVars, err := s.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: owner}, 10)
	if err != nil || !slices.ContainsFunc(ownerVars, func(v core.ReleaseVariant) bool { return v.Release.ID == localRel.ID }) {
		t.Fatalf("owner Variants missing local file: vars=%+v err=%v", ownerVars, err)
	}
	restrictedVars, err := s.Variants(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: restricted}, 10)
	if err != nil || slices.ContainsFunc(restrictedVars, func(v core.ReleaseVariant) bool { return v.Release.ID == localRel.ID }) {
		t.Fatalf("restricted Variants leaked local file: vars=%+v err=%v", restrictedVars, err)
	}

	// Explicit version slot selection (PreferredOnly: true) must still resolve allowed native local files.
	slotAuto := versionSlot{Kind: "auto"}.id()
	autoSlotOwner, err := s.Resolve(ctx, core.ResolveRequest{
		Title:         matrixTitle(),
		Client:        webCaps(),
		User:          owner,
		Prefer:        slotAuto,
		PreferredOnly: true,
	})
	if err != nil || autoSlotOwner.Release.ID != localRel.ID {
		t.Fatalf("owner explicit Auto slot Resolve = %+v, err=%v; want %q", autoSlotOwner, err, localRel.ID)
	}
	autoSlotRestricted, err := s.Resolve(ctx, core.ResolveRequest{
		Title:         matrixTitle(),
		Client:        webCaps(),
		User:          restricted,
		Prefer:        slotAuto,
		PreferredOnly: true,
	})
	if err != nil || autoSlotRestricted.Release.ID != remoteRel.ID {
		t.Fatalf("restricted explicit Auto slot Resolve = %+v, err=%v; want %q", autoSlotRestricted, err, remoteRel.ID)
	}

	remote720 := withParsed(rel("remote:720", "The.Signal.1999.720p.WEB-DL.AAC2.0.H264-GRP", 1800))
	remote720.TitleIDs = matrixTitle().IDs
	remote720.TitleIDsEchoed = true
	tierIdx := &detachedLeakStreamingIndexer{
		nativeLocalTestIndexer: nativeLocalTestIndexer{
			localLib: 7,
			localRel: localRel,
			remote:   remote720,
		},
	}
	slotCfg := testCfg()
	slotCfg.Resolver.AlternativesPerResolution = true
	sSlot := New(tierIdx, fakeHealth{}, nil, slotCfg, Options{})
	t.Cleanup(func() { _ = sSlot.Close() })
	slot1080 := versionSlot{Kind: "tier", Height: 1080}.id()
	slotOwnerRes, err := sSlot.Resolve(ctx, core.ResolveRequest{
		Title:         matrixTitle(),
		Client:        appleTVCaps(),
		User:          owner,
		Prefer:        slot1080,
		PreferredOnly: true,
	})
	if err != nil || slotOwnerRes.Release.ID != localRel.ID {
		t.Fatalf("owner explicit 1080p slot Resolve = %+v, err=%v; want %q", slotOwnerRes, err, localRel.ID)
	}
	if slotRestrictedRes, err := sSlot.Resolve(ctx, core.ResolveRequest{
		Title:         matrixTitle(),
		Client:        appleTVCaps(),
		User:          restricted,
		Prefer:        slot1080,
		PreferredOnly: true,
	}); err == nil {
		t.Fatalf("restricted explicit 1080p slot Resolve unexpectedly succeeded with %+v", slotRestrictedRes)
	}

	// ReleaseChoices must show localRel to owner and hide it from restricted viewer.
	ownerChoices, err := s.ReleaseChoices(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: owner}, false)
	if err != nil || !slices.ContainsFunc(ownerChoices, func(v core.ReleaseVariant) bool { return v.Release.ID == localRel.ID }) {
		t.Fatalf("owner ReleaseChoices missing local file: choices=%+v err=%v", ownerChoices, err)
	}
	restrictedChoices, err := s.ReleaseChoices(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: restricted}, false)
	if err != nil || slices.ContainsFunc(restrictedChoices, func(v core.ReleaseVariant) bool { return v.Release.ID == localRel.ID }) {
		t.Fatalf("restricted ReleaseChoices leaked local file: choices=%+v err=%v", restrictedChoices, err)
	}

	// Owner console SearchReleases must still list native local files.
	consoleSearch, err := s.SearchReleases(t.Context(), matrixTitle(), SearchOptions{})
	if err != nil || !slices.ContainsFunc(consoleSearch.Releases, func(r ConsoleRelease) bool { return r.Release.ID == localRel.ID }) {
		t.Fatalf("SearchReleases missing local file: releases=%+v err=%v", consoleSearch, err)
	}

	// VersionSlots detail cache must be partitioned by AllowedLibraries for the same user ID.
	allowedSameUser := &core.User{ID: restricted.ID, AllowedLibraries: []core.LibraryID{1, 7}}
	slotsAllowed, err := s.VersionSlots(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: allowedSameUser}, 10, true)
	if err != nil || !slices.ContainsFunc(slotsAllowed, func(v core.ReleaseVariant) bool { return v.Release.ID == localRel.ID }) {
		t.Fatalf("VersionSlots(allowed) missing local file: slots=%+v err=%v", slotsAllowed, err)
	}
	slotsRestricted, err := s.VersionSlots(core.WithLocalResponse(t.Context()), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: restricted}, 10, true)
	if err != nil || slices.ContainsFunc(slotsRestricted, func(v core.ReleaseVariant) bool { return v.Release.ID == localRel.ID }) {
		t.Fatalf("VersionSlots(restricted) bled cached local file across AllowedLibraries: slots=%+v err=%v", slotsRestricted, err)
	}
}

func TestNativeLocalColdDetailSlotsAndChoices(t *testing.T) {
	localRel := withParsed(rel("local:deadbeef", "The.Signal.1999.2160p.UHD.BluRay.REMUX.DV.HDR.TrueHD.7.1.Atmos.HEVC-GRP.mkv", 48_000))
	localRel.Protocol = "direct"
	localRel.GUID = "local-file:99"
	localRel.Indexer = "Local files"
	localRel.TitleIDs = matrixTitle().IDs
	localRel.TitleIDsEchoed = true

	remoteRel := withParsed(rel("remote:1", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4500))
	remoteRel.TitleIDs = matrixTitle().IDs
	remoteRel.TitleIDsEchoed = true

	idx := &nativeLocalTestIndexer{
		localLib: 7,
		localRel: localRel,
		remote:   remoteRel,
	}
	cfg := testCfg()
	s := New(idx, fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })

	probed := core.MediaInfo{
		Container: "mkv",
		Duration:  136 * time.Minute,
		Size:      48_000_000_000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, ColorTransfer: "smpte2084"},
			{Index: 1, Type: "audio", Codec: "truehd", Channels: 8, ChannelLayout: "7.1", Language: "eng", Title: "Dolby TrueHD Atmos 7.1", Default: true},
			{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"},
		},
	}
	s.SetProbedMedia(func(r core.Release) (core.MediaInfo, bool) {
		if r.GUID == "local-file:99" {
			return probed, true
		}
		return core.MediaInfo{}, false
	})

	owner := &core.User{ID: 1, IsOwner: true}
	restricted := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{1}}
	coldCtx := core.WithColdDetail(core.WithLocalResponse(t.Context()), matrixTitle().Key)

	slots, err := s.VersionSlots(coldCtx, core.ResolveRequest{
		Title:  matrixTitle(),
		Client: appleTVCaps(),
		User:   owner,
	}, core.MaxVariants, true)
	if err != nil || len(slots) == 0 {
		t.Fatalf("cold VersionSlots = %d, err=%v", len(slots), err)
	}
	if slots[0].Release.ID != localRel.ID {
		t.Fatalf("cold Auto slot Release.ID = %q, want %q", slots[0].Release.ID, localRel.ID)
	}
	if slots[0].Availability != core.VersionInstant {
		t.Fatalf("cold Auto slot Availability = %q, want %q", slots[0].Availability, core.VersionInstant)
	}
	if slots[0].Info.Estimated || slots[0].Info.Container != "mkv" || len(slots[0].Info.Streams) != 3 {
		t.Fatalf("cold Auto slot Info = %+v, want stored probe", slots[0].Info)
	}

	// Restricted viewer must not see the local file on cold detail or ReleaseChoices.
	rSlots, err := s.VersionSlots(coldCtx, core.ResolveRequest{
		Title:  matrixTitle(),
		Client: appleTVCaps(),
		User:   restricted,
	}, core.MaxVariants, true)
	if err != nil {
		t.Fatalf("restricted VersionSlots: %v", err)
	}
	for _, sl := range rSlots {
		if sl.Release.ID == localRel.ID {
			t.Fatalf("restricted viewer saw disallowed local file in VersionSlots: %+v", sl)
		}
	}

	choices, err := s.ReleaseChoices(t.Context(), core.ResolveRequest{
		Title:  matrixTitle(),
		Client: appleTVCaps(),
		User:   owner,
	}, false)
	if err != nil || len(choices) != 1 || choices[0].Release.ID != localRel.ID {
		t.Fatalf("owner ReleaseChoices = %+v, err=%v", choices, err)
	}
	if choices[0].Availability != core.VersionInstant || choices[0].Info.Estimated {
		t.Fatalf("owner ReleaseChoices[0] = %+v, want instant probed", choices[0])
	}

	rChoices, err := s.ReleaseChoices(t.Context(), core.ResolveRequest{
		Title:  matrixTitle(),
		Client: appleTVCaps(),
		User:   restricted,
	}, false)
	if err != nil || len(rChoices) != 0 {
		t.Fatalf("restricted ReleaseChoices = %+v, err=%v, want empty", rChoices, err)
	}

	vars, err := s.Variants(t.Context(), core.ResolveRequest{
		Title:  matrixTitle(),
		Client: appleTVCaps(),
		User:   owner,
	}, core.MaxVariants)
	if err != nil || len(vars) == 0 || vars[0].Release.ID != localRel.ID {
		t.Fatalf("owner Variants = %+v, err=%v", vars, err)
	}
}

type reconnectingLocalIndexer struct {
	nativeLocalTestIndexer
	reconnected bool
}

func (*reconnectingLocalIndexer) MissingSources() error { return core.ErrNoSources }

func (i *reconnectingLocalIndexer) MayHaveLocalFile(ctx context.Context, search core.SearchRequest) bool {
	return i.reconnected && i.nativeLocalTestIndexer.MayHaveLocalFile(ctx, search)
}

func (i *reconnectingLocalIndexer) NativeLocalFileReleases(ctx context.Context, search core.SearchRequest) []core.Release {
	if !i.reconnected {
		return nil
	}
	return i.nativeLocalTestIndexer.NativeLocalFileReleases(ctx, search)
}

func TestResolveRetriesAfterPlaybackReconnectsLocalRoot(t *testing.T) {
	local := withParsed(rel("local:reconnected", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP.mkv", 4000))
	local.Protocol, local.GUID, local.Indexer = "direct", "local-file:42", "Local files"
	local.TitleIDs, local.TitleIDsEchoed = matrixTitle().IDs, true
	idx := &reconnectingLocalIndexer{nativeLocalTestIndexer: nativeLocalTestIndexer{localLib: 7, localRel: local}}
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{
		OfflineLocalFile: func(_ context.Context, _ core.SearchRequest, reprobe bool) (bool, bool) {
			if !reprobe {
				return true, false
			}
			idx.reconnected = true
			return false, true
		},
	})
	t.Cleanup(func() { _ = s.Close() })

	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: &core.User{ID: 1, IsOwner: true}}
	if _, err := s.Resolve(t.Context(), req); err != core.ErrLocalRootOffline || idx.reconnected {
		t.Fatalf("passive lookup = %v, reconnected = %t", err, idx.reconnected)
	}
	got, err := s.Resolve(core.WithExplicitPlay(t.Context()), req)
	if err != nil || got == nil || got.Release.ID != local.ID {
		t.Fatalf("Play after root recovery = %+v, %v, want local release %q", got, err, local.ID)
	}
}
