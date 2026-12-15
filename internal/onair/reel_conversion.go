package onair

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func (s *Service) localClipPath(c ReelClip) string {
	name := "reel-" + c.ID
	if c.NormalizedKey != "" {
		name += "-" + c.NormalizedKey
	}
	return filepath.Join(s.o.Dir, name+".mp4")
}

// Persisted conversions enter the same lane whether requested by an upload,
// settings change, repair, or restart. Overflow feeds the bounded ready queue.
func (s *Service) queueLocalClip(ref clipRef) {
	hash := "reel-" + ref.clip
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending[hash] {
		return
	}
	s.pending[hash] = true
	s.clipBacklog = append(s.clipBacklog, renderJob{Hash: hash, localClip: &ref})
	s.fillClipQueueLocked()
}

func (s *Service) fillClipQueueLocked() {
	for len(s.clipBacklog) > 0 {
		select {
		case s.clipJobs <- s.clipBacklog[0]:
			s.clipBacklog[0] = renderJob{}
			s.clipBacklog = s.clipBacklog[1:]
		default:
			return
		}
	}
	s.clipBacklog = nil
}

func (s *Service) resumeConversions() {
	rows, err := s.db.QueryContext(s.ctx, "SELECT reel_id,data FROM onair_reel_clips WHERE status='converting' ORDER BY created_at,id")
	if err != nil {
		s.o.Logger.Warn("could not resume reel conversions", "error", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var ref clipRef
		var raw string
		var c ReelClip
		if rows.Scan(&ref.reel, &raw) == nil && json.Unmarshal([]byte(raw), &c) == nil && !c.Link {
			ref.clip = c.ID
			s.queueLocalClip(ref)
		}
	}
	if err := rows.Err(); err != nil {
		s.o.Logger.Warn("could not resume all reel conversions", "error", err)
	}
}

func (s *Service) processLocalClip(j renderJob) {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	s.mu.Lock()
	s.fillClipQueueLocked()
	s.activeCancel = cancel
	s.activeHash = j.Hash
	if len(s.liveJobs) > 0 {
		cancel()
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.activeCancel = nil
		s.activeHash = ""
		s.mu.Unlock()
	}()
	ref := *j.localClip
	c, err := s.reelClip(s.ctx, ref.reel, ref.clip)
	if err != nil || c.Link || c.Status != "converting" {
		s.clipMu.Lock()
		// A Save may have requested conversion since the initial read.
		c, err = s.reelClip(s.ctx, ref.reel, ref.clip)
		s.clearLocalJob(ref)
		if err == nil && !c.Link && c.Status == "converting" {
			s.queueLocalClip(ref)
		}
		s.clipMu.Unlock()
		return
	}
	_ = s.convertClip(ctx, ref.reel, c)
}

func (s *Service) clearLocalJob(ref clipRef) {
	s.mu.Lock()
	delete(s.pending, "reel-"+ref.clip)
	s.mu.Unlock()
}

func (s *Service) convertClip(parent context.Context, reel string, c ReelClip) error {
	r, _ := s.reelSettings(s.ctx, reel)
	plan := s.clipPlan(r.LoudnessMatch, r.TrimSilence)
	key := plan.key("upload:" + c.SourceDigest)
	dur, staged, err := s.renderLocalClip(parent, reel, c, plan)
	if staged != "" {
		defer os.Remove(staged)
	}
	ref := clipRef{reel, c.ID}
	changed, err := s.completeLocalClip(parent, ref, key, staged, dur, err)
	if changed {
		s.notifyReelsChanged(s.ctx)
	}
	return err
}

func (s *Service) renderLocalClip(parent context.Context, reel string, c ReelClip, plan normalizationPlan) (time.Duration, string, error) {
	if err := s.o.OperatorPolicy.Require(operatorpolicy.VideoEncode); err != nil {
		return 0, "", err
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
	defer cancel()
	if s.o.Acquire != nil {
		acquired, release, err := s.o.Acquire(ctx)
		if err != nil {
			return 0, "", err
		}
		defer release()
		ctx = acquired
	}
	source, err := s.assetPath(ctx, c.SourceDigest)
	if err != nil {
		return 0, "", err
	}
	file, err := os.CreateTemp(s.o.Dir, ".reel-*.mp4")
	if err != nil {
		return 0, "", err
	}
	staged := file.Name()
	_ = file.Close()
	dur, err := s.normalizeClipFile(ctx, plan, c.SourceDigest, source, staged, func(pct float64) {
		s.clipMu.Lock()
		defer s.clipMu.Unlock()
		current, err := s.reelClip(ctx, reel, c.ID)
		if err == nil && current.Status == "converting" {
			current.Progress = pct
			_ = s.setClip(ctx, reel, current)
		}
	})
	if err == nil {
		_, err = nonemptyClipFile(staged)
	}
	return dur, staged, err
}

func (s *Service) completeLocalClip(parent context.Context, ref clipRef, key, staged string, dur time.Duration, failure error) (bool, error) {
	s.clipMu.Lock()
	defer s.clipMu.Unlock()
	s.clearLocalJob(ref)
	if s.ctx.Err() != nil {
		return false, s.ctx.Err()
	}
	c, err := s.reelClip(s.ctx, ref.reel, ref.clip)
	if err != nil {
		if failure != nil {
			return false, failure
		}
		return false, err
	}
	if c.Link || c.Status != "converting" {
		return false, failure
	}
	r, err := s.reelSettings(s.ctx, ref.reel)
	if err != nil {
		return false, err
	}
	plan := s.clipPlan(r.LoudnessMatch, r.TrimSilence)
	if plan.key("upload:"+c.SourceDigest) != key || parent.Err() != nil {
		s.queueLocalClip(ref)
		return false, failure
	}
	oldPath := s.localClipPath(c)
	if failure == nil {
		next := c
		next.NormalizedKey = key
		next.Status, next.Error, next.Progress = "ready", "", 100
		next.DurationMS = dur.Milliseconds()
		path := s.localClipPath(next)
		if failure = os.Rename(staged, path); failure == nil {
			publish := s.setClip
			if c.Replacing != "" {
				publish = s.finishReplacement
			}
			if err := publish(s.ctx, ref.reel, next); err != nil {
				if path != oldPath {
					_ = os.Remove(path)
				}
				if c.Replacing == "" {
					return false, err
				}
				failure = err
			} else {
				s.mu.Lock()
				s.reelReady[c.ID] = path
				s.mu.Unlock()
				if path != oldPath {
					_ = os.Remove(oldPath)
				}
				return true, nil
			}
		}
	}
	s.o.Logger.Warn("reel clip conversion failed", "clip", c.ID, "error", failure)
	c.Status, c.Error, c.Progress = "error", clipConversionProblem(failure), 0
	return false, errors.Join(failure, s.setClip(s.ctx, ref.reel, c))
}

// requestLocalClip repairs missing media only in response to playback or preview demand.
func (s *Service) requestLocalClip(ctx context.Context, ref clipRef, manual bool) (ReelClip, error) {
	s.clipMu.Lock()
	defer s.clipMu.Unlock()
	c, err := s.reelClip(ctx, ref.reel, ref.clip)
	if err != nil || c.Link {
		return c, err
	}
	path := s.localClipPath(c)
	if c.DurationMS > 0 {
		if _, err := nonemptyClipFile(path); err == nil {
			s.mu.Lock()
			s.reelReady[c.ID] = path
			s.mu.Unlock()
			c.Cached = true
			return c, nil
		}
	}
	s.mu.Lock()
	delete(s.reelReady, c.ID)
	s.mu.Unlock()
	if c.Status == "error" && !manual {
		return c, nil
	}
	if err := s.o.OperatorPolicy.Require(operatorpolicy.VideoEncode); err != nil {
		return c, err
	}
	if s.ctx.Err() != nil || (s.o.Enabled != nil && !s.o.Enabled()) {
		return c, fmt.Errorf("Video preparation is paused.")
	}
	if c.Status != "converting" {
		c.Status, c.Error, c.Progress = "converting", "", 0
		if err := s.setClip(ctx, ref.reel, c); err != nil {
			return c, err
		}
	}
	s.queueLocalClip(ref)
	return c, nil
}
