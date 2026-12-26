package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// Every SQLite commit-work queue is claimed by exactly one restore hook. A
// queue is a local table no dump carries, so a restore would otherwise
// replay the triggers that fill it and redo, at commit, work the dump or a
// restore hook already did for every restored row (a second membership
// rebuild moved the network presence epoch past row-by-row writes).
func TestSQLiteKeyWorkQueuesClaimedByOneRestoreHook(t *testing.T) {
	queues := store.SQLiteKeyWorkQueues()
	if len(queues) == 0 {
		t.Fatal("no SQLite key work registered")
	}
	for _, queue := range queues {
		if hooks := store.RestoreMaintainers(queue); len(hooks) != 1 {
			t.Errorf("queue %s is maintained by restore hooks %v, want exactly one", queue, hooks)
		}
	}
}
