package availability

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// The source-suitability stamp ignores the node-local streaming
// parallelism, so switching a node to the Fast profile (or nodes with
// different speeds) does not invalidate stored verdicts.
func TestSettingsPolicyIgnoresStreamParallelism(t *testing.T) {
	a := config.Defaults(t.TempDir())
	b := a
	b.Usenet.ReadAheadParallel, b.Usenet.ReadParallel, b.Usenet.PrefetchParallel, b.Usenet.PrefetchSharePercent = 32, 32, 16, 50
	if settingsPolicy(a) != settingsPolicy(b) {
		t.Fatal("changing the streaming parallelism changed the suitability stamp")
	}
	b.Usenet.LoadMode = config.UsenetLoadBalanced
	if settingsPolicy(a) == settingsPolicy(b) {
		t.Fatal("a shared Usenet setting no longer changes the suitability stamp")
	}
}
