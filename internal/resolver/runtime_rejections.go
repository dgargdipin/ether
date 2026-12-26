package resolver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// The legacy rejections are reconsidered after the server listens, in
	// chunks; until then they stand as they did in v0.4.1, and the resolver
	// reloads them once the backfill is done (Service.reloadAfterUpgrade).
	store.Register("resolver", 25, store.BackfillPending(runtimeRejectionsBackfill))
	store.RegisterBackfill(runtimeRejectionsBackfill, "resolver", 25, runtimeRejectionsChunk, runtimeRejectionsChunk)
	store.Register("resolver_runtime_allowances", 1, `
CREATE TABLE resolver_runtime_allowances (
 rating_key BIGINT NOT NULL,
 release_id TEXT NOT NULL,
 PRIMARY KEY(rating_key, release_id)
);`)
}

const runtimeRejectionsBackfill = "resolver_runtime_rejections_backfill"

// runtimeRejectionRows is the most rejections or marks one chunk reads.
const runtimeRejectionRows = 500

// runtimeRejectionsChunk reconsiders the next range of rejections, then of
// automatic runtime marks. A retried release loses its rejection, its
// automatic runtime mark and its title's negative availability. Owner
// actions have their own durable block records and stay in force.
func runtimeRejectionsChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	var at struct {
		Marks bool   `json:"marks,omitempty"`
		Key   string `json:"key,omitempty"`
	}
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &at); err != nil {
			return "", false, err
		}
	}
	var r store.KeyRange
	var err error
	var unblock []string
	retry := map[core.RatingKey][]string{}
	if !at.Marks {
		r, err = store.NextKeyRange(ctx, tx, "resolver_rejected", "r", "rating_key,release_id", at.Key, runtimeRejectionRows)
		if err != nil {
			return "", false, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT r.rating_key, r.release_id, r.release_json FROM resolver_rejected r
WHERE `+r.Where+` AND NOT EXISTS (SELECT 1 FROM resolver_bad b WHERE b.release_id=r.release_id AND b.manual=1)
  AND NOT EXISTS (SELECT 1 FROM resolver_title_blocks b WHERE b.rating_key=r.rating_key AND b.release_id=r.release_id)`, r.Args...)
		if err != nil {
			return "", false, err
		}
		for rows.Next() {
			var key core.RatingKey
			var id, raw string
			if err := rows.Scan(&key, &id, &raw); err != nil {
				rows.Close()
				return "", false, err
			}
			var rel core.Release
			if key.Kind() == core.KindEpisode && json.Unmarshal([]byte(raw), &rel) == nil && rel.RuntimeRejection == "" {
				retry[key] = append(retry[key], id)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", false, err
		}
		for _, ids := range retry {
			for _, id := range ids {
				// A retried release's automatic runtime mark goes with it.
				marks, err := runtimeMarks(ctx, tx, `release_id=?`, id)
				if err != nil {
					return "", false, err
				}
				for _, mark := range marks {
					unblock = append(unblock, mark.id)
				}
			}
		}
	} else {
		r, err = store.NextKeyRange(ctx, tx, "resolver_bad", "b", "release_id", at.Key, runtimeRejectionRows)
		if err != nil {
			return "", false, err
		}
		marks, err := runtimeMarks(ctx, tx, r.Where, r.Args...)
		if err != nil {
			return "", false, err
		}
		for _, mark := range marks {
			if mark.key.Kind() == core.KindEpisode {
				unblock = append(unblock, mark.id)
				if _, ok := retry[mark.key]; !ok {
					retry[mark.key] = nil
				}
			}
		}
	}
	for _, id := range unblock {
		if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_bad WHERE release_id=? AND manual=0`, id); err != nil {
			return "", false, err
		}
	}
	for key, ids := range retry {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_rejected WHERE rating_key=? AND release_id=?`, int64(key), id); err != nil {
				return "", false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_availability WHERE rating_key=? AND available=0`, int64(key)); err != nil {
			return "", false, err
		}
	}
	at.Key = r.Next
	if r.Last {
		if at.Marks {
			return "", true, nil
		}
		at.Marks, at.Key = true, ""
	}
	next, err := json.Marshal(at)
	return string(next), false, err
}

type runtimeMark struct {
	id  string
	key core.RatingKey
}

// runtimeMarks reads the automatic runtime marks of resolver_bad b that
// match where.
func runtimeMarks(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]runtimeMark, error) {
	rows, err := tx.QueryContext(ctx, `SELECT b.release_id,b.rating_key,b.reason FROM resolver_bad b
WHERE `+where+` AND b.manual=0 AND b.reason LIKE '%runtime%'`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runtimeMark
	for rows.Next() {
		var mark runtimeMark
		var reason string
		if err := rows.Scan(&mark.id, &mark.key, &reason); err != nil {
			return nil, err
		}
		if strings.HasSuffix(reason, "runtime doesn't match this title") ||
			strings.HasSuffix(reason, "alternate runtime differs from this title") {
			out = append(out, mark)
		}
	}
	return out, rows.Err()
}

func (s *Service) hasRuntimeReprobe(ctx context.Context, key core.RatingKey) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.rejections[key] {
		if r.RuntimeRejection != "" && core.CanReprobeRuntime(ctx, key, r) {
			return true
		}
	}
	return false
}

type runtimeAllowanceKey struct {
	title   core.RatingKey
	release string
}

// RuntimeReleaseAllowed reports an explicit owner override for this episode
// or movie and release. Other rejection reasons still apply.
func (s *Service) RuntimeReleaseAllowed(ctx context.Context, key core.RatingKey, id string) bool {
	if key == 0 || id == "" {
		return false
	}
	if s.db != nil {
		var found int
		return s.db.QueryRowContext(ctx, `SELECT 1 FROM resolver_runtime_allowances WHERE rating_key=? AND release_id=?`, key, id).Scan(&found) == nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runtimeAllowances[runtimeAllowanceKey{key, id}]
}

// allowRuntimeRelease replaces a runtime verdict with a title-scoped override.
func (s *Service) allowRuntimeRelease(ctx context.Context, key core.RatingKey, id string) error {
	s.rejectionWriteMu.Lock()
	defer s.rejectionWriteMu.Unlock()

	if s.db != nil {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var raw string
		err = tx.QueryRowContext(ctx, `SELECT release_json FROM resolver_rejected WHERE rating_key=? AND release_id=?`, int64(key), id).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var rel core.Release
		if err == nil && json.Unmarshal([]byte(raw), &rel) == nil && rel.RuntimeRejection != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_runtime_allowances VALUES (?,?) ON CONFLICT DO NOTHING`, key, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_rejected WHERE rating_key=? AND release_id=? AND release_json=?`, int64(key), id, raw); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.loadRejectionsFor(ctx, key)
	} else {
		s.mu.Lock()
		kept := s.rejections[key][:0]
		for _, rel := range s.rejections[key] {
			if rel.ID != id || rel.RuntimeRejection == "" {
				kept = append(kept, rel)
				continue
			}
			if s.runtimeAllowances == nil {
				s.runtimeAllowances = make(map[runtimeAllowanceKey]bool)
			}
			s.runtimeAllowances[runtimeAllowanceKey{key, id}] = true
		}
		s.rejections[key] = kept
		s.mu.Unlock()
	}
	s.invalidateVersionPrechecks(key)
	s.notify("rejections:" + key.String())
	return s.forgetAvailability(ctx, key)
}

func (h *consoleAPI) allowRuntimeRelease(w http.ResponseWriter, r *http.Request) {
	key, ok := parseKey(w, r.PathValue("key"), true)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" || len(id) > 200 {
		consoleError(w, http.StatusBadRequest, "invalid", "Invalid release")
		return
	}
	if err := h.s.allowRuntimeRelease(r.Context(), key, id); err != nil {
		h.fail(w, err)
		return
	}
	h.invalidate(key)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) consoleRuntimeRejection(key core.RatingKey, rel core.Release) core.Release {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, blocked := s.titleBlocks[key][rel.ID]; blocked {
		return core.Release{}
	}
	return releaseRejection(s.rejections[key], rel)
}

// RejectRuntimeRelease records the check in History even if playback moves
// straight to an alternate without another resolver pass.
func (s *Service) RejectRuntimeRelease(ctx context.Context, t *core.Title, rel core.Release) error {
	if err := s.RejectRelease(ctx, t.Key, rel); err != nil {
		return err
	}
	candidate := CandidateTrace{
		origin:    rel.Origin,
		src:       sourceOf(rel),
		ReleaseID: rel.ID, Name: rel.Name, Indexer: rel.Indexer, IndexerID: rel.IndexerID,
		Size: rel.Size, Attempted: true, Rejected: true, Reason: rel.RuntimeRejection,
	}
	trace := Trace{
		At: s.now(), TitleKey: t.Key, ShowKey: t.EpisodeShowKey(), TitleName: consoleTitleName(t),
		Candidates: []CandidateTrace{candidate},
	}
	trace.Outcome = resolveAttemptOutcome("playback", t, trace, core.ErrReleaseRejected)
	trace.Outcome.Detail = rel.RuntimeRejection
	recordCandidateOutcomes(&trace)
	s.queueHistory(trace, nil)
	return nil
}

// ClearConsensusRuntimeRejections removes only this title's runtime verdicts
// whose measured cut agrees with the accepted runtime. Owner choices remain
// in their separate tables, and explicit rejections are never deleted here.
func (s *Service) ClearConsensusRuntimeRejections(ctx context.Context, key core.RatingKey, agrees func(time.Duration) bool) error {
	s.rejectionWriteMu.Lock()
	defer s.rejectionWriteMu.Unlock()

	pin, pinned := s.PinFor(key)
	clearVerdict := func(r core.Release) bool {
		actual, expected := r.RejectedRuntime()
		// Legacy records only identify unambiguous short cuts. A longer
		// legacy verdict could be an episode with the wrong broadcast slot.
		return actual > 0 && (r.RuntimeRejectionDuration > 0 || actual < expected) &&
			agrees(actual) && (!pinned || !nearRelease(pin.Release, r))
	}
	if s.db != nil {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		rows, err := tx.QueryContext(ctx, `SELECT release_id,release_json FROM resolver_rejected WHERE rating_key=?`, key)
		if err != nil {
			return err
		}
		type verdict struct{ id, raw string }
		var rejected []verdict
		for rows.Next() {
			var v verdict
			if err := rows.Scan(&v.id, &v.raw); err != nil {
				rows.Close()
				return err
			}
			var rel core.Release
			if json.Unmarshal([]byte(v.raw), &rel) == nil && clearVerdict(rel) {
				rejected = append(rejected, v)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(rejected) == 0 {
			return nil
		}
		for _, v := range rejected {
			if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_rejected WHERE rating_key=? AND release_id=? AND release_json=?`, key, v.id, v.raw); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.loadRejectionsFor(ctx, key)
	} else {
		s.mu.Lock()
		changed := false
		kept := s.rejections[key][:0]
		for _, rel := range s.rejections[key] {
			if clearVerdict(rel) {
				changed = true
			} else {
				kept = append(kept, rel)
			}
		}
		if changed {
			s.rejections[key] = kept
		}
		s.mu.Unlock()
		if !changed {
			return nil
		}
	}
	s.invalidateVersionPrechecks(key)
	s.notify("rejections:" + key.String())
	return s.forgetAvailability(ctx, key)
}
