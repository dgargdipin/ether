package resolver

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// Plex names a version by its position in the Media list (mediaIndex), and
// Plex apps can send a position they kept from an earlier list. Every row
// behind Auto must therefore name the same file whatever Auto presents: the
// ranked winner, the viewer's remembered pick, the copy that last played on
// Auto, the release being resumed, or the winner after a restart. A pick made
// on any of those lists must still open the file it named. A read before the
// search completes (after a restart, or once the search entry expired) lists
// a position only as the same row, filled with the same file or waiting as a
// placeholder.
func TestPlexEditionMenuOrderIsStableAcrossAutoChanges(t *testing.T) {
	for _, tc := range []plexMenuCase{
		{
			name: "two copies of each cut",
			rels: []core.Release{
				rel("theatrical-a", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 40000),
				rel("theatrical-b", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", 38000),
				rel("extended-a", "The.Signal.1999.EXTENDED.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 35000),
				rel("extended-b", "The.Signal.1999.EXTENDED.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", 33000),
			},
			cuts: map[string]string{"theatrical-a": "Theatrical", "theatrical-b": "Theatrical", "extended-a": "Extended", "extended-b": "Extended"},
			min:  2,
		},
		{
			name: "no cut, two copies of the same quality",
			rels: []core.Release{
				rel("copy-a", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 40000),
				rel("copy-b", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", 38000),
			},
			min: 1,
		},
		{
			// A fresh search finds releases nobody verified yet. They fill
			// rows as the saved copies do: the rows come from the title's
			// release set, never from which copies happen to be saved.
			name: "search finds more than the saved copies",
			rels: []core.Release{
				rel("saved-a", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 40000),
				rel("saved-b", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", 38000),
				rel("fresh-remux", "The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC.DTS-HD.MA.5.1-NEW", 60000),
				rel("fresh-c", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-THIRD", 39000),
			},
			saved: []string{"saved-a", "saved-b"},
			min:   1,
		},
		{
			// #1148 language rows: resuming a file whose probe carries a
			// wanted language does not remove that language's row.
			name: "language rows and a resume that covers one",
			rels: []core.Release{
				rel("jpn", "The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC.TrueHD.7.1.JPN-TOP", 60000),
				rel("ita", "The.Signal.1999.2160p.UHD.BluRay.x265.AAC.2.0.ITA.JPN-ITA", 30000),
				rel("eng", "The.Signal.1999.2160p.UHD.BluRay.x265.FLAC.2.0.ENG.JPN-ENG", 29000),
			},
			languages: []string{"en", "it"},
			min:       2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPlexMenuStable(t, tc)
		})
	}
}

type plexMenuCase struct {
	name string
	rels []core.Release
	// saved lists the releases with persisted evidence (verified or
	// cached); every release when empty.
	saved []string
	// cuts lists the cut of each release when the menu labels cuts.
	cuts map[string]string
	min  int
	// languages turns per-language versions on for a viewer who wants them.
	languages []string
}

// audioOf is the audio a probe of rel reports: the languages its name tags.
func audioOf(r core.Release) []string {
	info := releaseparse.Parse(r.Name)
	return slices.Clone(info.Languages)
}

func checkPlexMenuStable(t *testing.T, tc plexMenuCase) {
	ctx := context.Background()
	rels := tc.rels
	cfg := testCfg()
	title := matrixTitle()
	user := &core.User{ID: 7, Username: "viewer"}
	if len(tc.languages) > 0 {
		cfg.Resolver.LanguageVersions = true
		title.Language = "ja"
		user.AudioLanguages = tc.languages
	}
	db := store.OpenTest(t)
	caps := appleTVCaps()
	caps.Protocol, caps.ClientID = "plex", "plex-web-client"
	base := core.ResolveRequest{Title: title, Client: caps, User: user}
	var saved []core.Release
	for _, r := range rels {
		if len(tc.saved) == 0 || slices.Contains(tc.saved, r.ID) {
			saved = append(saved, r)
		}
	}
	// A release only the viewer's history knows: no search returns it and
	// nothing verified it.
	outsider := rel("outsider", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GONE", 36000)
	opts := Options{SavedVersionCandidates: func(context.Context, *core.Title) []core.Release { return slices.Clone(saved) }}
	// newService is a fresh process: a restart. warm primes its search
	// cache; otherwise the cache is empty, as after a restart or once the
	// search entry expired.
	newService := func(warm bool) *Service {
		svc := New(&fakeIndexer{releases: rels}, fakeHealth{}, db, cfg, opts)
		t.Cleanup(func() { _ = svc.Close() })
		if warm {
			if _, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: caps, User: user}); err != nil {
				t.Fatalf("prime resolve: %v", err)
			}
		}
		return svc
	}
	cold := core.WithColdDetail(core.WithLocalResponse(ctx), title.Key)
	menuIn := func(svc *Service, readCtx context.Context, req core.ResolveRequest) []core.ReleaseVariant {
		t.Helper()
		vs, err := svc.VersionSlots(readCtx, req, core.MaxVariants, true)
		if err != nil || len(vs) == 0 || !vs[0].Auto {
			t.Fatalf("VersionSlots = %+v, %v", vs, err)
		}
		// The Plex frontend orders every configured menu this way.
		return vs
	}
	menu := func(svc *Service, req core.ResolveRequest) []core.ReleaseVariant {
		t.Helper()
		return menuIn(svc, ctx, req)
	}
	// rows is the file behind each position after Auto, with its selector.
	rows := func(vs []core.ReleaseVariant) []string {
		var out []string
		for i, v := range vs[1:] {
			out = append(out, fmt.Sprintf("%d:%s|%s|%s", i+1, v.ID, v.Release.ID, v.MenuEdition))
		}
		return out
	}
	opens := func(svc *Service, req core.ResolveRequest, row core.ReleaseVariant) {
		t.Helper()
		open := req
		open.Prefer, open.PreferredOnly = row.ID, true
		open.PlayedRelease, open.PlayedSelector, open.PlayedReleaseRecord, open.ResumePlayback = "", "", nil, false
		open.PresentedAudioLanguages = nil
		if res, err := svc.Resolve(ctx, open); err != nil || res == nil || res.Release.ID != row.Release.ID {
			t.Fatalf("row %s opened %+v, %v; want %s", row.ID, res, err, row.Release.ID)
		}
	}

	first := menu(newService(true), base)
	want := rows(first)
	if len(first)-1 < tc.min {
		t.Fatalf("first menu %v: want at least %d rows after Auto", want, tc.min)
	}
	for _, v := range first[1:] {
		if cut, ok := tc.cuts[v.Release.ID]; ok && v.MenuEdition != cut {
			t.Fatalf("row %s is labelled %q, want %q: %v", v.Release.ID, v.MenuEdition, cut, want)
		}
	}
	if len(tc.cuts) > 0 {
		labelled := map[string]bool{}
		for _, v := range first[1:] {
			labelled[v.MenuEdition] = true
		}
		if !labelled["Theatrical"] || !labelled["Extended"] {
			t.Fatalf("first menu %v: want a Theatrical and an Extended row", want)
		}
	}
	if len(tc.languages) > 0 {
		var langs []string
		for _, v := range first[1:] {
			if lang := core.VersionSlotLanguage(v.ID); lang != "" {
				langs = append(langs, lang)
			}
		}
		if len(langs) == 0 {
			t.Fatalf("first menu %v: want language rows", want)
		}
	}
	files := map[string]core.Release{}
	for _, v := range first {
		if v.Release.ID != "" && !core.IsAutoVersionSelector(v.Release.ID) && !core.IsExplicitVersionSlotSelector(v.Release.ID) {
			files[v.Release.ID] = v.Release
		}
	}
	for _, r := range rels {
		files[r.ID] = r
	}
	// Every position of the first list names the same row and file on every
	// later list that knows the release set, whatever Auto presents.
	same := func(state string, got []core.ReleaseVariant) {
		t.Helper()
		if g := rows(got); !slices.Equal(g, want) {
			t.Fatalf("%s (Auto %s): the menu listed\n%v\nfirst\n%v", state, got[0].Release.ID, g, want)
		}
	}
	// A read before the search completes lists each position as the same
	// row: the same file, or a placeholder until the search fills it.
	coldSame := func(state string, got []core.ReleaseVariant) {
		t.Helper()
		checkColdRows(t, state, plexRows(got), plexRows(first))
	}

	if len(tc.saved) > 0 {
		// Which copies are saved does not decide the rows: a title nobody
		// played or verified lists the same rows, filled from its search.
		fresh := New(&fakeIndexer{releases: rels}, fakeHealth{}, db, cfg, Options{})
		t.Cleanup(func() { _ = fresh.Close() })
		if _, err := fresh.Resolve(ctx, base); err != nil {
			t.Fatalf("prime resolve: %v", err)
		}
		same("nothing saved", menu(fresh, base))
	}
	svc := newService(true)
	same("a second read", menu(svc, base))
	same("a cold detail read", menuIn(svc, cold, base))
	// A restart empties the search cache: the first detail read is cold.
	coldSame("a restart, cold read with an empty search cache", menuIn(newService(false), cold, base))
	same("a restart, then a search", menu(newService(true), base))

	// A remembered pick of every row: Auto shows the pick, no row moves,
	// and every kept position still opens its file.
	picks := slices.Clone(first[1:])
	picks = append(picks, core.ReleaseVariant{ID: outsider.ID, Release: outsider})
	for i, picked := range picks {
		if picked.Release.ID == "" || core.IsExplicitVersionSlotSelector(picked.Release.ID) {
			continue // a placeholder: nothing to pick
		}
		svc := newService(true)
		if err := svc.RecordViewerChoice(ctx, user.ID, base.Title, picked.ID, picked.Release, nil); err != nil {
			t.Fatal(err)
		}
		got := menu(svc, base)
		if picked.Release.ID != outsider.ID && got[0].Release.ID != picked.Release.ID {
			t.Fatalf("after picking row %d Auto shows %s, want the remembered %s", i+1, got[0].Release.ID, picked.Release.ID)
		}
		same(fmt.Sprintf("remembered %d (%s)", i+1, picked.Release.ID), got)
		coldSame(fmt.Sprintf("remembered %d (%s), restart with an empty search cache", i+1, picked.Release.ID), menuIn(newService(false), cold, base))
		for _, row := range got[1:] {
			opens(svc, base, row)
		}
		if _, err := svc.ClearViewerChoice(ctx, user.ID, base.Title, "title"); err != nil {
			t.Fatal(err)
		}
	}

	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for id := range files {
			if !yield(id) {
				return
			}
		}
	}) {
		file := files[id]
		// The last Auto play delivered this copy.
		svc := newService(true)
		svc.RecordDeliveredAuto(ctx, base, &core.Resolution{Release: file})
		got := menu(svc, base)
		if got[0].Release.ID != file.ID {
			t.Fatalf("after Auto played %s it shows %s", file.ID, got[0].Release.ID)
		}
		same("Auto last played "+file.ID, got)

		// Resuming this copy, whose probe reports its own audio.
		resume := base
		resume.PlayedRelease, resume.PlayedSelector, resume.ResumePlayback = file.ID, core.KindAutoVersionID, true
		rec := file
		resume.PlayedReleaseRecord = &rec
		resume.PresentedAudioLanguages = audioOf(file)
		svc = newService(true)
		got = menu(svc, resume)
		if got[0].Release.ID != file.ID {
			t.Fatalf("resuming %s Auto shows %s", file.ID, got[0].Release.ID)
		}
		same("resuming "+file.ID, got)
		for _, row := range got[1:] {
			opens(svc, base, row)
		}
		coldSame("resuming "+file.ID+" after a restart", menuIn(newService(false), cold, resume))
	}
}

// The resolver marks the releases a bounded Plex list must always list: the
// owner's pin, the viewer's remembered pick and the release being resumed. A
// remembered exact release stays listed while an owner pin overrides it.
func TestReleaseChoicesMarkChosenReleasesAlwaysListed(t *testing.T) {
	ctx := context.Background()
	rels := []core.Release{
		rel("pinned", "The.Signal.1999.1080p.BluRay.x264.DTS-HD.MA.5.1-PIN", 12000),
		rel("ready-1", "The.Signal.1999.1080p.BluRay.x264.DTS-HD.MA.5.1-ONE", 11000),
		rel("ready-2", "The.Signal.1999.1080p.BluRay.x264.DTS-HD.MA.5.1-TWO", 10000),
		rel("ready-3", "The.Signal.1999.1080p.BluRay.x264.DTS-HD.MA.5.1-THREE", 9000),
		rel("remembered", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-MINE", 6000),
		rel("resumed", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-RESUME", 5000),
	}
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{releases: rels}, fakeHealth{}, db, testCfg(), Options{})
	t.Cleanup(func() { _ = svc.Close() })
	user := &core.User{ID: 7, Username: "viewer"}
	caps := webCaps()
	caps.Protocol = "plex"
	req := core.ResolveRequest{Title: matrixTitle(), Client: caps, User: user}
	primeSearchCache(t, svc, caps)
	if _, err := svc.Pin(ctx, req.Title.Key, "The Signal (1999)", rels[0], ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordViewerChoice(ctx, user.ID, req.Title, "remembered", rels[4], nil); err != nil {
		t.Fatal(err)
	}
	req.PlayedRelease, req.PlayedSelector = "resumed", "resumed"
	choices, err := svc.ReleaseChoices(ctx, req, false)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, v := range choices {
		if v.AlwaysListed {
			kept[v.Release.ID] = true
		}
	}
	if !kept["pinned"] || !kept["remembered"] || !kept["resumed"] || len(kept) != 3 {
		t.Fatalf("always listed %v, want the pin, the remembered pick and the resumed release", kept)
	}
}

// A Plex detail read lists the same rows, with the same selectors and files,
// whether it reads the worker's snapshot (warm) or computes the menu itself
// (cold detail). After a restart the search cache is empty: until the search
// completes, a read lists each position as the same row, with the same file
// or as a placeholder, never another file. The lab saw the same Media id name
// different releases between those reads: a cold read ranked only the saved
// copies, a warm one the whole search. The rows now come from the title's
// release set only, so the saved copies cannot change them.
func TestPlexMenuIsTheSameColdAndWarm(t *testing.T) {
	ctx := context.Background()
	rels := []core.Release{
		rel("theatrical-a", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 40000),
		rel("theatrical-b", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", 38000),
		rel("extended-a", "The.Signal.1999.EXTENDED.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 35000),
		rel("extended-b", "The.Signal.1999.EXTENDED.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", 33000),
		// Only the search knows these two: the larger would win a ranking
		// of the whole search, and outranks every saved copy.
		rel("fresh-remux", "The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC.DTS-HD.MA.5.1-NEW", 60000),
		rel("fresh-extended", "The.Signal.1999.EXTENDED.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-THIRD", 34000),
	}
	saved := rels[:4]
	db := store.OpenTest(t)
	user := &core.User{ID: 7, Username: "viewer"}
	caps := appleTVCaps()
	caps.Protocol, caps.ClientID = "plex", "plex-web-client"
	req := core.ResolveRequest{Title: matrixTitle(), Client: caps, User: user}
	opts := Options{SavedVersionCandidates: func(context.Context, *core.Title) []core.Release { return slices.Clone(saved) }}
	newService := func(warm bool) *Service {
		svc := New(&fakeIndexer{releases: rels}, fakeHealth{}, db, testCfg(), opts)
		t.Cleanup(func() { _ = svc.Close() })
		if warm {
			primeSearchCache(t, svc, req.Client)
		}
		return svc
	}
	local := core.WithLocalResponse(ctx)
	cold := core.WithColdDetail(local, req.Title.Key)
	read := func(svc *Service, ctx context.Context) []plexRow {
		t.Helper()
		return plexRows(mustSlots(t, svc, ctx, req))
	}

	svc := newService(true)
	want := read(svc, ctx)
	if len(want) < 2 {
		t.Fatalf("warm rows %v: want at least two rows", want)
	}
	for name, got := range map[string][]plexRow{
		"warm snapshot read":       read(svc, local),
		"warm cold detail":         read(svc, cold),
		"a restart, then a search": read(newService(true), ctx),
		"a restart, a cold read":   nil,
		"a second restart, a cold": nil,
	} {
		if got == nil {
			restarted := newService(false)
			if _, ok := restarted.searchEntry(searchCacheKey(restarted.titleSearchRequest(req.Title))); ok {
				t.Fatal("a restarted service must start with an empty search cache")
			}
			checkColdRows(t, name, read(restarted, cold), want)
			continue
		}
		checkSameRows(t, name, got, want)
	}

	// A remembered pick moves Auto only.
	first := mustSlots(t, svc, ctx, req)
	if err := svc.RecordViewerChoice(ctx, user.ID, req.Title, first[1].ID, first[1].Release, nil); err != nil {
		t.Fatal(err)
	}
	checkSameRows(t, "with a remembered pick", read(svc, ctx), want)
	checkSameRows(t, "with a remembered pick, a cold detail read", read(svc, cold), want)
	checkColdRows(t, "with a remembered pick, a restart", read(newService(false), cold), want)
}

func mustSlots(t *testing.T, svc *Service, ctx context.Context, req core.ResolveRequest) []core.ReleaseVariant {
	t.Helper()
	vs, err := svc.VersionSlots(ctx, req, core.MaxVariants, true)
	if err != nil || len(vs) == 0 {
		t.Fatalf("VersionSlots = %+v, %v", vs, err)
	}
	return vs
}
