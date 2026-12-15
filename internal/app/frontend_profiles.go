package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s surfaceIdentity) ProfileSwitchingAvailable() bool {
	return s.surface == "vela" && !s.policy.ExternalIdentity && s.grants != nil && s.grants.ProfileSwitchingAvailable()
}

func (s surfaceIdentity) Profiles(ctx context.Context, credential string, d frontend.Device) (frontend.Profile, []frontend.Profile, error) {
	if !s.ProfileSwitchingAvailable() {
		return frontend.Profile{}, nil, core.ErrUnauthorized
	}
	return s.grants.Profiles(ctx, credential, d)
}

func (s surfaceIdentity) SwitchProfile(ctx context.Context, req frontend.ProfileSwitchRequest) (frontend.ProfileSwitchResult, error) {
	if !s.ProfileSwitchingAvailable() {
		return frontend.ProfileSwitchResult{}, core.ErrUnauthorized
	}
	return s.grants.SwitchProfile(ctx, req)
}

func (s surfaceIdentity) ProfileCredentialCanSignIn(ctx context.Context, access string, d frontend.Device) (bool, error) {
	if !s.ProfileSwitchingAvailable() {
		return true, nil
	}
	return s.grants.ProfileCredentialCanSignIn(ctx, access, d)
}

func (s surfaceIdentity) WatchProfileRevocation(scope string) (<-chan struct{}, func()) {
	if !s.ProfileSwitchingAvailable() {
		return nil, func() {}
	}
	return s.grants.WatchProfileRevocation(scope)
}
