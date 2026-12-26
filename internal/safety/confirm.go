package safety

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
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
	if u == nil || u.ID <= 0 {
		return nil, core.PlaybackViewerMissing
	}
	if s == nil || s.db == nil {
		return nil, core.PlaybackPolicyUnavailable
	}
	started := time.Now()
	fresh, policy, _, err := s.PageViewerPolicy(ctx, u)
	if errors.Is(err, core.ErrUnauthorized) {
		return nil, err
	}
	if err != nil {
		return confirmFallback(ctx, s.Restricted(u))
	}
	if !CanPlayWithPolicy(fresh, policy, remote, started) || !CanPlayWithPolicy(fresh, policy, remote, time.Now()) || !CanPlayWithPolicy(fresh, policy, remote, now) {
		return nil, core.PlaybackRemoteDisabled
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

// PageViewerPolicy shares durable viewer restrictions with other read-side
// projections. Authorization callers still validate the epoch before serving.
func (s *Service) PageViewerPolicy(ctx context.Context, u *core.User) (*core.User, Policy, int64, error) {
	if !reqmemo.PageSnapshot(ctx) {
		return readFreshPlayback(ctx, s.db, u)
	}
	type pagePolicy struct {
		user   *core.User
		policy Policy
		epoch  int64
	}
	snapshot, err := reqmemo.Snapshot(ctx, s.pageViewerPolicyKey(u.ID), func() (pagePolicy, error) {
		fresh, policy, epoch, err := readFreshPlayback(ctx, s.db, u)
		return pagePolicy{fresh, policy, epoch}, err
	})
	if err != nil {
		return nil, Policy{}, 0, err
	}
	merged := *u
	merged.IsOwner = snapshot.user.IsOwner
	merged.PlexRestricted = snapshot.user.PlexRestricted
	merged.StreamLimit = snapshot.user.StreamLimit
	merged.MaxContentRating = snapshot.user.MaxContentRating
	merged.AllowedLibraries = slices.Clone(snapshot.user.AllowedLibraries)
	return &merged, snapshot.policy, snapshot.epoch, nil
}

// ForgetPageViewerPolicy discards a snapshot rejected by an epoch check.
func (s *Service) ForgetPageViewerPolicy(ctx context.Context, viewerID int64) {
	reqmemo.ForgetSnapshot(ctx, s.pageViewerPolicyKey(viewerID))
}

func (s *Service) pageViewerPolicyKey(viewerID int64) string {
	return fmt.Sprintf("safety:preview:%p:%d", s, viewerID)
}

func (s *Service) confirmPlayback(ctx context.Context, u *core.User, remote bool, now time.Time, admission bool) (*core.User, error) {
	if u == nil || u.ID <= 0 {
		return nil, core.PlaybackViewerMissing
	}
	if s == nil || s.db == nil {
		return nil, core.PlaybackPolicyUnavailable
	}
	restricted := s.Restricted(u)
	if !restricted {
		epoch, err := viewerpolicy.Read(ctx, s.db)
		if err == nil {
			if merged, policy, ok := s.cachedConfirm(u.ID, epoch); ok {
				if !CanPlayWithPolicy(merged, policy, remote, now) {
					return nil, core.PlaybackRemoteDisabled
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
	started := time.Now()
	merged, policy, epoch, err := readFreshPlayback(ctx, s.db, u)
	if errors.Is(err, core.ErrUnauthorized) {
		return nil, err
	}
	if err != nil {
		return confirmFallback(ctx, restricted)
	}
	ended := time.Now()
	if !CanPlayWithPolicy(merged, policy, remote, started) || !CanPlayWithPolicy(merged, policy, remote, ended) || !CanPlayWithPolicy(merged, policy, remote, now) {
		return nil, core.PlaybackRemoteDisabled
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
		return nil, core.PlaybackPolicyUnavailable
	}
	return nil, core.ErrPolicyUnconfirmed
}

func readFreshPlayback(ctx context.Context, db *sql.DB, u *core.User) (*core.User, Policy, int64, error) {
	var active, owner, streams, restricted int
	var epoch int64
	var rating, allowed, plexSecs, raw string
	err := db.QueryRowContext(ctx, `SELECT active, is_owner, stream_limit, restricted, max_content_rating, allowed_libraries, plex_sections, COALESCE((SELECT policy FROM safety_policies WHERE user_id=auth_users.id), ''), e.generation
		FROM auth_users CROSS JOIN viewer_policy_generation e WHERE auth_users.id=? AND e.id=1`, u.ID).Scan(&active, &owner, &streams, &restricted, &rating, &allowed, &plexSecs, &raw, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Policy{}, 0, core.PlaybackViewerMissing
	}
	if err == nil && active != 1 {
		return nil, Policy{}, 0, core.PlaybackViewerInactive
	}
	if err != nil {
		return nil, Policy{}, 0, err
	}
	var policy Policy
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &policy); err != nil {
			return nil, Policy{}, 0, err
		}
		if err := policy.Validate(); err != nil {
			return nil, Policy{}, 0, err
		}
	}
	out := *u
	out.IsOwner = owner == 1
	out.PlexRestricted = restricted == 1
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
	return &out, policy, epoch, nil
}
