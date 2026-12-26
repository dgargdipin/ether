package livetv

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

type deviceSwitchKey struct{}

var errDeviceSwitchSuperseded = errors.New("live tune superseded")

type deviceSwitch struct {
	s              *Service
	id             string
	userID         int64
	caps           core.ClientCaps
	callerHandover bool
	cancel         context.CancelCauseFunc
	previous       map[string]bool
	yielded        atomic.Bool
}

func switchConflicts(oldUser int64, old core.ClientCaps, userID int64, caps core.ClientCaps) bool {
	return oldUser == userID && old.ClientID == caps.ClientID &&
		(caps.MultiviewGroup == "" || old.MultiviewGroup != caps.MultiviewGroup || old.MultiviewTile == caps.MultiviewTile)
}

func (s *Service) beginDeviceSwitch(ctx context.Context, userID int64, caps core.ClientCaps, id string) (context.Context, *deviceSwitch) {
	ctx, cancel := context.WithCancelCause(ctx)
	tx := &deviceSwitch{s: s, id: id, userID: userID, caps: caps, callerHandover: core.LiveHandover(ctx), cancel: cancel}
	if caps.ClientID != "" {
		s.mu.Lock()
		for oldID, old := range s.deviceSwitches {
			if switchConflicts(old.userID, old.caps, userID, caps) {
				old.cancel(errDeviceSwitchSuperseded)
				delete(s.deviceSwitches, oldID)
			}
		}
		if s.deviceSwitches == nil {
			s.deviceSwitches = make(map[string]*deviceSwitch)
		}
		s.deviceSwitches[id] = tx
		s.mu.Unlock()
	}
	return context.WithValue(ctx, deviceSwitchKey{}, tx), tx
}

func (tx *deviceSwitch) abort() {
	tx.cancel(nil)
	tx.s.mu.Lock()
	delete(tx.s.deviceSwitches, tx.id)
	tx.s.mu.Unlock()
}

// lockAdmission holds the service lock on success so checking the device
// generation, counting streams and inserting the session form one operation.
func (tx *deviceSwitch) lockAdmission(ctx context.Context, u *core.User) error {
	s := tx.s
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	var replaced []*session
	if tx.caps.ClientID != "" {
		tx.previous = make(map[string]bool)
		for id, old := range s.sessions {
			if !switchConflicts(old.info.UserID, old.caps, tx.userID, tx.caps) {
				continue
			}
			// A change of multiview group ends that group immediately.
			// Replacements within the same mode can keep the old stream.
			if old.caps.MultiviewGroup != tx.caps.MultiviewGroup {
				delete(s.sessions, id)
				replaced = append(replaced, old)
				continue
			}
			tx.previous[id] = true
		}
	}
	s.mu.Unlock()
	tx.closePrevious(replaced)

	var playing []*core.PlaySession
	if s.o.Playback != nil {
		playing = s.o.Playback.Sessions()
	}
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	limit := u.StreamLimit
	if s.o.StreamLimit != nil {
		limit = s.o.StreamLimit(u)
	}
	if limit > 0 && s.activeStreamCountLocked(u.ID, tx.caps.MultiviewGroup, tx.caps.ClientID, playing, tx.previous) >= limit {
		s.mu.Unlock()
		if tx.yieldRecording(ctx, viewerCapacity{userID: u.ID}) {
			s.mu.Lock()
			if err := ctx.Err(); err != nil {
				s.mu.Unlock()
				return err
			}
			if s.activeStreamCountLocked(u.ID, tx.caps.MultiviewGroup, tx.caps.ClientID, playing, tx.previous) < limit {
				return nil
			}
			s.mu.Unlock()
		}
		return core.ErrStreamLimit
	}
	return nil
}

func (tx *deviceSwitch) reserve(ctx context.Context, admit func() error) error {
	err := admit()
	if !errors.Is(err, core.ErrStreamLimit) {
		return err
	}
	if tx.dropPrevious(ctx, "") {
		err = admit()
	}
	if errors.Is(err, core.ErrStreamLimit) && tx.yieldRecording(ctx, viewerCapacity{userID: tx.userID}) {
		return admit()
	}
	return err
}

// Break before make only when the existing reservation blocks the switch.
// Explicit handovers and tile replacements keep their old session on failure.
func (tx *deviceSwitch) dropPrevious(ctx context.Context, account string) bool {
	s := tx.s
	s.mu.Lock()
	var replaced []*session
	if ctx.Err() == nil {
		for id := range tx.previous {
			old := s.sessions[id]
			if old == nil || isHandoverLiveSession(old, tx.userID, tx.caps, tx.callerHandover) {
				continue
			}
			if account != "" {
				old.mu.Lock()
				matches := providerSourceID(old.info.Channel, old.inputSource) == account
				if serving := old.servingProviderLocked(); serving != nil {
					matches = matches || serving.active.loginKey.source == account
				}
				old.mu.Unlock()
				if !matches {
					continue
				}
			}
			delete(s.sessions, id)
			replaced = append(replaced, old)
		}
	}
	s.mu.Unlock()
	tx.closePrevious(replaced)
	return len(replaced) != 0
}

func (tx *deviceSwitch) commit(ctx context.Context, ss *session, archive *catchUpSession) error {
	s := tx.s
	s.mu.Lock()
	ss.mu.Lock()
	if err := ctx.Err(); err != nil {
		ss.mu.Unlock()
		s.mu.Unlock()
		return err
	}
	if ss.closed || s.sessions[tx.id] != ss {
		ss.mu.Unlock()
		s.mu.Unlock()
		return core.ErrNotFound
	}
	ss.ready = true
	ss.catchUp = archive
	vela := ss.velaLive
	ss.mu.Unlock()
	var replaced []*session
	for id := range tx.previous {
		if old := s.sessions[id]; old != nil && !(tx.callerHandover && isHandoverLiveSession(old, tx.userID, tx.caps, true)) {
			if vela != nil && vela.SessionID != "" {
				old.mu.Lock()
				old.velaReplaced = old.velaLive != nil && old.velaLive.SessionID == vela.SessionID
				old.mu.Unlock()
			}
			delete(s.sessions, id)
			replaced = append(replaced, old)
		}
	}
	delete(s.deviceSwitches, tx.id)
	s.mu.Unlock()
	tx.closePrevious(replaced)
	if vela != nil && vela.SessionID != "" {
		s.emitDirectVelaPlayback(ctx, ss, "SessionStarted", nil)
	}
	return nil
}

func (tx *deviceSwitch) closePrevious(replaced []*session) {
	for _, old := range replaced {
		tx.s.sessionLog(old).Info("live session superseded", "replacement_session", tx.id)
		old.closeWithReason(tx.s, false, true)
	}
	if len(replaced) != 0 {
		tx.s.notifySessionsChanged()
	}
}
