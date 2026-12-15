package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

type localPresenceResolver struct {
	*fakeResolver
	mayHaveLocal      bool
	preferredID       string
	preferredEligible bool
	strictPinID       string
	rechecks          int
}

func (r *localPresenceResolver) MayHaveLocalFile(context.Context, core.ResolveRequest) bool {
	return r.mayHaveLocal
}

func (r *localPresenceResolver) PinnedReleaseID(core.ResolveRequest) string {
	return r.strictPinID
}

func (r *localPresenceResolver) PreferredRelease(core.ResolveRequest) (string, bool) {
	if r.preferredID == "" {
		return "", false
	}
	return r.preferredID, r.preferredEligible
}

func (r *localPresenceResolver) RecheckPreparedAuto(_ context.Context, _ core.ResolveRequest, primary *core.Resolution) (*core.Resolution, error) {
	r.rechecks++
	return primary, nil
}

func TestAutomaticSourceMatchesPinRespectsLocalPresence(t *testing.T) {
	rel := mkv("remote", 4<<30, 0)
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	res := &localPresenceResolver{fakeResolver: h.resolver}
	h.m.deps.Resolver = res
	title := &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "The Signal"}
	caps := defaultCaps("client")

	if !h.m.AutomaticSourceMatchesPin(t.Context(), title, owner, caps, rel.ID) {
		t.Fatal("title without local or Arr files should keep its echoed Auto release")
	}

	res.mayHaveLocal = true
	if h.m.AutomaticSourceMatchesPin(t.Context(), title, owner, caps, rel.ID) {
		t.Fatal("title with potential local files should re-check Auto instead of pinning echoed remote release")
	}

	discCtx := core.WithDiscNavigation(t.Context())
	if !h.m.AutomaticSourceMatchesPin(discCtx, title, owner, caps, rel.ID) {
		t.Fatal("disc navigation must not force local-file re-selection")
	}

	res.preferredID, res.preferredEligible = rel.ID, true
	if !h.m.AutomaticSourceMatchesPin(t.Context(), title, owner, caps, rel.ID) {
		t.Fatal("eligible preferred owner pin must beat local-first re-selection")
	}
	if h.m.AutomaticSourceMatchesPin(t.Context(), title, owner, caps, "other") {
		t.Fatal("non-matching release must not satisfy eligible preferred owner pin")
	}

	res.preferredID, res.preferredEligible = "failed-pin", false
	if h.m.AutomaticSourceMatchesPin(t.Context(), title, owner, caps, "failed-pin") {
		t.Fatal("ineligible preferred owner pin must not keep its echoed release")
	}
	if h.m.AutomaticSourceMatchesPin(t.Context(), title, owner, caps, rel.ID) {
		t.Fatal("ineligible preferred owner pin with local files available must still re-check Auto")
	}
	res.mayHaveLocal = false
	if !h.m.AutomaticSourceMatchesPin(t.Context(), title, owner, caps, rel.ID) {
		t.Fatal("ineligible preferred owner pin without local files should keep fallback release")
	}

	res.preferredID, res.preferredEligible = "", false
	res.strictPinID, res.mayHaveLocal = rel.ID, true
	if !h.m.AutomaticSourceMatchesPin(t.Context(), title, owner, caps, rel.ID) {
		t.Fatal("strict owner pin must keep its release even when local files exist")
	}
}

func TestPreferredOwnerPinSkipsLocalRecheck(t *testing.T) {
	remote := mkv("remote", 4<<30, 120*time.Minute)
	h := newHarness(t, []*fakeRelease{remote}, []string{remote.ID})
	res := &localPresenceResolver{
		fakeResolver:      h.resolver,
		mayHaveLocal:      true,
		preferredID:       remote.ID,
		preferredEligible: true,
	}
	h.m.deps.Resolver = res
	caps := defaultCaps("vela-pin")
	caps.Protocol, caps.Product = "vela", "Vela"

	first, err := h.m.PrepareSurface(t.Context(), owner, movieKey, caps, "", false)
	if err != nil || first.Resolution.Release.ID != remote.ID {
		t.Fatalf("first prepare = %+v, %v", first, err)
	}
	h.m.waitResumeSaves()
	// Starting playback again on a stopped session must not recheck/replace a
	// preferred owner pin with a local file.
	h.m.Stop(first.ID)
	second, err := h.m.PrepareSurface(t.Context(), owner, movieKey, caps, "", false)
	if err != nil || second.Resolution.Release.ID != remote.ID {
		t.Fatalf("second prepare = %+v, %v", second, err)
	}
	if res.rechecks != 0 {
		t.Fatalf("preferred owner pin triggered %d local rechecks, want 0", res.rechecks)
	}
}

func TestLocalFirstProbedWrongAudioFailsOverToCompliantRemote(t *testing.T) {
	local := mkv("local", 2<<30, 120*time.Minute)
	local.AudioLanguages = []string{"jpn"}
	remote := mkv("remote", 4<<30, 120*time.Minute)
	remote.AudioLanguages = []string{"fra"}

	h := newHarness(t, []*fakeRelease{local, remote}, []string{local.ID, remote.ID})
	h.resolver.candidates[0].Protocol = "direct"
	h.resolver.candidates[0].GUID = "plugin:folders:file:/media/signal.mkv"
	h.resolver.candidates[0].Name = "The.Signal.1999.720p.WEB-DL.H264-GRP.mkv"
	h.resolver.candidates[0].Info = releaseparse.Parse(h.resolver.candidates[0].Name)
	h.resolver.candidates[1].Name = "The.Signal.1999.1080p.WEB-DL.FRENCH.H264-GRP"
	h.resolver.candidates[1].Info = releaseparse.Parse(h.resolver.candidates[1].Name)

	profile := core.QualityProfile{
		MaxHeight:         1080,
		Language:          "fr",
		AudioLanguageMode: core.AudioLanguageModePreferred,
	}
	h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return profile }

	viewer := &core.User{ID: 7, AudioLanguages: []string{"fr"}}
	ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), viewer, movieKey, defaultCaps("audio-local"), "", false)
	if err != nil {
		t.Fatalf("PrepareSurface failed: %v", err)
	}
	defer h.m.Stop(ps.ID)
	if ps.Resolution.Release.ID != remote.ID {
		t.Fatalf("probed wrong-audio local file stayed selected: got=%s, want=%s", ps.Resolution.Release.ID, remote.ID)
	}
}
