package resolver

import (
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestUncachedSummaryNamesTheLimitHit(t *testing.T) {
	stored := uncachedSummary(&core.UncachedError{}, fmt.Errorf("alldebrid: %w", core.ErrStoredLimit), false)
	if !strings.Contains(stored, "holds as many items as it may store") || strings.Contains(stored, "active-download") {
		t.Fatalf("stored limit summary %q", stored)
	}
	active := uncachedSummary(&core.UncachedError{}, fmt.Errorf("real-debrid: %w", core.ErrDownloadLimit), false)
	if !strings.Contains(active, "active-download limit") {
		t.Fatalf("active limit summary %q", active)
	}
}
