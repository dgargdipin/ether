package frontend

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrProfilePINRequired     = errors.New("profile PIN required")
	ErrProfilePINIncorrect    = errors.New("incorrect profile PIN")
	ErrProfileRequestConflict = errors.New("profile switch request changed")
)

type Profile struct {
	ID          int64
	Name        string
	PINRequired bool
}

// ProfileAvatarIssuer returns artwork for an eligible switch target.
type ProfileAvatarIssuer interface {
	IssueProfileAvatar(context.Context, string, Device, int64) (Image, string, error)
}

type ProfileSwitchRequest struct {
	Credential, Key, PIN string
	Device               Device
	TargetID             int64
	Body                 []byte
	ProjectViewer        func(*Viewer) ([]byte, error)
}

type ProfileSwitchResult struct {
	AccessToken  string          `json:"accessToken"`
	RefreshToken string          `json:"refreshToken"`
	ExpiresAt    time.Time       `json:"expiresAt"`
	Viewer       json.RawMessage `json:"viewer"`
	RetiredScope string          `json:"-"`
}

type ProfileSwitchIdentity interface {
	ProfileSwitchingAvailable() bool
	ProfileCredentialCanSignIn(context.Context, string, Device) (bool, error)
	Profiles(context.Context, string, Device) (Profile, []Profile, error)
	SwitchProfile(context.Context, ProfileSwitchRequest) (ProfileSwitchResult, error)
}

// ProfileRevocations signals local committed revocations of an exact Vela
// refresh family. Callers also verify access against the durable store.
type ProfileRevocations interface {
	WatchProfileRevocation(scope string) (<-chan struct{}, func())
}

// ProfilePlaybackRetirer may release an admitted session even when its
// viewer was disabled. The broker matches the original session binding.
type ProfilePlaybackRetirer interface {
	RetireProfilePlayback(context.Context, SessionAccess, string) error
}
