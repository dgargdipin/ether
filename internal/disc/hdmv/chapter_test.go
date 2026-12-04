package hdmv

import (
	"context"
	"math"
	"testing"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/iso"
)

const (
	moveImm    = 0x50400001 // GPR[dst] = immediate
	equalImm   = 0x48400200 // run the next command when GPR[dst] == immediate
	notEqual   = 0x48400300 // run the next command when GPR[dst] != immediate
	playItem   = 0x42c10000 // PlayPLatPI
	gotoOpcode = 0x20810000
)

// insertionDisc mirrors the navigation of a concert disc whose chapter menu
// broke on a top-menu start: First Play marks the warning as shown (GPR5) and
// asks for the menu intro (GPR17); a chapter routes back through the warning
// when GPR5 is unset.
func insertionDisc(firstPlay [][12]byte) fixtureSource {
	objects := fixtureObjects([]byte{0, 0, 0x80, 0},
		firstPlay,
		[][12]byte{ // top menu: intro (PlayItem 0) once, then the loop (PlayItem 1)
			rawCommand(equalImm, 17, 1), rawCommand(playItem, 100, 0), rawCommand(playItem, 100, 1),
		},
		[][12]byte{ // title 1: the chapter target
			rawCommand(notEqual, 5, 1), rawCommand(jumpObject, 3, 0), rawCommand(playMark, 0, 1),
		},
		[][12]byte{ // warning, then the top menu
			rawCommand(equalImm, 5, 1), rawCommand(jumpTitle, 0, 0),
			rawCommand(playList, 200, 0), rawCommand(moveImm, 5, 1), rawCommand(jumpTitle, 0, 0),
		},
	)
	return fixtureSource{
		"BDMV/index.bdmv":          {Data: fixtureIndex()},
		"BDMV/MovieObject.bdmv":    {Data: objects},
		"BDMV/PLAYLIST/00000.mpls": {Data: fixturePlaylist(3, 3)},
		"BDMV/PLAYLIST/00100.mpls": {Data: fixturePlaylist(1, 3)},
		"BDMV/PLAYLIST/00200.mpls": {Data: fixturePlaylist(3)},
		"BDMV/STREAM/00001.m2ts":   {Data: fixtureIG(false, rawCommand(jumpTitle, 1, 0))},
	}
}

func startInsertionDisc(t *testing.T, src fixtureSource, start string) (*Engine, disc.DiscState, *[]disc.PlaybackTarget) {
	t.Helper()
	e := New().(*Engine)
	t.Cleanup(func() { _ = e.Close() })
	targets := new([]disc.PlaybackTarget)
	d := disc.Disc{Source: src, Request: disc.DiscSessionRequest{Start: start},
		Asset: func(string, []byte) (string, error) { return "/png", nil },
		Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			*targets = append(*targets, target)
			return disc.PlaybackPlan{"playlist": *target.Playlist}, nil
		},
	}
	state, err := e.Start(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	return e, state, targets
}

func TestTopMenuStartRunsFirstPlaySoChaptersPlay(t *testing.T) {
	firstPlay := [][12]byte{rawCommand(moveImm, 5, 0), rawCommand(moveImm, 17, 1), rawCommand(jumpObject, 3, 0)}
	e, menu, targets := startInsertionDisc(t, insertionDisc(firstPlay), "topMenu")
	// The intro was skipped, not shown, and the menu opens on its authored intro item.
	if menu.Mode != disc.Scene || len(*targets) != 1 || *(*targets)[0].Playlist != 100 || (*targets)[0].StartSeconds != 0 || !(*targets)[0].Menu {
		t.Fatalf("top menu = %+v, targets %+v", menu, *targets)
	}
	if e.vm.GPR[5] != 1 || e.vm.GPR[17] != 1 {
		t.Fatalf("First Play registers were not applied: GPR5=%d GPR17=%d", e.vm.GPR[5], e.vm.GPR[17])
	}
	play, err := e.Input(t.Context(), disc.DiscInput{Action: "activate", Button: "b1"})
	if err != nil || play.Mode != disc.Play || len(*targets) != 2 {
		t.Fatalf("chapter = %+v, %v, targets %+v", play, err, *targets)
	}
	// PlayPLatMK(0, mark 1): mark 1 is 1 s into PlayItem 1, which starts at 2 s.
	if got := (*targets)[1]; *got.Playlist != 0 || got.StartSeconds != 3 || got.Menu {
		t.Fatalf("chapter target %+v", got)
	}
}

func TestTopMenuStartKeepsFirstPlayRegistersWhenIntroNeverEnds(t *testing.T) {
	firstPlay := [][12]byte{rawCommand(moveImm, 5, 1), rawCommand(moveImm, 17, 1), rawCommand(playList, 200, 0), rawCommand(gotoOpcode, 2, 0)}
	e, menu, targets := startInsertionDisc(t, insertionDisc(firstPlay), "topMenu")
	if menu.Mode != disc.Scene || len(*targets) != 1 || *(*targets)[0].Playlist != 100 || (*targets)[0].StartSeconds != 0 {
		t.Fatalf("top menu = %+v, targets %+v", menu, *targets)
	}
	if e.vm.PSR[psrTitle] != TopMenuTitle || e.vm.GPR[5] != 1 {
		t.Fatalf("PSR4=%d GPR5=%d", e.vm.PSR[psrTitle], e.vm.GPR[5])
	}
}

func TestFirstPlayStartStillPlaysTheIntro(t *testing.T) {
	firstPlay := [][12]byte{rawCommand(moveImm, 5, 0), rawCommand(moveImm, 17, 1), rawCommand(jumpObject, 3, 0)}
	e, state, targets := startInsertionDisc(t, insertionDisc(firstPlay), "firstPlay")
	if state.Mode != disc.Play || len(*targets) != 1 || *(*targets)[0].Playlist != 200 {
		t.Fatalf("first play = %+v, targets %+v", state, *targets)
	}
	menu, err := e.Input(t.Context(), disc.DiscInput{Action: "playback", Event: "ended"})
	if err != nil || menu.Mode != disc.Scene || len(*targets) != 2 || *(*targets)[1].Playlist != 100 || (*targets)[1].StartSeconds != 0 {
		t.Fatalf("menu = %+v, %v, targets %+v", menu, err, *targets)
	}
}

// The marks below are the concert disc's: a 3 s lead-in clip followed by the
// concert clip, both with IN_time 600 s. A mark's time is on its own PlayItem's
// clip clock, so the playlist offset adds the preceding items' durations and
// subtracts this item's IN_time once.
func TestMarkOffsetsUsePlayItemInTime(t *testing.T) {
	pl := &iso.MPLSPlayList{
		PlayItems: []iso.MPLSPlayItem{
			{ClipName: "00300", InTime: 27000000, OutTime: 27135000},
			{ClipName: "00000", InTime: 27000000, OutTime: 400725000},
		},
		Marks: []iso.MPLSMark{
			{Type: 1, PlayItem: 0, Time: 27000000},
			{Type: 1, PlayItem: 1, Time: 36174375},
			{Type: 2, PlayItem: 1, Time: 100000000}, // link point: not a chapter
			{Type: 1, PlayItem: 1, Time: 172033125},
		},
	}
	tl := newTimeline(pl)
	if tl.length() != 8308*ticksPerSecond {
		t.Fatalf("length %d", tl.length())
	}
	item, ticks, err := tl.locate(Playback{Kind: MarkStart, Index: 3})
	if err != nil || item != 1 || math.Abs(float64(ticks)/ticksPerSecond-3225.958333) > 1e-6 {
		t.Fatalf("mark 3: item %d at %d (%.6f s), %v", item, ticks, float64(ticks)/ticksPerSecond, err)
	}
	// PlayItem 1 starts at 3 s on the playlist clock.
	if item, ticks, _ := tl.locate(Playback{Kind: PlayItemStart, Index: 1}); item != 1 || ticks != 3*ticksPerSecond {
		t.Fatalf("PlayItem 1: %d at %d", item, ticks)
	}
	if len(tl.chapters) != 3 || tl.chapters[1] != 3*ticksPerSecond+(36174375-27000000) {
		t.Fatalf("chapters %v", tl.chapters)
	}
	vm := &VM{}
	tl.updateStatus(vm, item, ticks)
	if vm.PSR[psrTime] != 172033125 || vm.PSR[psrItem] != 1 || vm.PSR[psrChapter] != 3 {
		t.Fatalf("PSR time %d item %d chapter %d", vm.PSR[psrTime], vm.PSR[psrItem], vm.PSR[psrChapter])
	}
	if _, _, err := tl.locate(Playback{Kind: MarkStart, Index: 4}); err == nil {
		t.Fatal("accepted a missing mark")
	}
}

// A menu loop authored as one PlayItem repeated: each repetition starts where
// the previous one ends, even though every item has the same non-zero IN_time.
func TestRepeatedPlayItemsAccumulate(t *testing.T) {
	items := make([]iso.MPLSPlayItem, 47)
	for i := range items {
		items[i] = iso.MPLSPlayItem{ClipName: "00101", InTime: 189000000, OutTime: 194679375}
	}
	items[0].ClipName = "00100"
	pl := &iso.MPLSPlayList{PlayItems: items, Marks: []iso.MPLSMark{{Type: 1, PlayItem: 2, Time: 189000000 + 45000}}}
	tl := newTimeline(pl)
	if item, ticks, _ := tl.locate(Playback{Kind: PlayItemStart, Index: 1}); item != 1 || ticks != 194679375-189000000 {
		t.Fatalf("PlayItem 1: %d at %d", item, ticks)
	}
	if item, ticks, _ := tl.locate(Playback{Kind: MarkStart, Index: 0}); item != 2 || ticks != 2*(194679375-189000000)+45000 {
		t.Fatalf("mark: %d at %d", item, ticks)
	}
	if got := tl.itemAt(46*(194679375-189000000) + 1); got != 46 {
		t.Fatalf("itemAt %d", got)
	}
}
