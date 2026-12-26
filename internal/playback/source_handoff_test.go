package playback

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestGenerationHandoffDiscardsUnpublishableCandidate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		closed, stale bool
		cancel        bool
		want          error
	}{
		{name: "stopped", closed: true, want: core.ErrNotFound},
		{name: "stale", stale: true, want: core.ErrSourceChanged},
		{name: "canceled", cancel: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &session{id: "test", closed: tc.closed}
			old := &generation{sess: s, token: "old"}
			current := old
			if tc.stale {
				current = &generation{sess: s, token: "current"}
			}
			s.cur = current
			closes := 0
			next := &generation{sess: s, token: "next", sharedClose: func() error {
				closes++
				return nil
			}}
			m := &Manager{tokens: map[string]*generation{"test/next": next}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			update := func() { t.Error("rejected replacement updated the session") }
			err := m.replaceGeneration(ctx, s, old, next, "new-revision", update, update)
			if !errors.Is(err, tc.want) || s.cur != current || s.failovers != 0 || s.originalRevision != "" {
				t.Fatalf("rejected replacement changed the session: error=%v, want=%v", err, tc.want)
			}
			if _, ok := m.tokens["test/next"]; ok || closes != 1 {
				t.Fatalf("discarded candidate retained access or cleanup ran the wrong number of times: token=%t, closes=%d", ok, closes)
			}
		})
	}
}
