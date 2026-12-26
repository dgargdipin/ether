package newznab

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// AttemptResult can hold usable releases alongside a failure from another
// path in the same attempt.
type AttemptResult struct {
	Releases []core.Release
	Err      error
}

// Finish returns usable rows and records any missing coverage. An empty
// answer carries its failure so callers cannot treat it as a clean miss.
func (a AttemptResult) Finish(ctx context.Context) ([]core.Release, error) {
	if a.Err == nil {
		a.Err = ctx.Err()
	}
	if a.Err != nil && !core.NoteKeepMiss(ctx, a.Err) {
		core.NoteSearchIncomplete(ctx)
	}
	if a.Err != nil {
		if len(a.Releases) == 0 {
			return nil, a.Err
		}
	}
	return a.Releases, nil
}
