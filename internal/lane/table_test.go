package lane

import (
	"fmt"
	"strings"
	"testing"
)

// wantTable is the table written a second time, by hand, one line per
// action (and per class for add). A cell changed in table.go must be
// changed here too, so every policy change shows up twice in the diff.
const wantTable = `
add/add-only          yes           when-live        no   no            no  when-granted when-granted
add/cache-checked     yes           when-live        yes  no            no  when-granted when-granted
add/no-item           yes           when-live        yes  no            no  when-granted when-granted
add/stream-provision  yes           when-live        yes  no            no  when-granted when-granted
add/plugin            yes           when-live        yes  no            no  when-granted when-granted
add/indexer           no            no               no   no            no  no no
cached-acquire        yes           yes              yes  yes           yes  yes yes
download              yes           yes              yes  no            no  yes yes
list-read             yes           when-live        yes  no            no  yes yes
shared-list-read      no            no               no   when-budgeted when-budgeted  no no
list-warm             when-playback-tag when-detail when-playback-tag no no  no no
wait                  waits         yields           waits-keep-yields yields yields  yields yields
on-demand             unless-no-streams when-stream-grant unless-no-streams when-stream-grant when-stream-grant  no no
play-hints            when-explicit no               no   no            no  no no
search-hints          when-hint-tag when-hint-tag    when-hint-tag when-hint-tag when-hint-tag  no no
season-packs          yes           no               yes  no            no  no no
share                 share-by-tag  share-by-tag     share-by-tag share-by-tag share-by-tag  share-none share-none
grab-share            share-by-tag  share-by-tag     share-by-tag share-by-tag share-by-tag  share-none share-none
ceiling               no            yes              no   yes           yes  no no
pace                  waits         yields           waits-keep-yields yields yields  yields yields
live-search           unless-cached unless-cached    unless-cached unless-cached unless-cached  no no
rescue                unless-cached no               unless-cached no            no  no no
grab                  yes           when-granted     yes  when-granted  no  no no
burst                 yes           when-detail      yes  no            no  no no
`

func TestTableMatchesWrittenTable(t *testing.T) {
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(wantTable), "\n") {
		f := strings.Fields(line)
		if len(f) != 1+int(numLanes) {
			t.Fatalf("malformed line %q", line)
		}
		seen[f[0]] = true
		for l := Lane(0); l < numLanes; l++ {
			if got := cellAt(t, f[0], l).String(); got != f[1+int(l)] {
				t.Errorf("%s %s: table says %s, written table says %s", f[0], l, got, f[1+int(l)])
			}
		}
	}
	for a := Action(0); a < numActions; a++ {
		names := []string{a.String()}
		if a == Add {
			names = names[:0]
			for c := Class(0); c < numClasses; c++ {
				names = append(names, a.String()+"/"+c.String())
			}
		}
		for _, n := range names {
			if !seen[n] {
				t.Errorf("written table has no line for %s", n)
			}
		}
	}
}

func cellAt(t *testing.T, name string, l Lane) Cell {
	t.Helper()
	action, class, _ := strings.Cut(name, "/")
	for a := Action(0); a < numActions; a++ {
		if a.String() != action {
			continue
		}
		if class == "" {
			return Lookup(l, a, Indexer)
		}
		for c := Class(0); c < numClasses; c++ {
			if c.String() == class {
				return Lookup(l, a, c)
			}
		}
	}
	t.Fatalf("unknown row %q", name)
	return unset
}

func TestEveryCellIsSet(t *testing.T) {
	for l := Lane(0); l < numLanes; l++ {
		for a := Action(0); a < numActions; a++ {
			for c := Class(0); c < numClasses; c++ {
				if v := Lookup(l, a, c); v == unset || v >= numCells {
					t.Errorf("%s %s %s has no value", l, a, c)
				}
			}
		}
	}
	for c := Cell(0); c < numCells; c++ {
		if c.String() == "" || c.String() == "unknown" {
			t.Errorf("cell %d has no name", c)
		}
	}
}

func TestPinnedCells(t *testing.T) {
	for c := Class(0); c < numClasses; c++ {
		for _, l := range []Lane{Background, BackgroundKept} {
			if v := Lookup(l, Add, c); v != No {
				t.Errorf("%s add on %s is %s, want no", l, c, v)
			}
		}
		// Rule 2: a viewer about to play may add; a warm-up may not.
		if c != Indexer && Lookup(Prepare, Add, c) != WhenLive {
			t.Errorf("prepare add on %s is not when-live", c)
		}
	}
	// Rule 3: outside Play, Real-Debrid and AllDebrid take no owner ask's add.
	if v := Lookup(Ask, Add, AddOnly); v != No {
		t.Errorf("ask add on add-only providers is %s, want no", v)
	}
	// The maintainer's answer 4: no background add on cache-checked providers.
	if v := Lookup(Background, Add, CacheChecked); v != No {
		t.Errorf("background add on cache-checked providers is %s, want no", v)
	}
	for a := Action(0); a < numActions; a++ {
		for c := Class(0); c < numClasses; c++ {
			if k, b := Lookup(BackgroundKept, a, c), Lookup(Background, a, c); a != Grab && k != b {
				t.Errorf("background-kept %s %s is %s, background is %s", a, c, k, b)
			}
			if Lookup(Play, a, c) == Yields {
				t.Errorf("play yields at %s %s", a, c)
			}
		}
	}
}

// TestKeepMarkCells pins the two keep marks: a keep add is the ask lane
// with ask's add cells, and yields where ask waits unless explicitly marked Play;
// kept-background work is background-kept and adds nothing anywhere.
func TestKeepMarkCells(t *testing.T) {
	for p := range numPurposes {
		keep := FromMarks(MarkKeepAdd, p)
		explicit := FromMarks(MarkKeepAdd|MarkExplicitPlay, p)
		kept := FromMarks(MarkKeptBackground, p)
		keptExplicit := FromMarks(MarkKeptBackground|MarkExplicitPlay|MarkKeepAdd, p)
		background := p == PurposeFeed || p == PurposeAvailability
		switch {
		case background && keep.Lane != Background, !background && keep.Lane != Ask:
			t.Errorf("keep add with purpose %s is lane %s", p, keep.Lane)
		case explicit.Lane != Play || !explicit.Marked || keptExplicit.Lane != Play || !keptExplicit.Marked:
			t.Errorf("explicit Play with keep mark, purpose %s, is lane %s marked %v, want a marked play", p, explicit.Lane, explicit.Marked)
		case kept.Lane != BackgroundKept:
			t.Errorf("kept-background with purpose %s is lane %s / %s", p, kept.Lane, keptExplicit.Lane)
		}
		if background {
			continue
		}
		for _, a := range []Action{Wait, Pace} {
			if got := Decide(keep, a, AddOnly); got != Yields {
				t.Errorf("keep add %s with purpose %s: %s, want yields", a, p, got)
			}
			if got := Decide(explicit, a, AddOnly); got != Waits {
				t.Errorf("explicit Play with keep mark, %s with purpose %s: %s, want waits", a, p, got)
			}
			plain := FromMarks(0, PurposeConsole)
			if got := Decide(plain, a, AddOnly); got != Waits {
				t.Errorf("an owner's ask without the mark, %s: %s, want waits", a, got)
			}
		}
		for c := range numClasses {
			if got, want := Decide(keep, Add, c), Decide(Read{Lane: Ask, Purpose: p}, Add, c); got != want {
				t.Errorf("keep add on %s with purpose %s: %s, ask says %s", c, p, got, want)
			}
		}
	}
	for c := range numClasses {
		for _, a := range []Action{Add, Download} {
			for _, r := range []Read{FromMarks(MarkKeptBackground, PurposeOther), FromMarks(MarkKeptBackground|MarkKeepAdd, PurposePlayback)} {
				if got := Decide(r.WithLive(true, true), a, c); got != No {
					t.Errorf("kept-background %s on %s: %s, want no", a, c, got)
				}
			}
		}
	}
}

func TestDecideResolvesConditionalCells(t *testing.T) {
	prepare := FromMarks(MarkNextEpisode, PurposePlayback)
	for _, tc := range []struct {
		r    Read
		a    Action
		want Cell
	}{
		{prepare, Add, No},
		{prepare.WithLive(true, true), Add, Yes},
		{prepare.WithLive(true, false), Add, No},
		{FromMarks(0, PurposeDetail), Share, ShareDetail},
		{Read{Lane: Prepare, Purpose: PurposeWarmup, Marks: MarkSpeculative, KnownSourcesOnly: true}, Share, ShareNone},
		{Read{Lane: Background, Purpose: PurposeDetail, Marks: MarkUnattended, KnownSourcesOnly: true}, GrabShare, ShareNone},
		{Read{Lane: Play, Purpose: PurposeWarmup, KnownSourcesOnly: true}, Share, ShareNone},
		{FromMarks(MarkPromoted, PurposeWarmup), Share, ShareNone},
		{FromMarks(0, PurposeAvailability), Share, ShareNone},
		{FromMarks(0, PurposeAvailability), GrabShare, ShareWarm},
		{FromMarks(0, PurposeDetail), ListWarm, Yes},
		{FromMarks(0, PurposeOther), ListWarm, No},
		{FromMarks(MarkExplicitPlay, PurposePlayback), ListWarm, Yes},
		{FromMarks(0, PurposeRescue), SearchHints, Yes},
		{Read{Lane: Play, Purpose: PurposeWarmup, Granted: true}, SearchHints, Yes},
		{FromMarks(0, PurposeCaps), SearchHints, No},
		{FromMarks(MarkSpeculative, PurposeDetail), ListWarm, No},
		{FromMarks(MarkExplicitPlay, PurposePlayback), PlayHints, Yes},
		{FromMarks(0, PurposePlayback), PlayHints, No},
		{FromMarks(MarkExplicitPlay, PurposePlayback), LiveSearch, Yes},
		{Read{Lane: Play, CachedOnly: true}, LiveSearch, No},
		{Read{Lane: Background, CachedOnly: true}, LiveSearch, No},
		{Read{Lane: Background, Purpose: PurposeDetail, CachedOnly: true}, SearchHints, No},
		{Read{Lane: Background}, LiveSearch, Yes},
		{Read{Lane: Background, Granted: true}, Grab, Yes},
		{Read{Lane: BackgroundKept, Granted: true}, Grab, No},
		{Read{Lane: Background}, Grab, No},
	} {
		if got := Decide(tc.r, tc.a, CacheChecked); got != tc.want {
			t.Errorf("%s %s (%+v): got %s, want %s", tc.r.Lane, tc.a, tc.r, got, tc.want)
		}
	}
}

func TestLookupOutOfRange(t *testing.T) {
	if Lookup(numLanes, Add, AddOnly) != No || Lookup(Play, numActions, AddOnly) != No || Lookup(Play, Add, numClasses) != No {
		t.Fatal("out-of-range lookups must answer no")
	}
	if fmt.Sprint(numLanes, numActions, numClasses, numCells) == "" {
		t.Fatal("unreachable")
	}
}

// TestKeepAdmittedCells pins the two admitted Keep lanes: they add only with
// the admission's grant, yield to anyone playing, never ask an indexer or
// a cache-hint source, and an explicit Play stays play.
func TestKeepAdmittedCells(t *testing.T) {
	for p := range numPurposes {
		for _, restore := range []bool{false, true} {
			m, want := MarkKeepAdd|MarkKeepAdmitted, KeepAdd
			if restore {
				m, want = m|MarkKeepRestore, KeptPutBack
			}
			r := FromMarks(m, p)
			if r.Lane != want || FromMarks(m|MarkExplicitPlay, p).Lane != Play {
				t.Fatalf("marks %b purpose %s: lane %s, want %s", m, p, r.Lane, want)
			}
			for c := range numClasses {
				granted := r
				granted.Granted = true
				if got := Decide(r, Add, c); got != No {
					t.Errorf("%s add on %s without the grant: %s", want, c, got)
				}
				if got, w := Decide(granted, Add, c), Bool(c != Indexer); got != w {
					t.Errorf("%s add on %s with the grant: %s, want %s", want, c, got, w)
				}
				for _, a := range []Action{Wait, Pace} {
					if got := Decide(granted, a, c); got != Yields {
						t.Errorf("%s %s: %s, want yields", want, a, got)
					}
				}
				for _, a := range []Action{PlayHints, SearchHints, SharedListRead, ListWarm, OnDemand, LiveSearch, Rescue, Grab, Burst, SeasonPacks, Ceiling} {
					if got := Decide(granted, a, c); got != No {
						t.Errorf("%s %s on %s: %s, want no", want, a, c, got)
					}
				}
			}
		}
	}
}
