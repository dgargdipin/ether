package plex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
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

func (v testReleaseChoices) LookupReleaseChoice(context.Context, core.RatingKey, string) (core.Release, bool) {
	return v.choice.Release, true
}

type testReleaseChoicePolicy struct {
	frontend.ViewerPolicy
	testListingDefaults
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
	if w := f.get(t, detail); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Ready") ||
		strings.Contains(w.Body.String(), "Ready to play") || strings.Contains(w.Body.String(), "Needs download") ||
		strings.Count(w.Body.String(), "<Media ") != 2 {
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
	// #1557: the release row reports the probed payload size.
	if !row.Cached || row.PartKey == "" || row.Size != 8_000_000_000 {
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
	if w := f.get(t, detail); w.Code != http.StatusOK || strings.Contains(w.Body.String(), " · Ready") ||
		strings.Contains(w.Body.String(), "Ready to play") || strings.Count(w.Body.String(), "<Media ") != 1 {
		t.Fatalf("revoked stock release choices: %d %s", w.Code, w.Body)
	}
	for _, target := range []string{path, row.PartKey} {
		if w := f.get(t, target); w.Code != http.StatusForbidden {
			t.Fatalf("revoked release choice for %s: %d %s", target, w.Code, w.Body)
		}
	}
}

func TestPlexReleaseChoiceMergeKeepsReadyCopyAndSeparateFiles(t *testing.T) {
	const slot = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	first, second := 0, 1
	pack := core.Release{ID: "original", InfoHash: strings.Repeat("a", 40), Target: &core.ReleaseTarget{FileIndex: &first}}
	alt := core.ReleaseVariant{ID: slot, Release: pack, Availability: core.VersionFetch}
	cached := core.ReleaseVariant{Release: pack, Availability: core.VersionCached}
	cached.Release.ID = "cached-copy"
	otherFile := cached
	otherFile.Release.ID = "other-file"
	otherFile.Release.Target = &core.ReleaseTarget{FileIndex: &second}
	otherRelease := cached
	otherRelease.Release.ID, otherRelease.Release.InfoHash = "other-release", strings.Repeat("b", 40)
	versions := []core.ReleaseVariant{{Auto: true}, alt}

	out := mergePlexReleaseChoices(versions, []core.ReleaseVariant{cached, otherFile, otherRelease}, &Request{}, false)
	if len(out) != 4 || !out[0].Auto || out[1].ID != slot || out[1].Release.ID != cached.Release.ID ||
		out[1].Availability != core.VersionCached || out[2].Release.ID != otherFile.Release.ID ||
		out[3].Release.ID != otherRelease.Release.ID || versions[1].Release.ID != pack.ID {
		t.Fatalf("unexpected picker projection: %+v", out)
	}

	// A cached Usenet/vault choice that matches Auto's corroborated release
	// lends Auto its readiness, and keeps its own row: Auto moves with the
	// viewer's pick and plays, and a row that folded into Auto would hand
	// its position to the next release.
	usenetName := "Star.Blazers.2199.S01E01.1080p.WEB-DL.AAC2.0.H.265-GRP.mkv"
	autoRel := core.Release{
		ID: "indexer-usenet-1080", Name: usenetName, Size: 322_122_547,
		Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceWEBDL},
	}
	vaultChoice := core.ReleaseVariant{
		Label:        "1080p WEB-DL",
		Availability: core.VersionCached,
		Release: core.Release{
			ID: "vault-usenet-1080", Name: usenetName, Size: 322_122_547,
			Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceWEBDL},
		},
	}
	fetch720 := core.ReleaseVariant{
		Label:        "720p WEB-DL",
		Availability: core.VersionFetch,
		Release: core.Release{
			ID: "indexer-usenet-720", Name: "Star.Blazers.2199.S01E01.720p.WEB-DL.AAC2.0.H.264-GRP.mkv", Size: 429_496_730,
			Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 720, Source: core.SourceWEBDL},
		},
	}
	merged := mergePlexReleaseChoices(
		[]core.ReleaseVariant{{ID: core.KindAutoVersionID, Auto: true, Release: autoRel, Availability: core.VersionFetch}},
		[]core.ReleaseVariant{vaultChoice, fetch720},
		&Request{Product: "Plex for Android (Mobile)"},
		true,
	)
	if len(merged) != 3 || !merged[0].Auto || merged[0].Availability != core.VersionCached ||
		merged[1].Release.ID != vaultChoice.Release.ID || merged[2].Release.ID != fetch720.Release.ID ||
		strings.Contains(merged[2].Label, "Needs download") || strings.Contains(merged[2].Label, "Ready") {
		t.Fatalf("expected Auto upgraded in place, the cached copy on its own row and the fetch choice without status text, got %+v", merged)
	}
}

// A title's search can hold hundreds of eligible releases (the lab's copy of
// The Martian listed 591 Media rows). The Media list carries a bounded number
// of exact-release rows, grouped by cut; the release list keeps them all.
func TestPlexReleaseChoiceRowsAreBoundedPerCut(t *testing.T) {
	versions := []core.ReleaseVariant{{ID: core.KindAutoVersionID, Auto: true, Release: core.Release{ID: "auto", Size: 1}}}
	var choices []core.ReleaseVariant
	for i := range 300 {
		edition := ""
		if i%2 == 1 {
			edition = "Extended"
		}
		id := fmt.Sprintf("rel-%03d", i)
		choices = append(choices, core.ReleaseVariant{ID: id, Label: "2160p REMUX", Availability: core.VersionFetch,
			Release: core.Release{ID: id, Name: id, Size: int64(1000 + i), Info: core.ReleaseInfo{Height: 2160, Edition: edition}}})
	}
	out := orderPlexVersionMenu(mergePlexReleaseChoices(versions, choices, &Request{}, false))
	perCut := map[string]int{}
	for _, v := range out[1:] {
		if !isReleaseChoice(v.ID) || v.MenuEdition == "" {
			t.Fatalf("row %+v: want an exact-release row labelled with its cut", v)
		}
		perCut[v.MenuEdition]++
	}
	if len(out) != 1+2*maxReleaseChoiceRowsPerEdition || perCut["Theatrical"] != maxReleaseChoiceRowsPerEdition ||
		perCut["Extended"] != maxReleaseChoiceRowsPerEdition {
		t.Fatalf("listed %d rows %v, want Auto and %d per cut", len(out), perCut, maxReleaseChoiceRowsPerEdition)
	}
	// Grouped by cut: the standard cut first.
	for i, v := range out[1:] {
		if want := i >= maxReleaseChoiceRowsPerEdition; (v.MenuEdition == "Extended") != want {
			t.Fatalf("row %d is %s: cuts are not grouped: %+v", i+1, v.MenuEdition, out)
		}
	}

	// Many cuts stop at the overall bound.
	choices = choices[:0]
	for i, cut := range []string{"Director's Cut", "Final Cut", "Unrated", "IMAX", "Remastered", "Open Matte", "Uncut", "Criterion"} {
		for j := range 2 {
			id := fmt.Sprintf("cut-%d-%d", i, j)
			choices = append(choices, core.ReleaseVariant{ID: id, Availability: core.VersionFetch,
				Release: core.Release{ID: id, Name: id, Size: int64(1000 + 10*i + j), Info: core.ReleaseInfo{Height: 1080, Edition: cut}}})
		}
	}
	if out := mergePlexReleaseChoices(versions, choices, &Request{}, false); len(out) != 1+maxReleaseChoiceRows {
		t.Fatalf("listed %d rows, want Auto and %d exact releases", len(out), maxReleaseChoiceRows)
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

func exactChoice(id string, size int64, availability core.VersionAvailability) core.ReleaseVariant {
	return core.ReleaseVariant{ID: id, Label: "2160p REMUX", Availability: availability,
		Release: core.Release{ID: id, Name: id, Size: size, Info: core.ReleaseInfo{Height: 2160}}}
}

// ranked gives each choice its place in the title's stable order (MenuRank)
// and marks the release set known, as the resolver does once the search
// completed.
func ranked(choices ...core.ReleaseVariant) []core.ReleaseVariant {
	out := slices.Clone(choices)
	for i := range out {
		out[i].MenuRank, out[i].MenuKnown, out[i].MenuRanked = i+1, true, true
	}
	return out
}

// An exact pick at position k stays at k after it plays and Auto presents
// it: its row does not fold into Auto and no row moves. The file Auto showed
// before keeps its own exact row, as it had all along.
func TestPlexExactPickKeepsItsPositionWhenItBecomesAuto(t *testing.T) {
	const alt = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	first := exactChoice("first", 9000, core.VersionCached)
	other := exactChoice("alt-file", 8000, core.VersionFetch)
	choices := ranked(first, exactChoice("b", 7000, core.VersionFetch),
		exactChoice("c", 6000, core.VersionFetch), exactChoice("d", 5000, core.VersionFetch), exactChoice("e", 4000, core.VersionFetch))
	render := func(auto core.Release, remembered bool, choices []core.ReleaseVariant) []core.ReleaseVariant {
		rows := []core.ReleaseVariant{{ID: core.KindAutoVersionID, Auto: true, Remembered: remembered, Release: auto, Availability: core.VersionFetch},
			{ID: alt, Release: other.Release, Availability: other.Availability}}
		return orderPlexVersionMenu(mergePlexReleaseChoices(rows, choices, &Request{}, false))
	}
	before := render(first.Release, false, choices)
	k := slices.IndexFunc(before, func(v core.ReleaseVariant) bool { return v.Release.ID == "b" })
	if k <= 0 || !isReleaseChoice(before[k].ID) || !slices.ContainsFunc(before[1:], func(v core.ReleaseVariant) bool { return v.Release.ID == first.Release.ID }) {
		t.Fatalf("before the pick: want b and Auto's file listed as exact rows, got %+v", before)
	}

	// b played: the resolver now presents it on Auto (remembered, and so
	// always listed). Nothing else changed.
	picked := slices.Clone(choices)
	picked[1].AlwaysListed = true
	after := render(picked[1].Release, true, picked)
	if len(after) != len(before) {
		t.Fatalf("after the pick listed %d rows, before %d: %+v", len(after), len(before), after)
	}
	for i := 1; i < len(before); i++ {
		if after[i].ID != before[i].ID || after[i].Release.ID != before[i].Release.ID {
			t.Fatalf("position %d was %s (%s), now %s (%s)", i, before[i].ID, before[i].Release.ID, after[i].ID, after[i].Release.ID)
		}
	}
}

// A remembered exact release is still listed when an owner pin overrides it
// on Auto and three ready copies of the same cut compete for the bound.
func TestPlexRememberedExactReleaseSurvivesPinAndReadyCopies(t *testing.T) {
	pin := exactChoice("pinned", 9000, core.VersionCached)
	pin.AlwaysListed = true
	remembered := exactChoice("remembered", 1000, core.VersionFetch)
	remembered.AlwaysListed = true
	// The pin leads the stable order; the remembered release ranks last.
	choices := ranked(pin,
		exactChoice("ready-1", 8000, core.VersionCached), exactChoice("ready-2", 7000, core.VersionCached),
		exactChoice("ready-3", 6000, core.VersionCached), exactChoice("ready-4", 5000, core.VersionCached),
		remembered,
	)
	versions := []core.ReleaseVariant{{ID: core.KindAutoVersionID, Auto: true, Pinned: true, Release: pin.Release}}
	out := orderPlexVersionMenu(mergePlexReleaseChoices(versions, choices, &Request{}, false))
	if !slices.ContainsFunc(out, func(v core.ReleaseVariant) bool { return v.Release.ID == "remembered" && isReleaseChoice(v.ID) }) {
		t.Fatalf("the remembered release is not listed: %+v", out)
	}
	exact := 0
	for _, v := range out {
		if isReleaseChoice(v.ID) && !v.AlwaysListed {
			exact++
		}
	}
	if exact > maxReleaseChoiceRowsPerEdition {
		t.Fatalf("listed %d unreserved exact rows for one cut, bound %d: %+v", exact, maxReleaseChoiceRowsPerEdition, out)
	}
}

// Reopening a pinned menu that gained rows keeps every issued row where it
// was and lists the new ones after them, in the order they came in (the
// title's stable order), never re-sorted by size.
func TestOrderAppendedPlexVersionsKeepsIssuedRows(t *testing.T) {
	auto := core.ReleaseVariant{ID: core.KindAutoVersionID, Auto: true, Release: core.Release{ID: "auto"}}
	small := exactChoice("small", 1000, core.VersionFetch)
	small.ID = releaseChoicePrefix + "small"
	big := exactChoice("big", 9000, core.VersionFetch)
	big.ID = releaseChoicePrefix + "big"
	mid := exactChoice("mid", 5000, core.VersionFetch)
	mid.ID = releaseChoicePrefix + "mid"
	issued := []core.ReleaseVariant{auto, small}
	out := orderAppendedPlexVersions(append(slices.Clone(issued), mid, big), len(issued))
	if got := []string{out[1].Release.ID, out[2].Release.ID, out[3].Release.ID}; !slices.Equal(got, []string{"small", "mid", "big"}) {
		t.Fatalf("rows %v: want the issued row first, then the new rows in the order given", got)
	}
}

// A readier copy of a listed file (a vault or cached copy under another
// release id) lends the row its readiness. A row named by its release (an
// edition row) keeps its id; a configured row keeps the Media and Part ids it
// was issued with. No position names another file.
func TestPlexReadierCopyKeepsRowIdentities(t *testing.T) {
	const alt = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	edition := exactChoice("edition", 9000, core.VersionFetch)
	auto := exactChoice("b", 7000, core.VersionFetch)
	other := exactChoice("c", 8000, core.VersionFetch)
	copyOf := func(v core.ReleaseVariant, id string) core.ReleaseVariant {
		c := v
		c.ID, c.Release.ID, c.Availability = id, id, core.VersionCached
		return c
	}
	render := func(choices []core.ReleaseVariant) []core.ReleaseVariant {
		rows := []core.ReleaseVariant{
			{ID: core.KindAutoVersionID, Auto: true, Remembered: true, Release: auto.Release, Availability: core.VersionFetch},
			{ID: alt, Release: other.Release, Availability: core.VersionFetch},
			{ID: edition.Release.ID, Release: edition.Release, Availability: core.VersionFetch},
		}
		return orderPlexVersionMenu(mergePlexReleaseChoices(rows, choices, &Request{}, false))
	}
	before := render(ranked(edition, auto, other, exactChoice("d", 5000, core.VersionFetch)))
	after := render(ranked(edition, copyOf(edition, "edition-vault"), auto, other, copyOf(other, "c-cached"), exactChoice("d", 5000, core.VersionFetch)))
	if len(after) != len(before) {
		t.Fatalf("a readier copy changed the row count: before %+v after %+v", before, after)
	}
	for i := range before {
		if before[i].ID != after[i].ID || versionPartIdentity(before[i]) != versionPartIdentity(after[i]) {
			t.Fatalf("position %d was %s (part %s), now %s (part %s)", i,
				before[i].ID, versionPartIdentity(before[i]), after[i].ID, versionPartIdentity(after[i]))
		}
	}
	at := slices.IndexFunc(after, func(v core.ReleaseVariant) bool { return v.ID == edition.Release.ID })
	if at < 0 || after[at].Release.ID != edition.Release.ID || after[at].Availability != core.VersionCached {
		t.Fatalf("the edition row %+v: want it keeping its id and release, with the copy's readiness", after)
	}
	at = slices.IndexFunc(after, func(v core.ReleaseVariant) bool { return v.ID == alt })
	if at < 0 || after[at].Release.ID != "c-cached" || versionPartIdentity(after[at]) != "c" {
		t.Fatalf("the configured row %+v: want the ready copy, keyed by the file it was issued for", after[at])
	}
}

// A configured row's Media and Part ids are keyed by the file it lists, so a
// refill that puts another file behind the selector mints another id, and an
// id kept from the earlier list still names its file.
func TestConfiguredRowIDsFollowTheirFile(t *testing.T) {
	const alt = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	title := &core.Title{Key: core.MovieKey(603)}
	row := func(file string) core.ReleaseVariant {
		return core.ReleaseVariant{ID: alt, Release: core.Release{ID: file, Name: file, Size: 1}}
	}
	if slotRef(title, row("a")) == slotRef(title, row("b")) {
		t.Fatal("two files behind one selector share a Media id")
	}
	if got := slotRef(title, row("a")).ReleaseID; got != "a" {
		t.Fatalf("a filled configured row is keyed by %q, want its file", got)
	}
	unfilled := core.ReleaseVariant{ID: alt, Release: core.Release{ID: alt}}
	if got := slotRef(title, unfilled).ReleaseID; got != alt {
		t.Fatalf("an unfilled row is keyed by %q, want its selector", got)
	}
	listed := []core.ReleaseVariant{{ID: core.KindAutoVersionID, Auto: true, Release: core.Release{ID: "x"}}, row("a")}
	if got, ok := filePartRow(listed, "a"); !ok || got.ID != alt {
		t.Fatalf("a Part keyed by file a finds %+v, %t; want the configured row", got, ok)
	}
	listed[1] = row("b")
	if got, ok := filePartRow(listed, "a"); ok {
		t.Fatalf("after a refill the Part for file a finds %+v; it must open file a, not the row", got)
	}
}

// resumeMenu is a positional menu source whose Auto presents a chosen file.
type resumeMenu struct {
	testEditions
	plan    func() []core.ReleaseVariant
	choices []core.ReleaseVariant
}

func (v *resumeMenu) VersionSlots(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error) {
	return v.plan(), nil
}

func (v *resumeMenu) ReleaseChoices(context.Context, core.ResolveRequest, bool) ([]core.ReleaseVariant, error) {
	return slices.Clone(v.choices), nil
}

func (v *resumeMenu) CheckReleaseChoice(context.Context, core.ResolveRequest, core.Release, core.MediaInfo) error {
	return nil
}

func (v *resumeMenu) LookupReleaseChoice(_ context.Context, _ core.RatingKey, id string) (core.Release, bool) {
	for _, c := range v.choices {
		if c.Release.ID == id {
			return c.Release, true
		}
	}
	return core.Release{}, false
}

// Plex Web resumes a title on the Media index it kept when that Media is
// fully described, and otherwise picks the highest-bitrate fully described
// Media. A viewer who picked exact row k (release B) and watched it must
// resume on B: Auto then presents B, row k (the same file) is described as
// fully as Auto, and A (a larger file, Auto before) keeps its own row.
func TestPlexWebResumesAnExactPickOnItsOwnRow(t *testing.T) {
	f, _ := newVariantPlaybackFixture(t)
	const alt = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	file := func(id string, kbps int) core.ReleaseVariant {
		v := mkVariant(id, id, "", false, 1080, "h264", "eac3", false, kbps)
		v.Release = core.Release{ID: id, Name: "Fight.Club.1999.1080p.BluRay.x264-" + id, Size: int64(kbps) << 20, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceBluRay}}
		v.Availability = core.VersionFetch
		return v
	}
	anchor, other, picked, extra := file("A", 20000), file("C", 15000), file("B", 6000), file("D", 5000)
	probed := sampleInfo
	probed.Estimated = false
	autoOn := func(rel core.ReleaseVariant) core.ReleaseVariant {
		a := rel
		a.ID, a.Auto, a.Label, a.Info = core.KindAutoVersionID, true, "Auto", probed
		return a
	}
	configured := other
	configured.ID = alt
	configured.Info.Estimated = false
	exact := func(v core.ReleaseVariant) core.ReleaseVariant {
		c := v
		c.Info.Estimated = true
		return c
	}
	menu := &resumeMenu{testEditions: testEditions{src: f.resolver}}
	menu.choices = ranked(exact(anchor), exact(picked), exact(extra))
	menu.plan = func() []core.ReleaseVariant { return []core.ReleaseVariant{autoOn(anchor), configured} }
	f.srv.setVariants(menu)
	f.srv.setTestPolicy(testReleaseChoicePolicy{})
	path := "/library/metadata/" + fightClub.Key.String()
	headers := []string{"X-Plex-Product", "Plex Web", "X-Plex-Client-Identifier", "web-1", "Accept", "application/json"}
	type media struct {
		id        int64
		bitrate   float64
		described bool
	}
	// read decodes the detail's Media list: a Media is fully described when
	// it carries a video codec and its Part lists streams.
	read := func() []media {
		t.Helper()
		w := f.get(t, path, headers...)
		var body struct {
			MediaContainer struct {
				Metadata []struct {
					Media []map[string]any `json:"Media"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || len(body.MediaContainer.Metadata) != 1 {
			t.Fatalf("detail: %d %v %s", w.Code, err, w.Body)
		}
		var out []media
		for _, m := range body.MediaContainer.Metadata[0].Media {
			var row media
			row.id, _ = strconv.ParseInt(fmt.Sprint(m["id"]), 10, 64)
			if f, ok := m["id"].(float64); ok {
				row.id = int64(f)
			}
			row.bitrate, _ = m["bitrate"].(float64)
			parts, _ := m["Part"].([]any)
			if codec, _ := m["videoCodec"].(string); codec != "" && len(parts) == 1 {
				streams, _ := parts[0].(map[string]any)["Stream"].([]any)
				row.described = len(streams) > 0
			}
			out = append(out, row)
		}
		return out
	}
	before := read()
	ik := playIdentityKey{userID: ownerUser.ID, clientID: "web-1", key: fightClub.Key}
	issued := f.srv.playIDs.pinned(ik, false, f.srv.now()).variants
	k := slices.IndexFunc(issued, func(v core.ReleaseVariant) bool { return v.Release.ID == picked.Release.ID })
	if k <= 0 || len(before) != len(issued) {
		t.Fatalf("the first list has no row for B: %+v", issued)
	}
	keptMedia := before[k].id

	// B played past the threshold: the resolver presents it on Auto and
	// keeps it listed. The rows do not change.
	menu.choices = ranked(exact(anchor), exact(picked), exact(extra))
	menu.choices[1].AlwaysListed = true
	menu.plan = func() []core.ReleaseVariant {
		a := autoOn(picked)
		a.Remembered = true
		return []core.ReleaseVariant{a, configured}
	}
	f.srv.playIDs = newPlayIdentities() // a new page load: no issued list to reuse
	after := read()
	issued = f.srv.playIDs.pinned(ik, false, f.srv.now()).variants
	if len(after) != len(before) || len(after) != len(issued) || k >= len(after) || after[k].id != keptMedia || issued[k].Release.ID != picked.Release.ID {
		t.Fatalf("row %d no longer names B with Media %d: %+v", k, keptMedia, issued)
	}
	// Plex Web's choice: the kept index if it is fully described, else the
	// highest-bitrate fully described Media.
	choose := func(list []media, kept int) int {
		if kept >= 0 && kept < len(list) && list[kept].described {
			return kept
		}
		best := -1
		for i, m := range list {
			if m.described && (best < 0 || m.bitrate > list[best].bitrate) {
				best = i
			}
		}
		return best
	}
	if got := choose(after, k); got != k || issued[got].Release.ID != picked.Release.ID {
		t.Fatalf("Plex Web resumes Media %d (%s), want row %d (B): %+v", got, issued[max(got, 0)].Release.ID, k, after)
	}
	if !slices.ContainsFunc(issued[1:], func(v core.ReleaseVariant) bool { return v.Release.ID == anchor.Release.ID }) {
		t.Fatalf("A lost its row: %+v", issued)
	}
}
