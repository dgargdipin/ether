package vela

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/writequeue"
)

func init() {
	frontend.RegisterMigration("vela_replays", 1, `CREATE TABLE vela_replays (key TEXT PRIMARY KEY, digest TEXT NOT NULL, response BLOB, expires INTEGER NOT NULL); CREATE INDEX vela_replays_expiry ON vela_replays(expires);`)
}

type savedResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func encryption(key []byte) (cipher.AEAD, error) {
	c, e := aes.NewCipher(key)
	if e != nil {
		return nil, e
	}
	return cipher.NewGCM(c)
}

// Keep public auth retries local and bound the number and size of receipts.
const (
	publicReplayLimit     = 1024
	publicReplayMaxBytes  = 16 << 10
	publicReplayRetention = 5 * time.Minute
)

func (i *instance) prunePublicReplays(now time.Time) {
	for key, entry := range i.publicReplays {
		if !entry.expires.IsZero() && !entry.expires.After(now) {
			delete(i.publicReplays, key)
		}
	}
}

// Evict the oldest completed receipt under pressure. In-flight keys stay
// reserved so concurrent retries cannot run the same auth mutation twice.
func (i *instance) makePublicReplayRoom() bool {
	if len(i.publicReplays) < publicReplayLimit {
		return true
	}
	var oldestKey string
	var oldestExpiry time.Time
	for key, entry := range i.publicReplays {
		if !entry.expires.IsZero() && (oldestExpiry.IsZero() || entry.expires.Before(oldestExpiry)) {
			oldestKey, oldestExpiry = key, entry.expires
		}
	}
	if oldestExpiry.IsZero() {
		return false
	}
	delete(i.publicReplays, oldestKey)
	return true
}

func cachePublicReplay(out *httptest.ResponseRecorder) bool {
	if out.Code < 200 || out.Code >= 300 {
		return false
	}
	size := out.Body.Len()
	for key, values := range out.Header() {
		size += len(key)
		for _, value := range values {
			size += len(value)
		}
	}
	return size <= publicReplayMaxBytes
}

// A cached refresh result must still belong to a live session when replayed.
func (i *instance) writeMutationReplay(w http.ResponseWriter, r *http.Request, d device, result savedResponse) {
	if r.Pattern == "POST /vela/v0/auth/refresh" && result.Status == http.StatusOK {
		var tokens struct {
			AccessToken string `json:"accessToken"`
		}
		if err := json.Unmarshal(result.Body, &tokens); err != nil {
			fail(w, err, r)
			return
		}
		if _, err := i.grantScope(r.Context(), tokens.AccessToken, d.neutral()); err != nil {
			fail(w, err, r)
			return
		}
	}
	for k, v := range result.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(result.Status)
	_, _ = w.Write(result.Body)
}

// Replay contract for clients. A mutation retried with the same key either
// replays the recorded outcome or runs again; it never stays unresolved:
//   - auth mutations (sign-in, refresh, pairing) finish even if the caller
//     disconnects, so a retried refresh with the same key gets the same
//     rotated tokens while that access grant and family remain live;
//   - an outcome that did not commit (cancelled, 5xx on auth, or a refusal) frees the key for the retry;
//   - while another attempt still holds the key the answer is 409
//     mutation_outcome_unknown with retry.allowed and Retry-After, at most
//     replayLease.
//
// Refresh reuse: presenting an already-rotated refresh token under a new key
// is treated as theft. identity.Grants.Refresh revokes the family and its
// current access grant and answers 401, so the device signs in again.
//
// replayLease bounds a pending claim. A claim whose owner neither recorded
// an outcome nor released it (the process died mid-mutation, or both writes
// failed) is taken over by the next request with the same key once the lease
// lapses, so no key is ever stuck. In-process duplicates are already excluded
// by i.replays while the owner runs; the lease only arbitrates crashes and
// other cluster nodes. It must exceed authMutationBound.
const replayLease = time.Minute

// replayRetention is how long a recorded outcome answers retries.
const replayRetention = 24 * time.Hour

// replaySweepEvery throttles the expired-row sweep. It runs beside the
// request that triggered it, never in front of it: the sweep takes the sqlite
// writer, and on the lab a scan here held it 6 s and timed out a refresh.
const replaySweepEvery = time.Minute

// pendingError is a claim another owner still holds. It always resolves:
// the owner records or releases it, or the lease lapses.
type pendingError struct{ retryAfter time.Duration }

func (pendingError) Error() string        { return "mutation outcome pending" }
func (pendingError) Is(target error) bool { return target == errPending }

// claim persists before admission. A pending claim makes concurrent retries
// on other nodes wait instead of admitting a duplicate; see replayLease.
func (i *instance) claim(ctx context.Context, key, digest string) (*savedResponse, bool, error) {
	if i.db == nil || i.seal == nil {
		return nil, false, errors.New("mutation persistence unavailable")
	}
	now := time.Now().UnixMilli()
	i.sweepReplays(now)
	written, e := putReplay(ctx, i.db, key, digest, nil, now+replayLease.Milliseconds(), now)
	if e != nil {
		return nil, false, e
	}
	if written {
		return nil, false, nil
	}
	var stored string
	var data []byte
	var expires int64
	e = i.db.QueryRowContext(ctx, `SELECT digest,response,expires FROM vela_replays WHERE key=?`, key).Scan(&stored, &data, &expires)
	if errors.Is(e, sql.ErrNoRows) {
		if frontend.PostgresDatabase(i.db) {
			return nil, false, pendingError{retryAfter: time.Second}
		}
		// Released between the two statements: the owner did not commit.
		return i.claim(ctx, key, digest)
	}
	if e != nil {
		return nil, false, e
	}
	if expires <= now && frontend.PostgresDatabase(i.db) {
		return nil, false, pendingError{retryAfter: time.Second}
	}
	return i.decodeReplay(key, digest, stored, data, expires, now)
}

// PostgreSQL checks for live receipts before attempting a write. The
// transaction-scoped try-lock serializes writers for a missing or expired
// key only for the duration of this statement. Ordinary reads stay lock-free.
func putReplay(ctx context.Context, db *sql.DB, key, digest string, response []byte, expires, cutoff int64) (bool, error) {
	const values = `INSERT INTO vela_replays(key,digest,response,expires) `
	const upsert = ` ON CONFLICT(key) DO UPDATE SET digest=excluded.digest,response=excluded.response,expires=excluded.expires
WHERE vela_replays.expires<=`
	if !frontend.PostgresDatabase(db) {
		res, err := db.ExecContext(ctx, values+`VALUES(?,?,?,?)`+upsert+`?`, key, digest, response, expires, cutoff)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n != 0, err
	}
	const postgres = `WITH incoming(key,digest,response,expires,cutoff) AS (
  VALUES(CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS BYTEA),CAST(? AS BIGINT),CAST(? AS BIGINT))
), candidate AS MATERIALIZED (
  SELECT * FROM incoming i WHERE NOT EXISTS (
    SELECT 1 FROM vela_replays r WHERE r.key=i.key AND r.expires>i.cutoff
  )
), admitted AS MATERIALIZED (
  SELECT * FROM candidate WHERE pg_try_advisory_xact_lock(hashtextextended(key, 3037000493))
), expired AS MATERIALIZED (
  SELECT r.key FROM vela_replays r JOIN admitted a ON a.key=r.key
  WHERE r.expires<=a.cutoff FOR UPDATE OF r NOWAIT
), written AS (` + values + `SELECT a.key,a.digest,a.response,a.expires FROM admitted a
  WHERE EXISTS (SELECT 1 FROM expired) OR NOT EXISTS (SELECT 1 FROM vela_replays r WHERE r.key=a.key)` +
		upsert + `(SELECT cutoff FROM incoming) RETURNING key
)
SELECT EXISTS (SELECT 1 FROM written),
       EXISTS (SELECT 1 FROM candidate) AND NOT EXISTS (SELECT 1 FROM admitted)`
	var written, busy bool
	err := db.QueryRowContext(ctx, postgres, key, digest, response, expires, cutoff).Scan(&written, &busy)
	if busy {
		return false, pendingError{retryAfter: time.Second}
	}
	return written, replayWriteError(err)
}

func replayWriteError(err error) error {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) && pgErr.SQLState() == "55P03" {
		return pendingError{retryAfter: time.Second}
	}
	return err
}

func (i *instance) decodeReplay(key, digest, stored string, data []byte, expires, now int64) (*savedResponse, bool, error) {
	if stored != digest {
		return nil, true, nil
	}
	if len(data) < i.seal.NonceSize() {
		wait := time.Duration(expires-now) * time.Millisecond
		if wait < time.Second {
			wait = time.Second
		}
		return nil, false, pendingError{retryAfter: wait}
	}
	plain, e := i.seal.Open(nil, data[:i.seal.NonceSize()], data[i.seal.NonceSize():], []byte(key))
	if e != nil {
		return nil, false, e
	}
	var out savedResponse
	e = json.Unmarshal(plain, &out)
	return &out, false, e
}

func (i *instance) sweepReplays(now int64) {
	last := i.replaySwept.Load()
	if now-last < replaySweepEvery.Milliseconds() || !i.replaySwept.CompareAndSwap(last, now) {
		return
	}
	db := frontend.BackgroundDatabase(i.db)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// ORDER BY expires pins the sweep to vela_replays_expiry; without it
		// the planner scanned every stored response to find nothing.
		query := `DELETE FROM vela_replays WHERE key IN (SELECT key FROM vela_replays WHERE expires<=? ORDER BY expires LIMIT 100)`
		if frontend.PostgresDatabase(db) {
			query = `DELETE FROM vela_replays WHERE key IN (
  SELECT key FROM vela_replays WHERE expires<=? ORDER BY expires LIMIT 100 FOR UPDATE SKIP LOCKED
)`
		}
		for {
			res, err := db.ExecContext(ctx, query, now)
			if err != nil {
				return
			}
			n, err := res.RowsAffected()
			if err != nil || n < 100 {
				return
			}
		}
	}()
}

// release drops a claim whose mutation did not commit, so the same key
// executes again instead of answering an outcome nobody recorded.
func (i *instance) release(ctx context.Context, key string) error {
	query := `DELETE FROM vela_replays WHERE key=? AND response IS NULL`
	if frontend.PostgresDatabase(i.db) {
		query = `DELETE FROM vela_replays WHERE key=(
  SELECT key FROM vela_replays WHERE key=? AND response IS NULL FOR UPDATE NOWAIT
)`
	}
	_, e := i.db.ExecContext(ctx, query, key)
	return e
}

// persistContext outlives the caller's connection: a client that gave up
// must still leave its key recorded or released, never pending.
func persistContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
}

func pendingProblem(w http.ResponseWriter, err error) {
	wait := replayLease
	var p pendingError
	if errors.As(err, &p) {
		wait = p.retryAfter
	}
	seconds := int((wait + time.Second - 1) / time.Second)
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	send(w, 409, object{"error": object{"class": "conflict", "code": "mutation_outcome_unknown", "message": "mutation outcome pending", "retry": object{"allowed": true, "afterSeconds": seconds}}})
}

var errPending = errors.New("mutation outcome pending")

// save records the outcome for replay until the later of until and the
// default retention.
func (i *instance) save(ctx context.Context, key string, out savedResponse, until time.Time) error {
	data, err := i.sealReplay(key, out)
	if err != nil {
		return err
	}
	if min := time.Now().Add(replayRetention); until.Before(min) {
		until = min
	}
	query := `UPDATE vela_replays SET response=?,expires=? WHERE key=?`
	if frontend.PostgresDatabase(i.db) {
		query = `UPDATE vela_replays SET response=?,expires=? WHERE key=(
  SELECT key FROM vela_replays WHERE key=? AND response IS NULL FOR UPDATE NOWAIT
)`
	}
	_, err = i.db.ExecContext(ctx, query, data, until.UnixMilli(), key)
	return err
}

func (i *instance) sealReplay(key string, out savedResponse) ([]byte, error) {
	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, i.seal.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return nil, err
	}
	return i.seal.Seal(nonce, nonce, b, []byte(key)), nil
}

type playbackReplayWrite struct {
	digest  string
	data    []byte
	expires int64
	cutoff  int64
}

func (i *instance) initPlaybackReplayWrites() {
	i.playbackReplayWrites = writequeue.New(writequeue.Options[string, playbackReplayWrite]{
		Name: "Vela playback replays", Cap: 1024, Timeout: time.Second,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Apply: func(ctx context.Context, key string, w playbackReplayWrite) error {
			_, err := putReplay(ctx, frontend.BackgroundDatabase(i.db), key, w.digest, w.data, w.expires, w.cutoff)
			return err
		},
	})
}

func playbackReplayRoute(pattern string) bool {
	switch pattern {
	case "POST /vela/v0/playback", "POST /vela/v0/titles/{id}/watch", "POST /vela/v0/sessions/{id}/commands":
		return true
	default:
		return false
	}
}

// The in-process claim in serve already serializes callers sharing a key.
// A completed receipt is replayable immediately and persisted by the outbox.
func (i *instance) serveLocalPlaybackMutation(out *httptest.ResponseRecorder, r *http.Request, device device, key, digest string) {
	ctx, cancel := persistContext(r)
	now := time.Now()
	i.sweepReplays(now.UnixMilli())
	var stored string
	var data []byte
	var expires int64
	var err error
	if pending, ok := i.playbackReplayWrites.Pending(key); ok {
		stored, data, expires = pending.digest, pending.data, pending.expires
	} else {
		err = i.db.QueryRowContext(ctx, `SELECT digest,response,expires FROM vela_replays WHERE key=? AND expires>?`, key, now.UnixMilli()).Scan(&stored, &data, &expires)
	}
	cancel()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		fail(out, err, r)
		return
	}
	if expires > now.UnixMilli() {
		saved, conflict, err := i.decodeReplay(key, digest, stored, data, expires, now.UnixMilli())
		switch {
		case errors.Is(err, errPending):
			pendingProblem(out, err)
		case err != nil:
			fail(out, err, r)
		case conflict:
			problem(out, 409, "conflict", "idempotency_conflict")
		default:
			i.writeMutationReplay(out, r, device, *saved)
		}
		return
	}
	i.mux.ServeHTTP(out, r)
	if releasable(r, out, r.Context().Err() != nil) {
		return
	}
	data, err = i.sealReplay(key, savedResponse{Status: out.Code, Header: out.Header(), Body: out.Body.Bytes()})
	if err != nil {
		slog.Warn("seal Vela playback receipt", "route", r.Pattern, "err", err)
		return
	}
	if !i.playbackReplayWrites.Enqueue(key, playbackReplayWrite{digest: digest, data: data, cutoff: now.UnixMilli(), expires: time.Now().Add(replayRetention).UnixMilli()}) {
		slog.Warn("Vela playback receipt queued after close", "route", r.Pattern)
	}
}
