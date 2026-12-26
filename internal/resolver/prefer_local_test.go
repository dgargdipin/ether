package resolver

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Auto plays a granted local file before any fetched release,
// even when the local copy is below the profile's preferred quality.
func TestLocalFirstRanksGrantedFileFirst(t *testing.T) {
	local := rel("local", "The.Signal.1999.480p.WEB-DL.AAC2.0.H264-GRP.mkv", 900)
	local.Protocol = "direct"
	local.GUID = "plugin:tv.ether.examples.local-folders:file:/media/library/The Signal (1999)/The.Signal.1999.480p.WEB-DL.AAC2.0.H264-GRP.mkv"
	local.IndexerID = "plugin:tv.ether.examples.local-folders"
	lazy := rel("lazy", "The.Signal.1999.480p.WEB-DL.AAC2.0.H264-GRP.mkv", 900)
	lazy.Protocol = "direct"
	lazy.GUID = "plugin:tv.ether.examples.local-folders:lazy:abc"
	remote := rel("remote", "The.Signal.1999.1080p.WEB-DL.FRENCH.AAC2.0.H264-GRP", 6000)

	cfg := testCfg()
	s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	profile := s.ProfileFor(webCaps(), nil)
	profile.MinHeight = 720
	profile.Language = "fr"
	profile.AudioLanguageMode = core.AudioLanguageModeRequired
	releases := []core.Release{withParsed(remote), withParsed(lazy), withParsed(local)}
	cands, _, err := s.rankCandidates(t.Context(), req, searchRequestFor(req.Title), profile, releases, nil, "")
	s.Close()
	if err != nil || len(cands) != 3 {
		t.Fatalf("cands=%d err=%v", len(cands), err)
	}
	if got := cands[0].rel.ID; got != "local" {
		t.Fatalf("first=%s, want local", got)
	}
	if cands[0].fallback || !cands[0].audioUnverified {
		t.Fatalf("local file should bypass the quality floor while retaining audio verification: %+v", cands[0])
	}
	if primary, _ := splitDowngrades(cands, 1080); primary[0].rel.ID != "local" {
		t.Fatal("resolution fallback delayed the preferred local file")
	}
	if acceptableVariantAudio(cands)[0].rel.ID != "local" {
		t.Fatal("the Auto version slot dropped the local file")
	}
	if cands[1].rel.ID != "remote" {
		t.Fatalf("a lazy plugin stream is not a local file: second=%s", cands[1].rel.ID)
	}
}

func TestLocalFirstRespectsPolicyAudioAndDeviceCapability(t *testing.T) {
	t.Run("720p local beats 4K remote under Auto", func(t *testing.T) {
		cfg := testCfg()
		s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
		t.Cleanup(func() { _ = s.Close() })
		local := withParsed(rel("local", "The.Signal.1999.720p.WEB-DL.AAC2.0.H264-GRP.mkv", 2500))
		local.Protocol = "direct"
		local.GUID = "plugin:tv.ether.examples.local-folders:file:/media/signal-720p.mkv"
		remote4K := withParsed(rel("remote4k", "The.Signal.1999.2160p.WEB-DL.HDR.HEVC-GRP", 18000))
		caps := webCaps()
		caps.MaxHeight = 2160
		caps.VideoCodecs = []string{"h264", "hevc"}
		caps.HDR10 = true
		profile := s.ProfileFor(caps, nil)
		profile.MaxHeight = 2160
		profile.MinHeight = 1080
		profile.AllowHDR = true
		req := core.ResolveRequest{Title: matrixTitle(), Client: caps}
		cands, _, err := s.rankCandidates(t.Context(), req, searchRequestFor(req.Title), profile, []core.Release{remote4K, local}, nil, "")
		if err != nil || len(cands) != 2 {
			t.Fatalf("want both candidates, got %d err=%v", len(cands), err)
		}
		if cands[0].rel.ID != local.ID || !cands[0].localFirst || cands[0].fallback {
			t.Fatalf("720p local should beat 4K remote under Auto, got %+v", cands)
		}
	})

	for _, tc := range []struct {
		name           string
		policyFallback bool
	}{
		{name: "Never-play fallback tier ranks behind compliant remote", policyFallback: true},
		{name: "confirmed wrong audio ranks behind compliant remote"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
			t.Cleanup(func() { _ = s.Close() })
			local := signalRelease("local", "FALLBACK", "french")
			local.Protocol = "direct"
			local.GUID = "plugin:tv.ether.examples.local-folders:file:/media/movie.mkv"
			local.Info.Height = 480
			remote := signalRelease("remote", "PRIMARY", "french")
			req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
			profile := s.ProfileFor(webCaps(), nil)
			profile.MinHeight = 720
			profile.Language = "fr"
			if tc.policyFallback {
				local.Info.Languages = nil
				profile.AudioLanguageMode = core.AudioLanguageModeRequired
				profile.ReleaseRules = groupPolicy()
			} else {
				profile.AudioLanguageMode = core.AudioLanguageModePreferred
				s.SetProbedMedia(func(r core.Release) (core.MediaInfo, bool) {
					return core.MediaInfo{Streams: []core.StreamInfo{{Type: "audio", Language: "ja"}}}, r.ID == local.ID
				})
			}
			cands, _, err := s.rankCandidates(t.Context(), req, searchRequestFor(req.Title), profile, []core.Release{local, remote}, nil, "")
			if err != nil || len(cands) != 2 {
				t.Fatalf("want both candidates, got %d and %v", len(cands), err)
			}
			if cands[0].rel.ID != remote.ID {
				t.Fatalf("compliant remote should beat local outside policy/audio rules, got %+v", cands)
			}
			if cands[1].rel.ID != local.ID || cands[1].localFirst {
				t.Fatalf("local outside policy/audio rules must not keep localFirst, got %+v", cands[1])
			}
		})
	}

	t.Run("device capability limits reject incompatible local file", func(t *testing.T) {
		cfg := testCfg()
		cfg.Transcode.VideoTranscoding = "off"
		s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
		t.Cleanup(func() { _ = s.Close() })
		local4K := withParsed(rel("local4k", "The.Signal.1999.2160p.WEB-DL.HEVC-GRP.mkv", 14000))
		local4K.Protocol = "direct"
		local4K.GUID = "plugin:tv.ether.examples.local-folders:file:/media/signal-4k.mkv"
		remote1080 := withParsed(rel("remote1080", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 6000))
		caps := webCaps()
		caps.MaxHeight = 1080
		caps.VideoCodecs = []string{"h264"}
		profile := s.ProfileFor(caps, nil)
		req := core.ResolveRequest{Title: matrixTitle(), Client: caps}
		cands, _, err := s.rankCandidates(t.Context(), req, searchRequestFor(req.Title), profile, []core.Release{local4K, remote1080}, nil, "")
		if err != nil || len(cands) != 1 || cands[0].rel.ID != remote1080.ID {
			t.Fatalf("incompatible 4K HEVC local file should be rejected for 1080p H264 client, got cands=%+v err=%v", cands, err)
		}
	})
}

func TestGrantedLocalFile(t *testing.T) {
	for guid, want := range map[string]bool{
		"plugin:tv.ether.examples.local-folders:file:/media/a.mkv": true,
		"plugin:tv.ether.examples.local-folders:lazy:a":            false,
		"https://indexer.example/file:/a":                          false,
	} {
		if got := (core.Release{GUID: guid, Protocol: "direct"}).GrantedLocalFile(); got != want {
			t.Errorf("%s: %t, want %t", guid, got, want)
		}
	}
	if (core.Release{GUID: "plugin:x:file:/a.mkv"}).GrantedLocalFile() {
		t.Error("a non-direct release is not a granted local file")
	}
}

type localFirstIndexer struct {
	fakeIndexer
	arr     []core.Release
	folders []core.Release
}

func (i *localFirstIndexer) NativeLocalFileReleases(ctx context.Context, _ core.SearchRequest) []core.Release {
	if core.SpeculativeIndexerWork(ctx) {
		return nil
	}
	return i.arr
}

func (i *localFirstIndexer) LocalFileReleases(context.Context, core.SearchRequest) ([]core.Release, bool) {
	return i.folders, true
}

func TestLocalFirstRechecksPreparedAndRememberedAuto(t *testing.T) {
	for _, protocol := range []string{"vela", "plex"} {
		for _, guid := range []string{"local-file:42", "plugin:folders:file:/media/signal.mkv"} {
			t.Run(protocol+"/"+guid, func(t *testing.T) {
				ctx := t.Context()
				cfg := testCfg()
				cfg.Resolver.SourcePreference = PreferUsenet
				cfg.Resolver.SourceAlwaysFirst = true
				local := withParsed(rel("local", "The.Signal.1999.480p.WEB-DL.AAC2.0.H264-GRP.mkv", 900))
				local.Protocol, local.GUID = "direct", guid
				remote := withParsed(rel("remote", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 6000))
				indexer := &localFirstIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{remote}}}
				req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: &core.User{ID: 7}}
				req.Client.Protocol = core.Protocol(protocol)
				s := New(indexer, fakeHealth{}, store.OpenTest(t), cfg, Options{
					ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
						return core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 1080}}}, r.ID == remote.ID
					},
				})
				defer s.Close()

				warm, _ := core.WithSpeculative(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup))
				prepared, err := s.Resolve(warm, req)
				if err != nil || prepared == nil || prepared.Release.ID != remote.ID {
					t.Fatalf("warm resolution = %+v, %v", prepared, err)
				}
				if strings.HasPrefix(guid, "local-file:") {
					indexer.arr = []core.Release{local}
				} else {
					indexer.folders = []core.Release{local}
				}
				play := core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
				got, err := s.RecheckPreparedAuto(play, req, prepared)
				if err != nil || got == nil || got.Release.ID != local.ID {
					t.Fatalf("warm then play = %+v, %v", got, err)
				}

				if err := s.RecordViewerChoice(ctx, req.User.ID, req.Title, remote.ID, remote, nil); err != nil {
					t.Fatal(err)
				}
				got, err = s.RecheckPreparedAuto(play, req, prepared)
				if err != nil || got == nil || got.Release.ID != local.ID {
					t.Fatalf("remembered Auto = %+v, %v", got, err)
				}
				req.Exclude = []string{local.ID}
				got, err = s.Resolve(play, req)
				if err != nil || got == nil || got.Release.ID != remote.ID {
					t.Fatalf("fallback after local failure = %+v, %v", got, err)
				}
				req.Exclude, req.Prefer, req.PreferredOnly = nil, remote.ID, true
				got, err = s.Resolve(play, req)
				if err != nil || got == nil || got.Release.ID != remote.ID {
					t.Fatalf("exact pick = %+v, %v", got, err)
				}
			})
		}
	}
}

type presenceLocalIndexer struct {
	fakeIndexer
	mayHave      bool
	arrCalls     atomic.Int32
	folderCalls  atomic.Int32
	arr          []core.Release
	folders      []core.Release
	hangFolders  bool
	slowTail     bool
	tailAnswered atomic.Bool
}

func (i *presenceLocalIndexer) MayHaveLocalFile(context.Context, core.SearchRequest) bool {
	return i.mayHave
}

func (i *presenceLocalIndexer) NativeLocalFileReleases(context.Context, core.SearchRequest) []core.Release {
	i.arrCalls.Add(1)
	return i.arr
}

func (i *presenceLocalIndexer) LocalFileReleases(ctx context.Context, _ core.SearchRequest) ([]core.Release, bool) {
	i.folderCalls.Add(1)
	if i.hangFolders {
		<-ctx.Done()
		return nil, false
	}
	return i.folders, true
}

func (i *presenceLocalIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if !i.slowTail {
		if arrived != nil && len(i.releases) > 0 {
			arrived(i.releases)
		}
		return i.releases, nil
	}
	arrived(i.releases)
	select {
	case <-time.After(rankedSourceGrace):
		i.tailAnswered.Store(true)
		return i.releases, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type blockingHealth struct {
	blockID string
}

func (h blockingHealth) Check(ctx context.Context, payload []byte) (bool, error) {
	return h.CheckRelease(ctx, "", payload)
}

func (h blockingHealth) CheckRelease(ctx context.Context, releaseID string, _ []byte) (bool, error) {
	if releaseID == h.blockID {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return true, nil
}

func TestLocalFirstSkipsWhenNoLocalSourcesPresent(t *testing.T) {
	remote := withParsed(rel("remote", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 6000))
	idx := &presenceLocalIndexer{
		fakeIndexer: fakeIndexer{releases: []core.Release{remote}},
		mayHave:     false,
	}
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()

	play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	got, err := s.Resolve(play, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || got == nil || got.Release.ID != remote.ID {
		t.Fatalf("got=%+v err=%v, want remote", got, err)
	}
	if idx.arrCalls.Load() != 0 || idx.folderCalls.Load() != 0 {
		t.Fatalf("local sources queried despite MayHaveLocalFile=false: arr=%d folders=%d",
			idx.arrCalls.Load(), idx.folderCalls.Load())
	}
}

func TestLocalFirstHungSourceFailsFastAndFallsBack(t *testing.T) {
	t.Run("hung folder lookup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			remote := withParsed(rel("remote", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 6000))
			idx := &presenceLocalIndexer{
				fakeIndexer: fakeIndexer{releases: []core.Release{remote}},
				mayHave:     true,
				hangFolders: true,
				slowTail:    true,
			}
			s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			defer s.Close()

			start := time.Now()
			play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			got, err := s.Resolve(play, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
			elapsed := time.Since(start)
			if err != nil || got == nil || got.Release.ID != remote.ID {
				t.Fatalf("got=%+v err=%v, want remote fallback", got, err)
			}
			synctest.Wait()
			if elapsed > core.LocalFileProbeTimeout(play)+time.Second {
				t.Fatalf("hung folder lookup delayed fallback by %v (budget %v)", elapsed, core.LocalFileProbeTimeout(play))
			}
			if idx.tailAnswered.Load() {
				t.Fatal("timed-out folder lookup stalled early remote admission")
			}
		})
	})

	t.Run("hung local health check", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			local := withParsed(rel("local", "The.Signal.1999.720p.WEB-DL.AAC2.0.H264-GRP.mkv", 2000))
			local.Protocol, local.GUID = "direct", "local-file:42"
			remote := withParsed(rel("remote", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 6000))
			idx := &presenceLocalIndexer{
				fakeIndexer: fakeIndexer{releases: []core.Release{remote}},
				mayHave:     true,
				arr:         []core.Release{local},
			}
			s := New(idx, blockingHealth{blockID: local.ID}, nil, testCfg(), Options{})
			defer s.Close()

			start := time.Now()
			play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			got, err := s.Resolve(play, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
			elapsed := time.Since(start)
			if err != nil || got == nil || got.Release.ID != remote.ID {
				t.Fatalf("got=%+v err=%v, want remote fallback", got, err)
			}
			if elapsed > core.LocalFileProbeTimeout(play)+time.Second {
				t.Fatalf("hung local health check delayed fallback by %v (budget %v)", elapsed, core.LocalFileProbeTimeout(play))
			}
		})
	})
}

func TestLocalFirstRespectsPreferredOwnerPinAndSpecialModes(t *testing.T) {
	ctx := t.Context()
	local := withParsed(rel("local", "The.Signal.1999.720p.WEB-DL.AAC2.0.H264-GRP.mkv", 2000))
	local.Protocol, local.GUID = "direct", "plugin:folders:file:/media/signal.mkv"
	remote := withParsed(rel("remote", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 6000))

	t.Run("preferred owner pin beats local file on Auto", func(t *testing.T) {
		idx := &presenceLocalIndexer{
			fakeIndexer: fakeIndexer{releases: []core.Release{remote}},
			mayHave:     true,
			folders:     []core.Release{local},
		}
		s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		defer s.Close()

		if _, err := s.PinWithFallback(ctx, matrixTitle().Key, "", remote, "", true); err != nil {
			t.Fatal(err)
		}
		play := core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
		got, err := s.Resolve(play, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || got == nil || got.Release.ID != remote.ID {
			t.Fatalf("preferred owner pin lost to local file: got=%+v err=%v", got, err)
		}
		if idx.folderCalls.Load() != 0 || idx.arrCalls.Load() != 0 {
			t.Fatalf("preferred owner pin still queried local sources: arr=%d folders=%d",
				idx.arrCalls.Load(), idx.folderCalls.Load())
		}
	})

	t.Run("failed preferred owner pin falls back to local file", func(t *testing.T) {
		idx := &presenceLocalIndexer{
			fakeIndexer: fakeIndexer{releases: []core.Release{remote}},
			mayHave:     true,
			folders:     []core.Release{local},
		}
		health := fakeHealth{unhealthy: map[string]bool{remote.ID: true}}
		s := New(idx, health, nil, testCfg(), Options{})
		defer s.Close()

		if _, err := s.PinWithFallback(ctx, matrixTitle().Key, "", remote, "", true); err != nil {
			t.Fatal(err)
		}
		play := core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
		got, err := s.Resolve(play, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || got == nil || got.Release.ID != local.ID || got.PreferenceFailed != remote.ID {
			t.Fatalf("failed preferred pin fallback = %+v err=%v, want local with PreferenceFailed=%s", got, err, remote.ID)
		}
	})

	t.Run("disc navigation and background checks skip local admission", func(t *testing.T) {
		idx := &presenceLocalIndexer{
			fakeIndexer: fakeIndexer{releases: []core.Release{remote}},
			mayHave:     true,
			folders:     []core.Release{local},
		}
		s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		defer s.Close()

		discCtx := core.WithDiscNavigation(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
		got, err := s.Resolve(discCtx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || got == nil || got.Release.ID != remote.ID {
			t.Fatalf("disc navigation = %+v err=%v, want remote", got, err)
		}
		if idx.folderCalls.Load() != 0 {
			t.Fatalf("disc navigation ran local-first lookup: folders=%d", idx.folderCalls.Load())
		}

		bgCtx := core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
		got, err = s.Resolve(bgCtx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || got == nil || got.Release.ID != remote.ID {
			t.Fatalf("background check = %+v err=%v, want remote", got, err)
		}
		if idx.folderCalls.Load() != 0 {
			t.Fatalf("background check ran local-first lookup: folders=%d", idx.folderCalls.Load())
		}
	})
}

type cinemaLocalIndexer struct{ localFirstIndexer }

func (*cinemaLocalIndexer) MissingSources() error { return core.ErrNoSources }

func TestCinemaResolveUsesLocalSourceWithoutIndexers(t *testing.T) {
	local := withParsed(rel("local", "The.Signal.1999.480p.WEB-DL.AAC2.0.H264-GRP.mkv", 900))
	local.Protocol, local.GUID = "direct", "plugin:folders:file:/media/signal.mkv"
	idx := &cinemaLocalIndexer{localFirstIndexer: localFirstIndexer{folders: []core.Release{local}}}
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: &core.User{ID: 7}}
	ctx := core.WithPrerollPreparation(core.WithCachedIndexerSearch(t.Context()))
	got, err := s.Resolve(ctx, req)
	if err != nil || got == nil || got.Release.ID != local.ID {
		t.Fatalf("cache-only cinema warm-up = %+v, %v, want local release %q", got, err, local.ID)
	}

	// An exact choice already carries a release; it needs no indexer search
	// even when it has not appeared in the resolver's library candidates.
	req.Prefer, req.PreferredOnly = local.ID, true
	ctx = core.WithExactReleaseChoice(core.WithExplicitPlay(t.Context()), local)
	got, err = s.Resolve(ctx, req)
	if err != nil || got == nil || got.Release.ID != local.ID {
		t.Fatalf("exact local playback = %+v, %v, want local release %q", got, err, local.ID)
	}
}
