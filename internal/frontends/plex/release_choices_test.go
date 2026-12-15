package plex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type testReleaseChoices struct {
	testEditions
	choice core.ReleaseVariant
}

func (v testReleaseChoices) VersionSlots(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error) {
	return []core.ReleaseVariant{{ID: "slot:auto", Label: "Auto", Auto: true, Info: sampleInfo}}, nil
}

func (v testReleaseChoices) ReleaseChoices(context.Context, core.ResolveRequest, bool) ([]core.ReleaseVariant, error) {
	return []core.ReleaseVariant{v.choice}, nil
}

func (v testReleaseChoices) CheckReleaseChoice(context.Context, core.ResolveRequest, core.Release, core.MediaInfo) error {
	return nil
}

func (v testReleaseChoices) LookupReleaseChoice(core.RatingKey, string) (core.Release, bool) {
	return v.choice.Release, true
}

type testReleaseChoicePolicy struct {
	frontend.ViewerPolicy
	block int64
}

func (p testReleaseChoicePolicy) Allowed(*core.User, *core.Title) bool { return true }
func (p testReleaseChoicePolicy) CanChooseRelease(u *core.User) bool {
	return u != nil && u.ID != p.block
}
func (p testReleaseChoicePolicy) DiscoveryAllowed(*core.User, *core.Title) bool { return true }

func TestReleaseChoiceEndpointAndPlayback(t *testing.T) {
	f, pb := newVariantPlaybackFixture(t)
	const release = "release-for-choice"
	f.srv.setVariants(testReleaseChoices{testEditions: testEditions{src: f.resolver}, choice: core.ReleaseVariant{
		ID: release, Label: "1080p WEB-DL", Info: sampleInfo, Availability: core.VersionCached,
		Release: core.Release{ID: release, Name: "Fight.Club.1999.1080p.WEB-DL", Size: 4 << 30, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceWEBDL}},
	}})
	f.srv.setTestPolicy(testReleaseChoicePolicy{})
	detail := "/library/metadata/" + fightClub.Key.String()
	if w := f.get(t, detail); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Ready to play") || strings.Count(w.Body.String(), "<Media ") != 2 {
		t.Fatalf("stock Play Version menu: %d %s", w.Code, w.Body)
	}
	path := detail + "/ether/releases"
	w := f.get(t, path)
	var body struct {
		Releases          []listedReleaseChoice
		LiveSearchAllowed bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || len(body.Releases) != 1 || !body.LiveSearchAllowed {
		t.Fatalf("first listing: status=%d body=%s err=%v", w.Code, w.Body, err)
	}
	row := body.Releases[0]
	if !row.Cached || row.PartKey == "" || row.Size != 4<<30 {
		t.Fatalf("candidate metadata: %+v", row)
	}
	w = f.get(t, path)
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || body.LiveSearchAllowed {
		t.Fatalf("listing during cooldown: status=%d body=%s err=%v", w.Code, w.Body, err)
	}
	if w := f.get(t, row.PartKey, "X-Plex-Token", friendToken); w.Code != http.StatusNotFound {
		t.Fatalf("another viewer's Part: %d %s", w.Code, w.Body)
	}
	if w := f.get(t, row.PartKey); w.Code != http.StatusOK {
		t.Fatalf("chosen Part: %d %s", w.Code, w.Body)
	}
	if w := f.get(t, row.PartKey, "Range", "bytes=0-1"); w.Code != http.StatusPartialContent && w.Code != http.StatusOK {
		t.Fatalf("continuing the admitted Part: %d %s", w.Code, w.Body)
	}
	pb.mu.Lock()
	played := append([]string(nil), pb.variantCalls...)
	pb.mu.Unlock()
	if len(played) != 1 || played[0] != release {
		t.Fatalf("played %v, want %q", played, release)
	}
	f.srv.setTestPolicy(testReleaseChoicePolicy{block: ownerUser.ID})
	if w := f.get(t, detail); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Ready to play") || strings.Count(w.Body.String(), "<Media ") != 1 {
		t.Fatalf("revoked stock release choices: %d %s", w.Code, w.Body)
	}
	for _, target := range []string{path, row.PartKey} {
		if w := f.get(t, target); w.Code != http.StatusForbidden {
			t.Fatalf("revoked release choice for %s: %d %s", target, w.Code, w.Body)
		}
	}
}

func TestReleaseChoiceHandleAllowsOneAdmission(t *testing.T) {
	var store releaseChoices
	now := time.Unix(1, 0)
	item := core.MovieKey(9)
	parts, ok := store.issueHandles(1, item, []core.ReleaseVariant{{Release: core.Release{ID: "copy"}}}, now)
	if !ok || len(parts) != 1 || parts[0] == 0 {
		t.Fatal("no handle issued")
	}
	id := releaseHandleSelector(parts[0])
	if _, err := store.handle(id, 1, item, now, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.handle(id, 1, item, now, true); !errors.Is(err, core.ErrPreparing) {
		t.Fatalf("concurrent handle open: %v", err)
	}
	store.finish(id, "", now)
	if _, err := store.handle(id, 1, item, now, true); err != nil {
		t.Fatalf("retry pending open: %v", err)
	}
	store.finish(id, "play-1", now)
	if _, err := store.handle(id, 1, item, now, true); !errors.Is(err, core.ErrVersionUnavailable) {
		t.Fatalf("replayed handle: %v", err)
	}
	if _, err := store.handle(id, 1, item, now.Add(playIdentityTTL), false); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired handle: %v", err)
	}
}
