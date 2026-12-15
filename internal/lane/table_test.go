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
add/add-only          yes           when-live        no   no            no
add/cache-checked     yes           when-live        yes  no            no
add/no-item           yes           when-live        yes  no            no
add/stream-provision  yes           when-live        yes  no            no
add/plugin            yes           when-live        yes  no            no
add/indexer           no            no               no   no            no
cached-acquire        yes           yes              yes  yes           yes
download              yes           yes              yes  no            no
list-read             yes           when-live        yes  no            no
shared-list-read      no            no               no   when-budgeted when-budgeted
list-warm             when-playback-tag when-detail when-playback-tag no no
wait                  waits         yields           waits yields       yields
on-demand             unless-no-streams when-stream-grant unless-no-streams when-stream-grant when-stream-grant
play-hints            when-explicit no               no   no            no
search-hints          when-hint-tag when-hint-tag    when-hint-tag when-hint-tag when-hint-tag
season-packs          yes           no               yes  no            no
share                 share-by-tag  share-by-tag     share-by-tag share-by-tag share-by-tag
grab-share            share-by-tag  share-by-tag     share-by-tag share-by-tag share-by-tag
ceiling               no            yes              no   yes           yes
pace                  waits         yields           waits yields       yields
live-search           unless-cached unless-cached    unless-cached unless-cached unless-cached
rescue                unless-cached no               unless-cached no            no
grab                  yes           when-granted     yes  when-granted  when-granted
burst                 yes           when-detail      yes  no            no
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
			if k, b := Lookup(BackgroundKept, a, c), Lookup(Background, a, c); k != b {
				t.Errorf("background-kept %s %s is %s, background is %s", a, c, k, b)
			}
			if Lookup(Play, a, c) == Yields {
				t.Errorf("play yields at %s %s", a, c)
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
		{FromMarks(MarkSpeculative, PurposeWarmup), Share, ShareWarm},
		{FromMarks(MarkUnattended, PurposeDetail), Share, ShareWarm},
		{FromMarks(0, PurposeWarmup), Share, ShareNone},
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
