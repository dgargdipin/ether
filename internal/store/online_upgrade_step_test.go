package store

import (
	"testing"
	"time"
)

// The console names what the online upgrade works on now (#1717): the step,
// the kind of work, and the index it builds, removes or waits for.
func TestOnlineUpgradeNamesItsCurrentStep(t *testing.T) {
	lexicon := &onlineStep{m: migration{component: "catalog", version: 7}, kind: onlineBackfill}
	genres := &onlineStep{m: migration{component: "plugins", version: 3}, kind: onlineIndexes,
		ops: []onlineIndexOp{{name: "plugin_title_genres_folded"}, {name: "plugin_title_genres_old", drop: true}}}
	held := &onlineStep{m: migration{component: "people", version: 2}, kind: onlineHeld}
	done := &onlineStep{m: migration{component: "done", version: 1}, kind: onlineBackfill, finished: true}
	repair := &onlineRepair{m: migration{component: "catalog", version: 9}}
	p := &onlineUpgrade{log: quietOnlineLog(), steps: []*onlineStep{done, lexicon, genres, held}, repairs: []*onlineRepair{repair}}

	for _, c := range []struct {
		name    string
		working string
		prepare func()
		want    UpgradeStep
	}{
		{name: "between steps"},
		{name: "a backfill", working: "catalog/7",
			want: UpgradeStep{Migration: "catalog/7", Activity: UpgradeBackfill}},
		{name: "a backfill that waits for its index", working: "catalog/7",
			prepare: func() { lexicon.want = &SQLiteIndex{Name: "catalog_search_root_release_scope"} },
			want:    UpgradeStep{Migration: "catalog/7", Activity: UpgradeIndex, Index: "catalog_search_root_release_scope"}},
		{name: "an index-only migration before its first statement", working: "plugins/3",
			want: UpgradeStep{Migration: "plugins/3", Activity: UpgradeIndex}},
		{name: "an index-only migration building", working: "plugins/3",
			prepare: func() { genres.op = &genres.ops[0] },
			want:    UpgradeStep{Migration: "plugins/3", Activity: UpgradeIndex, Index: "plugin_title_genres_folded"}},
		{name: "an index-only migration removing", working: "plugins/3",
			prepare: func() { genres.op = &genres.ops[1] },
			want:    UpgradeStep{Migration: "plugins/3", Activity: UpgradeIndexDrop, Index: "plugin_title_genres_old"}},
		{name: "an index-only migration rebuilding its table beside itself", working: "plugins/3",
			prepare: func() { genres.swap = "catalog_person_title_rank" },
			want:    UpgradeStep{Migration: "plugins/3", Activity: UpgradeTableRebuild, Table: "catalog_person_title_rank"}},
		{name: "a held migration", working: "people/2",
			want: UpgradeStep{Migration: "people/2", Activity: UpgradeMigration}},
		{name: "a repair", working: "catalog/9",
			want: UpgradeStep{Migration: "catalog/9", Activity: UpgradeRepair}},
		{name: "a finished step", working: "done/1"},
	} {
		if c.prepare != nil {
			c.prepare()
		}
		before := time.Now()
		p.setWorking(c.working)
		after := time.Now()
		p.mu.Lock()
		got := p.current()
		p.mu.Unlock()
		if c.want.Activity != "" {
			if got.Started.IsZero() || got.Started.Before(before) || got.Started.After(after) {
				t.Errorf("%s: start time %v outside the setWorking interval [%v, %v]", c.name, got.Started, before, after)
			}
			c.want.Started = got.Started
		}
		if got != c.want {
			t.Errorf("%s: the step is %+v, want %+v", c.name, got, c.want)
		}
	}

	// A finished step names nothing any more.
	p.setWorking("plugins/3")
	p.finish(genres)
	p.mu.Lock()
	got := p.current()
	p.mu.Unlock()
	if got != (UpgradeStep{}) || genres.op != nil || genres.swap != "" {
		t.Errorf("after the step finished the step is %+v (op %+v, swap %q)", got, genres.op, genres.swap)
	}
}
