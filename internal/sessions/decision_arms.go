package sessions

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

const decisionDBTimeout = 5 * time.Second

// DecisionArms owns per-player decision authorization and, in a cluster, its
// publication to the peers. db is the cluster's shared database, or nil on a
// standalone server: there no other process ever reads an arm, so arms live
// in memory only. The host cancels ctx and
// joins wg before clearing its durable rows on shutdown.
type DecisionArms struct {
	ctx                context.Context
	db                 *sql.DB
	now                func() time.Time
	node               string
	log                *slog.Logger
	wg                 *sync.WaitGroup
	mu                 sync.Mutex
	decisionArms       map[string]decisionArm
	decisionWriterOnce sync.Once
	decisionWriter     chan decisionArmWrite
}

func NewDecisionArms(ctx context.Context, db *sql.DB, now func() time.Time, node string, log *slog.Logger, wg *sync.WaitGroup) *DecisionArms {
	return &DecisionArms{ctx: ctx, db: db, now: now, node: node, log: log, wg: wg}
}

func (s *DecisionArms) Expire(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, arm := range s.decisionArms {
		if now.Sub(arm.at) > 3*time.Minute {
			delete(s.decisionArms, id)
		}
	}
}

func init() {
	store.Register("plex_decision_arms", 1, `CREATE TABLE plex_decision_arms(user_id BIGINT NOT NULL,client_id TEXT NOT NULL,session_id TEXT NOT NULL,title_key BIGINT NOT NULL,expires BIGINT NOT NULL,PRIMARY KEY(user_id,client_id,session_id,title_key)); CREATE INDEX plex_decision_arms_expiry ON plex_decision_arms(expires);`)
	store.Register("plex_decision_arms", 2, `ALTER TABLE plex_decision_arms ADD COLUMN node_id TEXT NOT NULL DEFAULT ''; CREATE INDEX plex_decision_arms_node ON plex_decision_arms(node_id);`)
	store.Register("plex_decision_arms", 3, `ALTER TABLE plex_decision_arms ADD COLUMN active INTEGER NOT NULL DEFAULT 1;`)
	store.Register("plex_decision_arms", 4, `ALTER TABLE plex_decision_arms ADD COLUMN generation TEXT NOT NULL DEFAULT '';`)
	store.RegisterViewerTable("plex_decision_arms", "plex_decision_arms", "user_id", store.ViewerMergeDrop)
}

type decisionArm struct {
	user            int64
	client, session string
	items           map[core.RatingKey]bool
	generations     map[core.RatingKey]string
	probes          map[core.RatingKey]bool
	at              time.Time
}

// The public player session owns its decision state; the encoder's session=
// value is an independent delivery handle and cannot authorize another player.
func (s *DecisionArms) Arm(ctx context.Context, pr DecisionOwner, key core.RatingKey) {
	if pr.ID == "" || key == 0 {
		return
	}
	s.mu.Lock()
	if s.decisionArms == nil {
		s.decisionArms = make(map[string]decisionArm)
	}
	id := pr.ID
	a := s.decisionArms[id]
	if _, seen := a.items[key]; pr.Probe && seen && s.now().Sub(a.at) <= 3*time.Minute {
		s.mu.Unlock()
		return
	}
	if a.items == nil {
		a.items = make(map[core.RatingKey]bool)
	}
	a.user, a.client, a.session = pr.UserID, pr.ClientID, pr.SessionID
	a.items[key] = true
	if a.generations == nil {
		a.generations = make(map[core.RatingKey]string)
	}
	a.generations[key] = pr.Generation
	if pr.Probe {
		if a.probes == nil {
			a.probes = make(map[core.RatingKey]bool)
		}
		a.probes[key] = true
	} else {
		delete(a.probes, key)
	}
	a.at = s.now()
	s.decisionArms[id] = a
	s.mu.Unlock()
	if pr.Probe {
		// A HEAD skips immediate arm publication. Refresh shares it with peers.
		return
	}
	s.persistDecisionChange(ctx, pr, key, false)
}

// Rearm lets a completed decision recover its own stopped delivery. A newer
// decision may have committed on another node since the start read the stop.
func (s *DecisionArms) Rearm(ctx context.Context, pr DecisionOwner, key core.RatingKey) bool {
	if s.db == nil {
		s.Arm(ctx, pr, key)
		return true
	}
	ctx, cancel := context.WithTimeout(store.CaptureQueryAttribution(ctx).WithContext(s.ctx), decisionDBTimeout)
	defer cancel()
	now := s.now()
	result, err := s.db.ExecContext(ctx, `UPDATE plex_decision_arms SET active=1,expires=? WHERE user_id=? AND client_id=? AND session_id=? AND title_key=? AND generation=? AND active=0 AND expires>=?`, now.Add(3*time.Minute).UnixMilli(), pr.UserID, pr.ClientID, pr.SessionID, key, pr.Generation, now.UnixMilli())
	if err != nil {
		s.log.Warn("re-arm playback decision", "err", err)
		return false
	}
	n, err := result.RowsAffected()
	return err == nil && n == 1
}

func (s *DecisionArms) Armed(pr DecisionOwner, key core.RatingKey) bool {
	if pr.ID == "" {
		return false
	}
	id := pr.ID
	s.mu.Lock()
	a, ok := s.decisionArms[id]
	if ok && s.now().Sub(a.at) <= 3*time.Minute {
		active, known := a.items[key]
		generation := a.generations[key]
		armed := key == 0 || active && (pr.Generation == "" || generation == "" || generation == pr.Generation)
		if armed {
			a.at = s.now()
			s.decisionArms[id] = a
		}
		if s.db == nil && (key == 0 || known) {
			s.mu.Unlock()
			return armed
		}
	}
	s.mu.Unlock()
	if s.db == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
	defer cancel()
	query := `SELECT 1 FROM plex_decision_arms WHERE user_id=? AND client_id=? AND session_id=? AND expires>=?`
	args := []any{pr.UserID, pr.ClientID, pr.SessionID, s.now().UnixMilli()}
	if key != 0 {
		query += ` AND title_key=? AND active=1`
		args = append(args, key)
		if pr.Generation != "" {
			query += ` AND (generation=? OR generation='')`
			args = append(args, pr.Generation)
		}
	}
	query += ` LIMIT 1`
	var found int
	return s.db.QueryRowContext(ctx, query, args...).Scan(&found) == nil
}

// Current distinguishes delivery generations inside the same public player.
// A client that omits session= supplies no generation to compare. The durable
// row is authoritative across nodes, just as it is for Armed.
func (s *DecisionArms) Current(pr DecisionOwner, key core.RatingKey) bool {
	if pr.Generation == "" {
		return true
	}
	if s.db != nil {
		ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
		defer cancel()
		var generation string
		err := s.db.QueryRowContext(ctx, `SELECT generation FROM plex_decision_arms WHERE user_id=? AND client_id=? AND session_id=? AND title_key=? AND expires>=?`, pr.UserID, pr.ClientID, pr.SessionID, key, s.now().UnixMilli()).Scan(&generation)
		return err == sql.ErrNoRows || err == nil && (generation == "" || generation == pr.Generation)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.decisionArms[pr.ID]
	return !ok || s.now().Sub(a.at) > 3*time.Minute || a.generations[key] == "" || a.generations[key] == pr.Generation
}

// Stopped reports whether this delivery generation of the title was ended by
// the player's own stop. A start carrying that generation is a stale request
// from a finished playback, not a new one: it must not reopen it. Without a
// generation there is nothing to compare, so nothing is stale.
func (s *DecisionArms) Stopped(request context.Context, pr DecisionOwner, key core.RatingKey) bool {
	if pr.ID == "" || pr.Generation == "" || key == 0 {
		return false
	}
	if s.db != nil {
		ctx, cancel := context.WithTimeout(store.CaptureQueryAttribution(request).WithContext(s.ctx), decisionDBTimeout)
		defer cancel()
		var found int
		return s.db.QueryRowContext(ctx, `SELECT 1 FROM plex_decision_arms WHERE user_id=? AND client_id=? AND session_id=? AND title_key=? AND active=0 AND generation=? AND expires>=? LIMIT 1`, pr.UserID, pr.ClientID, pr.SessionID, key, pr.Generation, s.now().UnixMilli()).Scan(&found) == nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.decisionArms[pr.ID]
	if !ok || s.now().Sub(a.at) > 3*time.Minute {
		return false
	}
	active, seen := a.items[key]
	return seen && !active && a.generations[key] == pr.Generation
}

// Stopping one item clears its start/bandwidth authorization while retaining
// the session's history of having made a decision.
func (s *DecisionArms) Disarm(ctx context.Context, pr DecisionOwner, key core.RatingKey) {
	if pr.ID == "" {
		return
	}
	id := pr.ID
	s.mu.Lock()
	if a, ok := s.decisionArms[id]; ok {
		if _, seen := a.items[key]; seen && (pr.Generation == "" || a.generations[key] == "" || a.generations[key] == pr.Generation) {
			a.items[key] = false
			s.decisionArms[id] = a
		}
	}
	s.mu.Unlock()
	s.persistDecisionChange(ctx, pr, key, true)
}

type decisionArmWrite struct {
	disarm          bool
	probe           bool
	user            int64
	client, session string
	generation      string
	key             core.RatingKey
	expires         int64
	done            chan struct{}
	attribution     store.QueryAttribution
}

// Shared runtimes acknowledge publication before the request returns, so
// another node can serve the start without relying on this process's memory.
func (s *DecisionArms) persistDecisionChange(ctx context.Context, pr DecisionOwner, key core.RatingKey, disarm bool) {
	if s.db == nil {
		return
	}
	s.decisionWriterOnce.Do(func() {
		s.decisionWriter = make(chan decisionArmWrite, 64)
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.writeDecisionArms() }()
	})
	cmd := decisionArmWrite{disarm: disarm, user: pr.UserID, client: pr.ClientID, session: pr.SessionID, generation: pr.Generation, key: key, expires: s.now().Add(3 * time.Minute).UnixMilli(), done: make(chan struct{}), attribution: store.CaptureQueryAttribution(ctx)}
	select {
	case s.decisionWriter <- cmd:
	case <-s.ctx.Done():
		return
	}
	select {
	case <-cmd.done:
	case <-s.ctx.Done():
	}
}

func (s *DecisionArms) writeDecisionArms() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case first := <-s.decisionWriter:
			batch := []decisionArmWrite{first}
		drain:
			for len(batch) < 64 {
				select {
				case cmd := <-s.decisionWriter:
					batch = append(batch, cmd)
				default:
					break drain
				}
			}
			ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
			tx, err := s.db.BeginTx(first.attribution.WithContext(ctx), nil)
			if err == nil {
				for _, cmd := range batch {
					stmtCtx := cmd.attribution.WithContext(ctx)
					if cmd.disarm {
						query := `UPDATE plex_decision_arms SET active=0 WHERE user_id=? AND client_id=? AND session_id=? AND title_key=?`
						args := []any{cmd.user, cmd.client, cmd.session, cmd.key}
						if cmd.generation != "" {
							query += ` AND (generation=? OR generation='')`
							args = append(args, cmd.generation)
						}
						_, err = tx.ExecContext(stmtCtx, query, args...)
						if err != nil {
							break
						}
						continue
					}
					_, err = tx.ExecContext(stmtCtx, `INSERT INTO plex_decision_arms(user_id,client_id,session_id,title_key,expires,node_id,active,generation)
VALUES(?,?,?,?,?,?,1,?) ON CONFLICT(user_id,client_id,session_id,title_key) DO UPDATE SET
active=1,generation=excluded.generation,
expires=CASE WHEN plex_decision_arms.expires>excluded.expires THEN plex_decision_arms.expires ELSE excluded.expires END,
node_id=CASE WHEN plex_decision_arms.expires>excluded.expires THEN plex_decision_arms.node_id ELSE excluded.node_id END
WHERE plex_decision_arms.active<>1 OR plex_decision_arms.generation<>excluded.generation OR plex_decision_arms.expires<excluded.expires
OR (plex_decision_arms.expires=excluded.expires AND plex_decision_arms.node_id<>excluded.node_id)`, cmd.user, cmd.client, cmd.session, cmd.key, cmd.expires, s.node, cmd.generation)
					if err != nil {
						break
					}
				}
				// All readers check expiry. The session janitors prune
				// those rows independently of publishing a decision.
				if err == nil {
					err = tx.Commit()
				} else {
					_ = tx.Rollback()
				}
			}
			cancel()
			if err != nil {
				s.log.Warn("persist playback decision arms", "err", err)
			}
			for _, cmd := range batch {
				close(cmd.done)
			}
		}
	}
}

// The session janitor refreshes live arms and removes expired durable entries.
func (s *DecisionArms) Refresh(now time.Time) {
	if s.db == nil {
		return
	}
	s.mu.Lock()
	rows := make([]decisionArmWrite, 0, len(s.decisionArms))
	for _, arm := range s.decisionArms {
		if now.Sub(arm.at) > 3*time.Minute {
			continue
		}
		for key, active := range arm.items {
			rows = append(rows, decisionArmWrite{disarm: !active, probe: arm.probes[key], user: arm.user, client: arm.client, session: arm.session, generation: arm.generations[key], key: key, expires: arm.at.Add(3 * time.Minute).UnixMilli()})
		}
	}
	s.mu.Unlock()
	if len(rows) == 0 {
		// Nothing live to extend. Expired rows are invisible to every
		// read (expires>=now) and the broker's prune removes them, so an
		// idle cluster node begins no transaction here.
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	for _, row := range rows {
		active := 1
		if row.disarm {
			active = 0
		}
		// A HEAD may seed a missing arm, but its refresh may not change a
		// durable decision or tombstone, even if the generation matches.
		query := `INSERT INTO plex_decision_arms(user_id,client_id,session_id,title_key,expires,node_id,active,generation) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(user_id,client_id,session_id,title_key) `
		if row.probe {
			query += `DO NOTHING`
		} else {
			query += `DO UPDATE SET expires=excluded.expires,node_id=excluded.node_id WHERE plex_decision_arms.generation=excluded.generation AND plex_decision_arms.expires<excluded.expires`
		}
		if _, err = tx.ExecContext(ctx, query, row.user, row.client, row.session, row.key, row.expires, s.node, active, row.generation); err != nil {
			return
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM plex_decision_arms WHERE expires<?`, now.UnixMilli()); err != nil {
		return
	}
	if err = tx.Commit(); err != nil {
		s.log.Warn("refresh playback decision arms", "err", err)
		return
	}
}

func (s *DecisionArms) ClearOwn() {
	if s.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), decisionDBTimeout)
	defer cancel()
	// A node that published nothing has nothing to clear: look before
	// deleting, so starting or stopping an idle node writes nothing.
	var own int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM plex_decision_arms WHERE node_id=? LIMIT 1`, s.node).Scan(&own); err != nil {
		if err != sql.ErrNoRows {
			s.log.Warn("clear playback decision arms", "err", err)
		}
		return
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM plex_decision_arms WHERE node_id=?`, s.node); err != nil {
		s.log.Warn("clear playback decision arms", "err", err)
	}
}

type DecisionOwner = frontend.DecisionOwner
