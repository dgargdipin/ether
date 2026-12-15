package resolver

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestBetterPreparedReleasesIncludesCompatibleHDAfterLargeSearch(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.PreferDirectVersions = "off"
	svc := New(nil, nil, nil, cfg, Options{})
	t.Cleanup(func() { _ = svc.Close() })
	title := matrixTitle()
	primary := rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.HDR10.x265-GRP", 20000)
	hd := rel("hd", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRP", 4000)
	primary.Info, hd.Info = releaseparse.Parse(primary.Name), releaseparse.Parse(hd.Name)
	hdHEVC := rel("hd-hevc", "The.Signal.1999.1080p.BluRay.x265-GRP", 8000)
	hdHEVC.Info = releaseparse.Parse(hdHEVC.Name)
	releases := make([]core.Release, 0, 281)
	for i := 0; i < 140; i++ {
		uhd, incompatibleHD := primary, hdHEVC
		uhd.ID = fmt.Sprintf("uhd-%d", i)
		incompatibleHD.ID = fmt.Sprintf("hd-%d", i)
		releases = append(releases, uhd, incompatibleHD)
	}
	releases = append(releases, hd)
	svc.searchCache[searchCacheKey(svc.cachedSearchRequest(title))] = searchCacheEntry{
		results: releases, expires: svc.now().Add(time.Minute),
	}
	req := core.ResolveRequest{Title: title, Client: core.ClientCaps{PreferredSourceHeight: 1080, VideoCodecs: []string{"h264"}}}
	profile := core.QualityProfile{MaxHeight: 2160, AllowHDR: true}
	better := svc.BetterPreparedReleases(t.Context(), req, profile, &core.Resolution{Release: primary}, core.MediaInfo{})
	if len(better) == 0 || better[0].ID != hd.ID {
		t.Fatalf("first fitting release missing from %d prepared alternates", len(better))
	}
}

func TestBetterPreparedReleasesUsesResumeProbeAndInFlightSearch(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.PreferDirectVersions = "off"
	svc := New(nil, nil, nil, cfg, Options{})
	t.Cleanup(func() { _ = svc.Close() })
	title := matrixTitle()
	primary := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.AVC-GRP", 25000)
	primary.Info = releaseparse.Parse(primary.Name)
	hd := rel("hd", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRP", 4000)
	search := svc.beginLiveSearch(svc.cachedSearchRequest(title))
	unknown := rel("unknown", "The.Signal.1999.1080p.BluRay.REMUX.TrueHD-GRP", 26000)
	search.add(svc, []core.Release{unknown, hd})
	t.Cleanup(func() { svc.finishLiveSearch(search, nil) })
	req := core.ResolveRequest{Title: title, Client: core.ClientCaps{PreferredSourceHeight: 1080, VideoCodecs: []string{"h264"}}}
	profile := core.QualityProfile{MaxHeight: 2160}
	probe := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "vc1", Width: 1920, Height: 1080}}}

	better := svc.BetterPreparedReleases(t.Context(), req, profile, &core.Resolution{Release: primary}, probe)
	if len(better) != 1 || better[0].ID != hd.ID {
		t.Fatalf("better prepared releases = %v, want only %s", better, hd.ID)
	}
	probe.Streams[0].Codec = "h264"
	if got := svc.BetterPreparedReleases(t.Context(), req, profile, &core.Resolution{Release: primary}, probe); len(got) != 0 {
		t.Fatalf("compatible prepared source was displaced by %v", got)
	}
}

func TestRequestedSourceHeightFavorsVideoCopyBeforeOpening(t *testing.T) {
	release := func(id, codec string, height, videoPenalty int) candidate {
		return candidate{
			rel:          core.Release{ID: id, Info: core.ReleaseInfo{VideoCodec: codec, Height: height}},
			langOK:       true,
			videoPenalty: videoPenalty,
		}
	}
	candidates := []candidate{
		release("uhd", "hevc", 2160, 3),
		release("hd-mislabeled-avc", "h264", 1080, 2),
		release("hd-avc", "h264", 1080, 0),
	}
	favorRequestedSource(candidates, core.ClientCaps{PreferredSourceHeight: 1080, VideoCodecs: []string{"h264"}})
	got := []string{candidates[0].rel.ID, candidates[1].rel.ID, candidates[2].rel.ID}
	if want := []string{"hd-avc", "hd-mislabeled-avc", "uhd"}; !slices.Equal(got, want) {
		t.Fatalf("ranked releases = %v, want %v", got, want)
	}
}

func TestAutoDevicePlaybackPreference(t *testing.T) {
	for _, tc := range []struct {
		name, mode, want string
		uhd, unavailable bool
		pin              string
	}{
		{name: "default", want: "hd"},
		{name: "4K client", uhd: true, want: "uhd"},
		{name: "off", mode: "off", want: "uhd"},
		{name: "strong", mode: "strong", want: "hd"},
		{name: "only", mode: "only", want: "hd"},
		{name: "strict pin", mode: "only", pin: "strict", want: "uhd"},
		{name: "preferred pin", mode: "only", pin: "preferred", want: "uhd"},
		{name: "no encoder overrides off", mode: "off", unavailable: true, want: "hd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Quality.Default = "test"
			cfg.Quality.DefaultAway = ""
			cfg.Quality.Rules = nil
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "test", MaxHeight: 2160, AllowHDR: true}}
			cfg.Resolver.PreferDirectVersions = tc.mode
			cfg.Resolver.AlternativesPerResolution = true
			releases := []core.Release{
				rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.HDR10.x265-GRP", 20000),
				rel("hd", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRP", 4000),
			}
			s := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
			defer s.Close()
			s.SetVideoUnavailable(func() bool { return tc.unavailable })
			if tc.pin != "" {
				preferRelease(t, s, "uhd", tc.pin == "preferred")
			}
			caps := core.ClientCaps{MaxHeight: 1080, VideoCodecs: []string{"h264"}}
			if tc.uhd {
				caps.MaxHeight, caps.VideoCodecs, caps.HDR10 = 2160, []string{"hevc", "h264"}, true
			}
			req := core.ResolveRequest{Title: matrixTitle(), Client: caps}
			res, err := s.Resolve(t.Context(), req)
			if err != nil || res.Release.ID != tc.want {
				t.Fatalf("Resolve = %+v, %v; want %s", res, err, tc.want)
			}
			if tc.unavailable {
				for _, list := range []func() ([]core.ReleaseVariant, error){
					func() ([]core.ReleaseVariant, error) { return s.VersionSlots(t.Context(), req, core.MaxVariants, true) },
					func() ([]core.ReleaseVariant, error) { return s.Variants(t.Context(), req, core.MaxVariants) },
				} {
					versions, err := list()
					if err != nil || len(versions) < 2 || versions[0].Release.ID != "hd" || versions[1].Release.ID != "uhd" || versions[1].Availability != core.VersionUnavailable {
						t.Fatalf("version menu = %+v, %v", versions, err)
					}
				}
			}
		})
	}
}

func TestAutoVideoPlaybackUsesProbedFacts(t *testing.T) {
	cfg := testCfg()
	cfg.Transcode.VideoTranscoding = "off"
	s := New(&fakeIndexer{releases: []core.Release{
		rel("mislabeled", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRP", 4000),
	}}, fakeHealth{}, nil, cfg, Options{})
	defer s.Close()
	s.SetProbedMedia(func(core.Release) (core.MediaInfo, bool) {
		return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, ColorTransfer: "smpte2084"},
		}}, true
	})
	_, err := s.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: core.ClientCaps{MaxHeight: 1080, VideoCodecs: []string{"h264"}}})
	if !errors.Is(err, core.ErrVideoTranscodingDisabled) {
		t.Fatalf("Resolve = %v; want video transcoding disabled", err)
	}
}

func TestDevicePlaybackPreferenceSeparatesDeviceLimitsFromQualityRules(t *testing.T) {
	// The owner limits this device to 720p/4 Mbps, but the device itself can
	// decode 1080p H.264. Compatibility ranking must reject the genuinely
	// incompatible 4K HEVC HDR source without demoting the 1080p source merely
	// because delivery will encode it to satisfy the owner's rule.
	effective := core.ClientCaps{
		MaxHeight:                 720,
		DeviceMaxHeight:           1080,
		DeviceMaxHeightCaptured:   true,
		QualityRuleMaxHeight:      720,
		MaxBitrateKbps:            4000,
		QualityRuleMaxBitrateKbps: 4000,
		VideoCodecs:               []string{"h264"},
		Containers:                []string{"mkv"},
	}
	device, remoteCap := devicePlaybackCaps(effective, 4000, false)
	info := func(codec string, height, bitrate int, hdr bool) core.MediaInfo {
		transfer := ""
		if hdr {
			transfer = "smpte2084"
		}
		return core.MediaInfo{Container: "mkv", BitrateKbps: bitrate, Streams: []core.StreamInfo{
			{Type: "video", Codec: codec, Width: height * 16 / 9, Height: height, ColorTransfer: transfer},
		}}
	}
	releases := []core.Release{{ID: "4k"}, {ID: "1080p"}, {ID: "720p"}}
	penalties := []int{
		releaseVideoPenalty(releases[0], matrixTitle(), device, remoteCap, info("hevc", 2160, 22000, true), true),
		releaseVideoPenalty(releases[1], matrixTitle(), device, remoteCap, info("h264", 1080, 9000, false), true),
		releaseVideoPenalty(releases[2], matrixTitle(), device, remoteCap, info("h264", 720, 3500, false), true),
	}
	if penalties[0] == 0 || penalties[1] != 0 || penalties[2] != 0 {
		t.Fatalf("device compatibility penalties = %v; want 4K penalized and 1080p/720p unchanged", penalties)
	}

	ordered := rankDevicePlayback([]candidate{
		{rel: releases[0], videoPenalty: penalties[0]},
		{rel: releases[1], videoPenalty: penalties[1]},
		{rel: releases[2], videoPenalty: penalties[2]},
	}, "prefer", "", false, nil, false)
	if got := []string{ordered[0].rel.ID, ordered[1].rel.ID, ordered[2].rel.ID}; got[0] != "1080p" || got[1] != "720p" || got[2] != "4k" {
		t.Fatalf("device-ranked releases = %v; want [1080p 720p 4k]", got)
	}

	// With encoding unavailable, the same 1080p source is correctly
	// ineligible because all effective quality-rule limits must then apply.
	requireCopy, copyRemoteCap := devicePlaybackCaps(effective, 4000, true)
	if penalty := releaseVideoPenalty(releases[1], matrixTitle(), requireCopy, copyRemoteCap, info("h264", 1080, 9000, false), true); penalty == 0 {
		t.Fatal("1080p source was eligible with encoding unavailable despite the 720p/4 Mbps rule")
	}
}

func TestAutoDevicePlaybackPrefersCompatibleAudio(t *testing.T) {
	for _, tc := range []struct {
		name, mode, want                                        string
		probed, noVideoEncoder, badCopy, mobilePlay, equalVideo bool
	}{
		{name: "default", want: "copy"},
		{name: "mobile foreground ties on video quality", mode: "prefer", want: "copy", mobilePlay: true, equalVideo: true},
		{name: "mobile foreground keeps higher quality", mode: "prefer", want: "convert", mobilePlay: true},
		{name: "off", mode: "off", want: "convert"},
		{name: "strong uses probed tracks", mode: "strong", want: "copy", probed: true},
		{name: "only", mode: "only", want: "copy"},
		{name: "no healthy audio copy", mode: "only", want: "convert", badCopy: true},
		{name: "video encoding disabled", mode: "prefer", want: "copy", noVideoEncoder: true},
		{name: "video encoding disabled still allows audio conversion", mode: "only", want: "convert", noVideoEncoder: true, badCopy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Quality.Default = "test"
			cfg.Quality.Rules = nil
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "test", MaxHeight: 2160}}
			cfg.Resolver.PreferDirectVersions = tc.mode
			cfg.Resolver.OptimisticStart = false
			releases := []core.Release{
				rel("convert", "The.Signal.1999.1080p.BluRay.H264.DTS.5.1-GRP", 8000),
				rel("copy", "The.Signal.1999.1080p.WEB-DL.H264.AAC.5.1-GRP", 4000),
			}
			if tc.equalVideo {
				releases[1].Name = "The.Signal.1999.1080p.BluRay.H264.AAC.5.1-GRP"
				releases[1].Size = releases[0].Size - 200<<20
			}
			health := fakeHealth{}
			if tc.badCopy {
				health.unhealthy = map[string]bool{"copy": true}
			}
			s := New(&fakeIndexer{releases: releases}, health, nil, cfg, Options{})
			defer s.Close()
			s.SetVideoUnavailable(func() bool { return tc.noVideoEncoder })
			if tc.probed {
				s.SetProbedMedia(func(r core.Release) (core.MediaInfo, bool) {
					codec := "ac3"
					if r.ID == "copy" {
						codec = "aac"
					}
					return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
						{Index: 0, Type: "video", Codec: "h264", Height: 1080},
						{Index: 1, Type: "audio", Codec: codec, Channels: 6, Language: "en"},
						{Index: 2, Type: "audio", Codec: "aac", Channels: 2, Default: true, Language: "fr"},
					}}, true
				})
			}
			caps := core.ClientCaps{MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}
			req := core.ResolveRequest{Title: matrixTitle(), Client: caps, User: &core.User{AudioLanguages: []string{"en"}}}
			ctx := t.Context()
			if tc.mobilePlay {
				req.Client.Protocol, req.Client.Product, req.Client.Platform = "jellyfin", "Findroid", "Android"
				ctx = core.WithExplicitPlay(ctx)
			}
			res, err := s.Resolve(ctx, req)
			if err != nil || res.Release.ID != tc.want {
				t.Fatalf("Resolve = %+v, %v; want %s", res, err, tc.want)
			}
		})
	}
}

func TestAutoDevicePlaybackKeepsPreferredLanguage(t *testing.T) {
	for _, fallbackLanguage := range []string{"jpn", "und"} {
		t.Run(fallbackLanguage, func(t *testing.T) {
			cfg := testCfg()
			cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "test", "", nil
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "test", MaxHeight: 2160, Language: "English", AudioLanguageMode: core.AudioLanguageModePreferred}}
			cfg.Resolver.OptimisticStart = false
			cfg.Resolver.AlternativesPerResolution = true
			releases := []core.Release{
				rel("english", "The.Signal.1999.1080p.BluRay.DUAL.H264.DTS-GRP", 8000),
				rel("copy", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRP", 4000),
			}
			s := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
			t.Cleanup(func() { _ = s.Close() })
			s.SetProbedMedia(func(r core.Release) (core.MediaInfo, bool) {
				streams := []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}
				if r.ID == "english" {
					streams = append(streams, core.StreamInfo{Type: "audio", Index: 1, Codec: "aac", Language: "jpn", Default: true},
						core.StreamInfo{Type: "audio", Index: 2, Codec: "dts", Language: "eng"})
				} else {
					streams = append(streams, core.StreamInfo{Type: "audio", Index: 1, Codec: "aac", Language: fallbackLanguage})
				}
				return core.MediaInfo{Container: "mkv", Streams: streams}, true
			})
			title := matrixTitle()
			title.Language = "ja"
			req := core.ResolveRequest{Title: title, Client: core.ClientCaps{MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}}
			res, err := s.Resolve(t.Context(), req)
			if err != nil || res.Release.ID != "english" {
				t.Fatalf("Auto playback = %+v, %v; want the English-capable release", res, err)
			}
			// A previously played fallback cannot stand in for the current
			// Auto release on a detail response.
			req.PlayedRelease = "copy"
			versions, err := s.VersionSlots(t.Context(), req, core.MaxVariants, true)
			if err != nil || len(versions) == 0 || versions[0].Release.ID != "english" {
				t.Fatalf("Auto details = %+v, %v; want the English-capable release", versions, err)
			}
		})
	}
}

func TestVelaAutoRechecksRememberedSDRAgainstNewEpisodeReleases(t *testing.T) {
	for _, tc := range []struct {
		name, want, prefer                       string
		dv, hdr, ownerSDR, brokenDV, staleSearch bool
	}{
		{name: "Dolby Vision posted after the cached SDR search", want: "dv", dv: true, hdr: true, staleSearch: true},
		{name: "HDR10 without Dolby Vision", want: "hdr", hdr: true},
		{name: "explicit SDR", want: "sdr", prefer: "sdr", dv: true, hdr: true},
		{name: "owner SDR profile", want: "sdr", dv: true, hdr: true, ownerSDR: true},
		{name: "unhealthy Dolby Vision falls through to HDR10", want: "hdr", dv: true, hdr: true, brokenDV: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "test", "", nil
			cfg.Quality.Profiles = []core.QualityProfile{{Name: "test", MaxHeight: 2160, AllowHDR: !tc.ownerSDR, AllowDolbyVision: !tc.ownerSDR}}
			cfg.Resolver.PreferDirectVersions = "off"
			cfg.Resolver.OptimisticStart = false
			title := &core.Title{Key: core.EpisodeKey(95396, 1, 1), Type: core.TypeEpisode, Title: "Good News About Hell", ShowTitle: "Severance", Season: 1, Episode: 1}
			sdr := withParsed(rel("sdr", "Severance.S01E01.2160p.WEB-DL.HEVC-GRP", 12000))
			hdr := rel("hdr", "Severance.S01E01.2160p.WEB-DL.HDR10.HEVC-GRP", 10000)
			dv := rel("dv", "Severance.S01E01.2160p.WEB-DL.DV.HEVC-GRP", 9000)
			ix := &fakeIndexer{releases: []core.Release{hdr, dv}}
			health := fakeHealth{}
			if tc.brokenDV {
				health.unhealthy = map[string]bool{"dv": true}
			}
			s := New(ix, health, nil, cfg, Options{})
			t.Cleanup(func() { _ = s.Close() })
			if tc.staleSearch {
				search := searchRequestFor(title)
				s.storeSearchCache(search, []core.Release{sdr})
				key := searchCacheKey(search)
				s.mu.Lock()
				entry := s.searchCache[key]
				entry.refreshed = s.now().Add(-freshReleaseCooloff)
				s.searchCache[key] = entry
				s.mu.Unlock()
				s.setAvailability(t.Context(), int64(title.Key), true, s.searchTTL())
			}
			caps := core.ClientCaps{Protocol: "vela", Platform: "Android TV", MaxHeight: 2160, HDR10: tc.hdr, DolbyVision: tc.dv,
				VideoCodecs: []string{"hevc"}, Containers: []string{"mkv"}, DVProfilesExplicit: true, DVProfiles: []int{5}, DVProfileVariants: []string{"5"}}
			req := core.ResolveRequest{Title: title, Client: caps, Prefer: tc.prefer}
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			result, err := s.RecheckPreparedAuto(ctx, req, &core.Resolution{Release: sdr, NZB: []byte("nzb:sdr")})
			if err != nil || result.Release.ID != tc.want {
				t.Fatalf("rechecked = %+v, %v; want %s", result, err, tc.want)
			}
			if ix.searches.Load() == 0 || result.SelectionDetail == "" {
				t.Fatalf("searches = %d, selection detail = %q", ix.searches.Load(), result.SelectionDetail)
			}
		})
	}
}

func TestOnlyWhenPossibleKeepsDeviceCompatibleSourceUnderOutputCap(t *testing.T) {
	for _, tc := range []struct {
		name        string
		unavailable bool
		want        string
	}{
		{name: "encoding available", want: "uhd"},
		{name: "encoding unavailable", unavailable: true, want: "hd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Resolver.PreferDirectVersions = "only"
			cfg.Quality.DefaultAway = "4K"
			cfg.Transcode.RemoteMaxBitrateKbps = 8000
			uhd := rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.HDR10.x265-GRP", 20000)
			hd := rel("hd", "The.Signal.1999.1080p.WEB-DL.H264.AAC-GRP", 4000)
			svc := New(&fakeIndexer{releases: []core.Release{uhd, hd}}, fakeHealth{}, nil, cfg, Options{})
			t.Cleanup(func() { _ = svc.Close() })
			svc.SetVideoUnavailable(func() bool { return tc.unavailable })
			req := core.ResolveRequest{Title: matrixTitle(), Client: core.ClientCaps{
				Remote: true, MaxHeight: 2160, VideoCodecs: []string{"hevc", "h264"}, HDR10: true,
			}}
			res, err := svc.Resolve(t.Context(), req)
			if err != nil || res.Release.ID != tc.want {
				t.Fatalf("Auto = %+v, %v, want %s", res, err, tc.want)
			}
			versions, err := svc.VersionSlots(t.Context(), req, core.MaxVariants, true)
			if err != nil || len(versions) == 0 || versions[0].Release.ID != tc.want {
				t.Fatalf("version Auto = %+v, %v, want %s", versions, err, tc.want)
			}
		})
	}
}

func TestOnlyWhenPossibleKeepsExplicitVersionOrderUnderOutputCap(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.PreferDirectVersions = "only"
	svc := New(nil, nil, nil, cfg, Options{})
	t.Cleanup(func() { _ = svc.Close() })
	req := core.ResolveRequest{Title: matrixTitle(), Client: core.ClientCaps{
		Remote: true, MaxHeight: 2160, VideoCodecs: []string{"hevc", "h264"},
	}}
	offer := func(id, codec string, height, bitrate int) core.ReleaseVariant {
		return core.ReleaseVariant{ID: id, Release: core.Release{ID: id}, Info: core.MediaInfo{
			Container: "mkv", BitrateKbps: bitrate,
			Streams: []core.StreamInfo{{Type: "video", Codec: codec, Width: height * 16 / 9, Height: height}},
		}}
	}
	uhd, hd := offer("uhd", "hevc", 2160, 20000), offer("hd", "h264", 1080, 4000)
	got := svc.includeVideoCopyVersion(t.Context(), req,
		[]candidate{{rel: uhd.Release}, {rel: hd.Release}},
		[]core.ReleaseVariant{{Auto: true}, uhd, hd}, nil, core.MaxVariants)
	if got[1].ID != uhd.ID || got[2].ID != hd.ID {
		t.Fatalf("explicit version order = [%s %s], want [uhd hd]", got[1].ID, got[2].ID)
	}
}

func TestFireTVCubeAvoidsAV1ReleaseSelection(t *testing.T) {
	capsFor := func(product, device string) core.ClientCaps {
		pb := clientreg.Playback(clientreg.Identity{Product: product, Platform: "Android", Device: device}, nil)
		return core.ClientCaps{
			Protocol:    "plex",
			Product:     product,
			Platform:    "Android",
			Device:      device,
			MaxHeight:   pb.MaxHeight,
			HDR10:       pb.HDR10,
			DolbyVision: pb.DolbyVision,
			VideoCodecs: slices.Clone(pb.Video),
			AudioCodecs: slices.Clone(pb.Audio),
			Containers:  slices.Clone(pb.Containers),
		}
	}

	t.Run("same-tier 4K HEVC beats 4K AV1 on AFTR", func(t *testing.T) {
		for _, product := range []string{"Plezy", "Plex for Android (TV)"} {
			cfg := testCfg()
			cfg.Quality = config.DefaultQuality()
			av1 := rel("uhd-av1", "The.Signal.1999.2160p.WEB-DL.HDR10.AV1.DDP5.1-GRP", 18000)
			hevc := rel("uhd-hevc", "The.Signal.1999.2160p.WEB-DL.HDR10.x265.DDP5.1-GRP", 18000)
			svc := New(&fakeIndexer{releases: []core.Release{av1, hevc}}, fakeHealth{}, nil, cfg, Options{})
			t.Cleanup(func() { _ = svc.Close() })

			res, err := svc.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: capsFor(product, "AFTR")})
			if err != nil || res.Release.ID != "uhd-hevc" {
				t.Fatalf("%s on AFTR: Resolve = %+v, %v; want uhd-hevc", product, res, err)
			}
		}
	})

	t.Run("higher-tier 4K AV1 demoted on AFTR during warmup and rejected when video transcoding off", func(t *testing.T) {
		av1Bluray := rel("uhd-bluray-av1", "The.Signal.1999.2160p.UHD.BluRay.HDR10.AV1.DDP5.1-GRP", 22000)
		hevcWeb := rel("uhd-web-hevc", "The.Signal.1999.2160p.WEB-DL.HDR10.x265.DDP5.1-GRP", 18000)

		cfg := testCfg()
		cfg.Quality = config.DefaultQuality()
		svc := New(&fakeIndexer{releases: []core.Release{av1Bluray, hevcWeb}}, fakeHealth{}, nil, cfg, Options{})
		t.Cleanup(func() { _ = svc.Close() })
		res, err := svc.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: capsFor("Plezy", "AFTR")})
		if err != nil || res.Release.ID != "uhd-web-hevc" {
			t.Fatalf("Plezy on AFTR (default prefer direct): Resolve = %+v, %v; want uhd-web-hevc", res, err)
		}

		// A hardware-AV1 Fire TV (AFTGAZL / AFTKM) still picks the higher-tier 4K BluRay AV1.
		for _, model := range []string{"AFTGAZL", "AFTKM", "AFTMA08C15"} {
			resAV1, err := svc.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: capsFor("Plezy", model)})
			if err != nil || resAV1.Release.ID != "uhd-bluray-av1" {
				t.Fatalf("Plezy on %s: Resolve = %+v, %v; want uhd-bluray-av1", model, resAV1, err)
			}
		}

		// With video transcoding off, AFTR hard-rejects AV1 even on foreground playback.
		cfgOff := testCfg()
		cfgOff.Quality = config.DefaultQuality()
		cfgOff.Transcode.VideoTranscoding = "off"
		svcOff := New(&fakeIndexer{releases: []core.Release{av1Bluray}}, fakeHealth{}, nil, cfgOff, Options{})
		t.Cleanup(func() { _ = svcOff.Close() })
		pbCtx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		_, err = svcOff.Resolve(pbCtx, core.ResolveRequest{Title: matrixTitle(), Client: capsFor("Plezy", "AFTR")})
		if !errors.Is(err, core.ErrVideoTranscodingDisabled) {
			t.Fatalf("Plezy on AFTR with video transcoding off: err = %v, want ErrVideoTranscodingDisabled", err)
		}
	})
}
