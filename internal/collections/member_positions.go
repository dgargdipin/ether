package collections

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Member positions are sparse: a collection's members are stored at
// increasing positions spaced memberGap apart, so a member that joins takes
// the midpoint between its neighbours and one that leaves is deleted, and
// nothing else moves. Readers only order by pos (or seek past a pos), so the
// numbers themselves carry no meaning. When two neighbours have no number
// left between them, only the members around them are spread out again
// (spreadWindow), never the whole collection.
//
// Each member also stores its sort key (memberSortKey), the order it holds
// in its collection as one byte-comparable string, so a delta finds a
// joining member's neighbours with one indexed read.
const (
	memberGap    = int64(1) << 20
	memberOrigin = int64(1) << 40
	// memberPosMax bounds positions far below the int64 limit, so a gap
	// computation never overflows.
	memberPosMax = int64(1) << 62
)

const memberSortComponent = "collections_member_sort"

func init() {
	store.RegisterAfter(memberSortComponent, "collections")
	store.Register(memberSortComponent, 1, `ALTER TABLE collections_members ADD COLUMN sort_key TEXT NOT NULL DEFAULT '';
ALTER TABLE collections_specs ADD COLUMN change_epoch INTEGER NOT NULL DEFAULT 0;
ALTER TABLE collections_specs ADD COLUMN change_pos INTEGER NOT NULL DEFAULT 0;
ALTER TABLE collections_specs ADD COLUMN member_count INTEGER NOT NULL DEFAULT -1;
ALTER TABLE collections_specs ADD COLUMN change_spec TEXT NOT NULL DEFAULT '';`)
	store.RegisterDialect(memberSortComponent, 1, store.Postgres, `ALTER TABLE collections_members ADD COLUMN sort_key TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE collections_specs ADD COLUMN change_epoch BIGINT NOT NULL DEFAULT 0;
ALTER TABLE collections_specs ADD COLUMN change_pos BIGINT NOT NULL DEFAULT 0;
ALTER TABLE collections_specs ADD COLUMN member_count BIGINT NOT NULL DEFAULT -1;
ALTER TABLE collections_specs ADD COLUMN change_spec TEXT NOT NULL DEFAULT '';`)
	// An index-only version: built online after the server listens.
	store.Register(memberSortComponent, 2, `CREATE INDEX collections_members_sort ON collections_members(spec_id,sort_key) WHERE sort_key<>'';
CREATE INDEX collections_specs_change_pos ON collections_specs(change_epoch,change_pos) WHERE change_pos>0;`)
}

// memberRow is one stored member.
type memberRow struct {
	pos     int64
	key     core.RatingKey
	shared  bool
	sortKey string
}

// memberPlan is what storing a new member order writes: the positions to
// delete, then the rows to insert or rewrite.
type memberPlan struct {
	deletes []int64
	upserts []memberRow
	// positions holds each new member's position, in the new order.
	positions []int64
}

func (p *memberPlan) empty() bool { return len(p.deletes) == 0 && len(p.upserts) == 0 }

// planMembers places keys (the new order) over old (the stored rows, in
// position order). The longest run of members that keep their relative order
// keeps its positions; every other member is deleted or placed between its
// kept neighbours.
func planMembers(old []memberRow, keys []core.RatingKey, unshared map[core.RatingKey]bool, sortKeys map[core.RatingKey]string) *memberPlan {
	oldIndex := make(map[core.RatingKey]int, len(old))
	for i, r := range old {
		if _, dup := oldIndex[r.key]; !dup {
			oldIndex[r.key] = i
		}
	}
	// The candidates are the new members already stored, by stored index.
	seq := make([]int, len(keys)) // stored index, or -1
	seen := make(map[core.RatingKey]bool, len(keys))
	for i, k := range keys {
		seq[i] = -1
		if j, ok := oldIndex[k]; ok && !seen[k] {
			seq[i] = j
		}
		seen[k] = true
	}
	anchor := longestIncreasing(seq)
	plan := &memberPlan{positions: make([]int64, len(keys))}
	kept := make(map[int]bool, len(old))
	for i := range keys {
		if anchor[i] {
			kept[seq[i]] = true
		}
	}
	for j, r := range old {
		if !kept[j] {
			plan.deletes = append(plan.deletes, r.pos)
		}
	}
	fixed := make([]bool, len(keys))
	for i := range keys {
		if anchor[i] {
			fixed[i] = true
			plan.positions[i] = old[seq[i]].pos
		}
	}
	placeRuns(plan.positions, fixed, -1, memberPosMax, func(i int) {
		// An anchor spread to make room leaves its old position.
		plan.deletes = append(plan.deletes, old[seq[i]].pos)
	})
	for i, k := range keys {
		row := memberRow{pos: plan.positions[i], key: k, shared: !unshared[k], sortKey: sortKeys[k]}
		if anchor[i] && fixed[i] {
			if o := old[seq[i]]; o.shared == row.shared && o.sortKey == row.sortKey {
				continue
			}
		}
		plan.upserts = append(plan.upserts, row)
	}
	return plan
}

// placeRuns gives every member that is not fixed a position strictly
// between lo and hi and between its fixed neighbours: a gap apart where
// there is room, evenly spread otherwise. A run with no room between its
// neighbours takes them in (unfix is called for each), alternating sides,
// until it has room; it reports false when even the whole span has none.
func placeRuns(pos []int64, fixed []bool, lo, hi int64, unfix func(int)) bool {
	n := len(pos)
	for i := 0; i < n; {
		if fixed[i] {
			i++
			continue
		}
		start, end := i, i // the run is [start, end)
		for end < n && !fixed[end] {
			end++
		}
		for !fitRun(pos, start, end, lo, hi) {
			switch {
			case end < n && (start == 0 || (end-start)%2 == 0):
				fixed[end] = false
				unfix(end)
				for end < n && !fixed[end] {
					end++
				}
			case start > 0:
				start--
				fixed[start] = false
				unfix(start)
				for start > 0 && !fixed[start-1] {
					start--
				}
			default:
				return false
			}
		}
		i = end
	}
	return true
}

// fitRun places pos[start:end] between its neighbours, or reports that
// there is no room.
func fitRun(pos []int64, start, end int, lo, hi int64) bool {
	l, h := lo, hi
	if start > 0 {
		l = pos[start-1]
	}
	if end < len(pos) {
		h = pos[end]
	}
	m := int64(end - start)
	if end == len(pos) {
		// Open towards hi: a gap after l (or from the origin, when the
		// collection is empty).
		base := l
		if start == 0 && l < 0 && h == memberPosMax {
			base = memberOrigin - memberGap
		}
		if base+memberGap*m < h {
			for j := start; j < end; j++ {
				base += memberGap
				pos[j] = base
			}
			return true
		}
	} else if start == 0 && h-memberGap*m > l {
		// Open towards lo: a gap before h.
		for j := end - 1; j >= start; j-- {
			h -= memberGap
			pos[j] = h
		}
		return true
	}
	if h-l-1 < m {
		return false
	}
	step := (h - l) / (m + 1)
	for j := start; j < end; j++ {
		pos[j] = l + step*int64(j-start+1)
	}
	return true
}

// longestIncreasing marks a longest strictly increasing subsequence of the
// non-negative values in seq.
func longestIncreasing(seq []int) []bool {
	tails := []int{} // index into seq of the smallest tail per length
	prev := make([]int, len(seq))
	for i, v := range seq {
		prev[i] = -1
		if v < 0 {
			continue
		}
		lo, hi := 0, len(tails)
		for lo < hi {
			mid := (lo + hi) / 2
			if seq[tails[mid]] < v {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo > 0 {
			prev[i] = tails[lo-1]
		}
		if lo == len(tails) {
			tails = append(tails, i)
		} else {
			tails[lo] = i
		}
	}
	out := make([]bool, len(seq))
	if len(tails) == 0 {
		return out
	}
	for i := tails[len(tails)-1]; i >= 0; i = prev[i] {
		out[i] = true
	}
	return out
}

// memberWriteChunk bounds the rows one member upsert binds.
const memberWriteChunk = 200

// applyMemberPlan writes plan in tx: the deletes, then the rows.
func (s *Service) applyMemberPlan(ctx context.Context, tx *sql.Tx, id int64, plan *memberPlan) error {
	// PostgreSQL can scan every position of this collection for a batch
	// of deletes. Bind the whole set once so a rebuild never repeats
	// that scan per chunk. Positions can use all 62 bits.
	if len(plan.deletes) != 0 {
		positions, arg := store.IntegerKeyRows(store.DialectOf(s.db), plan.deletes)
		if _, err := tx.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id=? AND pos IN (`+positions+`)`, id, arg); err != nil {
			return err
		}
	}
	for start := 0; start < len(plan.upserts); start += memberWriteChunk {
		part := plan.upserts[start:min(start+memberWriteChunk, len(plan.upserts))]
		values := make([]string, len(part))
		args := make([]any, 0, len(part)*5)
		for i, r := range part {
			values[i] = "(?,?,?,?,?)"
			args = append(args, id, r.pos, int64(r.key), store.BoolInt(r.shared), r.sortKey)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared,sort_key) VALUES `+strings.Join(values, ",")+`
			ON CONFLICT(spec_id,pos) DO UPDATE SET key=excluded.key,shared=excluded.shared,sort_key=excluded.sort_key`, args...); err != nil {
			return err
		}
	}
	return nil
}

// readMemberRows reads a collection's stored members in position order.
func readMemberRows(ctx context.Context, tx *sql.Tx, id int64) ([]memberRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT pos,key,shared,sort_key FROM collections_members WHERE spec_id=? ORDER BY pos`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []memberRow
	for rows.Next() {
		var r memberRow
		var key int64
		var shared int
		if err := rows.Scan(&r.pos, &key, &shared, &r.sortKey); err != nil {
			return nil, err
		}
		r.key, r.shared = core.RatingKey(key), shared != 0
		out = append(out, r)
	}
	return out, rows.Err()
}
