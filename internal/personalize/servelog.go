package personalize

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

// The serve log is the learned ranker's training data (ranker.go). Unlike
// the compacted impression tables (impressions.go), it keeps one record per
// served page with what the viewer plausibly saw (the first
// RankerOptions.LogRows rows × LogItems items), each item's hand-tuned
// score, exploration treatment and a feature snapshot captured at assembly
// time, so the model trains on exactly what assembly knew when it ranked.
//
//	personalize_serves       one served page: viewer, time, surface, context.
//	personalize_serve_items  one item on it: row, positions, baseline score,
//	                         exploration propensity, features and label
//	                         (-1 pending, 0 negative, 1 played, 2 superseded
//	                         by a later serve of the same title that got the
//	                         play).
//	personalize_ranker       the trained model (JSON) and its metadata.
//
// Size is bounded three ways: an identical page re-served within
// serveRepeatWindow only bumps last_at, each viewer logs at most
// RankerOptions.MaxServesPerDay pages a day, and retention removes pages
// older than RankerOptions.Retention (60 days) and the oldest pages beyond
// RankerOptions.MaxItems logged items.
func init() {
	store.Register("personalize", 3, `
CREATE TABLE personalize_serves (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL,
  first_at INTEGER NOT NULL,
  last_at INTEGER NOT NULL,
  surface TEXT NOT NULL,
  device TEXT NOT NULL DEFAULT '',
  daypart TEXT NOT NULL DEFAULT '',
  weekend INTEGER NOT NULL DEFAULT 0,
  repeats INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX personalize_serves_user ON personalize_serves(user_id, last_at);
CREATE INDEX personalize_serves_last ON personalize_serves(last_at);
CREATE TABLE personalize_serve_items (
  serve_id INTEGER NOT NULL,
  user_id INTEGER NOT NULL,
  item_key INTEGER NOT NULL,
  taste_key INTEGER NOT NULL,
  hub_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  row_pos INTEGER NOT NULL,
  item_pos INTEGER NOT NULL,
  baseline REAL NOT NULL DEFAULT 0,
  explore REAL NOT NULL DEFAULT 0,
  propensity REAL NOT NULL DEFAULT 0,
  fv INTEGER NOT NULL DEFAULT 0,
  features BLOB,
  label INTEGER NOT NULL DEFAULT -1,
  play_id INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (serve_id, row_pos, item_pos)
);
CREATE INDEX personalize_serve_items_user ON personalize_serve_items(user_id, taste_key);
CREATE INDEX personalize_serve_items_label ON personalize_serve_items(label);
CREATE TABLE personalize_ranker (
  id INTEGER PRIMARY KEY CHECK(id=1),
  trained_at INTEGER NOT NULL,
  model TEXT NOT NULL
);`)
}

// Serve labels.
const (
	labelPending    = -1
	labelNegative   = 0
	labelPlayed     = 1
	labelSuperseded = 2
)

// serveRepeatWindow: an identical page served again within this long is
// the same serve (clients poll /hubs every minute or so).
const serveRepeatWindow = 30 * time.Minute

// serveRec is one served page queued for the writer.
type serveRec struct {
	id      int64
	userID  int64
	at      time.Time
	surface string
	app     string
	hc      core.HubContext
	items   []serveItem
}

type serveItem struct {
	key         core.RatingKey
	hubID, kind string
	rowPos      int
	itemPos     int
	snap        itemSnap
}

// serveOp is a write: a new serve, or a repeat of one (touch).
type serveOp struct {
	rec   *serveRec
	touch int64
	at    time.Time
}

// serveWriter batches serve-log writes off the request path, like the
// impression recorder: enqueue never blocks, a full buffer drops.
type serveWriter struct {
	db       *sql.DB
	log      *slog.Logger
	ch       chan serveOp
	flushReq chan chan struct{}
	every    time.Duration
	stop     <-chan struct{} // closed when the engine shuts down
	dropped  atomic.Int64
	written  atomic.Int64
	// ids maps the engine-local serve handles (serveRec.id, which repeats
	// touch) onto the ids the database assigned. Nodes of a cluster share
	// one database, so serve ids are never chosen locally. Owned by run.
	ids *serveIDs
}

// maxServeIDs bounds the handle map. The least recently used handles are
// forgotten first; a repeat of a forgotten serve is simply not counted.
const maxServeIDs = 8192

// serveIDs maps local serve handles onto database serve ids.
type serveIDs struct {
	m map[int64]serveHandle
	// top is the newest handle seen: handles are allocated in increasing
	// order, so it is the clock used to judge recency.
	top int64
}

type serveHandle struct {
	db   int64 // database serve id
	used int64 // top when the handle was last created or touched
}

func newServeIDs() *serveIDs { return &serveIDs{m: map[int64]serveHandle{}} }

func newServeWriter(db *sql.DB, log *slog.Logger, buffer int, every time.Duration, stop <-chan struct{}) *serveWriter {
	return &serveWriter{db: db, log: log, ch: make(chan serveOp, buffer), flushReq: make(chan chan struct{}), every: every, stop: stop,
		ids: newServeIDs()}
}

func (w *serveWriter) enqueue(op serveOp) bool {
	select {
	case w.ch <- op:
		return true
	default:
		w.dropped.Add(1)
		return false
	}
}

// flush writes everything queued so far.
func (w *serveWriter) flush(ctx context.Context) {
	done := make(chan struct{})
	select {
	case w.flushReq <- done:
	case <-ctx.Done():
		return
	case <-w.stop:
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-w.stop:
	}
}

func (rs *rankerState) runServeWriter(ctx context.Context) {
	ctx = perftrace.WithOrigin(ctx, "personalize serve log")
	w := rs.writer
	t := time.NewTicker(w.every)
	defer t.Stop()
	var batch []serveOp
	write := func() {
		if len(batch) == 0 {
			return
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := rs.writeServeBatch(wctx, batch); err != nil {
			w.log.Warn("personalize: writing serve log failed", "err", err, "ops", len(batch))
		} else {
			w.written.Add(int64(len(batch)))
		}
		clear(batch)
		batch = batch[:0]
	}
	drain := func() {
		for {
			select {
			case op := <-w.ch:
				batch = append(batch, op)
			default:
				return
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			drain()
			write()
			return
		case op := <-w.ch:
			batch = append(batch, op)
			if len(batch) >= 64 {
				write()
			}
		case <-t.C:
			write()
		case done := <-w.flushReq:
			drain()
			write()
			close(done)
		}
	}
}

func (rs *rankerState) writeServeBatch(ctx context.Context, batch []serveOp) error {
	rs.exposureMu.Lock()
	defer rs.exposureMu.Unlock()
	err := writeServes(ctx, rs.writer.db, batch, rs.writer.ids)
	// The writer discards the batch on failure. In either case, its serves
	// are no longer pending, and this update must precede the next snapshot.
	rs.mu.Lock()
	for _, op := range batch {
		if op.rec != nil {
			delete(rs.pendingServes, op.rec.id)
		}
	}
	rs.mu.Unlock()
	return err
}

// writeServes writes a batch in one transaction. New serves get their id
// from the database (ids maps each local handle onto it, for later
// touches); ids is only updated once the batch commits. New serves are
// written before touches, so a repeat queued just ahead of its own serve
// (two requests racing in logServe) still finds it.
func writeServes(ctx context.Context, db *sql.DB, ops []serveOp, ids *serveIDs) error {
	if ids == nil {
		ids = newServeIDs()
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	serveStmt, err := tx.PrepareContext(ctx, `INSERT INTO personalize_serves
		(user_id, first_at, last_at, surface, device, daypart, weekend, app, session_id) VALUES (?,?,?,?,?,?,?,?,?) RETURNING id`)
	if err != nil {
		return err
	}
	defer serveStmt.Close()
	itemStmt, err := tx.PrepareContext(ctx, `INSERT INTO personalize_serve_items
		(serve_id, user_id, item_key, taste_key, hub_id, kind, row_pos, item_pos, baseline, explore, propensity, fv, features)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT (serve_id, row_pos, item_pos) DO NOTHING`)
	if err != nil {
		return err
	}
	defer itemStmt.Close()
	touchStmt, err := tx.PrepareContext(ctx, `UPDATE personalize_serves SET last_at = CASE WHEN ? > last_at THEN ? ELSE last_at END,
		repeats = repeats + 1 WHERE id = ?`)
	if err != nil {
		return err
	}
	defer touchStmt.Close()
	fresh := map[int64]int64{}
	for _, op := range ops {
		if op.rec == nil {
			continue
		}
		r := op.rec
		at := ms(r.at)
		var id int64
		if err := serveStmt.QueryRowContext(ctx, r.userID, at, at, r.surface, r.hc.Device, r.hc.Daypart, store.BoolInt(r.hc.Weekend), r.app, r.hc.SessionID).Scan(&id); err != nil {
			return err
		}
		fresh[r.id] = id
		for _, it := range r.items {
			if _, err := itemStmt.ExecContext(ctx, id, r.userID, int64(it.key), int64(tasteKey(it.key)), it.hubID, it.kind,
				it.rowPos, it.itemPos, float64(it.snap.baseline), float64(it.snap.explore), float64(it.snap.propensity),
				rawFeatureVersion, encodeFeatures(it.snap.raw[:])); err != nil {
				return err
			}
		}
	}
	var touched []int64
	for _, op := range ops {
		if op.rec != nil {
			continue
		}
		id, ok := fresh[op.touch]
		if !ok {
			var h serveHandle
			h, ok = ids.m[op.touch]
			id = h.db
		}
		if !ok {
			continue
		}
		if _, err := touchStmt.ExecContext(ctx, ms(op.at), ms(op.at), id); err != nil {
			return err
		}
		touched = append(touched, op.touch)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	ids.record(fresh, touched)
	return nil
}

// record remembers a committed batch's new handles and marks the touched
// ones as recently used, then evicts the least recently used half when
// the map is full. A long-lived serve (a screen left on Home, re-served
// every few minutes) keeps being touched and so is never evicted.
func (s *serveIDs) record(fresh map[int64]int64, touched []int64) {
	for h := range fresh {
		s.top = max(s.top, h)
	}
	for h, id := range fresh {
		s.m[h] = serveHandle{db: id, used: h}
	}
	for _, h := range touched {
		if e, ok := s.m[h]; ok {
			e.used = s.top
			s.m[h] = e
		}
	}
	if len(s.m) <= maxServeIDs {
		return
	}
	cut := s.top - maxServeIDs/2
	for h, e := range s.m {
		if e.used <= cut {
			delete(s.m, h)
		}
	}
	if len(s.m) > maxServeIDs {
		clear(s.m)
	}
}

// encodeFeatures packs a feature snapshot as little-endian float32s.
func encodeFeatures(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

// decodeSnapshot reads a stored snapshot of any known version into the
// current layout: version 1 lacks the crowd, consensus and buzz features,
// which read as zero.
func decodeSnapshot(fv int, b []byte, out *[numRaw]float32) bool {
	if raw, ok := bytes.CutPrefix(b, []byte("base64:")); ok {
		var err error
		b, err = base64.StdEncoding.DecodeString(string(raw))
		if err != nil {
			return false
		}
	}
	switch fv {
	case rawFeatureVersion:
		return decodeFeatures(b, out[:])
	case 1:
		*out = [numRaw]float32{}
		return decodeFeatures(b, out[:v1Features])
	}
	return false
}

func decodeFeatures(b []byte, out []float32) bool {
	if len(b) != 4*len(out) {
		return false
	}
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return true
}

// ---- recording (RecordImpressions hook) -----------------------------------------

// surfaceOf names the page a hubs request served: "home", "movies" or
// "shows".
func (e *Engine) surfaceOf(hc core.HubContext, hubs []core.Hub) string {
	if hc.SectionID <= 0 {
		return "home"
	}
	if t, ok := e.sectionMediaType(e.ctx, hc.SectionID); ok {
		return sectionName(t)
	}
	for _, h := range hubs {
		switch {
		case strings.HasPrefix(h.ID, "movie."):
			return "movies"
		case strings.HasPrefix(h.ID, "tv."):
			return "shows"
		}
	}
	return "home"
}

// rankerRecordServe logs a served page for the learned ranker: the first
// LogRows rows × LogItems items that have a feature snapshot from the
// assembly that built them. Called from RecordImpressions; never blocks.
func (e *Engine) rankerRecordServe(user *core.User, hc core.HubContext, hubs []core.Hub, at time.Time) {
	e.rankerRecordServeNeutral(user, hc, hubs, at, "plex", nil, 0)
}

func (e *Engine) rankerRecordServeNeutral(user *core.User, hc core.HubContext, hubs []core.Hub, at time.Time, app string, explicitKinds map[string]string, positionOffset int) {
	rs := e.rk
	if rs == nil || user == nil || len(hubs) == 0 {
		return
	}
	surface := e.surfaceOf(hc, hubs)
	pass := rs.snapshotPass(user.ID, surface, hc.Bucket())
	if pass == nil {
		return
	}
	rec := &serveRec{userID: user.ID, at: at, surface: surface, app: app, hc: hc}
	sig := fnv.New64a()
	var b [8]byte
	hashNumber := func(n uint64) {
		binary.LittleEndian.PutUint64(b[:], n)
		sig.Write(b[:])
	}
	hashString := func(s string) {
		hashNumber(uint64(len(s)))
		sig.Write([]byte(s))
	}
	hashString(hc.Bucket())
	hashString(app)
	hashString(hc.SessionID)
	hashNumber(pass.generation)
	hashNumber(rawFeatureVersion)
	for rowIndex, h := range hubs {
		rowPos := rowIndex + positionOffset
		if rowPos >= rs.opts.LogRows {
			break
		}
		kind := e.kindOfHub(h.ID)
		if k := explicitKinds[h.ID]; k != "" {
			kind = k
		}
		if kind == KindContinue || kind == KindUpNext {
			continue
		}
		for itemPos, t := range h.Items {
			if itemPos >= rs.opts.LogItems {
				break
			}
			sn, ok := pass.snaps[featKey{h.ID, t.Key}]
			if !ok {
				continue
			}
			rec.items = append(rec.items, serveItem{key: t.Key, hubID: h.ID, kind: kind, rowPos: rowPos, itemPos: itemPos, snap: *sn})
			hashString(h.ID)
			hashString(kind)
			hashNumber(uint64(rowPos))
			hashNumber(uint64(itemPos))
			hashNumber(uint64(t.Key))
		}
	}
	if len(rec.items) == 0 {
		return
	}
	rs.logServe(rec, sig.Sum64(), dayOf(at, e.loc))
}

// logServe dedupes repeats and enforces the daily cap, then queues.
func (rs *rankerState) logServe(rec *serveRec, sig uint64, day int) {
	sk := sigKey{rec.userID, rec.surface, sig}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if last, ok := rs.lastSig[sk]; ok && rec.at.Sub(last.at) < serveRepeatWindow && !rec.at.Before(last.at) {
		if rs.writer.enqueue(serveOp{touch: last.id, at: rec.at}) {
			last.at = rec.at
			rs.lastSig[sk] = last
		}
		return
	}
	dk := dailyKey{rec.userID, day}
	if rs.daily[dk] >= rs.opts.MaxServesPerDay {
		return
	}
	// Exposure describes the page delivered to the viewer, even when the
	// training queue is full. Update only the items on this page.
	recordExposure(rs.expo, rec)

	// Admission and charging share the lock with repeat detection. The
	// nonblocking send succeeds before a slot or repeat entry is committed.
	rec.id = rs.nextID.Add(1)
	if !rs.writer.enqueue(serveOp{rec: rec}) {
		return
	}
	rs.pendingServes[rec.id] = rec
	if len(rs.daily) > 4096 {
		for k := range rs.daily {
			if k.day != day {
				delete(rs.daily, k)
			}
		}
	}
	rs.daily[dk]++
	if len(rs.lastSig) >= 4096 {
		for k := range rs.lastSig {
			delete(rs.lastSig, k)
			break
		}
	}
	rs.lastSig[sk] = lastServe{id: rec.id, at: rec.at}
}

// ---- labels (trackProgress hook) -----------------------------------------------

// rankerLabelPlay carries the shared exposure match into the serve log.
func (e *Engine) rankerLabelPlay(ctx context.Context, p *playRecord) {
	rs := e.rk
	if rs == nil || p == nil || p.id == 0 || (p.app != "" && p.exposure.hub == "") {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	rs.writer.flush(fctx)
	cancel()
	from := p.started.Add(-attributionWindow)
	var err error
	if p.exposure.hub == "" {
		_, err = labelServe(ctx, rs.db, p.userID, tasteKey(p.key), from, p.started, p.hubID, p.id)
	} else {
		_, err = labelMatchedServe(ctx, rs.db, p.userID, tasteKey(p.key), from, p.started, p.hubID, p.id, p.exposure)
	}
	if err != nil {
		e.log.Debug("personalize: labelling serve failed", "err", err)
	}
}

func labelServe(ctx context.Context, db *sql.DB, userID int64, tk core.RatingKey, from, to time.Time, hubID string, playID int64) (bool, error) {
	return labelMatchedServe(ctx, db, userID, tk, from, to, hubID, playID, recommendationMatch{})
}

func labelMatchedServe(ctx context.Context, db *sql.DB, userID int64, tk core.RatingKey, from, to time.Time,
	hubID string, playID int64, match recommendationMatch) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(db), tx, fmt.Sprintf("ranker-label:%d:%d", userID, tk)); err != nil {
		return false, err
	}
	query := `SELECT i.serve_id, i.observation, i.row_pos, i.item_pos, i.hub_id, i.surface,
   i.first_at, i.last_at, i.item_key, i.session_id, i.label, i.play_id,
   COALESCE(NULLIF(i.play_started_at, 0), p.started_at, i.first_at)
  FROM personalize_rank_samples i
  LEFT JOIN personalize_plays p ON p.id = i.play_id
  WHERE i.user_id = ? AND i.taste_key = ? AND i.last_at >= ? AND i.first_at <= ? AND i.label IN (?,?,?)`
	args := []any{userID, int64(tk), ms(from), ms(to), labelPending, labelNegative, labelPlayed}
	if match.hub != "" {
		query += ` AND i.app = ?`
		args = append(args, match.app)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	type cand struct {
		serve, observation int64
		row, item          int
		hub, surface       string
		first, last, key   int64
		session            string
	}
	var cs []cand
	var latestPlay sql.NullInt64
	alreadyLabelled := false
	for rows.Next() {
		var c cand
		var label int
		var pid, started int64
		if err := rows.Scan(&c.serve, &c.observation, &c.row, &c.item, &c.hub, &c.surface, &c.first, &c.last, &c.key, &c.session, &label, &pid, &started); err != nil {
			rows.Close()
			return false, err
		}
		if label != labelPlayed {
			cs = append(cs, c)
			continue
		}
		alreadyLabelled = alreadyLabelled || pid == playID
		if !latestPlay.Valid || started > latestPlay.Int64 {
			latestPlay = sql.NullInt64{Int64: started, Valid: true}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if alreadyLabelled {
		return false, nil
	}
	// A distinct play can credit a fresh exposure after the previous play.
	// A previously credited play already accounts for earlier exposures.
	if latestPlay.Valid {
		cs = slices.DeleteFunc(cs, func(c cand) bool { return c.first <= latestPlay.Int64 })
	}
	if len(cs) == 0 {
		return false, nil
	}
	wantSurface := surfaceOfHub(hubID)
	rank := func(c cand) int {
		switch {
		case hubID != "" && c.hub == hubID:
			return 2
		case hubID != "" && c.surface == wantSurface:
			return 1
		}
		return 0
	}
	// A card can be observed again after its page was logged. Use the
	// corresponding earlier page, and never pick a layout first seen later.
	evidenceAt := ms(to)
	if match.hub != "" {
		evidenceAt = match.at
	}
	best := -1
	for i, a := range cs {
		if match.hub != "" && (a.hub != match.hub || a.key != match.item || a.session != match.session ||
			a.first > evidenceAt || a.row*1000+a.item != match.rank) {
			continue
		}
		if best == -1 {
			best = i
			continue
		}
		b := cs[best]
		ra, rb := rank(a), rank(b)
		switch {
		case ra != rb:
			if ra > rb {
				best = i
			}
		case min(a.last, evidenceAt) != min(b.last, evidenceAt):
			if min(a.last, evidenceAt) > min(b.last, evidenceAt) {
				best = i
			}
		case a.serve != b.serve:
			if a.serve > b.serve && a.serve > 0 || a.serve < b.serve && b.serve < 0 {
				best = i
			}
		case a.row*1000+a.item < b.row*1000+b.item:
			best = i
		}
	}
	if best == -1 {
		return false, nil
	}
	for i, c := range cs {
		label, pid, started := labelSuperseded, int64(0), int64(0)
		if i == best {
			label, pid, started = labelPlayed, playID, ms(to)
		}
		var result sql.Result
		if c.serve < 0 {
			result, err = tx.ExecContext(ctx, `INSERT INTO personalize_home_rank_labels
			  (user_id,window_id,observation,item_pos,label,play_id,play_started_at) VALUES (?,?,?,?,?,?,?)
			  ON CONFLICT(user_id,window_id,observation,item_pos) DO NOTHING`,
				userID, -c.serve, c.observation, c.item, label, pid, started)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE personalize_serve_items SET label = ?, play_id = ?, play_started_at = ?
			  WHERE serve_id = ? AND row_pos = ? AND item_pos = ? AND label IN (?, ?)`,
				label, pid, started, c.serve, c.row, c.item, labelPending, labelNegative)
		}
		if err != nil {
			return false, err
		}
		if i == best {
			n, err := result.RowsAffected()
			if err != nil || n == 0 {
				return false, err
			}
		}
	}
	return true, tx.Commit()
}

// finalizeNegatives labels pending serves whose attribution window closed
// without a play. It returns how many were labelled.
func finalizeNegatives(ctx context.Context, db *sql.DB, now time.Time) (int64, error) {
	var total int64
	cutoff := ms(now.Add(-attributionWindow))
	for {
		rows, err := db.QueryContext(ctx, `SELECT i.serve_id,i.row_pos,i.item_pos FROM personalize_serve_items i JOIN personalize_serves s ON s.id=i.serve_id WHERE i.label=? AND s.last_at<? LIMIT 128`, labelPending, cutoff)
		if err != nil {
			return total, err
		}
		var keys [][3]int64
		for rows.Next() {
			var k [3]int64
			if err := rows.Scan(&k[0], &k[1], &k[2]); err != nil {
				rows.Close()
				return total, err
			}
			keys = append(keys, k)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return total, err
		}
		if len(keys) == 0 {
			return total, nil
		}
		var clauses []string
		args := []any{labelNegative, labelPending, cutoff}
		for _, k := range keys {
			clauses = append(clauses, `(serve_id=? AND row_pos=? AND item_pos=?)`)
			args = append(args, k[0], k[1], k[2])
		}
		res, err := db.ExecContext(ctx, `UPDATE personalize_serve_items SET label=? WHERE label=? AND EXISTS (SELECT 1 FROM personalize_serves s WHERE s.id=personalize_serve_items.serve_id AND s.last_at<?) AND (`+strings.Join(clauses, " OR ")+`)`, args...)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
	}
}

// purgeServes applies serve-log retention: pages older than retention,
// then the oldest pages beyond maxItems logged items. Every delete runs in
// store.PruneBatched batches picked through an index (personalize_serves_last
// or a primary key), items before their pages so no item outlives its page.
func purgeServes(ctx context.Context, db *sql.DB, now time.Time, retention time.Duration, maxItems int) (int64, error) {
	var total int64
	run := func(steps []string, arg any) error {
		for _, q := range steps {
			n, err := store.PruneBatched(ctx, db, q, arg)
			total += n
			if err != nil {
				return err
			}
		}
		return nil
	}
	if err := run([]string{
		`DELETE FROM personalize_serve_items WHERE (serve_id,row_pos,item_pos) IN (SELECT serve_id,row_pos,item_pos FROM personalize_serve_items WHERE serve_id IN (SELECT id FROM personalize_serves WHERE last_at<?) LIMIT ?)`,
		`DELETE FROM personalize_serves WHERE id IN (SELECT id FROM personalize_serves WHERE last_at<? ORDER BY last_at LIMIT ?)`,
	}, ms(now.Add(-retention))); err != nil {
		return total, err
	}
	if maxItems <= 0 {
		return total, nil
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personalize_serve_items`).Scan(&n); err != nil {
		return total, err
	}
	if n <= maxItems {
		return total, nil
	}
	// The serve id below which dropping pages brings the log under the cap.
	var cutID sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT serve_id FROM personalize_serve_items ORDER BY serve_id DESC LIMIT 1 OFFSET ?`, maxItems).Scan(&cutID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return total, err
	}
	if !cutID.Valid {
		return total, nil
	}
	err = run([]string{
		`DELETE FROM personalize_serve_items WHERE (serve_id,row_pos,item_pos) IN (SELECT serve_id,row_pos,item_pos FROM personalize_serve_items WHERE serve_id<=? ORDER BY serve_id LIMIT ?)`,
		`DELETE FROM personalize_serves WHERE id IN (SELECT id FROM personalize_serves WHERE id<=? ORDER BY id LIMIT ?)`,
	}, cutID.Int64)
	return total, err
}

// ---- exposure statistics ---------------------------------------------------------

// expo is how often and how recently a viewer was served a title.
type expo struct {
	n    int
	last time.Time
}

type userExpo struct {
	mu     sync.RWMutex
	serves int
	items  map[core.RatingKey]expo
}

func (ux *userExpo) forTitle(key core.RatingKey) (int, expo) {
	ux.mu.RLock()
	defer ux.mu.RUnlock()
	return ux.serves, ux.items[key]
}

func recordExposure(ex map[int64]*userExpo, rec *serveRec) {
	ux := ex[rec.userID]
	if ux == nil {
		ux = &userExpo{items: map[core.RatingKey]expo{}}
		ex[rec.userID] = ux
	}
	ux.record(rec)
}

func (ux *userExpo) record(rec *serveRec) {
	ux.mu.Lock()
	defer ux.mu.Unlock()
	ux.serves++
	for _, it := range rec.items {
		x := ux.items[it.key]
		x.n++
		if rec.at.After(x.last) {
			x.last = rec.at
		}
		ux.items[it.key] = x
	}
}

// loadExposure reads per-viewer serve counts and per-title server-wide
// play rates from the serve log since `since`.
func loadExposure(ctx context.Context, db *sql.DB, since time.Time) (map[int64]*userExpo, map[core.RatingKey]float64, error) {
	out := map[int64]*userExpo{}
	giveWay, id, done, err := store.LongRead(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT user_id, COUNT(*) FROM (
		SELECT user_id,last_at FROM personalize_serves WHERE `+giveWay+`
		UNION ALL SELECT user_id,MAX(last_at) FROM personalize_home_rank_items WHERE `+giveWay+` GROUP BY user_id,serve_id
		) serves WHERE last_at >= ? GROUP BY user_id`, id, id, ms(since))
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var uid int64
		var n int
		if err := rows.Scan(&uid, &n); err != nil {
			rows.Close()
			return nil, nil, err
		}
		out[uid] = &userExpo{serves: n, items: map[core.RatingKey]expo{}}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = db.QueryContext(ctx, `SELECT i.user_id, i.item_key, COUNT(*), MAX(i.last_at)
		FROM personalize_rank_samples i
		WHERE `+giveWay+` AND i.last_at >= ? GROUP BY i.user_id, i.item_key`, id, ms(since))
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var uid, key, last int64
		var n int
		if err := rows.Scan(&uid, &key, &n, &last); err != nil {
			rows.Close()
			return nil, nil, err
		}
		ux := out[uid]
		if ux == nil {
			ux = &userExpo{items: map[core.RatingKey]expo{}}
			out[uid] = ux
		}
		ux.items[core.RatingKey(key)] = expo{n: n, last: fromMS(last)}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rates := map[core.RatingKey]float64{}
	rows, err = db.QueryContext(ctx, `SELECT i.taste_key, COUNT(*), SUM(CASE WHEN i.label = 1 THEN 1 ELSE 0 END)
		FROM personalize_rank_samples i
		WHERE `+giveWay+` AND i.last_at >= ? AND i.label IN (0, 1) GROUP BY i.taste_key`, id, ms(since))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var n, plays float64
		if err := rows.Scan(&key, &n, &plays); err != nil {
			return nil, nil, err
		}
		rates[core.RatingKey(key)] = smoothedRate(plays, n)
	}
	return out, rates, rows.Err()
}

// smoothedRate is a title's play rate per serve, shrunk toward a 1% prior
// so a single lucky serve does not look like a hit.
func smoothedRate(plays, serves float64) float64 {
	const prior, strength = 0.01, 50.0
	return (plays + prior*strength) / (serves + strength)
}
