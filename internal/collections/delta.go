package collections

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Delta refreshes.
//
// A collection built from the catalogue alone is kept up to date from what
// changed since its last evaluation, not by evaluating it again:
//
//   - the titles the catalogue's change journal (catalog.TitleChangesSince)
//     lists since the build's journal position, and
//   - the titles whose standing against a moving date can have changed
//     since the build's time: those released since (a title joins a
//     collection once released), and for each date window relative to now,
//     those whose date crossed one of its edges (catalog.DatedBetween).
//
// Only those titles are read and evaluated against the rules. A member
// among them leaves; one that matches is placed by its sort key between
// its new neighbours (member_positions.go). Everything else stays where it
// is, so a refresh reads and writes rows in proportion to what changed.
//
// A delta stores the same members in the same order a full evaluation
// would (TestCollectionDeltaParity). A spec whose membership depends on
// more than the catalogue (external lists, TMDB discover, providers, air
// dates, viewers, plugins, random order), a build capped at maxMembers, a
// journal that no longer covers the build, and a burst of more than
// deltaChangeLimit changes are refreshed by a full evaluation.
const (
	deltaConsumer    = "collections"
	deltaChangeLimit = 2000
)

// deltaSorts are the orders a member's sort key can hold.
var deltaSorts = map[string]bool{"": true, "popularity": true, "rating": true, "released": true, "title": true, "added": true}

// deltaCapable reports whether sp's membership is a function of the
// catalogue and the clock alone, so deltas can keep it.
func (s *Service) deltaCapable(ctx context.Context, sp core.CollectionSpec) bool {
	if len(sp.Sources) != 1 || sp.Sources[0].Kind != "catalog" || len(sp.Sources[0].Params) > 0 {
		return false
	}
	if !deltaSorts[sp.Sort] || (sp.ReleaseMode != "" && sp.ReleaseMode != "released") || sp.WatchOrder {
		return false
	}
	if sp.MediaType != MediaMovie && sp.MediaType != MediaShow && sp.MediaType != MediaMixed {
		return false
	}
	if sp.HasLibraryScope() || specHasNonCatalogScopes(sp) || s.specIncludesPluginContent(ctx, sp) {
		return false
	}
	rules, err := compileRules(sp.Rules)
	if err != nil {
		return false
	}
	excludes, err := compileRules(sp.Exclude)
	if err != nil {
		return false
	}
	for _, r := range append(rules, excludes...) {
		if !deltaRule(r, sp.LocalOnly) {
			return false
		}
	}
	return true
}

func deltaRule(r *rule, localOnly bool) bool {
	if r.personal() || r.field == "watchProvider" || r.airDateRule() {
		return false
	}
	// Away from LocalOnly, a detail rule is pushed down to TMDB discover,
	// whose answers are not in the catalogue's journal.
	if !localOnly && r.detailOnly() {
		return false
	}
	for _, c := range r.children {
		if !deltaRule(c, localOnly) {
			return false
		}
	}
	return true
}

// memberSortKey is e's place in a collection sorted by mode, as a string
// whose byte order is sortCands' order: the sort's value (descending when
// desc), then popularity, most popular first, then the key.
func memberSortKey(mode string, desc bool, e *entry) string {
	var b strings.Builder
	switch mode {
	case "rating":
		writeOrdered(&b, floatBits(e.rating), desc)
		writeOrdered(&b, intBits(int64(e.votes)), desc)
	case "released":
		writeOrdered(&b, intBits(e.released), desc)
	case "added":
		writeOrdered(&b, intBits(e.displayAdded), desc)
	case "title":
		for i := 0; i < len(e.sortTitle); i++ {
			c := e.sortTitle[i]
			if desc {
				b.WriteByte('e')
				writeHex(&b, uint64(255-c), 2)
			} else {
				b.WriteByte('1')
				writeHex(&b, uint64(c), 2)
			}
		}
		// The end of a title sorts before any further character.
		if desc {
			b.WriteByte('f')
		} else {
			b.WriteByte('0')
		}
	default:
		writeOrdered(&b, floatBits(e.pop), desc)
	}
	writeOrdered(&b, floatBits(e.pop), true)
	writeOrdered(&b, uint64(e.key)^(1<<63), false)
	return b.String()
}

// floatBits maps a float to a uint64 in the same order.
func floatBits(f float64) uint64 {
	if f == 0 {
		f = 0 // -0 sorts with 0
	}
	u := math.Float64bits(f)
	if u&(1<<63) != 0 {
		return ^u
	}
	return u | 1<<63
}

func intBits(v int64) uint64 { return uint64(v) ^ 1<<63 }

func writeOrdered(b *strings.Builder, u uint64, desc bool) {
	if desc {
		u = ^u
	}
	writeHex(b, u, 16)
}

func writeHex(b *strings.Builder, u uint64, digits int) {
	const hexDigits = "0123456789abcdef"
	for i := digits - 1; i >= 0; i-- {
		b.WriteByte(hexDigits[(u>>(4*uint(i)))&0xf])
	}
}

// deltaState is what a delta needs of a stored build.
type deltaState struct {
	changeEpoch int64
	changePos   int64
	memberCount int
	builtAt     time.Time
	hash        string
	warnings    string
}

func (s *Service) readDeltaState(ctx context.Context, id int64, raw string) (*deltaState, error) {
	var st deltaState
	var built int64
	err := s.db.QueryRowContext(ctx, `SELECT change_epoch,change_pos,member_count,last_built_at,build_hash,warnings_json FROM collections_specs WHERE id=? AND spec_json=? AND change_spec=?`, id, raw, specDigest(raw)).
		Scan(&st.changeEpoch, &st.changePos, &st.memberCount, &built, &st.hash, &st.warnings)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	st.builtAt = unixStamp(built)
	return &st, err
}

// specDigest names a stored spec document.
func specDigest(raw string) string {
	sum := sha1.Sum([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

// errNoDelta means a refresh needs a full evaluation.
var errNoDelta = errors.New("collections: refresh needs a full evaluation")

// deltaResult is a stored delta.
type deltaResult struct {
	added, removed int
	count          int
	itemCount      int
	baseHash       string
	hash           string
	at             time.Time
	changedAt      time.Time
	// ops are the member changes in order, to apply to a cached member set.
	removedKeys map[core.RatingKey]bool
	placed      []placedMember
}

type placedMember struct {
	key   core.RatingKey
	after core.RatingKey // the member it follows; 0 at the front
}

// refreshDelta keeps row's stored build up to date from the catalogue's
// changes since. It returns errNoDelta when the build needs a full
// evaluation instead.
func (s *Service) refreshDelta(ctx context.Context, row *specRow) (*deltaResult, error) {
	if row.lastBuilt.IsZero() || row.partialBuild {
		return nil, fmt.Errorf("%w: not built", errNoDelta)
	}
	if !s.deltaCapable(ctx, row.spec) {
		return nil, fmt.Errorf("%w: the spec reads more than the catalogue", errNoDelta)
	}
	st, err := s.readDeltaState(ctx, row.id, row.rawSpec)
	if err != nil {
		return nil, err
	}
	if st == nil || st.changePos <= 0 || st.memberCount < 0 || st.memberCount >= maxMembers {
		return nil, fmt.Errorf("%w: the build has no journal position", errNoDelta)
	}
	covered, err := s.mirror.TitleChangesCovered(ctx, deltaConsumer, st.changeEpoch, st.changePos)
	if err != nil {
		return nil, err
	}
	if !covered {
		return nil, fmt.Errorf("%w: the journal no longer covers the build", errNoDelta)
	}
	now := s.now().UTC().Truncate(time.Second)
	if now.Before(st.builtAt) {
		return nil, fmt.Errorf("%w: the evaluation clock moved backwards", errNoDelta)
	}
	changed, next, overflow, err := s.mirror.TitleChangesSince(ctx, st.changePos, deltaChangeLimit)
	if err != nil {
		return nil, err
	}
	if overflow {
		return nil, fmt.Errorf("%w: more than %d changes", errNoDelta, deltaChangeLimit)
	}
	keys := map[core.RatingKey]bool{}
	for _, k := range changed {
		keys[k] = true
	}
	dated, err := s.datedSince(ctx, row.spec, st.builtAt, now)
	if err != nil {
		return nil, err
	}
	for _, k := range dated {
		keys[k] = true
	}
	if len(keys) > deltaChangeLimit {
		return nil, fmt.Errorf("%w: more than %d changes", errNoDelta, deltaChangeLimit)
	}
	only := make([]core.RatingKey, 0, len(keys))
	for k := range keys {
		only = append(only, k)
	}
	slices.Sort(only)
	var matched *buildResult
	if len(only) > 0 {
		matched, err = s.evaluate(ctx, row.spec, evalOptions{seed: row.spec.Name, persist: true, only: only, now: now})
		if err != nil {
			return nil, err
		}
		if matched.incomplete || matched.rulesIncomplete {
			return nil, fmt.Errorf("%w: a rule lookup failed", errNoDelta)
		}
	} else {
		matched = &buildResult{}
	}
	out, err := s.storeDelta(ctx, row, st, only, matched, next, now)
	if err != nil {
		return nil, err
	}
	// After the write transaction has ended: these use connections of
	// their own.
	s.forgetRowMemo(ctx)
	s.advanceDeltaConsumer(ctx, st.changeEpoch)
	return out, nil
}

// datedSince lists the titles whose standing against a moving date can
// have changed between from and to.
func (s *Service) datedSince(ctx context.Context, sp core.CollectionSpec, from, to time.Time) ([]core.RatingKey, error) {
	if !to.After(from) {
		return nil, nil
	}
	type span struct {
		field  catalog.DatedField
		lo, hi int64
	}
	// A title released since joins.
	spans := []span{{catalog.DatedReleased, from.Unix(), to.Unix()}}
	if sp.Sort == "added" {
		// A show's date added moves when an episode airs.
		spans = append(spans, span{catalog.DatedDisplayAdded, from.Unix(), to.Unix()})
	}
	rules, _ := compileRules(sp.Rules)
	excludes, _ := compileRules(sp.Exclude)
	var walk func([]*rule)
	walk = func(rs []*rule) {
		for _, r := range rs {
			walk(r.children)
			if r.class != classDate || r.airDateRule() {
				continue
			}
			field := catalog.DatedReleased
			switch r.field {
			case "displayAddedAt":
				field = catalog.DatedDisplayAdded
			case "addedAt", "etherAdded":
				field = catalog.DatedCatalogAdded
			}
			edge := func(at func(time.Time) time.Time) {
				a, b := at(from).Unix(), at(to).Unix()
				if a != b {
					spans = append(spans, span{field, min(a, b), max(a, b)})
				}
			}
			if r.op == "within" {
				edge(func(t time.Time) time.Time { return t.Add(-r.within) })
				edge(func(t time.Time) time.Time { return t })
				continue
			}
			if r.from.set {
				edge(r.from.at)
			}
			if r.to.set {
				edge(r.to.at)
			}
		}
	}
	walk(rules)
	walk(excludes)
	var out []core.RatingKey
	for _, sp := range spans {
		keys, overflow, err := s.mirror.DatedBetween(ctx, sp.field, sp.lo, sp.hi, deltaChangeLimit)
		if err != nil {
			return nil, err
		}
		if overflow {
			return nil, fmt.Errorf("%w: more than %d titles crossed a date", errNoDelta, deltaChangeLimit)
		}
		out = append(out, keys...)
	}
	return out, nil
}

// storeDelta writes a delta: the evaluated titles leave, and those that
// match are placed by sort key.
func (s *Service) storeDelta(ctx context.Context, row *specRow, st *deltaState, only []core.RatingKey, matched *buildResult, next int64, now time.Time) (*deltaResult, error) {
	tx, finish, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return nil, err
	}
	defer finish()
	// Serialize publishers across nodes before touching member rows. A
	// second build within the same second may still change the hash.
	query := `SELECT id FROM collections_specs WHERE id=? AND spec_json=? AND last_built_at=? AND change_epoch=? AND change_pos=? AND build_hash=?`
	if store.DialectOf(s.db) == store.Postgres {
		query += " FOR UPDATE"
	}
	var id int64
	if err := tx.QueryRowContext(ctx, query, row.id, row.rawSpec, st.builtAt.Unix(), st.changeEpoch, st.changePos, st.hash).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errBuildSuperseded
		}
		return nil, err
	}
	res := &deltaResult{removedKeys: map[core.RatingKey]bool{}, at: now, baseHash: st.hash}
	matchSet := make(map[core.RatingKey]bool, len(matched.keys))
	for _, k := range matched.keys {
		matchSet[k] = true
	}
	// The evaluated titles that are members: one whose sort key still
	// holds stays where it is; every other one leaves, and is placed again
	// below if it still matches.
	stored := make(map[core.RatingKey]string, len(only))
	for start := 0; start < len(only); start += memberWriteChunk {
		part := only[start:min(start+memberWriteChunk, len(only))]
		args := []any{row.id}
		for _, k := range part {
			args = append(args, int64(k))
		}
		rows, err := tx.QueryContext(ctx, `SELECT key,sort_key FROM collections_members WHERE spec_id=? AND key IN (`+store.Placeholders(len(part))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k int64
			var sortKey string
			if err := rows.Scan(&k, &sortKey); err != nil {
				rows.Close()
				return nil, err
			}
			stored[core.RatingKey(k)] = sortKey
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	var place, leave []core.RatingKey
	for _, k := range matched.keys {
		if sortKey, ok := stored[k]; !ok || sortKey != matched.sortKeys[k] {
			place = append(place, k)
		}
	}
	for _, k := range only {
		if sortKey, ok := stored[k]; ok && (!matchSet[k] || sortKey != matched.sortKeys[k]) {
			leave = append(leave, k)
			res.removedKeys[k] = true
			if !matchSet[k] {
				res.removed++
			}
		} else if !ok && matchSet[k] {
			res.added++
		}
	}
	for start := 0; start < len(leave); start += memberWriteChunk {
		part := leave[start:min(start+memberWriteChunk, len(leave))]
		args := []any{row.id}
		for _, k := range part {
			args = append(args, int64(k))
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id=? AND key IN (`+store.Placeholders(len(part))+`)`, args...); err != nil {
			return nil, err
		}
	}
	res.count = st.memberCount + res.added - res.removed
	if res.count >= maxMembers {
		return nil, fmt.Errorf("%w: the collection reached %d members", errNoDelta, maxMembers)
	}
	// Place the rest, in order, each run between the same neighbours.
	for i := 0; i < len(place); {
		k := place[i]
		key := matched.sortKeys[k]
		before, err := memberNeighbour(ctx, tx, row.id, key, true)
		if err != nil {
			return nil, err
		}
		after, err := memberNeighbour(ctx, tx, row.id, key, false)
		if err != nil {
			return nil, err
		}
		j := i + 1
		for j < len(place) && (after == nil || matched.sortKeys[place[j]] < after.sortKey) {
			j++
		}
		run := place[i:j]
		if err := s.placeMembers(ctx, tx, row.id, before, after, run, matched.sortKeys); err != nil {
			return nil, err
		}
		prev := core.RatingKey(0)
		if before != nil {
			prev = before.key
		}
		for _, k := range run {
			res.placed = append(res.placed, placedMember{key: k, after: prev})
			prev = k
		}
		i = j
	}
	// A delta that moved nothing keeps the build's name, so cached member
	// sets stay current.
	changed := len(leave) > 0 || len(place) > 0
	res.hash = st.hash
	if changed {
		res.hash = deltaHash(st.hash, only, matched.keys)
	}
	limit := row.spec.Limit
	itemCount := res.count
	if limit > 0 && itemCount > limit {
		itemCount = limit
	}
	res.itemCount = itemCount
	warnings := deltaWarnings(st.warnings, res.count)
	var changedAt int64
	if err := tx.QueryRowContext(ctx, `UPDATE collections_specs SET changed_at=CASE WHEN ?=1 THEN ? ELSE changed_at END,
		last_built_at=?, item_count=?, warnings_json=?, build_hash=?, change_pos=?, member_count=? WHERE id=? RETURNING changed_at`,
		store.BoolInt(changed), now.Unix(), now.Unix(), itemCount, warnings, res.hash, next, res.count, row.id).Scan(&changedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	res.changedAt = unixStamp(changedAt)
	return res, nil
}

// memberNeighbour reads the stored member just before (or after) sortKey.
func memberNeighbour(ctx context.Context, tx *sql.Tx, id int64, sortKey string, before bool) (*memberRow, error) {
	q := `SELECT pos,key,shared,sort_key FROM collections_members WHERE spec_id=? AND sort_key<>'' AND sort_key>? ORDER BY sort_key LIMIT 1`
	if before {
		q = `SELECT pos,key,shared,sort_key FROM collections_members WHERE spec_id=? AND sort_key<>'' AND sort_key<? ORDER BY sort_key DESC LIMIT 1`
	}
	var r memberRow
	var key int64
	var shared int
	err := tx.QueryRowContext(ctx, q, id, sortKey).Scan(&r.pos, &key, &shared, &r.sortKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.key, r.shared = core.RatingKey(key), shared != 0
	return &r, nil
}

// placeMembers stores run between before and after (either may be nil, at
// an end). Without room between them, the members around them are spread
// out over a window that widens until it has room.
func (s *Service) placeMembers(ctx context.Context, tx *sql.Tx, id int64, before, after *memberRow, run []core.RatingKey, sortKeys map[core.RatingKey]string) error {
	for width := 0; ; width = max(8, width*2) {
		var left, right []memberRow
		lo, hi := int64(-1), memberPosMax
		var err error
		if before != nil {
			left, lo, err = memberWindow(ctx, tx, id, before.pos, width, true)
			if err != nil {
				return err
			}
		}
		if after != nil {
			right, hi, err = memberWindow(ctx, tx, id, after.pos, width, false)
			if err != nil {
				return err
			}
		}
		rows := append(append(slices.Clone(left), make([]memberRow, len(run))...), right...)
		pos := make([]int64, len(rows))
		fixed := make([]bool, len(rows))
		for i, r := range left {
			pos[i], fixed[i] = r.pos, true
		}
		for i, k := range run {
			rows[len(left)+i] = memberRow{key: k, shared: true, sortKey: sortKeys[k]}
		}
		for i, r := range right {
			j := len(left) + len(run) + i
			pos[j], fixed[j] = r.pos, true
		}
		var moved []int
		if !placeRuns(pos, fixed, lo, hi, func(i int) { moved = append(moved, i) }) {
			if width >= maxMembers {
				return fmt.Errorf("collections: no room for %d members in collection %d", len(run), id)
			}
			continue
		}
		plan := &memberPlan{}
		for _, i := range moved {
			plan.deletes = append(plan.deletes, rows[i].pos)
		}
		for i := range rows {
			if fixed[i] {
				continue
			}
			r := rows[i]
			r.pos = pos[i]
			plan.upserts = append(plan.upserts, r)
		}
		return s.applyMemberPlan(ctx, tx, id, plan)
	}
}

// memberWindow reads up to width members from pos outwards (pos included),
// nearest last on the left and first on the right, and the position just
// past them, which bounds a placement (-1 or memberPosMax at an end).
func memberWindow(ctx context.Context, tx *sql.Tx, id int64, pos int64, width int, left bool) ([]memberRow, int64, error) {
	q := `SELECT pos,key,shared,sort_key FROM collections_members WHERE spec_id=? AND pos>=? ORDER BY pos LIMIT ?`
	bound := memberPosMax
	if left {
		q = `SELECT pos,key,shared,sort_key FROM collections_members WHERE spec_id=? AND pos<=? ORDER BY pos DESC LIMIT ?`
		bound = -1
	}
	rows, err := tx.QueryContext(ctx, q, id, pos, width+2)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []memberRow
	for rows.Next() {
		var r memberRow
		var key int64
		var shared int
		if err := rows.Scan(&r.pos, &key, &shared, &r.sortKey); err != nil {
			return nil, 0, err
		}
		r.key, r.shared = core.RatingKey(key), shared != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) > width+1 {
		bound = out[width+1].pos
		out = out[:width+1]
	}
	if left {
		slices.Reverse(out)
	}
	return out, bound, nil
}

// deltaHash names a delta's membership after the build's: the same
// changes on the same build name the same membership.
func deltaHash(prev string, evaluated, matched []core.RatingKey) string {
	h := sha1.New()
	h.Write([]byte(prev))
	h.Write([]byte{'|'})
	for _, k := range evaluated {
		h.Write([]byte(strconv.FormatInt(int64(k), 10)))
		h.Write([]byte{','})
	}
	h.Write([]byte{'|'})
	for _, k := range matched {
		h.Write([]byte(strconv.FormatInt(int64(k), 10)))
		h.Write([]byte{','})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

const noMatchesWarning = "no titles match; loosen the rules or add a source"

// deltaWarnings keeps the build's warnings, with the one about an empty
// result following the new count.
func deltaWarnings(stored string, count int) string {
	var ws []string
	_ = jsonUnmarshalStrings(stored, &ws)
	ws = slices.DeleteFunc(ws, func(w string) bool { return w == noMatchesWarning })
	if count == 0 && len(ws) == 0 {
		ws = append(ws, noMatchesWarning)
	}
	return jsonStrings(ws)
}

// advanceDeltaConsumer moves the collections' journal position to the
// lowest one a delta-kept build still needs, which prunes the changes every
// build has applied.
func (s *Service) advanceDeltaConsumer(ctx context.Context, epoch int64) {
	var pos sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(change_pos) FROM collections_specs WHERE change_epoch=? AND change_pos>0`, epoch).Scan(&pos); err != nil || !pos.Valid {
		return
	}
	if err := s.mirror.AdvanceTitleChanges(ctx, deltaConsumer, pos.Int64); err != nil {
		s.log.Debug("collections: advance the change journal", "err", err)
	}
}

// deltaPosition registers the collections with the change journal and
// reads its epoch and position, for a build deltas will keep. The position
// is read after the registration is seen, so every later change is noted.
func (s *Service) deltaPosition(ctx context.Context) (epoch, pos int64, err error) {
	if epoch, err = s.mirror.RegisterTitleChanges(ctx, deltaConsumer); err != nil {
		return 0, 0, err
	}
	pos, err = s.mirror.TitleChangePosition(ctx)
	return epoch, pos, err
}

// onlySnapshot reads a delta's titles.
func (s *Service) onlySnapshot(ctx context.Context, keys []core.RatingKey, now time.Time) (*snapshot, error) {
	var catKeys []core.RatingKey
	for _, k := range keys {
		if !k.IsPluginKey() && (k.Kind() == core.KindMovie || k.Kind() == core.KindShow) {
			catKeys = append(catKeys, k)
		}
	}
	items, err := s.namedCatalogue(ctx, catKeys, now, true)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b catalogItem) int {
		if a.title.Popularity != b.title.Popularity {
			if a.title.Popularity > b.title.Popularity {
				return -1
			}
			return 1
		}
		return compareKeys(a.title.Key, b.title.Key)
	})
	snap := &snapshot{entries: make(map[core.RatingKey]*entry, len(items)), order: make([]*entry, 0, len(items)), builtAt: now}
	in := newInterner()
	for _, item := range items {
		e := entryFromTitle(item.title, in, now)
		e.detail = e.detail || item.detailed
		snap.entries[e.key] = e
		snap.order = append(snap.order, e)
	}
	return snap, nil
}

func jsonUnmarshalStrings(s string, out *[]string) error { return json.Unmarshal([]byte(s), out) }

func jsonStrings(ws []string) string {
	if ws == nil {
		return "[]"
	}
	b, _ := json.Marshal(ws)
	return string(b)
}

// deltaMembers is the member set after a delta: the cached one with the
// delta applied, or the stored one when none is cached.
func (s *Service) deltaMembers(ctx context.Context, row *specRow, d *deltaResult) (*memberSet, error) {
	s.mu.Lock()
	cached := s.members[row.id]
	s.mu.Unlock()
	var keys []core.RatingKey
	deferredKeys := false
	if cached != nil && cached.hash == d.baseHash && cached.itemRefs == nil {
		if len(d.placed) == 0 && len(d.removedKeys) == 0 {
			keys = cached.keys
		} else {
			keys = make([]core.RatingKey, 0, len(cached.keys)+len(d.placed))
			for _, k := range cached.keys {
				if !d.removedKeys[k] {
					keys = append(keys, k)
				}
			}
			for _, p := range d.placed {
				at := 0
				if p.after != 0 {
					at = slices.Index(keys, p.after) + 1
				}
				keys = slices.Insert(keys, at, p.key)
			}
		}
	} else if ctx.Value(scanBuildKey{}) != nil {
		// The scheduler only needs the build metadata. After a restart
		// a delta must not read its entire persisted member list.
		deferredKeys = true
	} else {
		loaded, _, err := s.loadMembers(ctx, row.id)
		if err != nil {
			return nil, err
		}
		keys = loaded
	}
	ms := s.newMemberSet(row.spec, keys, nil, d.at, d.changedAt, d.hash)
	ms.deferredKeys = deferredKeys
	if d.hash != d.baseHash {
		s.notifyBuilt()
	}
	if fn := s.onRebuilt.Load(); fn != nil && *fn != nil && d.added+d.removed > 0 {
		(*fn)(RebuildEvent{CollectionID: row.publicID(), CollectionName: row.spec.Name, SourceKind: "catalog",
			ItemCount: d.itemCount, Added: d.added, Removed: d.removed})
	}
	return ms, nil
}
