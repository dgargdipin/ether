package mediabrowser

import (
	"errors"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// A failed backend lookup does not establish that a saved login was
// rejected. The host marks store outages as ErrIdentityUnavailable.
func temporaryIdentityFailure(err error) bool {
	if err == nil || errors.Is(err, frontend.ErrUnauthorized) || errors.Is(err, frontend.ErrNotFound) ||
		errors.Is(err, frontend.ErrRateLimited) {
		return false
	}
	return errors.Is(err, frontend.ErrIdentityUnavailable)
}
