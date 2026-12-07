package experience

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type neutralLayoutTestSource struct {
	rows []core.NeutralHomeRow
	err  error
}

func TestLayoutRowsKeepsOwnerRowTitle(t *testing.T) {
	title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	rows := []frontend.Row{{
		ID: "home.trending", Title: "Producer title", Kind: "trending",
		Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &title}},
	}}
	arranged := []core.NeutralHomeRow{{ID: "home.trending", Title: "Owner title", Kind: "trending", ItemCount: 1}}
	got, err := LayoutRows(context.Background(), neutralLayoutTestSource{rows: arranged}, nil,
		frontend.RowRequest{Viewer: &core.User{ID: 1}, Placement: frontend.PlacementHome}, core.HomeSituation{}, rows)
	if err != nil || len(got) != 1 || got[0].Title != "Owner title" {
		t.Fatalf("LayoutRows title = %q, err = %v; want owner title", got[0].Title, err)
	}
}

func (s neutralLayoutTestSource) FinalizeNeutralHome(context.Context, *core.User, core.HomeSituation, string, []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	return s.rows, s.err
}

func TestArrangeNeutralHomeStableSidecars(t *testing.T) {
	rows := []core.NeutralHomeRow{{ID: "a", Title: "first"}, {ID: "b"}, {ID: "a", Title: "last"}}
	indices, err := ArrangeNeutralHome(context.Background(), neutralLayoutTestSource{rows: []core.NeutralHomeRow{{ID: "b"}, {ID: "missing"}, {ID: "a"}, {ID: "a"}}}, &core.User{}, core.HomeSituation{}, "home", rows)
	if err != nil || !reflect.DeepEqual(indices, []int{1, 2, 2}) {
		t.Fatalf("indices %v error %v", indices, err)
	}
	failure := errors.New("layout unavailable")
	if _, err := ArrangeNeutralHome(context.Background(), neutralLayoutTestSource{err: failure}, &core.User{}, core.HomeSituation{}, "home", rows); !errors.Is(err, failure) {
		t.Fatalf("layout error: %v", err)
	}
}

func TestArrangeLayoutOrderAndDuplicateIDs(t *testing.T) {
	rows := []LayoutCandidate{{ID: "a", ItemCount: 2}, {ID: "b", ItemCount: 4, Purpose: core.RowPurpose("continue")}, {ID: "a", ItemCount: 7}}
	got, err := ArrangeLayout(rows, func(input []LayoutCandidate) ([]string, error) {
		if len(input) != 3 || input[1].ItemCount != 4 || input[1].Purpose != core.RowPurpose("continue") {
			t.Fatal("rendered counts not passed to layout")
		}
		return []string{"b", "missing", "a", "a"}, nil
	})
	if err != nil || !reflect.DeepEqual(got, []int{1, 2, 2}) {
		t.Fatalf("indices %v, error %v", got, err)
	}
}

func TestArrangeLayoutPropagatesFailure(t *testing.T) {
	failure := errors.New("layout failed")
	got, err := ArrangeLayout(nil, func([]LayoutCandidate) ([]string, error) { return nil, failure })
	if got != nil || !errors.Is(err, failure) {
		t.Fatalf("indices %v, error %v", got, err)
	}
}

type tabLayoutTestSource struct {
	section string
}

func (s *tabLayoutTestSource) FinalizeNeutralHome(_ context.Context, _ *core.User, _ core.HomeSituation, section string, rows []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	s.section = section
	return rows, nil
}

func TestLayoutRowsUsesExplicitLibraryTab(t *testing.T) {
	layout := &tabLayoutTestSource{}
	req := frontend.RowRequest{Placement: frontend.PlacementLibrary, ViewID: "7", Tab: "discover"}
	if _, err := LayoutRows(t.Context(), layout, nil, req, core.HomeSituation{}, nil); err != nil {
		t.Fatal(err)
	}
	if want := string(core.LibraryPage(7, "discover")); layout.section != want {
		t.Fatalf("section = %q, want %q", layout.section, want)
	}
}
