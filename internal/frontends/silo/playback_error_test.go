package silo

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestDetailedPlaybackErrorRoutesTypedFailures(t *testing.T) {
	for _, err := range []error{
		core.ErrPreparing,
		core.ErrPrepareSlow,
		frontend.ErrArchiveUnstreamable,
		frontend.ErrReleaseRejected,
		frontend.ErrTrackNotFound,
		frontend.ErrSessionBusy,
	} {
		if !detailedPlaybackError(err) {
			t.Fatalf("%v should route to the detailed mapping", err)
		}
	}
	if detailedPlaybackError(errors.New("boom")) {
		t.Fatal("unknown errors keep the generic version-unavailable problem")
	}
}
