package resolver

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/vault"
)

type gatedReadyIndexer struct {
	fakeIndexer
	finish <-chan struct{}
}

func (i *gatedReadyIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, _ func([]core.Release)) ([]core.Release, error) {
	select {
	case <-i.finish:
		return i.releases, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type readyCountingHealth struct {
	calls atomic.Int32
	ok    bool
	err   error
}

func (h *readyCountingHealth) Check(context.Context, []byte) (bool, error) {
	h.calls.Add(1)
	return h.ok, h.err
}

type preparedReuseIndexer struct {
	releases   []core.Release
	searchWait <-chan struct{}
	searches   atomic.Int32
	fetches    atomic.Int32
	byID       map[string]func(core.Release) ([]byte, error)
	queueCalls atomic.Int32
	queueErr   error
}

func (i *preparedReuseIndexer) Name() string { return "test" }

func (i *preparedReuseIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return i.SearchWith(ctx, req, nil)
}

func (i *preparedReuseIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, _ func([]core.Release)) ([]core.Release, error) {
	i.searches.Add(1)
	if i.searchWait != nil {
		select {
		case <-i.searchWait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return i.releases, nil
}

func (i *preparedReuseIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	i.fetches.Add(1)
	if fn := i.byID[r.ID]; fn != nil {
		return fn(r)
	}
	return []byte("nzb:" + r.ID), nil
}

func (i *preparedReuseIndexer) QueueDownload(_ context.Context, _ core.Release) ([]byte, error) {
	i.queueCalls.Add(1)
	if i.queueErr != nil {
		return nil, i.queueErr
	}
	return nil, fmt.Errorf("queued: %w", core.ErrDownloadQueued)
}

func TestPreparedAutoRanksReadySourcesBeforeLiveSearchFinishes(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mobile         bool
		mode           string
		wantCopy       bool
		videoOff       bool
		preferredAudio bool
	}{
		{name: "only prefers SDR copy with the encoder available", mode: "only", wantCopy: true},
		{name: "strong keeps higher-scoring UHD", mode: "strong"},
		{name: "iPhone starts the prepared release with a cold cache", mode: "strong", mobile: true},
		{name: "disabled encoder uses SDR copy", mode: "only", videoOff: true, wantCopy: true},
		{name: "wrong audio waits for preferred language", mode: "only", preferredAudio: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				finish := make(chan struct{})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				clock := &fakeClock{t: time.Date(2026, 12, 4, 2, 52, 57, 0, time.UTC)}
				title := &core.Title{Key: core.MovieKey(438631), IDs: core.IDs{TMDB: 438631}, Type: core.TypeMovie, Title: "Dune", Year: 2021, Language: "en", Released: time.Date(2021, 9, 15, 0, 0, 0, 0, time.UTC)}
				cfg := testCfg()
				cfg.Resolver.PreferDirectVersions = tc.mode
				cfg.Resolver.OptimisticStart = true
				dv := withParsed(rel("stored", "Dune 2021 2160p BluRay REMUX DV HDR ENG LATINO CASTELLANO HINDI ITA FRE GER DDP5 1 H265 MP4 BEN THE MEN", 70000))
				hd := vault.Entry{Key: "bt:ade449279c83427964987c34c28ee1256adf2e3c", Kind: vault.KindTorrent,
					Name: "Dune 2021 BluRay 1080p DDP 5 1 x264-hallowed", Size: 12000 << 20, Health: vault.HealthOK}
				hdID := vault.ReleaseFor(hd).ID
				later := withParsed(rel("later", "Dune.2021.1080p.BluRay.x264.DUAL-C76", 14000))
				ix := &gatedReadyIndexer{
					finish:      finish,
					fakeIndexer: fakeIndexer{releases: []core.Release{later}},
				}
				s := New(ix, fakeHealth{}, nil, cfg, Options{
					Now:   clock.now,
					Vault: &replayVault{entries: []vault.Entry{hd}},
					ReleaseTitleIDs: func(_ context.Context, kind core.MediaType, name string) (core.IDs, error) {
						if kind == core.TypeMovie && name == "Dune 2021" {
							return title.IDs, nil
						}
						return core.IDs{}, nil
					},
					ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
						video := core.StreamInfo{Type: "video", Codec: "h264", Width: 1920, Height: 1080}
						switch r.ID {
						case dv.ID:
							video.Codec, video.Width, video.Height = "hevc", 3840, 2160
						case hdID:
						default:
							return core.MediaInfo{}, false
						}
						return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
							video, {Type: "audio", Codec: "eac3", Language: "en"},
						}}, true
					},
				})
				defer s.Close()
				caps := appleTVCaps()
				caps.Protocol = "vela"
				if tc.mobile {
					caps.Platform, caps.Device = "iOS", "iPhone"
				}
				caps.NoVideoTranscode = tc.videoOff
				ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
				ctx, search := core.WithAudioSearch(ctx, func(core.Release) bool { return false })
				if tc.preferredAudio {
					search.SetPreference(func(r core.Release, _ core.MediaInfo) core.AudioEvidence {
						if r.ID == later.ID {
							return core.AudioMultilingual
						}
						return core.AudioUnknown
					})
				}
				decide := func(info core.MediaInfo, _ *core.Resolution) core.Decision {
					if info.Video().Codec == "hevc" {
						return core.Decision{Kind: core.DecisionTranscode, ToneMap: true}
					}
					return core.Decision{Kind: core.DecisionRemux, VideoCopy: true}
				}
				ctx = core.WithSourceDecision(ctx, core.SourceDecision{
					Options: core.DecideOptions{DirectStream: true, AudioStream: -1, SubtitleStream: -1},
					Decide:  decide,
					Compatibility: func(info core.MediaInfo, res *core.Resolution, _ core.ClientCaps) core.Decision {
						return decide(info, res)
					},
				})
				var got *core.Resolution
				var err error
				go func() {
					got, err = s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: caps},
						&core.Resolution{Release: dv, NZB: []byte("stored-payload"), HealthVerified: true})
				}()
				synctest.Wait()
				if tc.preferredAudio {
					if got != nil || err != nil {
						t.Fatalf("selected wrong audio before live results: %+v, %v", got, err)
					}
					close(finish)
					synctest.Wait()
					if err != nil || got == nil || got.Release.ID != later.ID {
						t.Fatalf("after live search got %+v, %v, want %q", got, err, later.ID)
					}
					return
				}
				wantID, wantPayload := dv.ID, "stored-payload"
				if tc.wantCopy {
					wantID, wantPayload = hdID, "nzb:"+hdID
				}
				if err != nil || got == nil || got.Release.ID != wantID || string(got.NZB) != wantPayload {
					t.Fatalf("before releasing live search got %+v, %v, want ready release %q", got, err, wantID)
				}
				if _, ok := s.peekSearchCacheFor(searchRequestFor(title)); ok {
					t.Fatal("live results appeared in cache before the indexer answered")
				}
				close(finish)
				synctest.Wait()
				if results, ok := s.peekSearchCacheFor(searchRequestFor(title)); !ok || len(results) != 1 || results[0].ID != "later" {
					t.Fatalf("background discovery did not populate the cache: %+v, hit=%t", results, ok)
				}
			})
		})
	}
}

func TestPreparedAutoMobileQualificationGuards(t *testing.T) {
	title := &core.Title{Key: core.MovieKey(438631), IDs: core.IDs{TMDB: 438631}, Type: core.TypeMovie, Title: "Dune", Year: 2021, Language: "en", Released: time.Date(2021, 9, 15, 0, 0, 0, 0, time.UTC),
		// synctest starts its clock in 2000, so the home release must precede it.
		HomeVideoReleased: time.Date(1999, 12, 1, 0, 0, 0, 0, time.UTC)}
	dv := withParsed(rel("stored", "Dune.2021.2160p.UHD.BluRay.x265-STORED", 40000))
	hdVault := vault.Entry{
		Key:    "bt:ade449279c83427964987c34c28ee1256adf2e3c",
		Kind:   vault.KindTorrent,
		Name:   "Dune.2021.1080p.BluRay.x264-VAULT",
		Size:   12000 << 20,
		Health: vault.HealthOK,
	}
	hdVaultRel := vault.ReleaseFor(hdVault)
	liveRel := withParsed(rel("live", "Dune.2021.1080p.BluRay.x264-LIVE", 10000))

	mobileCaps := func() core.ClientCaps {
		caps := appleTVCaps()
		caps.Protocol = "vela"
		caps.Platform, caps.Device = "iOS", "iPhone"
		return caps
	}
	probed := func(r core.Release) (core.MediaInfo, bool) {
		video := core.StreamInfo{Type: "video", Codec: "h264", Width: 1920, Height: 1080}
		if r.ID == dv.ID {
			video = core.StreamInfo{Type: "video", Codec: "hevc", Width: 3840, Height: 2160}
		}
		return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
			video, {Type: "audio", Codec: "aac", Language: "en"},
		}}, true
	}

	t.Run("policy ceiling rejects prepared and does not start uncached vault on mobile cold cache", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			finish := make(chan struct{})
			cfg := testCfg()
			cfg.Quality.Default = "hd-cap"
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "hd-cap", MaxHeight: 1080}}
			ix := &gatedReadyIndexer{finish: finish, fakeIndexer: fakeIndexer{releases: []core.Release{liveRel}}}
			s := New(ix, fakeHealth{}, nil, cfg, Options{
				Vault:       &replayVault{entries: []vault.Entry{hdVault}},
				ProbedMedia: probed,
			})
			defer s.Close()

			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			var got *core.Resolution
			var err error
			go func() {
				got, err = s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: mobileCaps()},
					&core.Resolution{Release: dv, NZB: []byte("stored-payload"), HealthVerified: true})
			}()
			synctest.Wait()
			if got != nil || err != nil {
				t.Fatalf("mobile cold cache started disqualified prepared or uncached vault release: %+v, %v", got, err)
			}
			close(finish)
			synctest.Wait()
			if err != nil || got == nil || (got.Release.ID != liveRel.ID && got.Release.ID != hdVaultRel.ID) {
				t.Fatalf("after live discovery got %+v, %v", got, err)
			}
		})
	})

	t.Run("recently failed prepared release is not reused", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			finish := make(chan struct{})
			ix := &gatedReadyIndexer{finish: finish, fakeIndexer: fakeIndexer{releases: []core.Release{liveRel}}}
			s := New(ix, fakeHealth{}, nil, testCfg(), Options{ProbedMedia: probed})
			defer s.Close()

			s.noteFailedHealth(dv.ID)
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			var got *core.Resolution
			var err error
			go func() {
				got, err = s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: mobileCaps()},
					&core.Resolution{Release: dv, NZB: []byte("stored-payload"), HealthVerified: true})
			}()
			synctest.Wait()
			if got != nil || err != nil {
				t.Fatalf("reused recently failed prepared release before live search: %+v, %v", got, err)
			}
			close(finish)
			synctest.Wait()
			if err != nil || got == nil || got.Release.ID != liveRel.ID {
				t.Fatalf("after live search got %+v, %v; want %q", got, err, liveRel.ID)
			}
		})
	})

	t.Run("dead vault prepared release is rejected", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			finish := make(chan struct{})
			deadVault := hdVault
			deadVault.Health = vault.HealthDead
			ix := &gatedReadyIndexer{finish: finish, fakeIndexer: fakeIndexer{releases: []core.Release{liveRel}}}
			s := New(ix, fakeHealth{}, nil, testCfg(), Options{
				Vault:       &replayVault{entries: []vault.Entry{deadVault}},
				ProbedMedia: probed,
			})
			defer s.Close()

			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			var got *core.Resolution
			var err error
			go func() {
				got, err = s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: mobileCaps()},
					&core.Resolution{Release: hdVaultRel, NZB: []byte("stored-payload"), HealthVerified: true})
			}()
			synctest.Wait()
			if got != nil || err != nil {
				t.Fatalf("started dead vault prepared release before live search: %+v, %v", got, err)
			}
			close(finish)
			synctest.Wait()
			if err != nil || got == nil || got.Release.ID != liveRel.ID {
				t.Fatalf("after live search got %+v, %v; want %q", got, err, liveRel.ID)
			}
		})
	})

	t.Run("debrid payload validates expiry and provider allowlist", func(t *testing.T) {
		clock := &fakeClock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
		debridRel := withParsed(core.Release{
			ID: "debrid-hd", Protocol: core.ProtocolTorrent,
			Name: "Dune.2021.1080p.BluRay.x264-DEBRID", Size: 12000 << 20,
			InfoHash:     "0123456789abcdef0123456789abcdef01234567",
			DebridCached: []string{config.DebridRealDebrid},
		})
		mkPayload := func(exp time.Time) []byte {
			return (debrid.Payload{
				Provider: "rd-1",
				Kind:     config.DebridRealDebrid,
				InfoHash: debridRel.InfoHash,
				Path:     "Dune.2021.mkv",
				Size:     debridRel.Size,
				URL:      "https://cdn.example.invalid/dune.mkv",
				Expires:  exp,
			}).Encode()
		}

		// Fresh link starts immediately with zero health-check network calls.
		synctest.Test(t, func(t *testing.T) {
			finish := make(chan struct{})
			defer close(finish)
			hc := &readyCountingHealth{ok: true}
			ix := &gatedReadyIndexer{finish: finish, fakeIndexer: fakeIndexer{releases: []core.Release{liveRel}}}
			s := New(ix, hc, nil, testCfg(), Options{Now: clock.now, ProbedMedia: probed})
			defer s.Close()

			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			res, err := s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: mobileCaps()},
				&core.Resolution{Release: debridRel, NZB: mkPayload(clock.now().Add(time.Hour)), HealthVerified: true})
			if err != nil || res == nil || res.Release.ID != debridRel.ID {
				t.Fatalf("fresh debrid prepared release got %+v, %v; want %q", res, err, debridRel.ID)
			}
			if got := hc.calls.Load(); got != 0 {
				t.Fatalf("fresh debrid link invoked health checker %d times, want 0", got)
			}
		})

		// Expired link must check health and reject when unhealthy.
		synctest.Test(t, func(t *testing.T) {
			finish := make(chan struct{})
			hc := &readyCountingHealth{ok: false, err: core.ErrSourceUnavailable}
			ix := &gatedReadyIndexer{finish: finish, fakeIndexer: fakeIndexer{releases: []core.Release{liveRel}}}
			s := New(ix, hc, nil, testCfg(), Options{Now: clock.now, ProbedMedia: probed})
			defer s.Close()

			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			var got *core.Resolution
			var err error
			go func() {
				got, err = s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: mobileCaps()},
					&core.Resolution{Release: debridRel, NZB: mkPayload(clock.now().Add(-time.Minute)), HealthVerified: true})
			}()
			synctest.Wait()
			if got != nil || err != nil {
				t.Fatalf("expired unhealthy debrid release fast-started: %+v, %v", got, err)
			}
			if hc.calls.Load() == 0 {
				t.Fatal("expired debrid link did not run health verification")
			}
			close(finish)
			synctest.Wait()
		})

		// Disabled debrid kind is rejected even when unexpired.
		config.SetDebridKindAllowedFunc(func(kind string) bool { return kind != config.DebridRealDebrid })
		t.Cleanup(func() { config.SetDebridKindAllowedFunc(nil) })
		synctest.Test(t, func(t *testing.T) {
			finish := make(chan struct{})
			hc := &readyCountingHealth{ok: true}
			ix := &gatedReadyIndexer{finish: finish, fakeIndexer: fakeIndexer{releases: []core.Release{liveRel}}}
			s := New(ix, hc, nil, testCfg(), Options{Now: clock.now, ProbedMedia: probed})
			defer s.Close()

			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			var got *core.Resolution
			var err error
			go func() {
				got, err = s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: mobileCaps()},
					&core.Resolution{Release: debridRel, NZB: mkPayload(clock.now().Add(time.Hour)), HealthVerified: true})
			}()
			synctest.Wait()
			if got != nil || err != nil {
				t.Fatalf("disabled debrid provider fast-started: %+v, %v", got, err)
			}
			close(finish)
			synctest.Wait()
		})
	})

	t.Run("empty prepared payload does not bypass mobile cold cache", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			finish := make(chan struct{})
			ix := &gatedReadyIndexer{finish: finish, fakeIndexer: fakeIndexer{releases: []core.Release{liveRel}}}
			s := New(ix, fakeHealth{}, nil, testCfg(), Options{
				Vault:       &replayVault{entries: []vault.Entry{hdVault}},
				ProbedMedia: probed,
			})
			defer s.Close()

			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			var got *core.Resolution
			var err error
			go func() {
				got, err = s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: mobileCaps()},
					&core.Resolution{Release: dv, NZB: nil, HealthVerified: true})
			}()
			synctest.Wait()
			if got != nil || err != nil {
				t.Fatalf("empty prepared payload bypassed mobile cold cache: %+v, %v", got, err)
			}
			close(finish)
			synctest.Wait()
		})
	})
}

func TestPreferredPinBeatsPreparedAutoAndCachedDiscovery(t *testing.T) {
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	s := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, nil, testCfg(), Options{
		ProbedMedia: func(core.Release) (core.MediaInfo, bool) {
			return core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 1080}}}, true
		},
	})
	defer s.Close()
	pin := preferRelease(t, s, "sd720", true)
	prepared, ok := s.LookupRelease("hd")
	if !ok {
		t.Fatal("missing cached alternative")
	}
	for _, protocol := range []string{"plex", "jellyfin", "vela"} {
		t.Run(protocol, func(t *testing.T) {
			caps := webCaps()
			caps.Protocol = core.Protocol(protocol)
			res, err := s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: matrixTitle(), Client: caps},
				&core.Resolution{Release: prepared, NZB: []byte("ready"), HealthVerified: true})
			if err != nil || res == nil || res.Release.ID != pin.Release.ID {
				t.Fatalf("Auto played earlier source instead of pin: %+v %v", res, err)
			}
		})
	}
}

func TestPreparedAutoChecksHigherRankedCachedTier(t *testing.T) {
	title := matrixTitle()
	releases := movieReleases()
	prepared := withParsed(releases[1])
	s := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, testCfg(), Options{
		ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
			if r.ID != prepared.ID {
				return core.MediaInfo{}, false
			}
			return core.MediaInfo{Streams: []core.StreamInfo{
				{Type: "video", Codec: "hevc", Width: 3840, Height: 2160},
			}}, true
		},
	})
	defer s.Close()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	s.rememberSearchResults(searchRequestFor(title), releases)
	res, err := s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()},
		&core.Resolution{Title: title.Key, Release: prepared, NZB: []byte("prepared"), HealthVerified: true})
	if err != nil || res == nil || res.Release.ID != "uhd" || !res.HealthVerified {
		t.Fatalf("Auto did not check and pick UHD: %+v, %v", res, err)
	}
}

func TestPreparedAutoUsenetReusesPayloadWithoutRefetchOrForegroundHealth(t *testing.T) {
	title := matrixTitle()
	deadLead := withParsed(rel("dead-lead", "The.Signal.1999.2160p.UHD.BluRay.x265-LEAD", 25000))
	prepared := withParsed(rel("prepared-steps", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-STEPS", 12000))

	t.Run("Plex stream-scoped decision and excludes reuse prepared payload immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			finish := make(chan struct{})
			defer close(finish)
			hc := &readyCountingHealth{ok: true}
			ix := &preparedReuseIndexer{
				releases:   []core.Release{deadLead, prepared},
				searchWait: finish,
			}
			s := New(ix, hc, nil, testCfg(), Options{
				ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
					if r.ID != prepared.ID {
						return core.MediaInfo{}, false
					}
					return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
						{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
						{Index: 1, Type: "audio", Codec: "eac3", Language: "en"},
					}}, true
				},
			})
			defer s.Close()
			s.rememberSearchResults(searchRequestFor(title), []core.Release{deadLead, prepared})

			caps := appleTVCaps()
			caps.Protocol = "plex"
			decide := func(core.MediaInfo, *core.Resolution) core.Decision {
				return core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true}
			}
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			ctx = core.WithSourceDecision(ctx, core.SourceDecision{
				Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: 1, SubtitleStream: -1},
				Decide:  decide,
				Compatibility: func(info core.MediaInfo, res *core.Resolution, _ core.ClientCaps) core.Decision {
					return decide(info, res)
				},
			})

			// Exclude deadLead (mirroring Prewarm's FailedReleases) and pass an
			// opening-proven optimistic Usenet resolution (HealthVerified: false).
			res, err := s.RecheckPreparedAuto(ctx, core.ResolveRequest{
				Title:   title,
				Client:  caps,
				Exclude: []string{deadLead.ID},
			}, &core.Resolution{
				Title:          title.Key,
				Release:        prepared,
				NZB:            []byte("prepared-nzb-xml"),
				HealthVerified: false,
			})
			if err != nil || res == nil || res.Release.ID != prepared.ID || string(res.NZB) != "prepared-nzb-xml" {
				t.Fatalf("RecheckPreparedAuto got %+v, %v; want reused %q", res, err, prepared.ID)
			}
			if got := ix.fetches.Load(); got != 0 {
				t.Fatalf("prepared Usenet reuse re-fetched NZB %d times, want 0", got)
			}
			// Background optimistic check runs asynchronously after reuse returns.
			synctest.Wait()
			if got := hc.calls.Load(); got != 1 {
				t.Fatalf("background post-start health check ran %d times, want 1", got)
			}
		})
	})

	t.Run("fallback through validateOne reuses prepared NZB without refetch or foreground health block", func(t *testing.T) {
		healthUnblock := make(chan struct{})
		defer close(healthUnblock)
		var healthCalls atomic.Int32
		blockingHealth := preparedHealthFunc(func(ctx context.Context, _ []byte) (bool, error) {
			healthCalls.Add(1)
			select {
			case <-healthUnblock:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		})
		ix := &preparedReuseIndexer{releases: []core.Release{prepared}}
		// ProbedMedia absent forces resolveReadyAuto to fall through to
		// resolvePass -> validateOne while preparedAutoSource is attached.
		s := New(ix, blockingHealth, nil, testCfg(), Options{})
		defer s.Close()
		s.rememberSearchResults(searchRequestFor(title), []core.Release{prepared})

		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		res, err := s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()},
			&core.Resolution{Title: title.Key, Release: prepared, NZB: []byte("warm-nzb"), HealthVerified: false})
		if err != nil || res == nil || res.Release.ID != prepared.ID || string(res.NZB) != "warm-nzb" {
			t.Fatalf("fallback RecheckPreparedAuto got %+v, %v; want %q", res, err, prepared.ID)
		}
		if got := ix.fetches.Load(); got != 0 {
			t.Fatalf("validateOne re-fetched prepared NZB %d times, want 0", got)
		}
	})
}

type preparedHealthFunc func(context.Context, []byte) (bool, error)

func (f preparedHealthFunc) Check(ctx context.Context, data []byte) (bool, error) {
	return f(ctx, data)
}

func TestPreparedAutoSkipsRememberedDebridMissesAndWrongContent(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 9, 10, 14, 0, 0, time.UTC)}
	title := &core.Title{
		Key: core.MovieKey(9799), IDs: core.IDs{TMDB: 9799}, Type: core.TypeMovie,
		Title: "The Fast and the Furious", Year: 2001, Runtime: 106 * time.Minute, Language: "en",
		Released: time.Date(2001, 6, 22, 0, 0, 0, 0, time.UTC),
	}
	const (
		discHash     = "bd3521f600000000000000000000000000000001"
		uncachedHash = "e6d8c91200000000000000000000000000000002"
		preparedHash = "b71b40e200000000000000000000000000000003"
	)
	discVault := vault.Entry{
		Key: "bt:" + discHash, Kind: vault.KindTorrent,
		Name: "The.Fast.and.the.Furious.2001.2160p.BluRay.HEVC.DTS-X.7.1-TERMiNAL",
		Size: 68000 << 20, Health: vault.HealthOK, OwnerMatch: true,
	}
	preparedVault := vault.Entry{
		Key: "bt:" + preparedHash, Kind: vault.KindTorrent,
		Name: "The.Fast.and.the.Furious.2001.2160p.WEB-DL.DDP5.1.H.265-READY",
		Size: 22000 << 20, Health: vault.HealthOK, OwnerMatch: true,
	}
	discRel := vaultSearchRelease(discVault)
	preparedRel := vaultSearchRelease(preparedVault)

	liveDiscDup := withParsed(core.Release{
		ID: "live-disc-dup", Protocol: core.ProtocolTorrent,
		Name: discVault.Name, Size: discVault.Size, InfoHash: discHash,
	})
	liveUncached := withParsed(core.Release{
		ID: "live-uncached", Protocol: core.ProtocolTorrent,
		Name: "The.Fast.and.the.Furious.2001.2160p.UHD.BluRay.REMUX.HEVC.TrueHD.7.1-MISS",
		Size: 28000 << 20, InfoHash: uncachedHash,
	})
	liveUncachedDup := withParsed(core.Release{
		ID: "live-uncached-dup", Protocol: core.ProtocolTorrent,
		Name: liveUncached.Name, Size: liveUncached.Size, InfoHash: uncachedHash,
	})
	liveReady := withParsed(core.Release{
		ID: "live-ready", Protocol: core.ProtocolTorrent,
		Name: preparedVault.Name, Size: preparedVault.Size, InfoHash: preparedHash,
	})
	preparedPayload := (debrid.Payload{
		Provider: "tb-1",
		Kind:     config.DebridTorBox,
		InfoHash: preparedHash,
		Path:     "The.Fast.and.the.Furious.2001.1080p.mkv",
		Size:     preparedRel.Size,
		URL:      "https://cdn.example.invalid/ff2001.mkv",
		Expires:  clock.now().Add(time.Hour),
	}).Encode()

	synctest.Test(t, func(t *testing.T) {
		var blockLive atomic.Bool
		blocked := make(chan struct{})

		var discCalls, uncachedCalls atomic.Int32
		ix := &preparedReuseIndexer{
			releases: []core.Release{liveDiscDup, liveUncached, liveUncachedDup, liveReady},
			byID: map[string]func(core.Release) ([]byte, error){
				discRel.ID: func(core.Release) ([]byte, error) {
					discCalls.Add(1)
					return nil, fmt.Errorf("disc folder: %w", core.ErrWrongContent)
				},
				liveDiscDup.ID: func(core.Release) ([]byte, error) {
					discCalls.Add(1)
					return nil, fmt.Errorf("disc folder: %w", core.ErrWrongContent)
				},
				liveUncached.ID: func(core.Release) ([]byte, error) {
					uncachedCalls.Add(1)
					return nil, fmt.Errorf("torbox: not ready: %w", core.ErrNotCached)
				},
				liveUncachedDup.ID: func(core.Release) ([]byte, error) {
					uncachedCalls.Add(1)
					return nil, fmt.Errorf("torbox: not ready: %w", core.ErrNotCached)
				},
				preparedRel.ID: func(core.Release) ([]byte, error) {
					return preparedPayload, nil
				},
				liveReady.ID: func(core.Release) ([]byte, error) {
					return preparedPayload, nil
				},
			},
		}
		cfg := testCfg()
		cfg.Debrid.CachedOnly = true
		cfg.Resolver.MaxCandidates = 6
		cfg.Resolver.SearchCacheTTL = config.Duration(10 * time.Minute)
		s := New(&preparedReuseWaitIndexer{inner: ix, block: &blockLive, wait: blocked}, fakeHealth{}, nil, cfg, Options{
			Now:   clock.now,
			Vault: &putNoopVault{replayVault: replayVault{entries: []vault.Entry{discVault, preparedVault}}},
			ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
				if r.ID != preparedRel.ID {
					return core.MediaInfo{}, false
				}
				return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
					{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Type: "audio", Codec: "dts", Language: "en"},
				}}, true
			},
		})
		defer s.Close()

		caps := appleTVCaps()
		caps.Protocol = "vela"
		playCtx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)

		// Initial warm resolve learns that the higher-ranked BluRay disc folder
		// is ErrWrongContent and the 2160p WEB-DL torrent is ErrNotCached.
		warmRes, err := s.Resolve(playCtx, core.ResolveRequest{Title: title, Client: caps})
		if err != nil || warmRes == nil || (warmRes.Release.ID != preparedRel.ID && warmRes.Release.ID != liveReady.ID) {
			t.Fatalf("initial resolve got %+v, %v; want %q", warmRes, err, preparedRel.ID)
		}
		initialDisc, initialUncached := discCalls.Load(), uncachedCalls.Load()
		if initialDisc == 0 || initialUncached == 0 {
			t.Fatalf("expected initial resolve to observe higher-ranked misses (disc=%d, uncached=%d)", initialDisc, initialUncached)
		}

		// Expire search cache and block live search so any fallthrough to
		// live-early search or debrid FetchNZB would hang / increment counters.
		clock.add(15 * time.Minute)
		blockLive.Store(true)

		for play := 1; play <= 2; play++ {
			res, err := s.RecheckPreparedAuto(playCtx, core.ResolveRequest{Title: title, Client: caps},
				&core.Resolution{Title: title.Key, Release: preparedRel, NZB: preparedPayload, HealthVerified: true})
			if err != nil || res == nil || res.Release.ID != preparedRel.ID {
				t.Fatalf("play #%d got %+v, %v; want immediate reuse of %q", play, res, err, preparedRel.ID)
			}
			if discCalls.Load() != initialDisc || uncachedCalls.Load() != initialUncached {
				t.Fatalf("play #%d retried failed higher-ranked torrents (disc=%d->%d, uncached=%d->%d)",
					play, initialDisc, discCalls.Load(), initialUncached, uncachedCalls.Load())
			}
		}
		close(blocked)
		synctest.Wait()
	})

	t.Run("all-uncached slate still queues download when CachedOnly is false", func(t *testing.T) {
		ix := &preparedReuseIndexer{
			releases: []core.Release{liveUncached},
			byID: map[string]func(core.Release) ([]byte, error){
				liveUncached.ID: func(core.Release) ([]byte, error) {
					return nil, fmt.Errorf("torbox: not ready: %w", core.ErrNotCached)
				},
			},
		}
		cfg := testCfg()
		cfg.Debrid.CachedOnly = false
		s := New(ix, fakeHealth{}, nil, cfg, Options{Now: clock.now})
		defer s.Close()
		s.noteUncachedTorrent(liveUncached)

		playCtx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		_, err := s.Resolve(playCtx, core.ResolveRequest{Title: title, Client: appleTVCaps()})
		if !errors.Is(err, core.ErrDownloadQueued) || ix.queueCalls.Load() != 1 {
			t.Fatalf("Resolve with only recently-uncached candidates got err=%v, queueCalls=%d; want ErrDownloadQueued and 1 queue call",
				err, ix.queueCalls.Load())
		}
	})
}

type preparedReuseWaitIndexer struct {
	inner *preparedReuseIndexer
	block *atomic.Bool
	wait  <-chan struct{}
}

func (i *preparedReuseWaitIndexer) Name() string { return "test" }

func (i *preparedReuseWaitIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return i.SearchWith(ctx, req, nil)
}

func (i *preparedReuseWaitIndexer) SearchWith(ctx context.Context, req core.SearchRequest, onBatch func([]core.Release)) ([]core.Release, error) {
	if i.block.Load() {
		select {
		case <-i.wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return i.inner.SearchWith(ctx, req, onBatch)
}

func (i *preparedReuseWaitIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	return i.inner.FetchNZB(ctx, r)
}

type putNoopVault struct {
	replayVault
}

func (v *putNoopVault) Put(_ context.Context, _ vault.PutRequest) (vault.Key, error) {
	return "", nil
}

func TestPreparedAutoReuseLatencyHarness(t *testing.T) {
	// Local virtual-clock harness (synctest: 0 ms real wall time) measuring
	// Cause A (Plex Usenet: 1.3s NZB /api/stream + 1.2s par2/STAT = 2.5s) and
	// Cause B (Vela TorBox: 504ms live-early + 2x 1.3s trial add/info/delete = 3.1s).
	synctest.Test(t, func(t *testing.T) {
		title := matrixTitle()
		lead := withParsed(rel("lead-uhd", "The.Signal.1999.2160p.UHD.BluRay.x265-LEAD", 25000))
		prep := withParsed(rel("prepared-steps", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-STEPS", 12000))
		ix := &preparedReuseIndexer{
			releases: []core.Release{lead, prep},
			byID: map[string]func(core.Release) ([]byte, error){
				prep.ID: func(core.Release) ([]byte, error) {
					time.Sleep(1300 * time.Millisecond)
					return []byte("nzb-xml"), nil
				},
			},
		}
		slowHealth := preparedHealthFunc(func(context.Context, []byte) (bool, error) {
			time.Sleep(1200 * time.Millisecond)
			return true, nil
		})
		s := New(ix, slowHealth, nil, testCfg(), Options{
			ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
				if r.ID != prep.ID {
					return core.MediaInfo{}, false
				}
				return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
					{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Index: 1, Type: "audio", Codec: "eac3", Language: "en"},
				}}, true
			},
		})
		defer s.Close()
		s.rememberSearchResults(searchRequestFor(title), []core.Release{lead, prep})
		caps := appleTVCaps()
		caps.Protocol = "plex"
		decide := func(core.MediaInfo, *core.Resolution) core.Decision {
			return core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true}
		}
		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		ctx = core.WithSourceDecision(ctx, core.SourceDecision{
			Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: 1, SubtitleStream: -1},
			Decide:  decide,
			Compatibility: func(info core.MediaInfo, res *core.Resolution, _ core.ClientCaps) core.Decision {
				return decide(info, res)
			},
		})
		req := core.ResolveRequest{Title: title, Client: caps, Exclude: []string{lead.ID}}

		startCold := time.Now()
		_, err := s.Resolve(ctx, req)
		coldDur := time.Since(startCold)
		if err != nil {
			t.Fatalf("cold Resolve failed: %v", err)
		}

		startReuse := time.Now()
		res, err := s.RecheckPreparedAuto(ctx, req, &core.Resolution{
			Title: title.Key, Release: prep, NZB: []byte("nzb-xml"), HealthVerified: false,
		})
		reuseDur := time.Since(startReuse)
		if err != nil || res == nil || res.Release.ID != prep.ID {
			t.Fatalf("reuse failed: %+v, %v", res, err)
		}
		t.Logf("Cause A harness (Plex Usenet): cold/re-verified=%s -> prepared reuse=%s", coldDur, reuseDur)
		synctest.Wait()
	})
}

func TestPreparedAutoChecksCurrentViewerProfileBeforeReusingPlay(t *testing.T) {
	title := matrixTitle()
	web := rel("old-web", "The.Signal.1999.2160p.WEB-DL.HEVC.AAC-WEB", 4000)
	remux := rel("top-remux", "The.Signal.1999.2160p.BluRay.REMUX.HEVC.AAC-DISC", 12000)
	web.Protocol, remux.Protocol = core.ProtocolUsenet, core.ProtocolUsenet
	ix := &fakeIndexer{releases: []core.Release{web}}
	health := &readyCountingHealth{ok: true}
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = false
	cfg.Quality.Default = "Web"
	cfg.Quality.Rules = nil
	cfg.Quality.Profiles = []core.QualityProfile{
		{Name: "Web", MaxHeight: 2160, QualityOrder: []core.QualityItem{{Qualities: []string{"webdl-2160"}}}},
		{Name: "Remux", MaxHeight: 2160, QualityOrder: []core.QualityItem{
			{Qualities: []string{"remux-2160"}}, {Qualities: []string{"webdl-2160"}},
		}},
	}
	s := New(ix, health, nil, cfg, Options{
		ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
			if r.ID != web.ID {
				return core.MediaInfo{}, false
			}
			return core.MediaInfo{Streams: []core.StreamInfo{
				{Type: "video", Codec: "hevc", Width: 3840, Height: 2160},
				{Type: "audio", Codec: "aac"},
			}}, true
		},
	})
	defer s.Close()

	req := core.ResolveRequest{Title: title, User: &core.User{ID: 1}, Client: appleTVCaps()}
	req.Client.Protocol = "plex"
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	old, err := s.Resolve(ctx, req)
	if err != nil || old.Release.ID != web.ID || !old.HealthVerified {
		t.Fatalf("initial play = %+v, %v; want verified WEB-DL", old, err)
	}
	checks := health.calls.Load()
	reused, err := s.RecheckPreparedAuto(ctx, req, old)
	if err != nil || reused.Release.ID != web.ID || health.calls.Load() != checks ||
		s.Traces()[0].PlaybackReason != "Ether reused this release because it passed an earlier playback check." {
		t.Fatalf("same profile: got %+v, %v; want earlier WEB-DL without another health check", reused, err)
	}

	cfg.Quality.Rules = []config.QualityRule{{ID: "viewer-remux", Viewers: []int64{req.User.ID}, Profile: "Remux"}}
	s.UpdateConfig(cfg)
	ix.mu.Lock()
	ix.releases = []core.Release{web, remux}
	ix.mu.Unlock()
	s.mu.Lock()
	clear(s.searchCache)
	s.mu.Unlock()
	got, err := s.RecheckPreparedAuto(ctx, req, old)
	if err != nil || got.Release.ID != remux.ID || !got.HealthVerified || health.calls.Load() <= checks {
		t.Fatalf("new viewer profile: got %+v, %v; want Remux checked and selected first", got, err)
	}
}

func TestQuickAutoSlateIncludesColdRepostsAndInitialAudioSelection(t *testing.T) {
	ctx, audio := core.WithAudioSearch(withEquivalentGrace(t.Context(), time.Time{}), nil)
	lead := candidate{rel: core.Release{Protocol: core.ProtocolTorrent}}
	if quickAutoSlate(ctx, []candidate{lead}) {
		t.Fatal("a sole descriptor should keep its normal budget")
	}
	lead.fallbacks = []candidate{{rel: core.Release{Protocol: core.ProtocolTorrent, InfoHash: "known"}}}
	if !quickAutoSlate(ctx, []candidate{lead}) {
		t.Fatal("a known repost should get a chance during initial Auto selection")
	}
	audio.Start()
	if quickAutoSlate(ctx, []candidate{lead}) {
		t.Fatal("an active audio recovery search should keep its normal budget")
	}
}

func TestPlaybackHealthJoinsCheckUntilVerdict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		allow := make(chan struct{})
		health := preparedHealthFunc(func(context.Context, []byte) (bool, error) {
			calls.Add(1)
			<-allow
			return false, nil
		})
		s := New(nil, health, nil, testCfg(), Options{})
		defer s.Close()
		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		res := &core.Resolution{Release: core.Release{ID: "cold", Protocol: core.ProtocolUsenet}, NZB: []byte("payload")}
		errs := make(chan error, 2)
		for range 2 {
			go func() { errs <- s.VerifyPlaybackResolution(ctx, res) }()
		}
		synctest.Wait()
		if calls.Load() != 1 || len(errs) != 0 {
			t.Errorf("calls = %d, completed = %d before verdict", calls.Load(), len(errs))
		}
		close(allow)
		for range 2 {
			if err := <-errs; !errors.Is(err, core.ErrArticleMissing) {
				t.Errorf("admission = %v, want ErrArticleMissing", err)
			}
		}
	})
}
