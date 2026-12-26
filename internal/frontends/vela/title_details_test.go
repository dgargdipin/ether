package vela

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type titleDetailSourceFake struct {
	details []frontend.TitleDetail
	pending bool
}

func (f titleDetailSourceFake) TitleDetails(context.Context, *core.Viewer, core.Title) ([]frontend.TitleDetail, bool) {
	return f.details, f.pending
}

func TestVelaTitleDetailsPendingWire(t *testing.T) {
	title := core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "A film"}
	details := []frontend.TitleDetail{{Key: "notes", Title: "Notes"}}
	for _, tc := range []struct {
		name                     string
		source                   frontend.TitleDetailSource
		wantPending, wantDetails bool
	}{
		{name: "no provider"},
		{name: "cold", source: titleDetailSourceFake{pending: true}, wantPending: true},
		{name: "partial", source: titleDetailSourceFake{details: details, pending: true}, wantDetails: true, wantPending: true},
		{name: "settled empty", source: titleDetailSourceFake{}},
		{name: "settled with details", source: titleDetailSourceFake{details: details}, wantDetails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := &instance{host: frontend.Host{
				Identity:     identityFake{},
				TitleDetails: tc.source,
				Experience: frontendtest.Experience{
					ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
						return frontend.ItemDetail{Title: title}, nil
					},
				},
			}}
			_, out := detailColdRead(t, i, title.Key, "", "")
			if pending, present := out["titleDetailsPending"]; present != tc.wantPending ||
				present && string(pending) != "true" {
				t.Errorf("titleDetailsPending = %s, present = %v", pending, present)
			}
			if _, present := out["titleDetails"]; present != tc.wantDetails {
				t.Errorf("titleDetails present = %v, want %v", present, tc.wantDetails)
			}
		})
	}
}
