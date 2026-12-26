package resolver

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func twoCutReleases() []core.Release {
	return []core.Release{
		rel("theatrical-a", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 40000),
		rel("theatrical-b", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", 38000),
		rel("extended-a", "The.Signal.1999.EXTENDED.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 35000),
		rel("extended-b", "The.Signal.1999.EXTENDED.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-OTHER", 33000),
	}
}

func protocolCaps(protocol core.Protocol) core.ClientCaps {
	caps := appleTVCaps()
	caps.Protocol, caps.ClientID = protocol, string(protocol)+"-client"
	return caps
}

// versionRows is every filled row after Auto as release|cut, sorted: the
// rows a client lists, whatever order its own presentation puts them in.
func versionRows(vs []core.ReleaseVariant) []string {
	var out []string
	for _, v := range vs[1:] {
		if v.Release.ID == "" || core.IsAutoVersionSelector(v.Release.ID) || core.IsExplicitVersionSlotSelector(v.Release.ID) ||
			v.ID == core.MoreVersionsSelector {
			continue
		}
		out = append(out, v.Release.ID+"|"+v.MenuEdition)
	}
	slices.Sort(out)
	return out
}

func requireCutRows(t *testing.T, state string, rows []string) {
	t.Helper()
	var theatrical, extended bool
	for _, row := range rows {
		theatrical = theatrical || strings.HasSuffix(row, "|Theatrical")
		extended = extended || strings.HasSuffix(row, "|Extended")
	}
	if !theatrical || !extended {
		t.Fatalf("%s: rows %v, want a Theatrical and an Extended row", state, rows)
	}
}

// Vela and Plex list the same version rows for a title with two cuts: the
// same file under each row and each row labelled with its cut. That holds
// after the viewer remembers a row and after Auto plays another copy (Auto
// follows the last Auto play; the rows behind it do not).
func TestVelaListsThePlexVersionRowsForTwoCuts(t *testing.T) {
	ctx := context.Background()
	rels := twoCutReleases()
	db := store.OpenTest(t)
	user := &core.User{ID: 7, Username: "viewer"}
	newService := func() *Service {
		svc := New(&fakeIndexer{releases: rels}, fakeHealth{}, db, testCfg(), Options{})
		t.Cleanup(func() { _ = svc.Close() })
		primeSearchCache(t, svc, protocolCaps("plex"))
		return svc
	}
	menus := func(svc *Service) (plex, vela []core.ReleaseVariant) {
		t.Helper()
		for _, protocol := range []core.Protocol{"plex", "vela"} {
			vs, err := svc.VersionSlots(core.WithLocalResponse(ctx), core.ResolveRequest{Title: matrixTitle(), Client: protocolCaps(protocol), User: user}, core.MaxVariants, true)
			if err != nil || len(vs) == 0 || !vs[0].Auto {
				t.Fatalf("%s VersionSlots = %+v, %v", protocol, vs, err)
			}
			if protocol == "plex" {
				plex = vs
			} else {
				vela = vs
			}
		}
		return plex, vela
	}
	same := func(state string, plex, vela []core.ReleaseVariant) {
		t.Helper()
		p, v := versionRows(plex), versionRows(vela)
		if !slices.Equal(p, v) {
			t.Fatalf("%s: Vela listed\n%v\nPlex listed\n%v", state, v, p)
		}
		requireCutRows(t, state, v)
		if plex[0].Release.ID != vela[0].Release.ID || plex[0].MenuEdition != vela[0].MenuEdition {
			t.Fatalf("%s: Vela Auto %s|%s, Plex Auto %s|%s", state, vela[0].Release.ID, vela[0].MenuEdition, plex[0].Release.ID, plex[0].MenuEdition)
		}
	}

	plex, vela := menus(newService())
	same("first read", plex, vela)
	first, anchor := versionRows(vela), vela[0].Release.ID

	for _, picked := range vela[1:] {
		if picked.Release.ID == "" || core.IsExplicitVersionSlotSelector(picked.Release.ID) {
			continue
		}
		svc := newService()
		if err := svc.RecordViewerChoice(ctx, user.ID, matrixTitle(), picked.ID, picked.Release, nil); err != nil {
			t.Fatal(err)
		}
		plex, vela := menus(svc)
		same("remembered "+picked.Release.ID, plex, vela)
		if vela[0].Release.ID != picked.Release.ID {
			t.Fatalf("after remembering %s Vela's Auto shows %s", picked.Release.ID, vela[0].Release.ID)
		}
	}

	for _, file := range rels {
		svc := newService()
		for _, protocol := range []core.Protocol{"plex", "vela"} {
			svc.RecordDeliveredAuto(ctx, core.ResolveRequest{Title: matrixTitle(), Client: protocolCaps(protocol), User: user}, &core.Resolution{Release: file})
		}
		plex, vela := menus(svc)
		same("Auto last played "+file.ID, plex, vela)
		if got := versionRows(vela); !slices.Equal(withoutRelease(got, file.ID, anchor), withoutRelease(first, file.ID, anchor)) {
			t.Fatalf("Auto last played %s: Vela rows moved to\n%v\nfrom\n%v", file.ID, got, first)
		}
	}
}

// withoutRelease drops the rows of the file Auto presents and of the anchor:
// the anchor keeps a row of its own only while Auto presents another file.
func withoutRelease(rows []string, ids ...string) []string {
	return slices.DeleteFunc(slices.Clone(rows), func(row string) bool {
		return slices.ContainsFunc(ids, func(id string) bool { return strings.HasPrefix(row, id+"|") })
	})
}

// Restart drops the search cache. Both clients rebuild their cut rows from
// the published set and can still draw Auto from saved evidence.
func TestVelaVersionRowsFromStoredSetMatchPlex(t *testing.T) {
	ctx := core.WithLocalResponse(t.Context())
	rels := twoCutReleases()
	db := store.OpenTest(t)
	user := &core.User{ID: 7, Username: "viewer"}
	original := New(&fakeIndexer{releases: rels}, fakeHealth{}, db, testCfg(), Options{})
	primeSearchCache(t, original, protocolCaps("plex"))
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	idx := &fakeIndexer{}
	svc := New(idx, fakeHealth{}, db, testCfg(), Options{
		SavedVersionCandidates: func(context.Context, *core.Title) []core.Release { return slices.Clone(rels) },
	})
	t.Cleanup(func() { _ = svc.Close() })

	rows := map[core.Protocol][]string{}
	for _, protocol := range []core.Protocol{"plex", "vela"} {
		vs, err := svc.VersionSlots(ctx, core.ResolveRequest{Title: matrixTitle(), Client: protocolCaps(protocol), User: user}, core.MaxVariants, true)
		if err != nil || len(vs) == 0 || !vs[0].Auto {
			t.Fatalf("%s VersionSlots = %+v, %v", protocol, vs, err)
		}
		if core.IsAutoVersionSelector(vs[0].Release.ID) || core.IsExplicitVersionSlotSelector(vs[0].Release.ID) {
			t.Fatalf("%s Auto names no saved copy: %+v", protocol, vs[0])
		}
		rows[protocol] = versionRows(vs)
	}
	if idx.searches.Load() != 0 {
		t.Fatalf("a version menu searched indexers %d times", idx.searches.Load())
	}
	if !slices.Equal(rows["plex"], rows["vela"]) {
		t.Fatalf("Vela listed\n%v\nPlex listed\n%v", rows["vela"], rows["plex"])
	}
	requireCutRows(t, "saved evidence", rows["vela"])
}

func TestVelaAndPlexUseSavedAutoBeforeAReleaseSetExists(t *testing.T) {
	rels := twoCutReleases()
	idx := &fakeIndexer{}
	svc := New(idx, fakeHealth{}, store.OpenTest(t), testCfg(), Options{
		SavedVersionCandidates: func(context.Context, *core.Title) []core.Release { return slices.Clone(rels) },
	})
	t.Cleanup(func() { _ = svc.Close() })
	ctx := core.WithLocalResponse(t.Context())
	var auto string
	for _, protocol := range []core.Protocol{"plex", "vela"} {
		menu, err := svc.VersionSlots(ctx, core.ResolveRequest{Title: matrixTitle(), Client: protocolCaps(protocol)}, core.MaxVariants, true)
		if err != nil || len(menu) != 1 || !menu[0].Auto || core.IsAutoVersionSelector(menu[0].Release.ID) || menu[0].Release.ID == "" {
			t.Fatalf("%s should offer just Auto with a saved source: %d rows, err=%v", protocol, len(menu), err)
		}
		if auto != "" && menu[0].Release.ID != auto {
			t.Fatalf("%s chose saved source %q, want %q", protocol, menu[0].Release.ID, auto)
		}
		auto = menu[0].Release.ID
	}
	if searches := idx.searches.Load(); searches != 0 {
		t.Fatalf("building version menus started %d indexer searches", searches)
	}
}
