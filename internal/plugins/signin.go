package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
)

const signInPrefix = "/ether/sign-in/"

type signInCallKey struct{}

var ErrSignInUnavailable = frontend.ErrIdentityUnavailable

type SignInIdentity = signinwire.SignInIdentity

func (m *Manager) VerifySignIn(ctx context.Context, pluginID, username, password string) (SignInIdentity, error) {
	return m.signIn(ctx, pluginID, "verify", signinwire.SignInVerifyRequest{Username: username, Password: password})
}

func (m *Manager) LookupSignIn(ctx context.Context, pluginID, externalID string) (SignInIdentity, error) {
	return m.signIn(ctx, pluginID, "lookup", signinwire.SignInLookupRequest{ExternalID: externalID})
}

func (m *Manager) FindSignIn(ctx context.Context, pluginID, username string) (SignInIdentity, error) {
	return m.signIn(ctx, pluginID, "find", signinwire.SignInFindRequest{Username: username})
}

func (m *Manager) signIn(ctx context.Context, pluginID, route string, input any) (SignInIdentity, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return SignInIdentity{}, ErrSignInUnavailable
	}
	ctx = context.WithValue(ctx, signInCallKey{}, true)
	resp, err := m.Call(ctx, pluginID, Request{Method: http.MethodPost, Path: signInPrefix + route, Body: body})
	var result SignInIdentity
	if err != nil || resp.Status != http.StatusOK || json.Unmarshal(resp.Body, &result) != nil {
		return SignInIdentity{}, ErrSignInUnavailable
	}
	if len(result.ExternalID) > 1024 || (result.Active && strings.TrimSpace(result.ExternalID) == "") {
		return SignInIdentity{}, ErrSignInUnavailable
	}
	return result, nil
}

func (m *Manager) SignInEnabled(ctx context.Context, id string) (bool, error) {
	record, err := m.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && record.Enabled && !record.Shadow && record.Manifest.HasCapability(CapSignIn), err
}
