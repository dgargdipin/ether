package plugins

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKindLibraryWhen(t *testing.T) {
	m := contentManifest()
	m.Ether.Contributes.MediaKinds[0].Library.When = &core.Schedule{Dates: []core.DateRange{{From: "04-01", To: "04-01", Yearly: true}}}
	if err := m.Validate(); err != nil {
		t.Fatalf("library.when on April 1 rejected: %v", err)
	}
	lib := m.Ether.Contributes.MediaKinds[0].Library
	if !lib.OpenAt(time.Date(2027, 4, 1, 12, 0, 0, 0, time.Local)) {
		t.Fatal("library should be open on April 1")
	}
	if lib.OpenAt(time.Date(2027, 4, 2, 0, 0, 0, 0, time.Local)) {
		t.Fatal("library should be closed on April 2")
	}
	if (KindLibraryDecl{Name: "Always"}).OpenAt(time.Date(2027, 4, 2, 0, 0, 0, 0, time.Local)) != true {
		t.Fatal("a library without when is always open")
	}

	// The manifest field decodes from JSON the way plugins write it.
	var decl KindLibraryDecl
	if err := json.Unmarshal([]byte(`{"name":"CornHub","when":{"dates":[{"from":"04-01","to":"04-01","yearly":true}]}}`), &decl); err != nil {
		t.Fatal(err)
	}
	if decl.When == nil || len(decl.When.Dates) != 1 || !decl.When.Dates[0].Yearly {
		t.Fatalf("when not decoded: %+v", decl.When)
	}

	bad := contentManifest()
	bad.Ether.Contributes.MediaKinds[0].Library.When = &core.Schedule{Months: []int{13}}
	err := bad.Validate()
	if err == nil {
		t.Fatal("month 13 accepted")
	}
	found := false
	for _, f := range err.(*ValidationError).Fields {
		if strings.Contains(f.Field, ".library.when") {
			found = true
		}
	}
	if !found {
		t.Fatalf("want a .library.when field error, got %v", err)
	}
}
