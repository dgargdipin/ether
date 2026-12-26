package debrid

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// settleRemovals waits until the claim writer drained and every deferred
// removal decision of s finished, then drains the writer again.
func settleRemovals(t *testing.T, s *claimScope) {
	t.Helper()
	if s == nil {
		return
	}
	flushClaims(t, s.w)
	s.removals.Wait()
	flushClaims(t, s.w)
}

// withClaims gives req the claim scope every acquisition through the
// service has (a working record, this installation), so the removal rule
// can prove the add's own item; settle ends the acquisition's claims and
// waits for any removal it deferred.
func withClaims(t *testing.T, req AcquireRequest, kind string) (AcquireRequest, func(*Acquired, error)) {
	t.Helper()
	scope := claimTestScope(store.OpenTest(t), kind, req.CachedOnly)
	if !req.CachedOnly {
		scope.purpose = purposeDownload
	}
	req.claims = scope
	return req, func(acq *Acquired, err error) {
		scope.settle(acq, err)
		settleRemovals(t, scope)
	}
}
