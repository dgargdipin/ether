package resolver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

// A title's release set is what a positional (Plex) version list is built
// from (positional_menu.go). It is the union of every completed search for
// the title: each search adds the releases it found that the set does not
// hold yet, and nothing ever leaves it on its own. A release that stops
// appearing in a search (indexers cap their answers, newest first), fails a
// health check or is probed and found wrong keeps its place: playing it
// fails over to an equivalent copy, or says the version is unavailable.
//
// The set is written in the background when a search completes, never on a
// read, and read back after a restart or once the search cache expires, so a
// list does not shrink or go cold then. It holds at most maxReleaseSetMembers
// releases: once full, later releases are not added (Auto still presents
// them), so no listed row ever moves to make room. The owner's Forget clears
// it with the rest of the title's search state.
func init() {
	store.Register("resolver", 27, `CREATE TABLE resolver_release_set (
		rating_key INTEGER NOT NULL,
		member TEXT NOT NULL,
		batch INTEGER NOT NULL,
		seq INTEGER NOT NULL,
		release_json TEXT NOT NULL,
		PRIMARY KEY (rating_key, member)
	);`)
}

const (
	// maxReleaseSetMembers bounds one title's release set, its rows read
	// and the releases a list ranks.
	maxReleaseSetMembers = 500
	// maxReleaseSetTitles bounds the sets held in memory; a set with a
	// write still queued is never dropped.
	maxReleaseSetTitles = 1024
	// releaseSetIdle is how long an unused set stays in memory. After that a
	// Plex list card shows no versions once, until the set is read again, so
	// it covers the usual pause between visits to Home. A list or
	// menu that needs it later reads it from the database again. A set with
	// searched members stays as long as their search answer is valid: they
	// carry what the database does not store, such as a plugin's reference.
	releaseSetIdle = time.Hour

	heldReleaseBytes = 2 << 10 // one release with its strings, measured
	minHeldReleases  = 40_000
	maxHeldReleases  = 200_000
)

// heldReleaseLimit bounds the releases all held sets keep together, by the
// memory this process may use.
func heldReleaseLimit() int {
	return int(min(max(hoststat.OptionalMemoryLimit()/16/heldReleaseBytes, minHeldReleases), maxHeldReleases))
}

// releaseSetMember is one release of a title's set. rel is its descriptor
// as stored (what a restart reads back), which is what a list ranks; full
// is the release as this process's search found it, when it did, which a
// listed row offers (it may carry fields the stored form omits).
type releaseSetMember struct {
	key   string
	batch int
	rel   core.Release
	full  *core.Release
}

type releaseSet struct {
	members  []releaseSetMember
	index    map[string]int
	batches  int
	revision uint64
	// persisted counts the members (a prefix) the database holds; queued
	// marks a write job in the bookkeeping queue. A set with members still
	// to write is never dropped from memory, and each write job writes
	// every member not yet stored, so a write that fails or is displaced
	// is completed by the next one.
	persisted int
	queued    bool
	searched  int       // members that also hold the release as found
	used      time.Time // last read by a list, a menu or a search
}

// held is the releases the set keeps in memory.
func (set *releaseSet) held() int { return len(set.members) + set.searched }

// unwritten reports members the database does not hold yet.
func (set *releaseSet) unwritten() bool {
	return set.persisted < len(set.members) || set.queued
}

type releaseSetState struct {
	mu    sync.Mutex
	sets  map[core.RatingKey]*releaseSet
	epoch uint64 // invalidates request snapshots when published sets can change
	// loading names the sets a background read is filling (fillReleaseSets).
	loading map[core.RatingKey]bool
	filling bool
	reads   lifecycle.Activity
	sweep   *time.Timer // pending dropIdleReleaseSets, nil without held sets
}

var releaseSetRevisions atomic.Uint64

// releaseSetMemberKey names a release of the set. A release's ID is stable
// (its indexer and GUID); facts learned later (an info hash, a file list)
// do not make it another member.
func releaseSetMemberKey(r core.Release) string {
	return r.ID
}

// storedReleaseSetDescriptor is r as the set stores it: its descriptor only,
// without verdicts a later check wrote onto it.
func storedReleaseSetDescriptor(r core.Release) (core.Release, []byte, bool) {
	r.RuntimeRejection, r.RuntimeRejectionDuration = "", 0
	r.Score = 0
	data, err := json.Marshal(r)
	if err != nil {
		return core.Release{}, nil, false
	}
	var out core.Release
	if json.Unmarshal(data, &out) != nil {
		return core.Release{}, nil, false
	}
	return out, data, true
}

// releaseSetFor returns the title's set, reading it from the database when
// this process does not hold it. ok is false when the set is unknown: no
// search for the title has completed with results here or on another node.
func (s *Service) releaseSetFor(ctx context.Context, key core.RatingKey) ([]releaseSetMember, uint64, bool) {
	if s == nil || key == 0 {
		return nil, 0, false
	}
	s.relSets.mu.Lock()
	if set := s.relSets.sets[key]; set != nil {
		set.used = s.now()
		members, rev := slices.Clone(set.members), set.revision
		s.relSets.mu.Unlock()
		return members, rev, len(members) > 0
	}
	if page := s.currentReleaseSetPage(ctx); page != nil {
		if set := page.sets[key]; set != nil {
			delete(page.sets, key)
			s.keepReleaseSetLocked(key, set)
			members, rev := slices.Clone(set.members), set.revision
			s.relSets.mu.Unlock()
			return members, rev, len(members) > 0
		}
	}
	s.relSets.mu.Unlock()
	set := s.loadReleaseSet(ctx, key)
	if set == nil {
		return nil, 0, false
	}
	s.relSets.mu.Lock()
	defer s.relSets.mu.Unlock()
	if cur := s.relSets.sets[key]; cur != nil {
		// A search completed while this read loaded the rows.
		return slices.Clone(cur.members), cur.revision, len(cur.members) > 0
	}
	s.keepReleaseSetLocked(key, set)
	return slices.Clone(set.members), set.revision, len(set.members) > 0
}

func (s *Service) keepReleaseSetLocked(key core.RatingKey, set *releaseSet) {
	if s.relSets.sets == nil {
		s.relSets.sets = make(map[core.RatingKey]*releaseSet)
	}
	set.used = s.now()
	s.relSets.sets[key] = set
	s.boundReleaseSetsLocked(key)
	if s.relSets.sweep == nil {
		s.relSets.sweep = time.AfterFunc(releaseSetIdle/2, s.dropIdleReleaseSets)
	}
}

// boundReleaseSetsLocked drops the least recently used sets once the held
// ones pass a bound, down to three quarters of it, those with searched
// members last. keep and sets the database does not hold completely stay.
func (s *Service) boundReleaseSetsLocked(keep core.RatingKey) {
	held := 0
	for _, set := range s.relSets.sets {
		held += set.held()
	}
	limit := heldReleaseLimit()
	if held <= limit && len(s.relSets.sets) <= maxReleaseSetTitles {
		return
	}
	keys := make([]core.RatingKey, 0, len(s.relSets.sets))
	for key, set := range s.relSets.sets {
		if key != keep && !set.unwritten() {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b core.RatingKey) int {
		x, y := s.relSets.sets[a], s.relSets.sets[b]
		if (x.searched > 0) != (y.searched > 0) {
			if y.searched > 0 {
				return -1
			}
			return 1
		}
		return x.used.Compare(y.used)
	})
	for _, key := range keys {
		if held <= limit*3/4 && len(s.relSets.sets) <= maxReleaseSetTitles*3/4 {
			return
		}
		held -= s.relSets.sets[key].held()
		delete(s.relSets.sets, key)
	}
}

// dropIdleReleaseSets forgets the sets nothing used for their idle time and
// the pools ranked from them, and runs again while any set is left.
func (s *Service) dropIdleReleaseSets() {
	searchedIdle := max(releaseSetIdle, s.searchTTL())
	s.relSets.mu.Lock()
	defer s.relSets.mu.Unlock()
	now := s.now()
	for key, set := range s.relSets.sets {
		idle := releaseSetIdle
		if set.searched > 0 {
			idle = searchedIdle
		}
		if now.Sub(set.used) >= idle && !set.unwritten() {
			delete(s.relSets.sets, key)
		}
	}
	s.descriptorPools.dropIdle(now)
	s.relSets.sweep = nil
	if len(s.relSets.sets) > 0 && (s.bgCtx == nil || s.bgCtx.Err() == nil) {
		s.relSets.sweep = time.AfterFunc(releaseSetIdle/2, s.dropIdleReleaseSets)
	}
}

func newReleaseSet() *releaseSet {
	return &releaseSet{index: map[string]int{}, revision: releaseSetRevisions.Add(1)}
}

// addStored appends one stored row, in the stored order, up to the bound.
func (set *releaseSet) addStored(member string, batch int, data string) {
	if len(set.members) >= maxReleaseSetMembers {
		return
	}
	var rel core.Release
	if json.Unmarshal([]byte(data), &rel) != nil || rel.ID == "" {
		return
	}
	if _, dup := set.index[member]; dup {
		return
	}
	set.index[member] = len(set.members)
	set.members = append(set.members, releaseSetMember{key: member, batch: batch, rel: rel})
	set.batches = max(set.batches, batch)
}

const releaseSetRowsSQL = ` FROM resolver_release_set WHERE rating_key=? ORDER BY batch,seq,member LIMIT ?`

type releaseSetPageKey struct{}

type releaseSetPage struct {
	service *Service
	epoch   uint64
	sets    map[core.RatingKey]*releaseSet // owned by relSets.mu until consumed
}

// WithHubReleaseSetPage prepares the positional menus' release sets without
// reading vault copies, which only contribute to labelled menus.
func (s *Service) WithHubReleaseSetPage(ctx context.Context, keys []core.RatingKey) context.Context {
	if len(keys) < 2 {
		return ctx
	}
	return s.withReleaseSetPage(ctx, keys)
}

// withReleaseSetPage reads only the cold sets for cards known to need a
// positional menu. The request holds each result until releaseSetFor takes
// ownership. In particular, this does not make a set "published" on a card
// that only lists versions when they are already in the service cache.
func (s *Service) withReleaseSetPage(ctx context.Context, keys []core.RatingKey) context.Context {
	if s.db == nil || len(keys) == 0 || ctx.Err() != nil {
		return ctx
	}
	page := &releaseSetPage{service: s, sets: make(map[core.RatingKey]*releaseSet)}
	s.relSets.mu.Lock()
	page.epoch = s.relSets.epoch
	if prior := s.currentReleaseSetPage(ctx); prior != nil {
		for key, set := range prior.sets {
			page.sets[key] = set
		}
	}
	missing := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if _, seen := page.sets[key]; s.relSets.sets[key] == nil && !seen {
			page.sets[key] = newReleaseSet()
			missing = append(missing, key)
		}
	}
	s.relSets.mu.Unlock()
	for chunk := range store.Chunks(missing, 64) {
		if err := s.readReleaseSetPage(ctx, chunk, page.sets); err != nil {
			return ctx
		}
	}
	if len(missing) == 0 {
		return ctx
	}
	return context.WithValue(ctx, releaseSetPageKey{}, page)
}

func (s *Service) readReleaseSetPage(ctx context.Context, keys []core.RatingKey, sets map[core.RatingKey]*releaseSet) error {
	parts := make([]string, 0, len(keys))
	args := make([]any, 0, len(keys)*2)
	for i, key := range keys {
		parts = append(parts, "SELECT "+strconv.Itoa(i)+" AS input_index, r.* FROM (SELECT member,batch,seq,release_json"+releaseSetRowsSQL+") AS r")
		args = append(args, int64(key), maxReleaseSetMembers)
	}
	query := "SELECT input_index,member,batch,release_json FROM (" + strings.Join(parts, " UNION ALL ") +
		") AS sets ORDER BY input_index,batch,seq,member"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var i, batch int
		var member, data string
		if err := rows.Scan(&i, &member, &batch, &data); err != nil {
			return err
		}
		sets[keys[i]].addStored(member, batch, data)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range keys {
		set := sets[key]
		set.persisted = len(set.members)
	}
	return nil
}

// currentReleaseSetPage is called under relSets.mu.
func (s *Service) currentReleaseSetPage(ctx context.Context) *releaseSetPage {
	page, _ := ctx.Value(releaseSetPageKey{}).(*releaseSetPage)
	if page == nil || page.service != s || page.epoch != s.relSets.epoch || ctx.Err() != nil {
		return nil
	}
	return page
}

func (s *Service) releaseSetMembersForPage(ctx context.Context, key core.RatingKey) []releaseSetMember {
	s.relSets.mu.Lock()
	defer s.relSets.mu.Unlock()
	if set := s.relSets.sets[key]; set != nil {
		set.used = s.now()
		return slices.Clone(set.members)
	}
	if page := s.currentReleaseSetPage(ctx); page != nil {
		if set := page.sets[key]; set != nil {
			return slices.Clone(set.members)
		}
	}
	return nil
}

// loadReleaseSet reads a title's stored set. nil means the read failed.
func (s *Service) loadReleaseSet(ctx context.Context, key core.RatingKey) *releaseSet {
	set := newReleaseSet()
	if s.db == nil {
		return set
	}
	rows, err := s.db.QueryContext(ctx, "SELECT member,batch,release_json"+releaseSetRowsSQL, int64(key), maxReleaseSetMembers)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var member, data string
		var batch int
		if rows.Scan(&member, &batch, &data) != nil {
			return nil
		}
		set.addStored(member, batch, data)
	}
	if rows.Err() != nil {
		return nil
	}
	set.persisted = len(set.members)
	return set
}

// releaseSetFillBatch bounds the titles one background set read covers.
const releaseSetFillBatch = 100

// ReleaseSetPublished reports whether this process holds the title's
// release set (known, or known to be empty), without any I/O. A list card
// lists versions only from a held set. A set not held is read behind the
// caller, with the other titles waiting for theirs, so a later list has it.
func (s *Service) ReleaseSetPublished(t *core.Title) bool {
	if s == nil || t == nil || t.Key == 0 {
		return true
	}
	if kind := t.Key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
		// The resolver lists no indexer versions for other kinds.
		return true
	}
	if s.db == nil {
		return true
	}
	s.relSets.mu.Lock()
	if set := s.relSets.sets[t.Key]; set != nil {
		set.used = s.now()
		s.relSets.mu.Unlock()
		return true
	}
	if s.relSets.loading == nil {
		s.relSets.loading = make(map[core.RatingKey]bool)
	}
	if len(s.relSets.loading) < maxReleaseSetTitles {
		s.relSets.loading[t.Key] = true
	}
	start := !s.relSets.filling
	if start {
		s.relSets.filling = true
		s.relSets.reads.Add()
	}
	s.relSets.mu.Unlock()
	if start {
		s.bgMu.Lock()
		closed := s.bgClosed || s.bgCtx == nil
		if !closed {
			s.bgWG.Add(1)
		}
		s.bgMu.Unlock()
		if closed {
			s.relSets.mu.Lock()
			s.relSets.loading, s.relSets.filling = nil, false
			s.relSets.mu.Unlock()
			s.relSets.reads.Done()
		} else {
			go s.fillReleaseSets()
		}
	}
	return false
}

// ReleaseSetReadsIdle signals when the outstanding list-card reads finish.
// A caller rendering a list never waits for these reads.
func (s *Service) ReleaseSetReadsIdle() <-chan struct{} {
	return s.relSets.reads.Idle()
}

// fillReleaseSets reads the sets ReleaseSetPublished found missing, a
// batch of titles per statement, until none is waiting.
func (s *Service) fillReleaseSets() {
	defer s.bgWG.Done()
	defer s.relSets.reads.Done()
	for {
		s.relSets.mu.Lock()
		keys := make([]core.RatingKey, 0, min(len(s.relSets.loading), releaseSetFillBatch))
		for key := range s.relSets.loading {
			if len(keys) == releaseSetFillBatch {
				break
			}
			keys = append(keys, key)
		}
		if len(keys) == 0 || s.bgCtx.Err() != nil {
			s.relSets.loading = nil
			s.relSets.filling = false
			s.relSets.mu.Unlock()
			return
		}
		s.relSets.mu.Unlock()
		sets := s.loadReleaseSets(s.bgCtx, keys)
		s.relSets.mu.Lock()
		for _, key := range keys {
			delete(s.relSets.loading, key)
			// A search completed while the rows were read keeps its set.
			if set := sets[key]; set != nil && s.relSets.sets[key] == nil {
				s.keepReleaseSetLocked(key, set)
			}
		}
		s.relSets.mu.Unlock()
		if sets == nil {
			// The read failed: later lists ask again.
			s.relSets.mu.Lock()
			s.relSets.loading = nil
			s.relSets.filling = false
			s.relSets.mu.Unlock()
			return
		}
	}
}

// loadReleaseSets reads several titles' stored sets in one statement. Every
// key gets a set (empty when nothing is stored). nil means the read failed.
func (s *Service) loadReleaseSets(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]*releaseSet {
	out := make(map[core.RatingKey]*releaseSet, len(keys))
	args := make([]any, len(keys))
	for i, key := range keys {
		out[key] = newReleaseSet()
		args[i] = int64(key)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key,member,batch,release_json FROM resolver_release_set
		WHERE rating_key IN (`+store.Placeholders(len(keys))+`) ORDER BY rating_key,batch,seq,member`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var member, data string
		var batch int
		if rows.Scan(&key, &member, &batch, &data) != nil {
			return nil
		}
		if set := out[core.RatingKey(key)]; set != nil {
			set.addStored(member, batch, data)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	for _, set := range out {
		set.persisted = len(set.members)
	}
	return out
}

// unionReleaseSet adds a completed search's releases to the title's set.
// The set in memory changes at once; the rows are written in the
// background (the bookkeeping queue), never on the caller's statement path.
func (s *Service) unionReleaseSet(key core.RatingKey, results []core.Release) {
	s.queueReleaseSetWrite(s.addToReleaseSet(key, results, s.preloadReleaseSet(key, results)))
}

// preloadReleaseSet reads the title's stored set when this process does
// not hold it, so addToReleaseSet adds to what earlier searches stored
// without a database read. nil: nothing to load, or the read failed.
func (s *Service) preloadReleaseSet(key core.RatingKey, results []core.Release) *releaseSet {
	if s == nil || key == 0 || len(results) == 0 {
		return nil
	}
	s.relSets.mu.Lock()
	held := s.relSets.sets[key] != nil
	s.relSets.mu.Unlock()
	if held {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.loadReleaseSet(ctx, key)
}

// addToReleaseSet adds results to the title's set in memory, without any
// I/O (the caller may hold the search cache's lock, so the set changes
// before the completed search is visible). loaded is the stored set
// preloadReleaseSet read, used when this process does not hold it. The
// returned key, when non-zero, has members to write: queueReleaseSetWrite.
func (s *Service) addToReleaseSet(key core.RatingKey, results []core.Release, loaded *releaseSet) core.RatingKey {
	if s == nil || key == 0 || len(results) == 0 {
		return 0
	}
	s.relSets.mu.Lock()
	defer s.relSets.mu.Unlock()
	set := s.relSets.sets[key]
	if set == nil {
		if loaded == nil {
			// The stored rows could not be read: adding to an empty set
			// here would put these releases ahead of the stored ones.
			return 0
		}
		set = loaded
		s.keepReleaseSetLocked(key, set)
	}
	batch := set.batches + 1
	added := false
	for _, r := range results {
		if len(set.members) >= maxReleaseSetMembers {
			break
		}
		if r.ID == "" || isNativeLocalFile(r) {
			continue
		}
		member := releaseSetMemberKey(r)
		if _, ok := set.index[member]; ok {
			continue
		}
		stored, _, ok := storedReleaseSetDescriptor(r)
		if !ok {
			continue
		}
		full := r
		set.index[member] = len(set.members)
		set.members = append(set.members, releaseSetMember{key: member, batch: batch, rel: stored, full: &full})
		set.searched++
		added = true
	}
	if !added {
		if set.persisted < len(set.members) && !set.queued {
			// An earlier write did not finish: retry it.
			return key
		}
		return 0
	}
	set.batches = batch
	set.revision = releaseSetRevisions.Add(1)
	set.used = s.now()
	s.relSets.epoch++
	s.boundReleaseSetsLocked(key)
	return key
}

// queueReleaseSetWrite queues one write of every member of the title's set
// the database does not hold yet. At most one write per title is queued; it
// reads the members when it runs, so it also writes members added after it
// was queued. The job is never displaced from the queue.
func (s *Service) queueReleaseSetWrite(key core.RatingKey) {
	if key == 0 {
		return
	}
	s.relSets.mu.Lock()
	set := s.relSets.sets[key]
	if set == nil || set.queued || set.persisted >= len(set.members) {
		s.relSets.mu.Unlock()
		return
	}
	if s.db == nil {
		set.persisted = len(set.members)
		s.relSets.mu.Unlock()
		return
	}
	set.queued = true
	s.relSets.mu.Unlock()
	s.queueBookkeeping(bookkeepingJob{choice: true, keep: true, write: func(ctx context.Context) error {
		type row struct {
			member     string
			batch, seq int
			data       []byte
		}
		s.relSets.mu.Lock()
		if s.relSets.sets[key] != set {
			// The owner's Forget cleared the set while this was queued.
			s.relSets.mu.Unlock()
			return nil
		}
		set.queued = false
		from, to := set.persisted, len(set.members)
		rows := make([]row, 0, to-from)
		for i := from; i < to; i++ {
			m := set.members[i]
			_, data, ok := storedReleaseSetDescriptor(m.rel)
			if !ok {
				continue
			}
			rows = append(rows, row{member: m.key, batch: m.batch, seq: i, data: data})
		}
		s.relSets.mu.Unlock()
		err := s.writeReleaseSetRows(ctx, key, func(exec func(member string, batch, seq int, data []byte) error) error {
			for _, r := range rows {
				if err := exec(r.member, r.batch, r.seq, r.data); err != nil {
					return err
				}
			}
			return nil
		})
		s.relSets.mu.Lock()
		if err == nil && s.relSets.sets[key] == set && set.persisted >= from {
			set.persisted = max(set.persisted, to)
		}
		s.relSets.mu.Unlock()
		if err == nil {
			s.notify("relset:" + strconv.FormatInt(int64(key), 10))
		}
		return err
	}})
}

func (s *Service) writeReleaseSetRows(ctx context.Context, key core.RatingKey, each func(exec func(member string, batch, seq int, data []byte) error) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	err = each(func(member string, batch, seq int, data []byte) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json)
			VALUES (?,?,?,?,?) ON CONFLICT(rating_key,member) DO NOTHING`,
			int64(key), member, batch, seq, string(data))
		return err
	})
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// forgetReleaseSet clears a title's set (the owner's Forget).
func (s *Service) forgetReleaseSet(ctx context.Context, key core.RatingKey) error {
	s.relSets.mu.Lock()
	delete(s.relSets.sets, key)
	s.relSets.epoch++
	s.relSets.mu.Unlock()
	if s.db == nil {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_release_set WHERE rating_key=?`, int64(key)); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	s.relSets.mu.Lock()
	s.relSets.epoch++
	s.relSets.mu.Unlock()
	s.notify("relset:" + strconv.FormatInt(int64(key), 10))
	return nil
}

// dropReleaseSet forgets the in-memory copy of a set another node changed;
// the next read loads it again.
func (s *Service) dropReleaseSet(key core.RatingKey) {
	s.relSets.mu.Lock()
	defer s.relSets.mu.Unlock()
	s.relSets.epoch++
	if set := s.relSets.sets[key]; set != nil && !set.unwritten() {
		delete(s.relSets.sets, key)
	}
}
