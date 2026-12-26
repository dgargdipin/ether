package collections

import (
	"log/slog"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Builds stored before members_plain existed get it from the maintenance
// backfill; a value a build already recorded is kept.
func TestRecordMembersPlainBackfill(t *testing.T) {
	db := stampsDB(t)
	type member struct {
		key    core.RatingKey
		shared int
	}
	specs := []struct {
		id      int64
		plain   int
		members []member
		want    int
	}{
		{1, -1, []member{{core.MovieKey(1), 1}, {core.MovieKey(2), 1}}, 1},
		{2, -1, []member{{core.MovieKey(1), 1}, {core.MovieKey(3), 0}}, 0},
		{3, -1, []member{{core.MovieKey(1), 1}, {core.PluginKey(7), 1}}, 0},
		{4, -1, nil, 1},
		{5, 0, []member{{core.MovieKey(1), 1}}, 0},
	}
	for _, sp := range specs {
		if _, err := db.Exec(`INSERT INTO collections_specs(id,spec_json,members_plain) VALUES(?,'{}',?)`, sp.id, sp.plain); err != nil {
			t.Fatal(err)
		}
		for pos, m := range sp.members {
			if _, err := db.Exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(?,?,?,?)`, sp.id, pos, int64(m.key), m.shared); err != nil {
				t.Fatal(err)
			}
		}
	}
	s := &Service{db: db, log: slog.Default()}
	s.recordMembersPlain(t.Context())
	if !s.recordedPlain.Load() {
		t.Fatal("backfill did not finish")
	}
	for _, sp := range specs {
		var got int
		if err := db.QueryRow(`SELECT members_plain FROM collections_specs WHERE id=?`, sp.id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != sp.want {
			t.Errorf("spec %d: members_plain=%d, want %d", sp.id, got, sp.want)
		}
	}
}
