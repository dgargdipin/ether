package resolver

import (
	"errors"
	"strings"
	"testing"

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
