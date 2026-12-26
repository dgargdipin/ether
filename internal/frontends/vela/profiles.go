package vela

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

const profileRevocationPoll = 2 * time.Second

func (i *instance) profileIdentity() (frontend.ProfileSwitchIdentity, bool) {
	id, ok := i.host.Identity.(frontend.ProfileSwitchIdentity)
	return id, ok && id.ProfileSwitchingAvailable()
}

func profileWire(p frontend.Profile) object {
	id, _ := ids.GUID(ids.User, p.ID)
	var initials []rune
	for _, word := range strings.Fields(p.Name) {
		for _, r := range word {
			initials = append(initials, unicode.ToUpper(r))
			break
		}
		if len(initials) == 2 {
			break
		}
	}
	return object{"id": id, "name": p.Name, "initials": string(initials), "pinRequired": p.PINRequired}
}

func (i *instance) profiles(w http.ResponseWriter, r *http.Request) {
	id, ok := i.profileIdentity()
	if !ok {
		profileProblem(w, r, frontend.ErrNotFound)
		return
	}
	access, _ := authhdr.Bearer(r.Header.Get("Authorization"))
	active, alternatives, err := id.Profiles(r.Context(), access, requestDevice(r))
	if err != nil {
		profileProblem(w, r, err)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	profiles := make([]object, 0, len(alternatives))
	avatars, _ := i.host.ImageGrants.(frontend.ProfileAvatarIssuer)
	device := requestDevice(r)
	for _, alt := range alternatives {
		wire := profileWire(alt)
		if avatars != nil {
			img, secret, err := avatars.IssueProfileAvatar(r.Context(), access, device, alt.ID)
			if err == nil && secret != "" {
				wire["avatar"] = avatarWire(img, secret)
			}
		}
		profiles = append(profiles, wire)
	}
	activeProfile := profileWire(active)
	if viewer, _, err := i.viewer(r); err == nil && viewer.ID == active.ID {
		if avatar := i.viewerAvatar(r, viewer, access, device); avatar != nil {
			activeProfile["avatar"] = avatar
		}
	}
	send(w, http.StatusOK, object{"active": activeProfile, "switchable": profiles})
}

func (i *instance) switchProfile(w http.ResponseWriter, r *http.Request) {
	id, ok := i.profileIdentity()
	if !ok {
		profileProblem(w, r, frontend.ErrNotFound)
		return
	}
	access, _ := authhdr.Bearer(r.Header.Get("Authorization"))
	dev := requestDevice(r)
	if access == "" || dev.ID == "" {
		profileProblem(w, r, frontend.ErrUnauthorized)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	raw, bodyErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var input struct {
		ProfileID string `json:"profileId"`
		PIN       string `json:"pin"`
	}
	if key == "" || len(key) > 256 || bodyErr != nil || json.Unmarshal(raw, &input) != nil {
		profileProblem(w, r, errProfileRequest)
		return
	}
	target, err := ids.ParseGUID(ids.User, input.ProfileID)
	if err != nil {
		profileProblem(w, r, errProfileRequest)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), authMutationBound)
	defer cancel()
	result, err := id.SwitchProfile(ctx, frontend.ProfileSwitchRequest{
		Credential: access, Key: key, TargetID: target, PIN: input.PIN, Device: dev, Body: raw,
		ProjectViewer: func(v *frontend.Viewer) ([]byte, error) {
			wire, err := i.viewerPolicyWire(r.WithContext(ctx), v, dev, nil)
			if err != nil {
				return nil, err
			}
			return json.Marshal(wire)
		},
	})
	if err != nil {
		profileProblem(w, r, err)
		return
	}
	if result.RetiredScope != "" {
		i.stopProfilePlayback(ctx, result.RetiredScope)
	}
	send(w, http.StatusOK, result)
}

var errProfileRequest = errors.New("invalid profile request")

func profileProblem(w http.ResponseWriter, r *http.Request, err error) {
	status, class, code, message := http.StatusBadRequest, "request", "invalid_request", "Check the information and try again."
	retry := object{"allowed": false}
	var limited *frontend.IdentityRateLimitError
	switch {
	case errors.Is(err, errProfileRequest):
	case errors.Is(err, frontend.ErrUnauthorized):
		status, class, code, message = http.StatusUnauthorized, "auth", "authentication_failed", "Sign in again."
	case errors.Is(err, frontend.ErrProfilePINRequired):
		status, class, code, message = http.StatusForbidden, "policy", "pin_required", "Enter this profile’s PIN."
	case errors.Is(err, frontend.ErrProfilePINIncorrect):
		status, class, code, message = http.StatusForbidden, "policy", "pin_incorrect", "That PIN is incorrect."
	case errors.Is(err, frontend.ErrForbidden), errors.Is(err, frontend.ErrHouseholdProfileIneligible):
		status, class, code, message = http.StatusForbidden, "policy", "forbidden", "You do not have access to this setting."
	case errors.Is(err, frontend.ErrNotFound):
		status, class, code, message = http.StatusNotFound, "not-found", "not_found", "This is no longer available."
	case errors.Is(err, frontend.ErrProfileRequestConflict):
		status, class, code, message = http.StatusConflict, "conflict", "idempotency_conflict", "Start a new request."
	case errors.As(err, &limited):
		status, class, code, message = http.StatusTooManyRequests, "capacity", "try_again_later", "Try again in {seconds} seconds."
		seconds := strconv.FormatInt(max(1, int64((limited.RetryAfter+time.Second-1)/time.Second)), 10)
		w.Header().Set("Retry-After", seconds)
		retry = object{"allowed": true, "afterSeconds": json.Number(seconds)}
		localized := rowtext.Template(message, "seconds", seconds).Render(rowtext.Locale(requestDevice(r).Language), message)
		message = strings.ReplaceAll(localized, "{seconds}", seconds)
	default:
		status, class, code, message = http.StatusServiceUnavailable, "capacity", "resource_capacity", "The server is busy. Try again shortly."
	}
	message = rowtext.Template(message).Render(rowtext.Locale(requestDevice(r).Language), message)
	send(w, status, object{"error": object{"class": class, "code": code, "message": message, "retry": retry}})
}

func (i *instance) stopProfilePlayback(ctx context.Context, scope string) {
	i.mu.Lock()
	var matching []*playSession
	for _, s := range i.sessions {
		if s.scope == scope {
			matching = append(matching, s)
		}
	}
	i.mu.Unlock()
	for _, s := range matching {
		i.retireProfilePlayback(ctx, s)
	}
}

func (i *instance) retireProfilePlayback(ctx context.Context, s *playSession) {
	s.mu.Lock()
	if !s.ended.IsZero() || s.stopping {
		s.mu.Unlock()
		return
	}
	s.stopping = true
	viewer, device := s.accessViewer, s.accessDevice
	position := s.position
	isArchive := s.archive != nil
	info, save := s.catchUpToSave("stopped", i.catchUpNow())
	s.mu.Unlock()

	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "vela"}
	err := i.stopPlayback(ctx, access, s.id, s)
	if errors.Is(err, frontend.ErrUnauthorized) && !isArchive {
		if retire, ok := i.host.Sessions.(frontend.ProfilePlaybackRetirer); ok {
			err = retire.RetireProfilePlayback(ctx, access, s.id)
		}
	}
	if save && (err == nil || errors.Is(err, frontend.ErrNotFound)) {
		i.saveCatchUp(ctx, viewer, info, position, "stopped")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopping = false
	if err == nil || errors.Is(err, frontend.ErrNotFound) {
		s.ended = i.serverNow()
		s.clearDisconnectTimerLocked()
		s.plan["state"] = "ended"
		s.publish("ended")
		if s.stream != nil {
			s.stream()
		}
	}
}

// Database scope checks cover revocations from other nodes and the owner
// console. The request context is cancelled even if the stream is idle.
func (i *instance) watchProfileScope(parent context.Context, scope string, d frontend.Device) (context.Context, context.CancelFunc) {
	if _, ok := i.profileIdentity(); !ok {
		return parent, func() {}
	}
	grants, ok := i.host.Identity.(frontend.GrantScopes)
	if !ok {
		return parent, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	go func() {
		revoked, unwatch := i.watchProfileRevocation(scope)
		defer unwatch()

		ticker := time.NewTicker(profileRevocationPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-revoked:
				cancel()
				return
			case <-i.done():
				cancel()
				return
			case <-ticker.C:
				_, err := grants.GrantScopeCurrent(ctx, scope, d)
				if errors.Is(err, frontend.ErrUnauthorized) || errors.Is(err, frontend.ErrNotFound) {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

func (i *instance) profileCredentialCanSignIn(r *http.Request, access string) bool {
	identity, ok := i.profileIdentity()
	if !ok {
		return true
	}
	allowed, err := identity.ProfileCredentialCanSignIn(r.Context(), access, requestDevice(r))
	return err == nil && allowed
}

func (i *instance) watchProfileRevocation(scope string) (<-chan struct{}, func()) {
	if source, ok := i.host.Identity.(frontend.ProfileRevocations); ok {
		return source.WatchProfileRevocation(scope)
	}
	return nil, func() {}
}

// Disc menus own a separate engine and can keep serving a prepared stream
// even when no ordinary playback session has been opened yet.
func (i *instance) watchDiscProfile(owner frontend.DiscOwner, device frontend.Device, id string) {
	if _, ok := i.profileIdentity(); !ok || i.ctx == nil {
		return
	}
	ctx, cancel := i.watchProfileScope(i.ctx, owner.Grant, device)
	go func() {
		defer cancel()
		ticker := time.NewTicker(profileRevocationPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				if i.ctx.Err() == nil {
					stop, done := context.WithTimeout(context.Background(), authMutationBound)
					defer done()
					i.discs.Delete(stop, owner, id)
				}
				return
			case <-ticker.C:
				if _, err := i.discs.Title(owner, id); err != nil {
					return
				}
			}
		}
	}()
}
