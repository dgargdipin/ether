package dvd

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/dvd/render"
)

func TestMenuHighlightExpiryAndCommandUpdate(t *testing.T) {
	d, err := ParseVMGI(fixtureFiles()["VIDEO_TS/VIDEO_TS.IFO"].Data)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	v := NewVM(d, Options{Now: func() time.Time { return now }})
	if err := v.Start(false); err != nil {
		t.Fatal(err)
	}
	initial := render.PCI{VOBUStartPTM: 90000, Highlight: render.Highlight{
		Status: 1, StartPTM: 90000, EndPTM: 180000, ButtonEndPTM: 157500, ButtonCount: 1,
		ForcedSelect: 1, ForcedActivate: 1,
		Groups: []render.ButtonGroup{{Buttons: []render.Button{{Number: 1}}}},
	}}
	repeat := initial
	repeat.VOBUStartPTM = 112500
	update := render.PCI{VOBUStartPTM: 135000, Highlight: render.Highlight{
		Status: 3, ButtonCount: 1, Groups: []render.ButtonGroup{{Buttons: []render.Button{
			{Number: 1, Command: [8]byte{0x71, 0, 0, 2, 0, 5}},
		}}},
	}}
	scene := &disc.MenuScene{ID: "dvd-timeline", Buttons: []disc.MenuButton{{ID: "button-1", Number: 1}}}
	timeline := makeMenuTimeline(&render.RenderedMenu{
		Scene: scene, VOBUs: []render.VOBU{{PCI: initial}, {PCI: repeat}, {PCI: update}},
	}, render.Palette{}, render.Display43Only, time.Second, nil)
	if len(timeline.events) != 4 {
		t.Fatalf("expected one HLI page, one command change, lock and hide, got %+v", timeline.events)
	}
	timeline.epoch = now
	e := &engine{vm: v, menu: timeline.baseScene, timeline: timeline}
	if changed, err := e.advanceHighlights(); err != nil || !changed || len(e.menu.Buttons) != 1 {
		t.Fatalf("HLI start: %t, %v", changed, err)
	}
	now = now.Add(500 * time.Millisecond)
	if changed, err := e.advanceHighlights(); err != nil || changed || v.GPRM(2) != 0 {
		t.Fatalf("command-only update: %t, %v", changed, err)
	}
	now = now.Add(250 * time.Millisecond)
	if changed, err := e.advanceHighlights(); err != nil || !changed || !e.menu.Buttons[0].Disabled || v.GPRM(2) != 5 {
		t.Fatalf("force at selection expiry: %t, %v, GPRM2=%d", changed, err, v.GPRM(2))
	}
	now = now.Add(250 * time.Millisecond)
	if changed, err := e.advanceHighlights(); err != nil || !changed || len(e.menu.Buttons) != 0 || len(v.buttons) != 0 {
		t.Fatalf("HLI end: %t, %v, buttons=%v", changed, err, e.menu.Buttons)
	}
}
