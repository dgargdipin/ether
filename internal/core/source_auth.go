package core

import "errors"

// ErrSourceAuth is safe to return to a playback client.
var ErrSourceAuth = errors.New("Playback unavailable")

// SourceAuthError identifies the indexer for owner diagnostics.
type SourceAuthError struct {
	Indexer string
}

func (e *SourceAuthError) Error() string { return ErrSourceAuth.Error() }
func (e *SourceAuthError) Unwrap() error { return ErrSourceAuth }
