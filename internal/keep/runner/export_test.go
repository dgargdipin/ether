package runner

import (
	"context"
	"testing"
)

// RecordWarnings returns the warnings since the last call.
func RecordWarnings(t *testing.T) func() []string {
	return recordWarnings(t).take
}

// TurnOnce runs one leader turn of r as node (epoch zero, the first turn of
// a term), for tests outside the package.
func TurnOnce(ctx context.Context, r Runner, node string) error {
	w := worker{store: r.Store.AsLeader(node, 0), node: node, rec: r.Reconcile, rs: &reconState{}}
	started := false
	return w.turn(ctx, &started, func() Step { return r.NewPass(w.store) }).err
}
