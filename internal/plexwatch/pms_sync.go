package plexwatch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// Per-pass bounds. One pass of one mapping reads at most
// pmsHistoryPages×pmsHistoryPage views plus boundary checks, scans at most pmsOutRows
// changed Ether rows and makes at most pmsOutWrites writes.
const (
	pmsHistoryPage  = 100
	pmsHistoryPages = 5
	pmsOutRows      = 200
	pmsOutWrites    = 50
	pmsDuePerTick   = 8
	// pmsCatchUp paces consecutive passes while a full-history backfill still
	// has pages left, independent of the mapping's steady-state interval.
	pmsCatchUp = time.Minute
	// pmsEchoBefore/After bound how far a PMS history row may sit from
	// Ether's own scrobble of that title and still be its echo. PMS stamps
	// the view with its own clock, so both sides allow for skew.
	pmsEchoBefore = 5 * time.Minute
	pmsEchoAfter  = 15 * time.Minute
	// pmsOffsetStep is the smallest resume-position change worth sending.
	pmsOffsetStep = 30 * time.Second
	// pmsNoMatchRetry is how long a title that did not match is left alone.
	pmsNoMatchRetry = 24 * time.Hour
)

var pmsWatchKind = store.RatingKeyKindSQL("rating_key") + " IN (1,4)"

// viewerWatchCounts counts one viewer's own watched and in-progress movie and
// episode rows on the primary key of state_watch, never touching the catalogue.
func (s *Servers) viewerWatchCounts(ctx context.Context, userID int64) (watched, inProgress int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN view_count>0 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN view_count=0 AND view_offset_ns>0 THEN 1 ELSE 0 END), 0)
		FROM state_watch
		WHERE user_id=? AND (view_count>0 OR view_offset_ns>0)
		  AND `+pmsWatchKind, userID).Scan(&watched, &inProgress)
	return watched, inProgress, err
}

// Run syncs due mappings until ctx ends or Close. Start it under cluster
// leadership; the per-mapping lease also serializes overlapping leaders and
// the owner's Sync now.
func (s *Servers) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		s.RunOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			return
		case <-s.wake:
		case <-tick.C:
		}
	}
}

// RunOnce syncs up to pmsDuePerTick due mappings and step-aside inventories.
func (s *Servers) syncEnabled() bool { return s.enabled == nil || s.enabled() }

func (s *Servers) RunOnce(ctx context.Context) {
	if !s.syncEnabled() {
		return
	}
	now := s.now().UnixNano()
	rows, err := s.db.QueryContext(ctx, `SELECT server_id,account_id FROM plexwatch_pms_viewer
		WHERE direction<>0 AND next_run<=? AND next_allowed<=? AND lease<=? ORDER BY next_run LIMIT ?`, now, now, now, pmsDuePerTick)
	if err != nil {
		return
	}
	type due struct{ server, account int64 }
	var list []due
	for rows.Next() {
		var d due
		if rows.Scan(&d.server, &d.account) == nil {
			list = append(list, d)
		}
	}
	rows.Close()
	for _, d := range list {
		if ctx.Err() != nil {
			return
		}
		if err := s.syncPair(ctx, d.server, d.account); err != nil && ctx.Err() == nil {
			s.log.Info("plex media server sync paused", "server", d.server, "account", d.account, "err", err.Error())
		}
	}
	s.runDueHeld(ctx)
}

// SyncNow runs every mapping of one server now (and its step-aside inventory
// when enabled). A server that asked Ether to wait (HTTP 429) is still left
// alone until it said.
func (s *Servers) SyncNow(ctx context.Context, id int64) (PMSServer, error) {
	srv, err := s.loadServer(ctx, id)
	if err != nil {
		return PMSServer{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT account_id FROM plexwatch_pms_viewer WHERE server_id=? AND direction<>0 ORDER BY account_id`, id)
	if err != nil {
		return PMSServer{}, err
	}
	var accounts []int64
	for rows.Next() {
		var a int64
		if rows.Scan(&a) == nil {
			accounts = append(accounts, a)
		}
	}
	rows.Close()
	for _, a := range accounts {
		if err := s.syncPair(ctx, id, a); err != nil && ctx.Err() != nil {
			return PMSServer{}, err
		}
	}
	if srv.stepAside {
		if err := s.syncHeld(ctx, id); err != nil && ctx.Err() != nil {
			return PMSServer{}, err
		}
	}
	return s.Server(ctx, id)
}

type pmsCachedItem struct {
	ratingKey core.RatingKey
	checkedAt int64
	identity  string
}

type pmsPair struct {
	serverID, accountID, userID int64
	owner                       bool
	direction, interval         int
	failures                    int
	lease                       int64
	client                      *pmsClient
	serverToken, writeToken     string

	// Step-aside scan state. A non-nil items map enables the lookup budget.
	heldLookupsRemaining int
	heldPending          []pmsHeldItemRow
	items                map[int64]pmsCachedItem
	heldShows            map[int64]core.RatingKey

	inCursor          int64
	inSkip            int
	inBoundary        string
	inclusiveHistory  bool // detected during the current pass
	inBackfill        int
	inBackfillRead    int
	inBackfillTotal   int
	inBackfillDone    int64
	outCursor, outKey int64 // legacy timestamp cursor
	outSeq            int64
	outBaseline       int64
	outBackfill       int
	outBackfillKey    int64
	outBackfillSent   int
	outBackfillTotal  int
	outBackfillDone   int64
	sections          []pmsSection
	sectionsLoaded    bool
	pulled, pushed    bool
}

func (s *Servers) syncPair(ctx context.Context, serverID, accountID int64) error {
	if !s.syncEnabled() {
		return nil
	}
	now := s.now()
	lease := now.Add(10 * time.Minute).UnixNano()
	res, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET lease=? WHERE server_id=? AND account_id=? AND direction<>0 AND lease<=? AND next_allowed<=?`,
		lease, serverID, accountID, now.UnixNano(), now.UnixNano())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	p, err := s.loadPair(ctx, serverID, accountID, lease)
	if err == nil {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err = s.runPair(pctx, p)
		cancel()
	}
	if ctx.Err() != nil || !s.syncEnabled() {
		// Leadership ended or the owner paused sync: release the lease with a short independent context.
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = s.db.ExecContext(cleanup, `UPDATE plexwatch_pms_viewer SET lease=0 WHERE server_id=? AND account_id=? AND lease=?`, serverID, accountID, lease)
		return ctx.Err()
	}
	if p == nil {
		p = &pmsPair{serverID: serverID, accountID: accountID, lease: lease, interval: 10}
	}
	if ferr := s.finishPair(ctx, p, err); ferr != nil {
		return ferr
	}
	return err
}

func (s *Servers) loadPair(ctx context.Context, serverID, accountID, lease int64) (*pmsPair, error) {
	srv, err := s.loadServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	p := &pmsPair{serverID: serverID, accountID: accountID, lease: lease}
	var owner int
	var token string
	err = s.db.QueryRowContext(ctx, `SELECT user_id,owner,token,direction,interval_min,failures,in_cursor,in_skip,in_boundary,
		in_backfill,in_backfill_read,in_backfill_total,in_backfill_done,
		out_cursor,out_key,out_seq,out_baseline,
		out_backfill,out_backfill_key,out_backfill_sent,out_backfill_total,out_backfill_done
		FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=? AND lease=?`, serverID, accountID, lease).
		Scan(&p.userID, &owner, &token, &p.direction, &p.interval, &p.failures, &p.inCursor, &p.inSkip, &p.inBoundary,
			&p.inBackfill, &p.inBackfillRead, &p.inBackfillTotal, &p.inBackfillDone,
			&p.outCursor, &p.outKey, &p.outSeq, &p.outBaseline,
			&p.outBackfill, &p.outBackfillKey, &p.outBackfillSent, &p.outBackfillTotal, &p.outBackfillDone)
	if err != nil {
		return nil, err
	}
	p.owner = owner != 0
	if p.client, err = s.clientFor(srv.baseURL); err != nil {
		return p, err
	}
	// Recheck before each outbound sync request, including during a running pass.
	p.client.enabled = s.syncEnabled
	if p.serverToken, err = s.open(srv.token, srv.machineID); err != nil {
		return p, err
	}
	if p.owner {
		p.writeToken = p.serverToken
	}
	if token != "" {
		if p.writeToken, err = s.open(token, srv.machineID, "account", strconv.FormatInt(accountID, 10)); err != nil {
			return p, err
		}
	}
	return p, nil
}

func (s *Servers) runPair(ctx context.Context, p *pmsPair) error {
	if p.direction&pmsReceive != 0 {
		if err := s.pull(ctx, p); err != nil {
			return err
		}
		p.pulled = true
	}
	if p.direction&pmsSend != 0 && p.writeToken != "" {
		writes, err := s.push(ctx, p)
		if err != nil {
			return err
		}
		if p.outBackfill != pmsBackfillIdle {
			if err := s.pushBackfill(ctx, p, pmsOutWrites-writes); err != nil {
				return err
			}
		}
		p.pushed = true
	}
	return nil
}

// finishPair records the outcome and schedules the next pass: the configured
// interval after success, pmsCatchUp while a full-history backfill still has
// pages left, exponential backoff after failure, and at least the server's
// Retry-After for 429, applied to every mapping of that server.
func (s *Servers) finishPair(ctx context.Context, p *pmsPair, err error) error {
	now := s.now()
	interval := p.interval
	if !validPMSInterval(interval) {
		interval = 10
	}
	delay := time.Duration(interval) * time.Minute
	jitter := time.Duration((p.accountID*31+p.userID)%61) * time.Second
	problem, failures, nextAllowed := "", 0, int64(0)
	serverProblem := ""
	wakeNow := false
	var st *StatusError
	isStatus := errors.As(err, &st)
	if err != nil {
		failures = p.failures + 1
		delay = time.Minute << min(failures-1, 8)
		switch {
		case errors.Is(err, errPMSAccountToken):
			problem = "account_token" // this person's own token; the server is fine
		case errors.Is(err, ErrPMSToken) || (isStatus && st.Status == http.StatusUnauthorized):
			problem, serverProblem = "token", "token"
		case isStatus && st.Status == http.StatusForbidden:
			problem = "forbidden"
		case isStatus && st.Status == http.StatusTooManyRequests:
			problem = "rate_limited"
		case isStatus && st.Status >= 500:
			problem = "server"
		case errors.Is(err, ErrPMSUnreachable):
			problem, serverProblem = "unreachable", "unreachable"
		default:
			problem = "error"
		}
		if isStatus && st.RetryAfter > delay {
			delay = min(st.RetryAfter, 24*time.Hour)
		}
		nextAllowed = now.Add(delay).UnixNano()
	} else {
		var curIn, curOut int
		_ = s.db.QueryRowContext(ctx, `SELECT in_backfill,out_backfill FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=? AND lease=?`,
			p.serverID, p.accountID, p.lease).Scan(&curIn, &curOut)
		inPending := p.direction&pmsReceive != 0 && curIn != pmsBackfillIdle
		outPending := p.direction&pmsSend != 0 && p.writeToken != "" && curOut != pmsBackfillIdle
		if inPending || outPending {
			jitter = 0
			if (inPending && p.inBackfill == pmsBackfillIdle && curIn == pmsBackfillQueued) || (outPending && p.outBackfill == pmsBackfillIdle && curOut == pmsBackfillQueued) {
				delay = 0
				wakeNow = true
			} else {
				delay = pmsCatchUp
			}
		}
	}
	next := now.Add(delay + jitter).UnixNano()
	pulled, pushed := int64(0), int64(0)
	if p.pulled {
		pulled = now.Unix()
	}
	if p.pushed {
		pushed = now.Unix()
	}
	if _, e := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET lease=0,problem=?,failures=?,next_allowed=?,next_run=?,
		last_import=CASE WHEN ?>0 THEN ? ELSE last_import END, last_send=CASE WHEN ?>0 THEN ? ELSE last_send END
		WHERE server_id=? AND account_id=? AND lease=?`,
		problem, failures, nextAllowed, next, pulled, pulled, pushed, pushed, p.serverID, p.accountID, p.lease); e != nil {
		return e
	}
	if isStatus && st.Status == http.StatusTooManyRequests {
		// One server's limit covers every account and inventory pass it serves.
		if _, e := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET next_allowed=CASE WHEN next_allowed<? THEN ? ELSE next_allowed END WHERE server_id=?`,
			nextAllowed, nextAllowed, p.serverID); e != nil {
			return e
		}
		if _, e := s.db.ExecContext(ctx, `UPDATE plexwatch_pms SET held_next_allowed=CASE WHEN held_next_allowed<? THEN ? ELSE held_next_allowed END WHERE id=?`,
			nextAllowed, nextAllowed, p.serverID); e != nil {
			return e
		}
	}
	if err == nil || serverProblem != "" {
		if _, e := s.db.ExecContext(ctx, `UPDATE plexwatch_pms SET problem=?,checked_at=CASE WHEN ?='' THEN ? ELSE checked_at END WHERE id=?`,
			serverProblem, serverProblem, now.Unix(), p.serverID); e != nil {
			return e
		}
	}
	if wakeNow {
		s.signal()
	}
	return nil
}

// pmsHistoryIdentity prefers the event's identity. Older responses may
// omit it. In that case, equivalent rows identify the same watch update.
func pmsHistoryIdentity(h pmsMetadata) string {
	if h.HistoryKey != "" {
		return "key:" + h.HistoryKey
	}
	return fmt.Sprintf("view:%d:%d:%s", h.AccountID, h.RatingKey, h.Type)
}

// historyPage verifies the previous boundary in the same response as the
// next page. If it moved, replay from the beginning of that second. The
// caller still consumes at most one page of views per iteration.
func (p *pmsPair) historyPage(ctx context.Context) ([]pmsMetadata, int, error) {
	after := p.inCursor - 1
	if p.inclusiveHistory {
		after = p.inCursor
	}
	if p.inSkip > 0 && p.inBoundary != "" {
		items, total, err := p.client.history(ctx, p.serverToken, p.accountID, after, p.inSkip-1, pmsHistoryPage+1)
		if err != nil {
			return nil, 0, err
		}
		if len(items) > 0 {
			at := int64(items[0].ViewedAt)
			if !p.inclusiveHistory && at == after {
				p.inclusiveHistory = true
				return p.historyPage(ctx)
			}
			if at == p.inCursor && pmsHistoryIdentity(items[0]) == p.inBoundary {
				return items[1:], total, nil
			}
		}
	}
	items, total, err := p.client.history(ctx, p.serverToken, p.accountID, after, 0, pmsHistoryPage)
	if err != nil {
		return nil, 0, err
	}
	if !p.inclusiveHistory && len(items) > 0 && int64(items[0].ViewedAt) == after {
		// PMS included the lower bound. Query from the cursor itself to
		// exclude the previous second, then recheck the saved boundary.
		p.inclusiveHistory = true
		return p.historyPage(ctx)
	}
	p.inBackfillRead = max(0, p.inBackfillRead-p.inSkip)
	p.inSkip, p.inBoundary = 0, ""
	return items, total, nil
}

// pull imports the account's new PMS views after the cursor, oldest first.
func (s *Servers) pull(ctx context.Context, p *pmsPair) error {
	backfill := p.inBackfill != pmsBackfillIdle
	if p.inBackfill == pmsBackfillQueued {
		// Retry misses from earlier imports, including legacy step-aside rejections.
		if _, err := s.db.ExecContext(ctx, `DELETE FROM plexwatch_pms_item WHERE server_id=? AND rating_key=0`, p.serverID); err != nil {
			return err
		}
		p.inCursor, p.inSkip, p.inBoundary = 1, 0, ""
		p.inBackfill, p.inBackfillRead, p.inBackfillTotal = pmsBackfillRunning, 0, 0
		if err := s.saveInCursor(ctx, p, backfill, nil); err != nil {
			return err
		}
	}
	for page := 0; page < pmsHistoryPages; page++ {
		items, total, err := p.historyPage(ctx)
		if err != nil {
			return err
		}
		if p.inBackfill == pmsBackfillRunning {
			est := p.inBackfillRead - p.inSkip + max(total, p.inSkip+len(items))
			if est > p.inBackfillTotal {
				p.inBackfillTotal = est
			}
		}
		start := p.inSkip
		for _, h := range items {
			at := int64(h.ViewedAt)
			if at < p.inCursor {
				continue // before the cursor: the server ignored the filter
			}
			if err := s.applyHistory(ctx, p, h); err != nil {
				return s.saveInCursor(ctx, p, backfill, err)
			}
			if at == p.inCursor {
				p.inSkip++
			} else {
				p.inCursor, p.inSkip = at, 1
			}
			p.inBoundary = pmsHistoryIdentity(h)
			if p.inBackfill == pmsBackfillRunning {
				p.inBackfillRead++
				if p.inBackfillRead > p.inBackfillTotal {
					p.inBackfillTotal = p.inBackfillRead
				}
			}
		}
		if len(items) == 0 || len(items) < pmsHistoryPage && start+len(items) >= total {
			if p.inBackfill == pmsBackfillRunning {
				p.inBackfill = pmsBackfillIdle
				p.inBackfillDone = s.now().Unix()
				p.inBackfillTotal = p.inBackfillRead
			}
			return s.saveInCursor(ctx, p, backfill, nil)
		}
		if err := s.saveInCursor(ctx, p, backfill, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Servers) saveInCursor(ctx context.Context, p *pmsPair, backfill bool, cause error) error {
	var err error
	if backfill {
		_, err = s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET in_cursor=?,in_skip=?,in_boundary=?,in_backfill=CASE WHEN (direction&2)<>0 THEN ? ELSE 0 END,in_backfill_read=?,in_backfill_total=?,in_backfill_done=?
			WHERE server_id=? AND account_id=? AND lease=?`,
			p.inCursor, p.inSkip, p.inBoundary, p.inBackfill, p.inBackfillRead, p.inBackfillTotal, p.inBackfillDone, p.serverID, p.accountID, p.lease)
	} else {
		_, err = s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET in_cursor=?,in_skip=?,in_boundary=? WHERE server_id=? AND account_id=? AND lease=?`,
			p.inCursor, p.inSkip, p.inBoundary, p.serverID, p.accountID, p.lease)
	}
	if cause != nil {
		return cause
	}
	return err
}

// pmsReconciliation is scoped to one matched PMS key. Local fields identify
// the last evaluated event; remote fields describe what PMS actually held.
type pmsReconciliation struct {
	pmsKey         int64
	remoteWatched  bool
	remoteOffsetMS int64
	localWatched   bool
	localAt        int64
	localSeq       int64
	sentAt         int64 // last scrobble sent by Ether, for history echo detection
}

func (r *pmsReconciliation) observe(md pmsMetadata) {
	r.remoteWatched = md.ViewCount > 0
	r.remoteOffsetMS = int64(md.ViewOffset)
}

func (s *Servers) loadSent(ctx context.Context, p *pmsPair, key core.RatingKey) (pmsReconciliation, error) {
	var r pmsReconciliation
	var rw, lw int
	err := s.db.QueryRowContext(ctx, `SELECT pms_key,remote_watched,local_watched,local_at,offset_ms,sent_at,local_seq FROM plexwatch_pms_sent
		WHERE server_id=? AND user_id=? AND rating_key=?`, p.serverID, p.userID, int64(key)).
		Scan(&r.pmsKey, &rw, &lw, &r.localAt, &r.remoteOffsetMS, &r.sentAt, &r.localSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	r.remoteWatched, r.localWatched = rw != 0, lw != 0
	return r, err
}

func (s *Servers) saveSent(ctx context.Context, p *pmsPair, key core.RatingKey, r pmsReconciliation) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO plexwatch_pms_sent(server_id,user_id,rating_key,pms_key,remote_watched,local_watched,local_at,offset_ms,sent_at,local_seq)
		VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(server_id,user_id,rating_key) DO UPDATE SET pms_key=excluded.pms_key,remote_watched=excluded.remote_watched,
		  local_watched=excluded.local_watched,local_at=excluded.local_at,offset_ms=excluded.offset_ms,sent_at=excluded.sent_at,
		  local_seq=excluded.local_seq,retry_at=0`,
		p.serverID, p.userID, int64(key), r.pmsKey, store.BoolInt(r.remoteWatched), store.BoolInt(r.localWatched), r.localAt, r.remoteOffsetMS, r.sentAt, r.localSeq)
	return err
}

// localWatch reads one viewer row: whether it is watched and its watch clock.
func (s *Servers) localWatch(ctx context.Context, userID int64, key core.RatingKey) (bool, int64, error) {
	r, err := s.localWatchRow(ctx, userID, key)
	return r.count > 0, max(r.watchAt, r.viewed), err
}

func (s *Servers) localWatchRow(ctx context.Context, userID int64, key core.RatingKey) (pmsLocalRow, error) {
	var r pmsLocalRow
	err := s.db.QueryRowContext(ctx, `SELECT view_count,watch_at,last_viewed_at,pms_export_seq FROM state_watch WHERE user_id=? AND rating_key=?`, userID, int64(key)).
		Scan(&r.count, &r.watchAt, &r.viewed, &r.exportSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	return r, err
}

// applyHistory imports one PMS view, newer-wins, unless it is the echo of
// Ether's own scrobble to this server.
func (s *Servers) applyHistory(ctx context.Context, p *pmsPair, h pmsMetadata) error {
	if h.AccountID > 0 && int64(h.AccountID) != p.accountID {
		return nil // a server that ignored the account filter
	}
	if (h.Type != "movie" && h.Type != "episode") || h.RatingKey <= 0 || h.ViewedAt <= 0 {
		return nil
	}
	pmsKey := int64(h.RatingKey)
	key, err := s.matchPMS(ctx, p, pmsKey, h)
	if err != nil || key == 0 {
		return err
	}
	viewedAt := time.Unix(int64(h.ViewedAt), 0)
	rec, err := s.loadSent(ctx, p, key)
	if err != nil {
		return err
	}
	if rec.pmsKey == pmsKey && rec.sentAt > 0 && rec.remoteWatched {
		sent := time.Unix(rec.sentAt, 0)
		if !viewedAt.Before(sent.Add(-pmsEchoBefore)) && !viewedAt.After(sent.Add(pmsEchoAfter)) {
			return nil // Ether's own scrobble coming back
		}
	}
	watched := true
	err = s.state.ApplyRemote(ctx, p.userID, key, &watched, viewedAt, nil, time.Time{})
	if err != nil && !errors.Is(err, state.ErrLocalNewer) {
		return err
	}
	local, err := s.localWatchRow(ctx, p.userID, key)
	if err != nil {
		return err
	}
	if rec.pmsKey != pmsKey {
		rec = pmsReconciliation{pmsKey: pmsKey, remoteOffsetMS: -1}
	}
	rec.remoteWatched, rec.remoteOffsetMS, rec.localWatched = true, -1, local.count > 0
	rec.localAt, rec.localSeq = max(local.watchAt, local.viewed), local.exportSeq
	return s.saveSent(ctx, p, key, rec)
}

type pmsLocalRow struct {
	key       core.RatingKey
	count     int
	offset    time.Duration
	watchAt   int64
	viewed    int64
	updatedAt int64
	exportSeq int64
}

// An unwatched item with a resume point can need both unscrobble and progress.
func (r pmsLocalRow) writeSlots() int {
	if r.count == 0 && r.offset > 0 {
		return 2
	}
	return 1
}

// push reads at most one batch of committed changes. Rows from before the
// sequence migration finish using the saved timestamp cursor.
func (s *Servers) push(ctx context.Context, p *pmsPair) (int, error) {
	writes, err := s.retryRetiredMatches(ctx, p)
	if err != nil || writes >= pmsOutWrites {
		return writes, err
	}
	const columns = `SELECT rating_key,view_count,view_offset_ns,watch_at,last_viewed_at,updated_at,pms_export_seq FROM state_watch WHERE user_id=? AND `
	batch, err := s.outboundRows(ctx, columns+`pms_export_seq=0 AND (updated_at,rating_key)>(?,?)
		ORDER BY updated_at,rating_key LIMIT ?`, p.userID, p.outCursor, p.outKey, pmsOutRows)
	if err != nil {
		return writes, err
	}
	if len(batch) < pmsOutRows {
		changed, err := s.outboundRows(ctx, columns+`pms_export_seq>0 AND pms_export_seq>?
			ORDER BY pms_export_seq LIMIT ?`, p.userID, p.outSeq, pmsOutRows-len(batch))
		if err != nil {
			return writes, err
		}
		batch = append(batch, changed...)
	}
	var cause error
	for _, r := range batch {
		if r.key.Kind() == core.KindMovie || r.key.Kind() == core.KindEpisode {
			if r.writeSlots() > pmsOutWrites-writes {
				break
			}
			n, err := s.pushRow(ctx, p, r)
			writes += n
			if err != nil {
				cause = err
				break
			}
		}
		if r.exportSeq > 0 {
			p.outSeq = r.exportSeq
		} else {
			p.outCursor, p.outKey = r.updatedAt, int64(r.key)
		}
		if writes >= pmsOutWrites {
			break
		}
	}
	_, err = s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET out_cursor=?,out_key=?,out_seq=? WHERE server_id=? AND account_id=? AND lease=?`,
		p.outCursor, p.outKey, p.outSeq, p.serverID, p.accountID, p.lease)
	if cause != nil {
		return writes, cause
	}
	return writes, err
}

func (s *Servers) outboundRows(ctx context.Context, query string, args ...any) ([]pmsLocalRow, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []pmsLocalRow
	for rows.Next() {
		var r pmsLocalRow
		var offset int64
		if err := rows.Scan(&r.key, &r.count, &offset, &r.watchAt, &r.viewed, &r.updatedAt, &r.exportSeq); err != nil {
			return nil, err
		}
		r.offset = time.Duration(offset)
		batch = append(batch, r)
	}
	return batch, rows.Err()
}

// pushBackfill walks this viewer's watched and in-progress movies and episodes
// in rating_key order when the owner requested a full send, bounded by budget
// writes and pmsHistoryPages pages per pass.
func (s *Servers) pushBackfill(ctx context.Context, p *pmsPair, budget int) error {
	if budget <= 0 {
		return nil
	}
	if p.outBackfill == pmsBackfillQueued {
		watched, inProg, err := s.viewerWatchCounts(ctx, p.userID)
		if err != nil {
			return err
		}
		p.outBackfill = pmsBackfillRunning
		p.outBackfillKey = 0
		p.outBackfillSent = 0
		p.outBackfillTotal = watched + inProg
		if err := s.saveOutBackfill(ctx, p); err != nil {
			return err
		}
	}
	for page := 0; page < pmsHistoryPages && budget > 0; page++ {
		batch, err := s.outboundRows(ctx, `SELECT rating_key,view_count,view_offset_ns,watch_at,last_viewed_at,updated_at,pms_export_seq FROM state_watch
			WHERE user_id=? AND rating_key>? AND (view_count>0 OR view_offset_ns>0)
			  AND `+pmsWatchKind+` ORDER BY rating_key LIMIT ?`, p.userID, p.outBackfillKey, pmsOutRows)
		if err != nil {
			return err
		}
		processed := 0
		var cause error
		for _, r := range batch {
			if r.writeSlots() > budget {
				return s.saveOutBackfill(ctx, p)
			}
			n, err := s.pushRowMode(ctx, p, r, true)
			if err != nil {
				cause = err
				break
			}
			budget -= n
			processed++
			p.outBackfillKey = int64(r.key)
			p.outBackfillSent++
			if p.outBackfillSent > p.outBackfillTotal {
				p.outBackfillTotal = p.outBackfillSent
			}
			if budget <= 0 {
				break
			}
		}
		done := cause == nil && processed == len(batch) && len(batch) < pmsOutRows
		if done {
			p.outBackfill = pmsBackfillIdle
			p.outBackfillDone = s.now().Unix()
			p.outBackfillTotal = p.outBackfillSent
		}
		if err := s.saveOutBackfill(ctx, p); err != nil && cause == nil {
			return err
		}
		if cause != nil || done {
			return cause
		}
	}
	return nil
}

func (s *Servers) saveOutBackfill(ctx context.Context, p *pmsPair) error {
	_, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET out_backfill=CASE WHEN (direction&1)<>0 THEN ? ELSE 0 END,out_backfill_key=?,out_backfill_sent=?,out_backfill_total=?,out_backfill_done=?
		WHERE server_id=? AND account_id=? AND lease=?`,
		p.outBackfill, p.outBackfillKey, p.outBackfillSent, p.outBackfillTotal, p.outBackfillDone, p.serverID, p.accountID, p.lease)
	return err
}

// pushRow reconciles one changed Ether row with the server and returns the
// number of writes made. It writes only when the local watch state changed
// since this server and title were last reconciled and the server does not
// already hold it, which is what keeps imports from echoing.
func (s *Servers) pushRow(ctx context.Context, p *pmsPair, r pmsLocalRow) (int, error) {
	return s.pushRowMode(ctx, p, r, false)
}

func (s *Servers) pushRowMode(ctx context.Context, p *pmsPair, r pmsLocalRow, backfill bool) (int, error) {
	watched := r.count > 0
	localAt := max(r.watchAt, r.viewed)
	localSec := int64(0)
	if localAt > 0 {
		localSec = time.Unix(0, localAt).Unix()
	}
	rec, err := s.loadSent(ctx, p, r.key)
	if err != nil {
		return 0, err
	}
	unwatch := !watched && rec.localWatched && (rec.remoteWatched || rec.pmsKey == 0)
	beforeBaseline := r.exportSeq == 0 && localAt < p.outBaseline
	if !backfill && beforeBaseline && !unwatch {
		return 0, nil
	}
	sameEvent := rec.localWatched == watched && rec.localAt == localAt && rec.localSeq == r.exportSeq
	if !backfill && rec.pmsKey != 0 && r.exportSeq > 0 && sameEvent {
		return 0, nil
	}
	if !watched && !unwatch && r.offset <= 0 {
		return 0, nil
	}

	remote, found, err := s.readPMSReconciliation(ctx, p, r.key, &rec)
	if err != nil || !found {
		return 0, err
	}
	remoteNewer := remote.LastViewedAt > 0 && int64(remote.LastViewedAt) > localSec
	writes := 0
	switch {
	case watched && !rec.remoteWatched && !remoteNewer:
		if err := p.writeErr(p.client.mark(ctx, p.writeToken, rec.pmsKey, true)); err != nil {
			return 0, s.writeRefused(ctx, p, r.key, rec.pmsKey, err)
		}
		rec.remoteWatched, rec.remoteOffsetMS, rec.sentAt = true, 0, s.now().Unix()
		writes++
	case unwatch && rec.remoteWatched && !remoteNewer:
		if err := p.writeErr(p.client.mark(ctx, p.writeToken, rec.pmsKey, false)); err != nil {
			return 0, s.writeRefused(ctx, p, r.key, rec.pmsKey, err)
		}
		rec.remoteWatched, rec.remoteOffsetMS, rec.sentAt = false, 0, 0
		rec.localWatched = false
		writes++
		// Keep the acknowledged mark if the following resume write has to retry.
		// The sequence is settled only after the resume decision.
		if err := s.saveSent(ctx, p, r.key, rec); err != nil {
			return writes, err
		}
	}
	offsetMS := r.offset.Milliseconds()
	// Backfill preserves a PMS resume with no clock when Ether's playback
	// predates the mapping. Incremental export uses the committed sequence.
	preserveUndated := backfill && localAt < p.outBaseline && remote.LastViewedAt == 0 && rec.remoteOffsetMS > 0
	if !watched && !rec.remoteWatched && r.offset > 0 && !remoteNewer && !preserveUndated &&
		(backfill || !beforeBaseline) &&
		absDuration(time.Duration(rec.remoteOffsetMS-offsetMS)*time.Millisecond) >= pmsOffsetStep {
		if err := p.writeErr(p.client.progress(ctx, p.writeToken, rec.pmsKey, r.offset)); err != nil {
			var st *StatusError
			if !errors.As(err, &st) || st.Status != http.StatusBadRequest {
				return writes, s.writeRefused(ctx, p, r.key, rec.pmsKey, err)
			}
			// PMS refused this resume point. Keep the observed remote offset.
		} else {
			rec.remoteOffsetMS = offsetMS
			writes++
		}
	}
	rec.localWatched, rec.localAt, rec.localSeq = watched, localAt, r.exportSeq
	return writes, s.saveSent(ctx, p, r.key, rec)
}

func (s *Servers) readPMSReconciliation(ctx context.Context, p *pmsPair, key core.RatingKey, rec *pmsReconciliation) (pmsMetadata, bool, error) {
	for range 2 {
		if rec.pmsKey == 0 {
			k, ok, err := s.pmsKeyFor(ctx, p, key)
			if err != nil || !ok {
				return pmsMetadata{}, false, err
			}
			*rec = pmsReconciliation{pmsKey: k}
		}
		md, err := p.client.metadata(ctx, p.writeToken, rec.pmsKey)
		err = p.writeErr(err)
		if !isNotFound(err) {
			if err != nil {
				return pmsMetadata{}, false, err
			}
			rec.observe(md)
			return md, true, nil
		}
		if err := s.retireMatch(ctx, p, key, rec.pmsKey, true); err != nil {
			return pmsMetadata{}, false, err
		}
		*rec = pmsReconciliation{}
	}
	return pmsMetadata{}, false, s.noteUnmatched(ctx, p, "out", key.String(), s.localTitle(ctx, key), "not_on_server")
}

// errPMSAccountToken is a person's own PMS token refused while the server
// token is still good.
var errPMSAccountToken = errors.New("plexwatch: the server refused this person's token")

// writeErr marks a 401 on a person's own token so it is not reported as the
// server's token failing.
func (p *pmsPair) writeErr(err error) error {
	var st *StatusError
	if !p.owner && errors.As(err, &st) && st.Status == http.StatusUnauthorized {
		return errPMSAccountToken
	}
	return err
}

// writeRefused settles a write the server refused for this item (404 or
// 400): the match is forgotten and the title listed as unmatched, so one
// stale item cannot hold the cursor. Any other error stays retryable.
func (s *Servers) writeRefused(ctx context.Context, p *pmsPair, key core.RatingKey, pmsKey int64, err error) error {
	var st *StatusError
	if !errors.As(err, &st) || (st.Status != http.StatusNotFound && st.Status != http.StatusBadRequest) {
		return err
	}
	retry := st.Status == http.StatusNotFound
	if err := s.retireMatch(ctx, p, key, pmsKey, retry); err != nil || retry {
		return err
	}
	return s.noteUnmatched(ctx, p, "out", key.String(), s.localTitle(ctx, key), "not_on_server")
}

// Retire the match and any stale unmatched backoff together. A bounded retry
// can then use the latest local state even after the outbound cursor advances.
func (s *Servers) retireMatch(ctx context.Context, p *pmsPair, key core.RatingKey, pmsKey int64, retry bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM plexwatch_pms_item WHERE server_id=? AND pms_key=?`, p.serverID, pmsKey); err != nil {
		return err
	}
	retryAt := int64(0)
	if retry {
		retryAt = s.now().Unix()
		if _, err := tx.ExecContext(ctx, `DELETE FROM plexwatch_pms_unmatched WHERE server_id=? AND user_id=? AND dir='out' AND ref=?`,
			p.serverID, p.userID, key.String()); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plexwatch_pms_sent(server_id,user_id,rating_key,retry_at)
		VALUES(?,?,?,?) ON CONFLICT(server_id,user_id,rating_key) DO UPDATE SET
		local_watched=CASE WHEN plexwatch_pms_sent.remote_watched<>0 OR plexwatch_pms_sent.pms_key=0
			THEN plexwatch_pms_sent.local_watched ELSE 0 END,
		pms_key=0,remote_watched=0,offset_ms=-1,sent_at=0,local_at=0,local_seq=0,retry_at=excluded.retry_at`,
		p.serverID, p.userID, key, retryAt); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Servers) retryRetiredMatches(ctx context.Context, p *pmsPair) (int, error) {
	now := s.now()
	rows, err := s.db.QueryContext(ctx, `SELECT w.rating_key,w.view_count,w.view_offset_ns,w.watch_at,w.last_viewed_at,w.pms_export_seq
		FROM plexwatch_pms_sent sent JOIN state_watch w ON w.user_id=sent.user_id AND w.rating_key=sent.rating_key
		WHERE sent.server_id=? AND sent.user_id=? AND sent.retry_at>0 AND sent.retry_at<=?
		ORDER BY sent.retry_at,sent.rating_key LIMIT ?`, p.serverID, p.userID, now.Unix(), pmsOutWrites)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var batch []pmsLocalRow
	for rows.Next() {
		var r pmsLocalRow
		var offset int64
		if err := rows.Scan(&r.key, &r.count, &offset, &r.watchAt, &r.viewed, &r.exportSeq); err != nil {
			return 0, err
		}
		r.offset = time.Duration(offset)
		batch = append(batch, r)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rows.Close()
	writes := 0
	for _, r := range batch {
		if r.writeSlots() > pmsOutWrites-writes {
			break
		}
		n, err := s.pushRowMode(ctx, p, r, true)
		if err != nil {
			return writes, err
		}
		writes += n
		// Successful reconciliation clears the retry in saveSent. Delay
		// unresolved matches to give Plex time to finish rescanning.
		if _, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_sent SET retry_at=?
			WHERE server_id=? AND user_id=? AND rating_key=? AND retry_at>0`,
			now.Add(pmsNoMatchRetry).Unix(), p.serverID, p.userID, r.key); err != nil {
			return writes, err
		}
	}
	return writes, nil
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func isNotFound(err error) bool {
	var st *StatusError
	return errors.As(err, &st) && st.Status == http.StatusNotFound
}

func (s *Servers) noteUnmatched(ctx context.Context, p *pmsPair, dir, ref, title, reason string) error {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plexwatch_pms_unmatched WHERE server_id=? AND user_id=?`, p.serverID, p.userID).Scan(&n); err != nil {
		return err
	}
	if n >= pmsUnmatchedCap {
		_, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_unmatched SET seen_at=?,reason=? WHERE server_id=? AND user_id=? AND dir=? AND ref=?`,
			s.now().Unix(), reason, p.serverID, p.userID, dir, ref)
		return err
	}
	title = textclip.Runes(title, 300)
	_, err := s.db.ExecContext(ctx, `INSERT INTO plexwatch_pms_unmatched(server_id,user_id,dir,ref,title,reason,seen_at) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(server_id,user_id,dir,ref) DO UPDATE SET title=excluded.title,reason=excluded.reason,seen_at=excluded.seen_at`,
		p.serverID, p.userID, dir, ref, title, reason, s.now().Unix())
	return err
}

func (s *Servers) clearUnmatched(ctx context.Context, p *pmsPair, dir, ref string) {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM plexwatch_pms_unmatched WHERE server_id=? AND user_id=? AND dir=? AND ref=?`, p.serverID, p.userID, dir, ref)
}

func (s *Servers) localTitle(ctx context.Context, key core.RatingKey) string {
	if s.catalog == nil {
		return key.String()
	}
	t, err := s.catalog.Get(ctx, key)
	if err != nil || t == nil || t.Title == "" {
		return key.String()
	}
	if t.Type == core.TypeEpisode && t.ShowTitle != "" {
		return t.ShowTitle + " S" + strconv.Itoa(t.Season) + "E" + strconv.Itoa(t.Episode) + " " + t.Title
	}
	return t.Title
}

// matchPMS maps a PMS item to an Ether title by identifier only: TMDB first,
// then IMDb and TVDB. Matches and misses are cached per server; a miss is
// stored as unmatched and retried after pmsNoMatchRetry.
func (s *Servers) matchPMS(ctx context.Context, p *pmsPair, pmsKey int64, h pmsMetadata) (core.RatingKey, error) {
	ref := strconv.FormatInt(pmsKey, 10)
	var cached, checked int64
	err := s.db.QueryRowContext(ctx, `SELECT rating_key,checked_at FROM plexwatch_pms_item WHERE server_id=? AND pms_key=?`, p.serverID, pmsKey).Scan(&cached, &checked)
	switch {
	case err == nil && cached > 0:
		return core.RatingKey(cached), nil
	case err == nil && s.now().Sub(time.Unix(checked, 0)) < pmsNoMatchRetry:
		return 0, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}
	md, err := p.client.metadata(ctx, p.serverToken, pmsKey)
	if isNotFound(err) {
		return 0, s.noteUnmatched(ctx, p, "in", ref, h.displayTitle(), "not_on_server")
	}
	if err != nil {
		return 0, err
	}
	key, reason, err := s.keyFromMetadata(ctx, p, md)
	if err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO plexwatch_pms_item(server_id,pms_key,rating_key,checked_at) VALUES(?,?,?,?)
		ON CONFLICT(server_id,pms_key) DO UPDATE SET rating_key=excluded.rating_key,checked_at=excluded.checked_at`,
		p.serverID, pmsKey, int64(key), s.now().Unix()); err != nil {
		return 0, err
	}
	if key == 0 {
		return 0, s.noteUnmatched(ctx, p, "in", ref, md.displayTitle(), reason)
	}
	s.clearUnmatched(ctx, p, "in", ref)
	return key, nil
}

func episodeNumbersFit(season, episode int) bool {
	return season >= 0 && season < 1000 && episode > 0 && episode < 10_000
}

func (s *Servers) keyFromMetadata(ctx context.Context, p *pmsPair, md pmsMetadata) (core.RatingKey, string, error) {
	if md.Type == "episode" {
		season, episode := int(md.ParentIndex), int(md.Index)
		if show := md.showKey(); show > 0 && episodeNumbersFit(season, episode) {
			sk, err := s.showKey(ctx, p, show)
			if err != nil {
				return 0, "", err
			}
			if key := pmsEpisodeKey(sk, season, episode); key != 0 {
				return key, "", nil
			}
		}
	}
	return s.keyFromMetadataIDs(ctx, p, md)
}

func pmsEpisodeKey(show core.RatingKey, season, episode int) core.RatingKey {
	if show.Kind() != core.KindShow || show.TMDB() <= 0 || show.TMDB() >= 100_000_000 || !episodeNumbersFit(season, episode) {
		return 0
	}
	return core.EpisodeKey(show.TMDB(), season, episode)
}

func (s *Servers) keyFromMetadataIDs(ctx context.Context, p *pmsPair, md pmsMetadata) (core.RatingKey, string, error) {
	// Held scans charge each uncached identifier match against the same
	// budget, including a parent show resolved on behalf of an episode.
	if p.items != nil {
		if p.heldLookupsRemaining == 0 {
			return 0, "", errHeldLookupDeferred
		}
		p.heldLookupsRemaining--
	}
	switch md.Type {
	case "movie":
		k, err := s.keyFromIDs(ctx, pmsIDs(md), core.TypeMovie)
		if k == 0 && err == nil {
			return 0, "no_match", nil
		}
		return k, "", err
	case "show":
		k, err := s.keyFromIDs(ctx, pmsIDs(md), core.TypeShow)
		if k == 0 && err == nil {
			return 0, "no_match", nil
		}
		return k, "", err
	case "episode":
		// The episode's own IMDb/TVDB identifiers. TMDB episode ids are not
		// Ether keys, so they are not used here.
		for _, id := range pmsIDs(md) {
			if id.source == "tmdb" || s.catalog == nil {
				continue
			}
			t, err := s.catalog.ByExternalIDForType(ctx, id.source, id.value, core.TypeEpisode)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return 0, "", err
			}
			if err == nil && t != nil && t.Key.Kind() == core.KindEpisode {
				return t.Key, "", nil
			}
		}
		return 0, "no_match", nil
	default:
		return 0, "kind", nil
	}
}

// showKey maps a PMS show to an Ether show, cached like any item.
func (s *Servers) showKey(ctx context.Context, p *pmsPair, pmsShow int64) (core.RatingKey, error) {
	if p.items != nil {
		if key, ok := p.heldShows[pmsShow]; ok {
			return key, nil
		}
		if p.heldLookupsRemaining == 0 {
			return 0, errHeldLookupDeferred
		}
		md, err := p.client.metadata(ctx, p.serverToken, pmsShow)
		var key core.RatingKey
		switch {
		case isNotFound(err):
		case err != nil:
			return 0, err
		case md.Type != "show" || int64(md.RatingKey) != pmsShow:
			return 0, errors.New("Plex returned a different show")
		default:
			key, err = s.matchHeldMetadata(ctx, p, md)
			if err != nil {
				return 0, err
			}
		}
		if p.heldShows == nil {
			p.heldShows = make(map[int64]core.RatingKey)
		}
		p.heldShows[pmsShow] = key
		return key, nil
	}
	var cached, checked int64
	err := s.db.QueryRowContext(ctx, `SELECT rating_key,checked_at FROM plexwatch_pms_item WHERE server_id=? AND pms_key=?`, p.serverID, pmsShow).Scan(&cached, &checked)
	switch {
	case err == nil && cached > 0:
		return core.RatingKey(cached), nil
	case err == nil && s.now().Sub(time.Unix(checked, 0)) < pmsNoMatchRetry:
		return 0, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}
	md, err := p.client.metadata(ctx, p.serverToken, pmsShow)
	if isNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var k core.RatingKey
	if md.Type == "show" {
		if k, err = s.keyFromIDs(ctx, pmsIDs(md), core.TypeShow); err != nil {
			return 0, err
		}
	}
	checked = s.now().Unix()
	_, err = s.db.ExecContext(ctx, `INSERT INTO plexwatch_pms_item(server_id,pms_key,rating_key,checked_at) VALUES(?,?,?,?)
		ON CONFLICT(server_id,pms_key) DO UPDATE SET rating_key=excluded.rating_key,checked_at=excluded.checked_at`,
		p.serverID, pmsShow, int64(k), checked)
	return k, err
}

type pmsID struct{ source, value string }

// pmsIDs lists external identifiers, TMDB first, then IMDb, then TVDB. It
// reads the Guid array and the legacy agent forms of the primary guid.
func pmsIDs(md pmsMetadata) []pmsID {
	raw := []string{md.GUID}
	for _, g := range md.GUIDs {
		raw = append(raw, g.ID)
	}
	var out []pmsID
	for _, want := range []struct{ source, prefix, legacy string }{
		{"tmdb", "tmdb://", "com.plexapp.agents.themoviedb://"},
		{"imdb", "imdb://", "com.plexapp.agents.imdb://"},
		{"tvdb", "tvdb://", "com.plexapp.agents.thetvdb://"},
	} {
		for _, g := range raw {
			v := ""
			switch {
			case strings.HasPrefix(g, want.prefix):
				v = strings.TrimPrefix(g, want.prefix)
			case strings.HasPrefix(g, want.legacy):
				v = strings.TrimPrefix(g, want.legacy)
			default:
				continue
			}
			if i := strings.IndexByte(v, '?'); i >= 0 {
				v = v[:i]
			}
			if v == "" || strings.Contains(v, "/") {
				continue
			}
			if want.source == "tvdb" {
				if n, err := strconv.ParseInt(v, 10, 64); err != nil || n <= 0 {
					continue
				}
			}
			out = append(out, pmsID{want.source, v})
		}
	}
	return out
}

type storedTitleCatalog interface {
	StoredTitle(ctx context.Context, key core.RatingKey) (*core.Title, error)
}

func (s *Servers) keyFromIDs(ctx context.Context, ids []pmsID, typ core.MediaType) (core.RatingKey, error) {
	stored, hasStored := s.catalog.(storedTitleCatalog)
	for _, id := range ids {
		if id.source == "tmdb" {
			n, err := strconv.ParseInt(id.value, 10, 64)
			if err != nil || n <= 0 {
				continue
			}
			k := core.MovieKey(n)
			if typ == core.TypeShow {
				k = core.ShowKey(n)
			}
			if s.catalog == nil {
				return k, nil
			}
			if hasStored {
				if st, serr := stored.StoredTitle(ctx, k); serr == nil && st != nil {
					if st.Adult {
						continue
					}
					if st.Type == typ {
						return k, nil
					}
					continue
				}
			}
			t, err := s.catalog.Get(ctx, k)
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			if err != nil {
				return 0, err
			}
			if t != nil && t.Type == typ {
				return k, nil
			}
			continue
		}
		if s.catalog == nil {
			continue
		}
		t, err := s.catalog.ByExternalIDForType(ctx, id.source, id.value, typ)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if t != nil && t.Type == typ {
			return t.Key, nil
		}
	}
	return 0, nil
}

// pmsKeyFor finds the server's item for an Ether title: a stored match
// first, then the title's verified plex:// GUID through the section guid
// filter. ok is false when the server has no such item.
func (s *Servers) pmsKeyFor(ctx context.Context, p *pmsPair, key core.RatingKey) (int64, bool, error) {
	var pmsKey int64
	err := s.db.QueryRowContext(ctx, `SELECT pms_key FROM plexwatch_pms_item WHERE server_id=? AND rating_key=? ORDER BY checked_at DESC LIMIT 1`,
		p.serverID, int64(key)).Scan(&pmsKey)
	if err == nil && pmsKey > 0 {
		return pmsKey, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	ref := key.String()
	var seen int64
	err = s.db.QueryRowContext(ctx, `SELECT seen_at FROM plexwatch_pms_unmatched WHERE server_id=? AND user_id=? AND dir='out' AND ref=?`,
		p.serverID, p.userID, ref).Scan(&seen)
	if err == nil && s.now().Sub(time.Unix(seen, 0)) < pmsNoMatchRetry {
		return 0, false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	guid := ""
	if s.guid != nil {
		guid, err = s.guid.Resolve(ctx, key)
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		if err != nil {
			guid = ""
		}
	}
	wantGUID := "plex://movie/"
	section, libType := "movie", 1
	if key.Kind() == core.KindEpisode {
		wantGUID, section, libType = "plex://episode/", "show", 4
	}
	if !strings.HasPrefix(guid, wantGUID) {
		return 0, false, s.noteUnmatched(ctx, p, "out", ref, s.localTitle(ctx, key), "no_plex_id")
	}
	if !p.sectionsLoaded {
		if p.sections, err = p.client.sections(ctx, p.serverToken); err != nil {
			return 0, false, err
		}
		p.sectionsLoaded = true
	}
	for _, sec := range p.sections {
		if sec.Type != section {
			continue
		}
		items, err := p.client.byGUID(ctx, p.serverToken, sec.Key, libType, guid)
		if err != nil {
			return 0, false, err
		}
		for _, it := range items {
			if it.GUID != guid || it.RatingKey <= 0 || !tmdbAgrees(it, key) {
				continue
			}
			if _, err := s.db.ExecContext(ctx, `INSERT INTO plexwatch_pms_item(server_id,pms_key,rating_key,checked_at) VALUES(?,?,?,?)
				ON CONFLICT(server_id,pms_key) DO UPDATE SET rating_key=excluded.rating_key,checked_at=excluded.checked_at`,
				p.serverID, int64(it.RatingKey), int64(key), s.now().Unix()); err != nil {
				return 0, false, err
			}
			s.clearUnmatched(ctx, p, "out", ref)
			return int64(it.RatingKey), true, nil
		}
	}
	return 0, false, s.noteUnmatched(ctx, p, "out", ref, s.localTitle(ctx, key), "not_on_server")
}

// tmdbAgrees rejects a movie whose own TMDB identifier names another title.
func tmdbAgrees(md pmsMetadata, key core.RatingKey) bool {
	if key.Kind() != core.KindMovie || key.Allocated() {
		return true
	}
	for _, id := range pmsIDs(md) {
		if id.source == "tmdb" {
			return id.value == strconv.FormatInt(key.TMDB(), 10)
		}
	}
	return true
}
