package safety

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// ConfirmPlayback reads membership and safety policy from one snapshot.
// Restricted viewers fail closed when the store is unavailable.
// Unrestricted viewers return ErrPolicyUnconfirmed so cached playback can continue.
// Unrestricted viewers can reuse the snapshot while its epoch is current.
func (s *Service) ConfirmPlayback(ctx context.Context, u *core.User, remote bool, now time.Time) (*core.User, error) {
	return s.confirmPlayback(ctx, u, remote, now, false)
}

// ConfirmAdmission adds the time limits (bedtime, allowed hours, daily watch
// time, episodes in a row) only when starting a new item or tuning a channel.
func (s *Service) ConfirmAdmission(ctx context.Context, u *core.User, remote bool, now time.Time) (*core.User, error) {
	return s.confirmPlayback(ctx, u, remote, now, true)
}

// PreviewPlayback reads the policy from one statement snapshot. A preview
// creates no admission or session. Playback checks current policy again when
// it opens the source.
func (s *Service) PreviewPlayback(ctx context.Context, u *core.User, remote bool, now time.Time, admission bool) (*core.User, error) {
	if s == nil || s.db == nil || u == nil || u.ID <= 0 {
		return nil, core.ErrUnauthorized
	}
	started := time.Now()
	fresh, policy, err := readFreshPlayback(ctx, s.db, u)
	if errors.Is(err, core.ErrUnauthorized) {
		return nil, err
	}
	if err != nil {
		return confirmFallback(ctx, s.Restricted(u))
	}
	if !CanPlayWithPolicy(fresh, policy, remote, started) || !CanPlayWithPolicy(fresh, policy, remote, time.Now()) || !CanPlayWithPolicy(fresh, policy, remote, now) {
		return nil, core.ErrUnauthorized
	}
	if admission {
		if err := CheckBedtime(fresh, policy, now); err != nil {
			return nil, err
		}
		if err := s.CheckWatchTime(ctx, fresh, policy, now); err != nil {
			return nil, err
		}
	}
	return fresh, nil
}

func (s *Service) confirmPlayback(ctx context.Context, u *core.User, remote bool, now time.Time, admission bool) (*core.User, error) {
	if s == nil || s.db == nil || u == nil || u.ID <= 0 {
		return nil, core.ErrUnauthorized
	}
	restricted := s.Restricted(u)
	if !restricted {
		epoch, err := viewerpolicy.Read(ctx, s.db)
		if err == nil {
			if merged, policy, ok := s.cachedConfirm(u.ID, epoch); ok {
				if !CanPlayWithPolicy(merged, policy, remote, now) {
					return nil, core.ErrUnauthorized
				}
				if admission {
					if err := CheckBedtime(merged, policy, now); err != nil {
						return nil, err
					}
					if err := s.CheckWatchTime(ctx, merged, policy, now); err != nil {
						return nil, err
					}
				}
				return merged, nil
			}
		}
	}
	var opts *sql.TxOptions
	if store.DialectOf(s.db) == store.SQLite {
		// The SQLite driver starts a deferred transaction for ReadOnly even
		// on our immediate DSN. The epoch SELECT establishes the snapshot
		// shared by the membership and safety policy reads.
		opts = &sql.TxOptions{ReadOnly: true}
	}
	for attempt := 0; attempt < 8; attempt++ {
		tx, err := s.db.BeginTx(ctx, opts)
		if err != nil {
			return confirmFallback(ctx, restricted)
		}
		var epoch int64
		if err := tx.QueryRowContext(ctx, `SELECT generation FROM viewer_policy_epoch WHERE id=1`).Scan(&epoch); err != nil {
			_ = tx.Rollback()
			return confirmFallback(ctx, restricted)
		}
		started := time.Now()
		if opts == nil {
			err = viewerpolicy.Fence(ctx, s.db, tx, epoch)
			if errors.Is(err, viewerpolicy.ErrChanged) {
				_ = tx.Rollback()
				continue
			}
			if err != nil {
				_ = tx.Rollback()
				return confirmFallback(ctx, restricted)
			}
		}
		merged, policy, err := readFreshPlayback(ctx, tx, u)
		if errors.Is(err, core.ErrUnauthorized) {
			_ = tx.Rollback()
			return nil, err
		}
		if err != nil {
			_ = tx.Rollback()
			return confirmFallback(ctx, restricted)
		}
		if err := tx.Commit(); err != nil {
			return confirmFallback(ctx, restricted)
		}
		ended := time.Now()
		if !CanPlayWithPolicy(merged, policy, remote, started) || !CanPlayWithPolicy(merged, policy, remote, ended) || !CanPlayWithPolicy(merged, policy, remote, now) {
			return nil, core.ErrUnauthorized
		}
		if !s.Restricted(merged) {
			s.storeConfirm(merged.ID, epoch, merged, policy)
		}
		if admission {
			if err := CheckBedtime(merged, policy, now); err != nil {
				return nil, err
			}
			if err := s.CheckWatchTime(ctx, merged, policy, now); err != nil {
				return nil, err
			}
		}
		return merged, nil
	}
	return confirmFallback(ctx, restricted)
}

func (s *Service) cachedConfirm(id, epoch int64) (*core.User, Policy, bool) {
	s.playbackMu.Lock()
	defer s.playbackMu.Unlock()
	hit, ok := s.playbackEpoch[id]
	if !ok || hit.epoch != epoch {
		return nil, Policy{}, false
	}
	user := hit.user
	user.AllowedLibraries = append([]core.LibraryID(nil), hit.user.AllowedLibraries...)
	return &user, hit.policy, true
}

func (s *Service) storeConfirm(id, epoch int64, user *core.User, policy Policy) {
	if user == nil {
		return
	}
	stored := *user
	stored.AllowedLibraries = append([]core.LibraryID(nil), user.AllowedLibraries...)
	s.playbackMu.Lock()
	defer s.playbackMu.Unlock()
	if s.playbackEpoch == nil {
		s.playbackEpoch = map[int64]playbackConfirm{}
	}
	s.playbackEpoch[id] = playbackConfirm{epoch: epoch, user: stored, policy: policy}
}

func confirmFallback(ctx context.Context, restricted bool) (*core.User, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if restricted {
		return nil, core.ErrUnauthorized
	}
	return nil, core.ErrPolicyUnconfirmed
}

type playbackPolicyReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readFreshPlayback(ctx context.Context, db playbackPolicyReader, u *core.User) (*core.User, Policy, error) {
	var active, owner, streams int
	var rating, allowed, plexSecs, raw string
	err := db.QueryRowContext(ctx, `SELECT active, is_owner, stream_limit, max_content_rating, allowed_libraries, plex_sections, COALESCE((SELECT policy FROM safety_policies WHERE user_id=auth_users.id), '') FROM auth_users WHERE id=?`, u.ID).Scan(&active, &owner, &streams, &rating, &allowed, &plexSecs, &raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && active != 1) {
		return nil, Policy{}, core.ErrUnauthorized
	}
	if err != nil {
		return nil, Policy{}, err
	}
	var policy Policy
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &policy); err != nil {
			return nil, Policy{}, err
		}
		if err := policy.Validate(); err != nil {
			return nil, Policy{}, err
		}
	}
	out := *u
	out.IsOwner = owner == 1
	out.StreamLimit = streams
	out.MaxContentRating = rating
	var sections []core.LibraryID
	var plex []int
	_ = json.Unmarshal([]byte(allowed), &sections)
	_ = json.Unmarshal([]byte(plexSecs), &plex)
	if len(sections) == 0 && len(plex) > 0 && !out.IsOwner {
		// Plex section id == LibraryID.
		for _, sec := range plex {
			sections = append(sections, core.LibraryID(sec))
		}
	}
	out.AllowedLibraries = append([]core.LibraryID(nil), sections...)
	return &out, policy, nil
}
