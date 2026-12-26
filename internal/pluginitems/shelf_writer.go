package pluginitems

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type shelfPolicy struct {
	id, collection, since int64
	program               shelfProgram
}

// One policy admitting an item, with the label band it puts the item in.
type shelfMember struct {
	policy int64
	band   int
}

type shelfNewCell struct {
	id      int64
	level   string
	members []shelfMember
}

// shelfState is a library's plan, policies and cell dictionary, read by a
// writer that holds the library lock.
type shelfState struct {
	library                     core.LibraryID
	epoch, built, pass, passSeq int64
	planHash                    string
	plan                        shelfPlan
	planSince                   int64
	nextPolicy, nextCell        int64
	policies                    []shelfPolicy
	cellKeys                    map[int64]string
	cellIDs                     map[string]int64
	newCells                    []shelfNewCell
	moved                       bool
}

// next is the epoch this transaction moves the library to. Everything one
// transaction adds shares it, so a single pass serves all of it.
func (st *shelfState) next() int64 {
	if !st.moved {
		st.epoch++
		st.moved = true
	}
	return st.epoch
}

// chunk is how many items one transaction evaluates. Every policy is asked
// about every item of a chunk, so the chunk shrinks as policies are added
// and the work of one transaction stays level.
func (st *shelfState) chunk() int {
	const level = 8
	return max(shelfChunk*level/max(len(st.policies), level), 16)
}

// A library whose rows another build derived differently is left to that
// build. Its marks stay, so every reader uses the exact predicate.
func (st *shelfState) foreign() bool {
	return st.plan.Format != shelfRowFormat
}

// shelfSyncStats counts the work of one batch. The guardrail tests bound
// these numbers; nothing else reads them.
type shelfSyncStats struct {
	Items, Rewritten, Written, Deleted, Statements int
}

func (s *shelfSyncStats) add(o shelfSyncStats) {
	s.Items += o.Items
	s.Rewritten += o.Rewritten
	s.Written += o.Written
	s.Deleted += o.Deleted
	s.Statements += o.Statements
}

func shelfCellKey(level string, members []shelfMember) string {
	var b strings.Builder
	b.WriteString(level)
	b.WriteByte(0)
	for i, m := range members {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(m.policy, 10))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(m.band))
	}
	return b.String()
}

// loadShelfState returns nil for a library no viewer has published.
func loadShelfState(ctx context.Context, q queryer, library core.LibraryID) (*shelfState, error) {
	st := &shelfState{library: library, cellKeys: make(map[int64]string), cellIDs: make(map[string]int64)}
	var plan string
	err := q.QueryRowContext(ctx, `SELECT epoch,built,pass,pass_seq,plan_hash,plan,plan_since,next_policy,next_cell
		FROM plugin_shelf_library WHERE library_id=?`, library).Scan(&st.epoch, &st.built, &st.pass, &st.passSeq,
		&st.planHash, &plan, &st.planSince, &st.nextPolicy, &st.nextCell)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st.plan, err = decodeShelfPlan(plan); err != nil {
		return nil, fmt.Errorf("shelf plan of library %d: %w", library, err)
	}
	rows, err := q.QueryContext(ctx, `SELECT policy_id,collection_id,program_hash,predicate,arguments,since
		FROM plugin_shelf_policy WHERE library_id=? ORDER BY policy_id`, library)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p shelfPolicy
		if err := rows.Scan(&p.id, &p.collection, &p.program.hash, &p.program.where, &p.program.encoded, &p.since); err != nil {
			rows.Close()
			return nil, err
		}
		p.program.collection = p.collection
		if err := p.program.decode(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("shelf policy %d of library %d: %w", p.id, library, err)
		}
		st.policies = append(st.policies, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	rows, err = q.QueryContext(ctx, `SELECT cell_id,level,policy_id,band FROM plugin_shelf_cell
		WHERE library_id=? ORDER BY cell_id,policy_id,band`, library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var current int64
	var level string
	var members []shelfMember
	flush := func() {
		if current == 0 {
			return
		}
		key := shelfCellKey(level, members)
		st.cellKeys[current] = key
		if _, taken := st.cellIDs[key]; !taken {
			st.cellIDs[key] = current
		}
	}
	for rows.Next() {
		var id int64
		var rowLevel string
		var m shelfMember
		if err := rows.Scan(&id, &rowLevel, &m.policy, &m.band); err != nil {
			return nil, err
		}
		if id != current {
			flush()
			current, level, members = id, rowLevel, members[:0]
		}
		members = append(members, m)
	}
	flush()
	return st, rows.Err()
}

// cell finds the cell for an exact set of admitting policies at a level.
// An item keeps the cell it has while that cell still means the same set,
// so removing a policy never moves an item.
func (st *shelfState) cell(level string, members []shelfMember, stored int64) int64 {
	key := shelfCellKey(level, members)
	if stored != 0 && st.cellKeys[stored] == key {
		return stored
	}
	if id, ok := st.cellIDs[key]; ok {
		return id
	}
	id := st.nextCell
	st.nextCell++
	st.cellIDs[key], st.cellKeys[id] = id, key
	st.newCells = append(st.newCells, shelfNewCell{id, level, slices.Clone(members)})
	return id
}

type shelfItem struct {
	level                 string
	released, addedAt     int64
	rating                float64
	sortTitle, trackOrder string
	year, idx             int64
}

type shelfEntryRow struct {
	collection        int64
	member            string
	cell              int64
	released, addedAt int64
	rating            float64
}

type shelfPostingRow struct {
	list, value string
	ord         int
	member      string
	cell        int64
	released, n int64
	r           float64
	t           string
}

// One member of a collection view: the item or part the view shows, with the
// order values the view shows it by.
type shelfMemberRow struct {
	collection int64
	member     string
	item       shelfItem
	members    []shelfMember
}

type shelfStored struct {
	digest  int64
	uniform bool
	rows    int
	cells   map[string]int64
}

type shelfFieldValue struct {
	field, text string
	whole       int64
	fraction    float64
}

type shelfWrite struct {
	ctx   context.Context
	tx    *sql.Tx
	stats *shelfSyncStats
}

func (w shelfWrite) query(query string, args ...any) (*sql.Rows, error) {
	w.stats.Statements++
	return w.tx.QueryContext(w.ctx, query, args...)
}

func (w shelfWrite) exec(query string, args ...any) (int, error) {
	w.stats.Statements++
	res, err := w.tx.ExecContext(w.ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (w shelfWrite) insert(table, columns string, width int, values []any) error {
	const rowsPerStatement = 64
	one := "(" + store.Placeholders(width) + ")"
	for start := 0; start < len(values); start += rowsPerStatement * width {
		end := min(start+rowsPerStatement*width, len(values))
		rows := (end - start) / width
		query := "INSERT INTO " + table + "(" + columns + ") VALUES " + strings.TrimSuffix(strings.Repeat(one+",", rows), ",")
		if _, err := w.exec(query, values[start:end]...); err != nil {
			return err
		}
		w.stats.Written += rows
	}
	return nil
}

func shelfMemberEntryKey(collection int64, member string) string {
	return strconv.FormatInt(collection, 10) + "\x00" + member
}

// syncShelfItems makes the shelf rows of a batch of items match what the
// library's policies and plan say about them now. Every writer goes through
// it: the transaction that changed the items, and online work.
//
// It asks each policy once which of the batch it admits, compares each
// item's rows with a stored digest, and rewrites only the items that
// differ. The number of statements follows the number of policies and
// lists, never the size of the library.
func syncShelfItems(ctx context.Context, tx *sql.Tx, d store.Dialect, st *shelfState, refs []string) (shelfSyncStats, error) {
	var stats shelfSyncStats
	if len(refs) == 0 {
		return stats, nil
	}
	w := shelfWrite{ctx, tx, &stats}
	pg := d == store.Postgres
	stats.Items = len(refs)
	itemRefs := make([]core.ItemRef, len(refs))
	for i, ref := range refs {
		itemRefs[i] = core.ItemRef(ref)
	}
	set, bind := memberRefSource(pg, itemRefs)

	items := make(map[string]shelfItem, len(refs))
	rows, err := w.query(`SELECT i.item_ref,i.level,i.released,i.added_at,i.rating,i.sort_title,i.year,i.idx,i.track_order
		FROM plugin_items i WHERE i.library_id=? AND i.item_ref IN (`+set+`)`, st.library, bind)
	if err != nil {
		return stats, err
	}
	for rows.Next() {
		var ref string
		var item shelfItem
		if err := rows.Scan(&ref, &item.level, &item.released, &item.addedAt, &item.rating, &item.sortTitle, &item.year, &item.idx, &item.trackOrder); err != nil {
			rows.Close()
			return stats, err
		}
		items[ref] = item
	}
	if err := closeRows(rows); err != nil {
		return stats, err
	}

	stored := make(map[string]*shelfStored, len(refs))
	rows, err = w.query(`SELECT source_ref,collection_id,item_ref,cell,digest FROM plugin_shelf_entry
		WHERE library_id=? AND source_ref IN (`+set+`)`, st.library, bind)
	if err != nil {
		return stats, err
	}
	for rows.Next() {
		var source, member string
		var collection, cell, digest int64
		if err := rows.Scan(&source, &collection, &member, &cell, &digest); err != nil {
			rows.Close()
			return stats, err
		}
		have := stored[source]
		if have == nil {
			have = &shelfStored{digest: digest, uniform: true, cells: make(map[string]int64)}
			stored[source] = have
		}
		have.uniform = have.uniform && have.digest == digest
		have.rows++
		have.cells[shelfMemberEntryKey(collection, member)] = cell
	}
	if err := closeRows(rows); err != nil {
		return stats, err
	}

	// Which policies admit which items of the batch.
	admitted := make(map[string][]shelfMember, len(refs))
	scoped := make(map[string]map[string]*shelfMemberRow)
	var scopedPolicies bool
	for _, p := range st.policies {
		if p.collection > 0 {
			scopedPolicies = true
			continue
		}
		band, bandArgs := p.program.labels.projection(d, pluginRatingKeySQL("i.seq"))
		query := "SELECT i.item_ref," + band + " FROM plugin_items i WHERE i.library_id=? AND i.item_ref IN (" + set + ")"
		args := append(append([]any(nil), bandArgs...), st.library, bind)
		if st.plan.Levels != nil {
			query += " AND i.level IN (" + store.Placeholders(len(st.plan.Levels)) + ")"
			for _, level := range st.plan.Levels {
				args = append(args, level)
			}
		}
		rows, err := w.query(query+" AND ("+p.program.where+")", append(args, p.program.args...)...)
		if err != nil {
			return stats, fmt.Errorf("shelf policy %d: %w", p.id, err)
		}
		for rows.Next() {
			var ref string
			var m = shelfMember{policy: p.id}
			if err := rows.Scan(&ref, &m.band); err != nil {
				rows.Close()
				return stats, err
			}
			admitted[ref] = append(admitted[ref], m)
		}
		if err := closeRows(rows); err != nil {
			return stats, err
		}
	}
	if scopedPolicies {
		// A collection view admits its own members. Only the collections
		// that hold an item of the batch are asked.
		holding := make(map[int64]bool)
		rows, err := w.query(`SELECT DISTINCT r.collection_id FROM plugin_collection_items r
			WHERE r.source_ref IN (`+set+`) AND r.live=1`, bind)
		if err != nil {
			return stats, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return stats, err
			}
			holding[id] = true
		}
		if err := closeRows(rows); err != nil {
			return stats, err
		}
		memberKey := "(" + memberKeySQL(true) + ")"
		for _, p := range st.policies {
			if p.collection == 0 || !holding[p.collection] {
				continue
			}
			band, bandArgs := p.program.labels.projection(d, memberKeySQL(true))
			where := strings.ReplaceAll(p.program.where, pluginRatingKeySQL("i.seq"), memberKey)
			args := append(append([]any(nil), bandArgs...), p.collection, st.library, bind)
			rows, err := w.query("SELECT i.item_ref,r.item_ref,i.level,r.released,r.added_at,r.rating,r.sort_title,r.year,r.idx,r.track_order,"+band+
				" FROM plugin_items i JOIN plugin_collection_items r ON r.source_ref=i.item_ref AND r.live=1 AND r.collection_id=?"+
				" WHERE i.library_id=? AND i.item_ref IN ("+set+") AND ("+where+")", append(args, p.program.args...)...)
			if err != nil {
				return stats, fmt.Errorf("shelf policy %d: %w", p.id, err)
			}
			for rows.Next() {
				var source string
				row := shelfMemberRow{collection: p.collection}
				m := shelfMember{policy: p.id}
				if err := rows.Scan(&source, &row.member, &row.item.level, &row.item.released, &row.item.addedAt, &row.item.rating,
					&row.item.sortTitle, &row.item.year, &row.item.idx, &row.item.trackOrder, &m.band); err != nil {
					rows.Close()
					return stats, err
				}
				if scoped[source] == nil {
					scoped[source] = make(map[string]*shelfMemberRow)
				}
				key := shelfMemberEntryKey(row.collection, row.member)
				have := scoped[source][key]
				if have == nil {
					have = &row
					scoped[source][key] = have
				}
				have.members = append(have.members, m)
			}
			if err := closeRows(rows); err != nil {
				return stats, err
			}
		}
	}

	// The values and declared filters of the items a policy admits.
	values := make(map[string][]shelfFieldValue)
	matched := make(map[string]map[string]bool)
	if len(admitted) > 0 || len(scoped) > 0 {
		if fields := st.plan.fields(); len(fields) > 0 {
			args := []any{bind}
			for _, field := range fields {
				args = append(args, field)
			}
			rows, err := w.query(`SELECT f.item_ref,f.field,f.v_text,f.v_int,f.v_real FROM plugin_item_fields f
				WHERE f.item_ref IN (`+set+`) AND f.field IN (`+store.Placeholders(len(fields))+`)`, args...)
			if err != nil {
				return stats, err
			}
			for rows.Next() {
				var ref string
				var v shelfFieldValue
				if err := rows.Scan(&ref, &v.field, &v.text, &v.whole, &v.fraction); err != nil {
					rows.Close()
					return stats, err
				}
				values[ref] = append(values[ref], v)
			}
			if err := closeRows(rows); err != nil {
				return stats, err
			}
		}
		for _, list := range st.plan.Lists {
			if list.Predicate == "" {
				continue
			}
			args := []any{st.library, bind}
			for _, level := range list.Levels {
				args = append(args, level)
			}
			rows, err := w.query("SELECT i.item_ref FROM plugin_items i WHERE i.library_id=? AND i.item_ref IN ("+set+
				") AND i.level IN ("+store.Placeholders(len(list.Levels))+") AND ("+list.Predicate+")", append(args, list.Args...)...)
			if err != nil {
				return stats, fmt.Errorf("shelf list %s: %w", list.Key, err)
			}
			hits := make(map[string]bool)
			for rows.Next() {
				var ref string
				if err := rows.Scan(&ref); err != nil {
					rows.Close()
					return stats, err
				}
				hits[ref] = true
			}
			if err := closeRows(rows); err != nil {
				return stats, err
			}
			matched[list.Key] = hits
		}
	}

	var changed, cleared []core.ItemRef
	var entryValues, postingValues []any
	for _, ref := range refs {
		item, present := items[ref]
		have := stored[ref]
		var entries []shelfEntryRow
		var postings []shelfPostingRow
		if present {
			storedCell := func(collection int64, member string) int64 {
				if have == nil {
					return 0
				}
				return have.cells[shelfMemberEntryKey(collection, member)]
			}
			if members := admitted[ref]; len(members) > 0 {
				cell := st.cell(item.level, members, storedCell(0, ref))
				entries = append(entries, shelfEntryRow{0, ref, cell, item.released, item.addedAt, item.rating})
				postings = shelfPostings(st.plan, ref, item, ref, item, cell, false, values[ref], matched)
			}
			for _, row := range scoped[ref] {
				cell := st.cell(row.item.level, row.members, storedCell(row.collection, row.member))
				entries = append(entries, shelfEntryRow{row.collection, row.member, cell, row.item.released, row.item.addedAt, row.item.rating})
				postings = append(postings, shelfPostings(st.plan, ref, item, row.member, row.item, cell, true, values[ref], matched)...)
			}
		}
		if len(entries) == 0 {
			if have != nil {
				cleared = append(cleared, core.ItemRef(ref))
			}
			continue
		}
		slices.SortFunc(entries, func(a, b shelfEntryRow) int {
			if a.collection != b.collection {
				return int(min(max(a.collection-b.collection, -1), 1))
			}
			return strings.Compare(a.member, b.member)
		})
		slices.SortFunc(postings, func(a, b shelfPostingRow) int {
			if c := strings.Compare(a.list, b.list); c != 0 {
				return c
			}
			if c := strings.Compare(a.value, b.value); c != 0 {
				return c
			}
			if a.cell != b.cell {
				return int(min(max(a.cell-b.cell, -1), 1))
			}
			return strings.Compare(a.member, b.member)
		})
		digest := shelfDigest(entries, postings)
		if have != nil && have.uniform && have.rows == len(entries) && have.digest == digest {
			continue
		}
		if have != nil {
			cleared = append(cleared, core.ItemRef(ref))
		}
		changed = append(changed, core.ItemRef(ref))
		for _, e := range entries {
			entryValues = append(entryValues, st.library, ref, e.collection, e.member, e.cell, digest, e.released, e.addedAt, e.rating)
		}
		for _, p := range postings {
			postingValues = append(postingValues, st.library, p.cell, ref, p.member, p.list, p.value, p.ord, p.released, p.n, p.r, p.t)
		}
	}
	stats.Rewritten = len(changed)
	if len(cleared) > 0 {
		clearedSet, clearedBind := memberRefSource(pg, cleared)
		for _, statement := range []string{
			"DELETE FROM plugin_shelf_entry WHERE library_id=? AND source_ref IN (" + clearedSet + ")",
			"DELETE FROM plugin_shelf_posting WHERE library_id=? AND source_ref IN (" + clearedSet + ")",
		} {
			n, err := w.exec(statement, st.library, clearedBind)
			if err != nil {
				return stats, err
			}
			stats.Deleted += n
		}
	}
	if len(st.newCells) > 0 {
		var cells []any
		for _, cell := range st.newCells {
			for _, m := range cell.members {
				cells = append(cells, st.library, m.policy, m.band, cell.id, cell.level)
			}
		}
		written := stats.Written
		if err := w.insert("plugin_shelf_cell", "library_id,policy_id,band,cell_id,level", 5, cells); err != nil {
			return stats, err
		}
		stats.Written = written // dictionary rows are per cell, not per item
		if _, err := w.exec("UPDATE plugin_shelf_library SET next_cell=? WHERE library_id=?", st.nextCell, st.library); err != nil {
			return stats, err
		}
		st.newCells = nil
	}
	if err := w.insert("plugin_shelf_entry", "library_id,source_ref,collection_id,item_ref,cell,digest,released,added_at,rating", 9, entryValues); err != nil {
		return stats, err
	}
	if err := w.insert("plugin_shelf_posting", "library_id,cell,source_ref,item_ref,list,value,ord,released,n,r,t", 11, postingValues); err != nil {
		return stats, err
	}
	return stats, nil
}

func closeRows(rows *sql.Rows) error {
	err := rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	return err
}

// shelfPostings lists the posting rows of one entry: one per value or bucket
// on each facet list, and one on each declared list its item matches.
//
// ref and item are the catalogue item: a filter reads its values, so they
// decide the lists and the buckets. member and shown are what the entry
// shows and the values it is ordered by: the item itself in its library, and
// the item or one of its parts in a collection view.
func shelfPostings(plan shelfPlan, ref string, item shelfItem, member string, shown shelfItem, cell int64, collection bool, values []shelfFieldValue, matched map[string]map[string]bool) []shelfPostingRow {
	var out []shelfPostingRow
	for _, list := range plan.Lists {
		if !slices.Contains(list.Levels, item.level) {
			continue
		}
		row := shelfPostingRow{list: list.Key, ord: list.Ord, member: member, cell: cell, released: shown.released}
		if collection {
			row.ord = shelfCollectionOrd(list.Ord)
		}
		if list.Source == "" {
			if list.Predicate != "" && !matched[list.Key][ref] {
				continue
			}
			switch list.Column {
			case "added_at":
				row.n = shown.addedAt
			case "year":
				row.n = shown.year
			case "idx":
				row.n = shown.idx
			case "rating":
				row.r = shown.rating
			case "sort_title":
				row.t = shown.sortTitle
			case "track_order":
				row.t = shown.trackOrder
			}
			out = append(out, row)
			continue
		}
		seen := make(map[string]bool)
		post := func(value string) {
			if !seen[value] {
				seen[value] = true
				row.value = value
				out = append(out, row)
			}
		}
		bucket := func(key int64, ok bool) {
			if ok {
				post(strconv.FormatInt(key, 10))
			}
		}
		switch list.Source {
		case "year":
			bucket(list.intBucket(item.year))
		case "rating":
			bucket(list.realBucket(item.rating))
		default:
			for _, v := range values {
				if v.field != list.Field {
					continue
				}
				switch list.Source {
				case "text":
					if v.text != "" {
						post(v.text)
					}
				case "int":
					if v.text == "" || v.whole != 0 {
						bucket(list.intBucket(v.whole))
					}
				case "real":
					if v.text == "" {
						bucket(list.realBucket(v.fraction))
					}
				}
			}
		}
	}
	return out
}

func shelfDigest(entries []shelfEntryRow, postings []shelfPostingRow) int64 {
	h := sha256.New()
	fmt.Fprintf(h, "%d\n", shelfRowFormat)
	for _, e := range entries {
		fmt.Fprintf(h, "e\x00%d\x00%s\x00%d\x00%d\x00%d\x00%x\n", e.collection, e.member, e.cell, e.released, e.addedAt, math.Float64bits(e.rating))
	}
	for _, p := range postings {
		fmt.Fprintf(h, "p\x00%s\x00%s\x00%s\x00%d\x00%d\x00%d\x00%d\x00%x\x00%s\n", p.member, p.list, p.value, p.ord, p.cell, p.released, p.n, math.Float64bits(p.r), p.t)
	}
	return int64(binary.BigEndian.Uint64(h.Sum(nil)[:8]))
}

// Writers touching more than one library take these locks in library ID
// order. Independent plugin libraries never serialize on a shared row.
func lockShelfLibrary(ctx context.Context, tx *sql.Tx, d store.Dialect, library core.LibraryID) error {
	return store.LockKey(ctx, d, tx, fmt.Sprintf("plugin-shelf-admission:%d", library))
}

func lockShelfLibraries(ctx context.Context, tx *sql.Tx, d store.Dialect, libraries []core.LibraryID) error {
	slices.Sort(libraries)
	for _, library := range slices.Compact(libraries) {
		if err := lockShelfLibrary(ctx, tx, d, library); err != nil {
			return err
		}
	}
	return nil
}

// takeShelfMarks removes up to limit of a library's marks and returns their
// items and the number of marks removed. Removing before reading the items
// means a mark committed later is never lost: its writer, or online work,
// still finds it.
func takeShelfMarks(ctx context.Context, tx *sql.Tx, library core.LibraryID, limit int) ([]string, int, error) {
	query := "DELETE FROM plugin_shelf_admission_dirty WHERE library_id=? RETURNING item_ref"
	args := []any{library}
	if limit > 0 {
		query = `DELETE FROM plugin_shelf_admission_dirty WHERE (library_id,item_ref,writer) IN (
			SELECT library_id,item_ref,writer FROM plugin_shelf_admission_dirty WHERE library_id=?
			ORDER BY item_ref,writer LIMIT ?) RETURNING item_ref`
		args = append(args, limit)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			rows.Close()
			return nil, 0, err
		}
		refs = append(refs, ref)
	}
	if err := closeRows(rows); err != nil {
		return nil, 0, err
	}
	taken := len(refs)
	slices.Sort(refs)
	return slices.Compact(refs), taken, nil
}

// dropShelfMarksOf removes the marks of items the caller is about to bring up
// to date.
func dropShelfMarksOf(ctx context.Context, tx *sql.Tx, d store.Dialect, library core.LibraryID, refs []string) error {
	itemRefs := make([]core.ItemRef, len(refs))
	for i, ref := range refs {
		itemRefs[i] = core.ItemRef(ref)
	}
	set, bind := memberRefSource(d == store.Postgres, itemRefs)
	_, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_admission_dirty WHERE library_id=? AND item_ref IN ("+set+")", library, bind)
	return err
}

// shelfMarkedLibraries lists the libraries that have marks. Each step seeks
// the next library in the mark index, so the cost follows the number of
// libraries and not the number of marks.
func shelfMarkedLibraries(ctx context.Context, q queryer) ([]core.LibraryID, error) {
	var marked []core.LibraryID
	for after := int64(-1 << 62); ; {
		var next sql.NullInt64
		if err := q.QueryRowContext(ctx, "SELECT MIN(library_id) FROM plugin_shelf_admission_dirty WHERE library_id>?", after).Scan(&next); err != nil {
			return nil, err
		}
		if !next.Valid {
			return marked, nil
		}
		after = next.Int64
		marked = append(marked, core.LibraryID(next.Int64))
	}
}

// maintainShelfMarks brings every marked library up to date before the
// caller commits, and takes the library locks the caller asks for.
//
// PostgreSQL keys a mark by its writing transaction as well, so two
// transactions that touch the same item reach the library lock without
// waiting on each other's mark. SQLite serializes writers itself.
//
// A library with more marks than one transaction should carry keeps them,
// and is returned so the caller can hand it to online work once it has
// committed. Readers use the exact predicate while a library has marks.
func maintainShelfMarks(ctx context.Context, tx *sql.Tx, d store.Dialect, lock ...core.LibraryID) ([]core.LibraryID, error) {
	dirty, err := shelfMarkedLibraries(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := lockShelfLibraries(ctx, tx, d, append(lock, dirty...)); err != nil {
		return nil, err
	}
	var deferred []core.LibraryID
	for _, library := range dirty {
		st, err := loadShelfState(ctx, tx, library)
		if err != nil {
			return nil, err
		}
		if st == nil {
			// Nothing is indexed for this library, so its marks mean nothing:
			// its first publication starts a pass over every item. A writer
			// drops its own marks here. A backlog somebody else left is not
			// this transaction's to carry; online work drops it in steps.
			_, taken, err := takeShelfMarks(ctx, tx, library, shelfDropMarks)
			if err != nil {
				return nil, err
			}
			if taken == shelfDropMarks {
				deferred = append(deferred, library)
			}
			continue
		}
		inline := shelfInlineChunks * st.chunk()
		var marks int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM plugin_shelf_admission_dirty
			WHERE library_id=? LIMIT ?) marks`, library, inline+1).Scan(&marks); err != nil {
			return nil, err
		}
		if marks > inline || st.foreign() {
			deferred = append(deferred, library)
			continue
		}
		refs, _, err := takeShelfMarks(ctx, tx, library, 0)
		if err != nil {
			return nil, err
		}
		for batch := range slices.Chunk(refs, st.chunk()) {
			if _, err := syncShelfItems(ctx, tx, d, st, batch); err != nil {
				return nil, fmt.Errorf("maintain shelf admission: %w", err)
			}
		}
	}
	return deferred, nil
}

// maintainShelfAdmissions is maintainShelfMarks for writers that cannot
// reach the database handle. Marks they leave are picked up by the next
// reader of the library, which submits the online drain.
func maintainShelfAdmissions(ctx context.Context, tx *sql.Tx, d store.Dialect, lock ...core.LibraryID) error {
	_, err := maintainShelfMarks(ctx, tx, d, lock...)
	return err
}

func markShelfAdmissionKeys(ctx context.Context, tx *sql.Tx, d store.Dialect, keys []core.RatingKey) error {
	var seqs []int64
	for _, key := range keys {
		if parent, _, part := key.PluginPart(); part {
			key = parent
		} else if parent, _, chapter := key.PluginChapter(); chapter {
			key = parent
		}
		if seq := key.PluginSeq(); seq > 0 {
			seqs = append(seqs, seq)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	set, bind := numberSet(d == store.Postgres, seqs)
	_, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref)
		SELECT library_id,item_ref FROM plugin_items WHERE seq IN (`+set+`)
		UNION SELECT i.library_id,i.item_ref FROM plugin_item_parts p JOIN plugin_items i ON i.item_ref=p.item_ref
			WHERE p.seq IN (`+set+`)
		ORDER BY library_id,item_ref ON CONFLICT DO NOTHING`, bind, bind)
	return err
}

func init() {
	store.RegisterPluginShelfWrite(markShelfAdmissionKeys, func(ctx context.Context, tx *sql.Tx, d store.Dialect, keys []core.RatingKey) error {
		if err := markShelfAdmissionKeys(ctx, tx, d, keys); err != nil {
			return err
		}
		return maintainShelfAdmissions(ctx, tx, d)
	})
}
