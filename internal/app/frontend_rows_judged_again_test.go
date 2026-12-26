package app

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// While titles change all the time, rows are only for a caller that judges them
// again. A change of the settings or the page refuses them to that one too.
func TestRowsOvertakenByChangedTitles(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exp := a.frontends.designerExperience
	var titles int64
	var settings uint64
	settingsMove := false
	exp.rowRevision = nil
	exp.generation = func(context.Context) (int64, error) { titles++; return titles, nil }
	exp.rowConfigGen = func() uint64 {
		if settingsMove {
			settings++
		}
		return settings
	}
	req := frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementHome, Device: frontend.Device{ID: "tv"}, Limit: 12}
	if _, err := exp.cachedRows(ctx, req, false); !errors.Is(err, frontend.ErrRowViewStale) {
		t.Fatalf("rows for an ordinary caller: %v", err)
	}
	if _, err := exp.cachedRows(core.WithRowsJudgedAgain(ctx), req, false); err != nil {
		t.Fatalf("rows for a caller that judges them again: %v", err)
	}
	exp.rowMu.Lock()
	kept := len(exp.rowCache)
	exp.rowMu.Unlock()
	if kept != 0 {
		t.Fatalf("%d overtaken results kept", kept)
	}
	settingsMove = true
	if _, err := exp.cachedRows(core.WithRowsJudgedAgain(ctx), req, false); !errors.Is(err, frontend.ErrRowViewStale) {
		t.Fatalf("rows across a changed setting: %v", err)
	}
}
