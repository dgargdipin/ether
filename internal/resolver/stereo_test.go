package resolver

import (
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestAutoSkipsStereoRelease(t *testing.T) {
	ctx := t.Context()
	stereo := signalRelease("stereo", "PRIMARY", "english")
	stereo.Name = "The Signal (1999) 3D HSBS 2160p BluRay"
	stereo.Info.Height = 2160
	regular := signalRelease("regular", "PRIMARY", "english")
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	for _, onlyStereo := range []bool{false, true} {
		releases := []core.Release{stereo}
		if !onlyStereo {
			releases = append(releases, regular)
		}
		s := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, testCfg(), Options{})
		t.Cleanup(func() { _ = s.Close() })
		if !onlyStereo {
			search := s.cachedSearchRequest(req.Title)
			profile := s.ProfileForTitle(ctx, req.Client, req.User, req.Title)
			ranked, _, err := s.rankCandidatesLocal(forVersionMenu(ctx), req, search, profile, releases, nil, "", false)
			if err != nil || len(ranked) != 2 || ranked[0].rel.ID != stereo.ID {
				t.Fatalf("test requires the 3D copy to rank first before Auto filtering: %v, %v", ranked, err)
			}
		}
		res, err := s.Resolve(ctx, req)
		if onlyStereo {
			if !errors.Is(err, core.ErrNotAvailable) || res != nil {
				t.Fatalf("Auto with only stereo returned %v, %v", res, err)
			}
		} else if err != nil || res == nil || res.Release.ID != regular.ID {
			t.Fatalf("Auto with both copies returned %v, %v", res, err)
		}
		versions, err := s.Variants(ctx, req, core.MaxVariants)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, v := range versions {
			if v.Release.ID == stereo.ID {
				found = !v.Auto && strings.Contains(v.Label, "3D · Half Side by Side")
			}
		}
		if !found {
			t.Fatalf("missing explicit 3D version in %+v", versions)
		}
		explicit := req
		explicit.Prefer, explicit.PreferredOnly = stereo.ID, true
		if res, err := s.Resolve(ctx, explicit); err != nil || res == nil || res.Release.ID != stereo.ID {
			t.Fatalf("explicit stereo pick returned %v, %v", res, err)
		}
	}
}

func TestReadyChannelSkipsStereoRelease(t *testing.T) {
	ctx := t.Context()
	stereo := signalRelease("stereo-channel", "PRIMARY", "english")
	stereo.Name = "The Signal (1999) 3D HSBS 1080p BluRay"
	regular := signalRelease("regular-channel", "PRIMARY", "english")
	stereo.Size, regular.Size = 2<<30, 2<<30
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	s.markVerified(ctx, stereo.ID)
	s.markVerified(ctx, regular.ID)
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	req.Client.BroadcastBitrateKbps = 6000
	if got, ok := s.readyChannelFrom(ctx, req, []core.Release{stereo, regular}); !ok || got.ID != regular.ID {
		t.Fatalf("ready channel returned %q, %t", got.ID, ok)
	}
	if got, ok := s.readyChannelFrom(ctx, req, []core.Release{stereo}); ok {
		t.Fatalf("ready channel admitted stereo release %q", got.ID)
	}
}

func questTestCaps() core.ClientCaps {
	return core.ClientCaps{
		Protocol:    "plex",
		Product:     "Plex for Meta Quest",
		Platform:    "Android",
		MaxHeight:   2160,
		VideoCodecs: []string{"h264", "hevc"},
		AudioCodecs: []string{"aac"},
		Containers:  []string{"mp4", "mkv"},
	}
}

func TestQuestStereoRule(t *testing.T) {
	regular := withParsed(signalRelease("2d", "PRIMARY", "english"))
	regular.Name = "The.Signal.1999.1080p.BluRay.REMUX.AAC.HEVC-GRP"
	regular = withParsed(regular)
	packed := signalRelease("3d", "PRIMARY", "english")
	packed.Name = "The.Signal.1999.1080p.BluRay.3D.H-SBS.DTS.x264-PublicHD"
	packed = withParsed(packed)
	mvc := signalRelease("mvc", "PRIMARY", "english")
	mvc.Name = "The Signal (1999) MVC 1080p BluRay"
	mvc = withParsed(mvc)
	quest := questTestCaps()
	for _, tc := range []struct {
		name, mode, want string
		questRuleOnly    bool
		caps             core.ClientCaps
		releases         []core.Release
	}{
		{"quest unset mode prefers HSBS over 1080p 2D", "", packed.ID, false, quest, []core.Release{regular, mvc, packed}},
		{"quest with no 3D release plays 2D", "", regular.ID, false, quest, []core.Release{regular, mvc}},
		{"non-quest with Prefer plays 3D", core.ThreeDPrefer, packed.ID, false, appleTVCaps(), []core.Release{regular, packed}},
		{"non-quest with unset mode plays 2D", "", regular.ID, false, appleTVCaps(), []core.Release{regular, packed}},
		{"quest with explicit Off plays 2D", core.ThreeDOff, regular.ID, false, quest, []core.Release{regular, packed}},
		{"quest requires 3D rejects 2D-only", core.ThreeDRequire, "", false, quest, []core.Release{regular, mvc}},
		{"device rule scopes Prefer to Quest only", core.ThreeDPrefer, regular.ID, true, appleTVCaps(), []core.Release{regular, packed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			if tc.questRuleOnly {
				profile := cfg.Quality.Profiles[0]
				profile.Name, profile.ThreeDMode = "Headset", tc.mode
				cfg.Quality.Profiles = append(cfg.Quality.Profiles, profile)
				cfg.Quality.Rules = append(cfg.Quality.Rules, config.QualityRule{
					ID: "quest", Profile: profile.Name, Devices: []config.DeviceMatch{{Type: "Meta Quest"}},
				})
			} else {
				for i := range cfg.Quality.Profiles {
					cfg.Quality.Profiles[i].ThreeDMode = tc.mode
				}
			}
			s := New(&fakeIndexer{releases: tc.releases}, fakeHealth{}, nil, cfg, Options{})
			t.Cleanup(func() { _ = s.Close() })
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			req := core.ResolveRequest{Title: matrixTitle(), Client: tc.caps}
			res, err := s.Resolve(ctx, req)
			if tc.want == "" {
				if res != nil || !errors.Is(err, core.ErrNotAvailable) {
					t.Fatalf("required 3D resolved %v, %v", res, err)
				}
				return
			}
			if err != nil || res == nil || res.Release.ID != tc.want {
				t.Fatalf("Resolve = %v, %v; want %s", res, err, tc.want)
			}
			if tc.want == packed.ID {
				got, err := s.Variants(t.Context(), req, core.MaxVariants)
				if err != nil || len(got) == 0 || !got[0].Auto || got[0].Release.ID != packed.ID || !strings.Contains(got[0].Label, "3D") {
					t.Fatalf("3D Auto menu = %+v, %v", got, err)
				}
			}
		})
	}
}

func TestPreferredStereoCustomFormatScoreAndRemembered2D(t *testing.T) {
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	uhd2D := signalRelease("uhd-2d", "PRIMARY", "english")
	uhd2D.Name = "The.Signal.1999.2160p.UHD.BluRay.REMUX.AAC.HEVC-GRP"
	uhd2D = withParsed(uhd2D)
	hd2D := signalRelease("hd-2d", "PRIMARY", "english")
	hd2D.Name = "The.Signal.1999.1080p.BluRay.REMUX.AAC.x264-GRP"
	hd2D = withParsed(hd2D)
	hsbs := signalRelease("hsbs", "PRIMARY", "english")
	hsbs.Name = "The.Signal.1999.1080p.BluRay.3D.H-SBS.DTS.x264-PublicHD"
	hsbs = withParsed(hsbs)
	hou := signalRelease("hou", "PRIMARY", "english")
	hou.Name = "The.Signal.1999.1080p.WEB-DL.3D.HOU.DTS.x264-GRP"
	hou = withParsed(hou)

	cfg := testCfg()
	// Give ether:3d and Half-SBS high custom-format scores and verify cf orders
	// preferred stereo candidates and is no longer pre-empted by 2D.
	for i := range cfg.Quality.Profiles {
		cfg.Quality.Profiles[i].ReleaseRules = append(cfg.Quality.Profiles[i].ReleaseRules, core.ReleaseRule{
			ID:         "hsbs",
			Name:       "Half-SBS",
			Action:     "prefer",
			Conditions: []core.ReleaseCondition{{Field: "name", Operator: "contains", Value: "H-SBS"}},
		})
		if cfg.Quality.Profiles[i].CustomFormatScores == nil {
			cfg.Quality.Profiles[i].CustomFormatScores = map[string]int{}
		}
		cfg.Quality.Profiles[i].CustomFormatScores[core.Format3D] = 10000
		cfg.Quality.Profiles[i].CustomFormatScores[core.RuleFormatPrefix+"hsbs"] = 5000
	}
	s := New(&fakeIndexer{releases: []core.Release{uhd2D, hd2D, hou, hsbs}}, fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })

	user := &core.User{ID: 42}
	// Earlier play on a 2D 4K TV remembered a 2D fallback choice after a 4K failure.
	if err := s.RecordViewerChoice(ctx, user.ID, matrixTitle(), hd2D.ID, hd2D, nil); err != nil {
		t.Fatal(err)
	}
	// On Apple TV (non-Quest, unset 3D mode), the remembered 2D choice still applies.
	tvReq := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps(), User: user}
	if res, err := s.Resolve(ctx, tvReq); err != nil || res == nil || res.Release.ID != hd2D.ID {
		t.Fatalf("non-Quest remembered 2D = %v, %v; want %s", res, err, hd2D.ID)
	}

	// On Meta Quest (unset 3D mode -> automatic Prefer), neither the remembered 2D
	// viewer choice nor a prepared 2D resume source nor PlayedRelease pins 2D.
	questReq := core.ResolveRequest{
		Title:         matrixTitle(),
		Client:        questTestCaps(),
		User:          user,
		PlayedRelease: hd2D.ID,
	}
	if got := s.ActiveViewerChoiceRelease(t.Context(), questReq); got != "" {
		t.Fatalf("ActiveViewerChoiceRelease on Quest = %q, want empty", got)
	}
	prepared2D := &core.Resolution{Title: matrixTitle().Key, Release: hd2D, NZB: []byte("nzb-2d"), HealthVerified: true}
	res, err := s.RecheckPreparedAuto(ctx, questReq, prepared2D)
	if err != nil || res == nil || res.Release.ID != hsbs.ID {
		t.Fatalf("Quest RecheckPreparedAuto with remembered 2D = %v, %v; want %s", res, err, hsbs.ID)
	}
	if res.Release.Score < 15000 {
		t.Fatalf("expected custom-format score on winner, got %v", res.Release.Score)
	}
	versions, err := s.Variants(t.Context(), questReq, core.MaxVariants)
	if err != nil || len(versions) == 0 || !versions[0].Auto || versions[0].Release.ID != hsbs.ID {
		t.Fatalf("Quest Variants with remembered 2D = %+v, %v; want Auto=%s", versions, err, hsbs.ID)
	}
}
