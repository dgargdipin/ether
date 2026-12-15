package dvd

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

var (
	jumpRoot       = Command{0x30, 6, 0, 1, 1, 0x83}
	jumpSecondPart = Command{0x30, 5, 0, 2, 0, 1}
	jumpTop        = Command{0x30, 6, 0, 0, 0, 0x42}
	rsm            = Command{0x20, 1, 0, 0, 0, 0, 0, 16}
)

func fixtureFiles() fstest.MapFS {
	vmg, vts := make([]byte, 6*SectorSize), make([]byte, 8*SectorSize)
	copy(vmg, "DVDVIDEO-VMG")
	copy(vts, "DVDVIDEO-VTS")
	vmg[0x21], vts[0x21] = 0x12, 0x12
	vmg[0x23] = 0xfd // region 2
	be.PutUint16(vmg[0x3e:], 1)
	fixtureFirstPlay(vmg, fixturePGC(nil, []Command{
		{0, 0xb1, 0, 0x94, 0, 2, 0, 4},  // If player region != 2, exit.
		{0, 0xb1, 0, 0x8d, 0, 15, 0, 4}, // If parental level is restricted, exit.
		jumpTop,
		{0x30, 1},
	}, nil, 0))

	titles := fixtureTable(vmg, 0xc4, 1, 20)
	be.PutUint16(titles, 1)
	titles[9] = 1
	be.PutUint16(titles[10:], 2)
	titles[14], titles[15] = 1, 1
	copy(fixtureSector(vmg, 0xc8, 2), fixtureMenus(0x82, fixturePGC(
		[]Cell{fixtureCell(0, 0, 0, 0)}, nil, []Command{jumpRoot}, 3,
	)))
	atrt := fixtureTable(vmg, 0xd0, 3, 12+356)
	be.PutUint16(atrt, 1)
	be.PutUint32(atrt[8:], 12)
	be.PutUint32(atrt[12:], 355)
	atrt[20] = 4 | 8 // preserve raw video attributes
	fixtureAddresses(vmg, 4, 0xd8, 0xdc, 0)

	parts := fixtureTable(vts, 0xc8, 1, 20)
	be.PutUint16(parts, 1)
	be.PutUint32(parts[8:], 12)
	for i := range 2 {
		be.PutUint16(parts[12+i*4:], 1)
		be.PutUint16(parts[14+i*4:], uint16(i+1))
	}
	a, b := fixtureCell(2, 14, 0, 0), fixtureCell(15, 28, 0, 1)
	title := fixturePGC([]Cell{a, b}, nil, []Command{jumpTop}, 0)
	// Cell 2 calls the root menu using the explicit cell 1 resume point.
	cmd := Command{0x30, 8, 0, 0, 1, 0x83}
	cmdOffset := 0xec + 8 + 8
	copy(title[cmdOffset:], cmd[:])
	copy(fixtureSector(vts, 0xcc, 2), fixtureChains(0x81, title))
	copy(fixtureSector(vts, 0xd0, 3), fixtureMenus(0x83, fixturePGC(
		[]Cell{fixtureCell(0, 0, 255, 0)}, nil, nil, 0,
	)))
	fixtureAddresses(vts, 4, 0xd8, 0xdc, 0)
	fixtureAddresses(vts, 6, 0xe0, 0xe4, 28)

	return fstest.MapFS{
		"VIDEO_TS/VIDEO_TS.IFO": {Data: vmg},
		"VIDEO_TS/VTS_01_0.IFO": {Data: vts},
		"VIDEO_TS/VIDEO_TS.VOB": {Data: fixtureNAV(jumpRoot)},
		"VIDEO_TS/VTS_01_0.VOB": {Data: fixtureNAV(jumpSecondPart)},
	}
}

func fixtureFirstPlay(vmg, pgc []byte) {
	const offset = 0x400
	copy(vmg[offset:], pgc)
	be.PutUint32(vmg[0x84:], offset)
	be.PutUint32(vmg[0x80:], uint32(offset+len(pgc)-1))
}

func fixtureSector(b []byte, pointer, sector int) []byte {
	be.PutUint32(b[pointer:], uint32(sector))
	return b[SectorSize*sector : SectorSize*(sector+1)]
}

func fixtureTable(b []byte, pointer, sector, size int) []byte {
	t := fixtureSector(b, pointer, sector)[:size]
	be.PutUint32(t[4:], uint32(size-1))
	return t
}

func fixtureAddresses(b []byte, sector, cellPointer, vobuPointer int, last uint32) {
	c := fixtureTable(b, cellPointer, sector, 20)
	be.PutUint16(c, 1)
	be.PutUint16(c[8:], 1)
	c[10] = 1
	be.PutUint32(c[16:], last)
	v := fixtureSector(b, vobuPointer, sector+1)
	be.PutUint32(v, 7)
	be.PutUint32(v[4:], 0)
}

func fixtureCell(first, last uint32, still, command byte) Cell {
	return Cell{CellAddress: CellAddress{VOBID: 1, CellID: 1, FirstSector: first, LastSector: last}, Duration: time.Second, Still: still, Command: command}
}

func fixturePGC(cells []Cell, pre, post []Command, still byte) []byte {
	const header = 0xec
	commands := 0
	for _, cell := range cells {
		commands = max(commands, int(cell.Command))
	}
	cmdEnd := header + 8 + 8*(len(pre)+len(post)+commands)
	playOffset := cmdEnd + len(cells)
	posOffset := playOffset + 24*len(cells)
	b := make([]byte, posOffset+4*len(cells))
	b[2], b[3], b[6], b[7], b[0xa2] = byte(len(cells)), byte(len(cells)), byte(len(cells)), 0xc0, still
	be.PutUint16(b[0xe4:], header)
	be.PutUint16(b[header:], uint16(len(pre)))
	be.PutUint16(b[header+2:], uint16(len(post)))
	be.PutUint16(b[header+4:], uint16(commands))
	be.PutUint16(b[header+6:], uint16(cmdEnd-header-1))
	for i, cmd := range append(append([]Command(nil), pre...), post...) {
		copy(b[header+8+8*i:], cmd[:])
	}
	if len(cells) == 0 {
		return b
	}
	be.PutUint16(b[0xe6:], uint16(cmdEnd))
	be.PutUint16(b[0xe8:], uint16(playOffset))
	be.PutUint16(b[0xea:], uint16(posOffset))
	for i, cell := range cells {
		b[cmdEnd+i] = byte(i + 1)
		play, pos := b[playOffset+24*i:], b[posOffset+4*i:]
		play[2], play[3], play[6], play[7] = cell.Still, cell.Command, 1, 0xc0
		be.PutUint32(play[8:], cell.FirstSector)
		be.PutUint32(play[16:], cell.LastSector)
		be.PutUint32(play[20:], cell.LastSector)
		be.PutUint16(pos, 1)
		pos[3] = byte(i + 1)
	}
	return b
}

func TestResolveMainFeatureUsesLongestAuthoredTitle(t *testing.T) {
	disc, err := Load(t.Context(), fixtureFiles())
	if err != nil {
		t.Fatal(err)
	}
	feature, ok := ResolveMainFeature(disc)
	if !ok {
		t.Fatal("main feature was not resolved")
	}
	if feature.Title != 1 || feature.Duration != 2*time.Second || len(feature.Targets) != 2 {
		t.Fatalf("main feature = %+v, want title 1 with two seconds/two cells", feature)
	}
	if feature.Targets[0].FirstSector != 2 || feature.Targets[0].LastSector != 14 ||
		feature.Targets[1].FirstSector != 15 || feature.Targets[1].LastSector != 28 {
		t.Fatalf("main feature cells = %+v", feature.Targets)
	}
}

func fixtureChains(id byte, pgc []byte) []byte {
	b := make([]byte, 16+len(pgc))
	be.PutUint16(b, 1)
	be.PutUint32(b[4:], uint32(len(b)-1))
	b[8] = id
	be.PutUint32(b[12:], 16)
	copy(b[16:], pgc)
	return b
}

func fixtureMenus(id byte, pgc []byte) []byte {
	chains := fixtureChains(id, pgc)
	b := make([]byte, 16+len(chains))
	be.PutUint16(b, 1)
	be.PutUint32(b[4:], uint32(len(b)-1))
	copy(b[8:], "en")
	b[11] = 0x80
	be.PutUint32(b[12:], 16)
	copy(b[16:], chains)
	return b
}

func fixtureNAV(cmd Command) []byte {
	b := make([]byte, SectorSize)
	copy(b, []byte{0, 0, 1, 0xba})
	copy(b[14:], []byte{0, 0, 1, 0xbf, 3, 0xd4, 0})
	pci := b[21:]
	be.PutUint32(pci[16:], 90000)
	h := pci[96:]
	be.PutUint16(h, 1)
	be.PutUint32(h[6:], 0xffffffff)
	be.PutUint32(h[10:], 0xffffffff)
	be.PutUint16(h[14:], 1<<12)
	h[17], h[18], h[20] = 1, 1, 1
	// Button rectangle (16,32)-(48,64), plus right/down/up/left self-links.
	copy(h[46:], []byte{1, 0, 48, 2, 0, 64, 1, 1, 1, 1})
	copy(h[56:], cmd[:])
	copy(b[1000:], []byte{0, 0, 1, 0xbf, 3, 0xfa, 1})
	be.PutUint16(b[1007+24:], 1)
	b[1007+27] = 1
	return b
}

func TestIFOAndVM(t *testing.T) {
	// The two domains reference separate local VOB sets, both starting at sector 0.
	d, err := Load(context.Background(), fixtureFiles())
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Attributes) != 1 || len(d.TitleSets[1].Title.VOBUs) != 1 || d.TitleSets[1].Title.Cells[0].LastSector != 28 {
		t.Fatalf("invalid IFO tables: %+v", d)
	}
	restricted := NewVM(d, Options{RegionMask: 1})
	if err := restricted.Start(false); err != nil || !restricted.State().Ended {
		t.Fatalf("authored region check result: %+v, %v", restricted.State(), err)
	}
	now := time.Now()
	vm := NewVM(d, Options{Now: func() time.Time { return now }})
	if err := vm.Start(false); err != nil {
		t.Fatal(err)
	}
	require := func(domain Domain, pgc, cell int) Presentation {
		t.Helper()
		s := vm.State()
		if s.Domain != domain || s.PGC != pgc || s.Cell != cell {
			t.Fatalf("unexpected VM state: %+v", s)
		}
		return s
	}
	require(VMGM, 1, 1)
	if vm.SPRM(20) != 2 || vm.SPRM(13) != 15 {
		t.Fatal("incorrect permissive player configuration")
	}
	now = now.Add(time.Second)
	if err := vm.Advance(); err != nil {
		t.Fatal(err)
	}
	if !require(VMGM, 1, 1).WaitingStill {
		t.Fatal("VM did not enter PGC hold")
	}
	now = now.Add(3 * time.Second)
	if err := vm.Advance(); err != nil {
		t.Fatal(err)
	}
	require(VTSM, 1, 1)
	if err := vm.SetHighlight(Highlight{ForcedSelect: 1, Buttons: []Button{
		{Number: 1, Right: 2}, {Number: 2, AutoAction: true, Command: jumpSecondPart},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := vm.Key("right"); err != nil {
		t.Fatal(err)
	}
	if err := vm.run(transition{op: jumpTitle, a: 99}); err == nil {
		t.Fatal("accepted a jump to a missing title")
	}
	if s := require(TitleDomain, 1, 2); s.Title != 1 || s.Chapter != 2 || s.TitlePosition != time.Second {
		t.Fatalf("unexpected title position: %+v", s)
	}
	vm.SetPlaybackOffset(300 * time.Millisecond)
	if err := vm.Key("topMenu"); err != nil {
		t.Fatal(err)
	}
	require(VMGM, 1, 1)
	if err := vm.SetHighlight(Highlight{ForcedActivate: 63, Buttons: []Button{{Number: 1, Command: rsm}}}); err != nil {
		t.Fatal(err)
	}
	if s := require(TitleDomain, 1, 2); s.Offset != 300*time.Millisecond {
		t.Fatalf("RSM offset = %s", s.Offset)
	}
	if err := vm.PlaybackEnded(); err != nil {
		t.Fatal(err)
	}
	require(VTSM, 1, 1)
	if err := vm.SetHighlight(Highlight{ForcedActivate: 1, Buttons: []Button{{Number: 1, Command: rsm}}}); err != nil {
		t.Fatal(err)
	}
	if s := require(TitleDomain, 1, 1); s.Chapter != 1 || s.Offset != 0 {
		t.Fatalf("explicit RSM state: %+v", s)
	}
}

type fsSource struct{ fs.FS }

func (s fsSource) Open(_ context.Context, name string) (disc.File, error) {
	f, err := s.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return f.(disc.File), nil
}
func (s fsSource) OpenImage(context.Context) (disc.File, error) { return nil, fs.ErrNotExist }

// fstest's file implements both ReaderAt and Seeker.
func TestEngineMenuToPlayback(t *testing.T) {
	var targets []disc.PlaybackTarget
	session := disc.Disc{
		Source:  fsSource{fixtureFiles()},
		Request: disc.DiscSessionRequest{Start: "topMenu"},
		Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			targets = append(targets, target)
			return disc.PlaybackPlan{"protocol": "http"}, nil
		},
		Asset: func(string, []byte) (string, error) { return "asset", nil },
	}
	ctx := context.Background()
	engine := NewEngine()
	defer engine.Close()
	state, err := engine.Start(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if state.Mode != disc.Scene || len(state.Scene.Buttons) != 1 || state.Scene.Focus != "button-1" ||
		!targets[0].DVD.Menu || targets[0].DVD.LastSector != 0 {
		t.Fatalf("unexpected top menu: %+v, %+v", state, targets)
	}
	state, err = engine.Input(ctx, disc.DiscInput{Action: "key", Key: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	if state.Mode != disc.Scene || targets[len(targets)-1].DVD.VTS != 1 {
		t.Fatalf("unexpected root menu: %+v", state)
	}
	state, err = engine.Input(ctx, disc.DiscInput{Action: "activate", Button: "button-1"})
	if err != nil {
		t.Fatal(err)
	}
	target := targets[len(targets)-1]
	if state.Mode != disc.Play || state.Title.Number != 1 || target.DVD.Menu || target.DVD.Chapter != 2 ||
		target.DVD.FirstSector != 15 || target.DVD.LastSector != 28 {
		t.Fatalf("unexpected playback: %+v, %+v", state, *target.DVD)
	}
}

func TestInstructionRegistersAndBudget(t *testing.T) {
	now := time.Now()
	v := NewVM(&Disc{}, Options{Now: func() time.Time { return now }, Random: rand.New(rand.NewPCG(1, 2))})
	commands := []Command{
		{0x00, 3, 0, 0, 0, 0, 8, 2},       // SetTmpPML(8), Goto(2)
		{0x71, 0, 0, 2, 0xff, 0xff},       // GPRM2 = 65535
		{0x73, 0, 0, 2, 0, 2},             // GPRM2 += 2 (saturates)
		{0x75, 0, 0, 2, 0xff, 0xff},       // multiply (must avoid int32 overflow)
		{0x76, 0, 0, 2},                   // divide by zero
		{0x53, 0, 0, 3, 0, 0x84},          // GPRM4 = 3, counter mode
		{0x46, 0xa0, 0, 0, 0, 0, 0x8d, 2}, // conditional SetHL_BTNN: false
		{0x56, 0, 0, 0, 8},                // highlight button 2
		{0x54, 0, 0, 0, 1, 2},             // karaoke mixing
		{0x51, 0, 0, 0x82, 0xc1, 0x83},    // SetSTN
		{0x00, 2},                         // Break
		{0x30, 1},
	}
	budget := maxInstructions
	tr, err := v.execute(commands, &budget)
	if err != nil || tr.op != 0 {
		t.Fatalf("unexpected instruction result %+v, %v", tr, err)
	}
	now = now.Add(2 * time.Second)
	if v.GPRM(2) != 65535 || v.GPRM(4) != 5 || v.SPRM(13) != 8 || v.SPRM(8) != 2048 ||
		v.SPRM(11) != 258 || v.SPRM(1) != 2 || v.SPRM(2) != 65 || v.SPRM(3) != 3 {
		t.Fatalf("unexpected registers: GPRM2=%d GPRM4=%d SPRM=%v", v.GPRM(2), v.GPRM(4), v.sprm)
	}
	if _, err = v.execute([]Command{{0, 1, 0, 0, 0, 0, 0, 1}}, &budget); !errors.Is(err, ErrLoop) {
		t.Fatalf("goto loop: %v", err)
	}
}

func TestRangeReader(t *testing.T) {
	reader := &rangeReader{ctx: context.Background(), src: strings.NewReader("0123456789"), start: 3, end: 7}
	buf := make([]byte, 4)
	if n, err := reader.ReadAt(buf, 5); n != 2 || err != io.EOF || string(buf[:n]) != "56" {
		t.Fatalf("read = %q, %d, %v", buf, n, err)
	}
	if n, err := reader.ReadAt(buf, 3); n != 4 || err != nil || string(buf) != "3456" {
		t.Fatalf("read = %q, %d, %v", buf, n, err)
	}
}

func TestCombinedSetCompareLink(t *testing.T) {
	v := NewVM(&Disc{}, Options{})
	v.writeGPRM(3, 7)
	v.writeGPRM(4, 8)
	for _, test := range []struct {
		name string
		cmd  Command
		dst  byte
		want uint16
		nav  operation
	}{
		{"set before compare", Command{0x91, 0xa2, 0, 9, 0, 9, 0, 1}, 2, 9, topCell},
		{"compare before register set", Command{0xa1, 0xa2, 3, 4, 0, 8, 0, 2}, 2, 7, nextCell},
		{"compare before immediate set", Command{0xb1, 0x22, 0, 42, 3, 3, 0, 3}, 2, 42, prevCell},
		{"compare false skips set and link", Command{0xa1, 0xa2, 3, 4, 0, 1, 0, 5}, 2, 42, next},
		{"compare false still links", Command{0xc1, 0xa2, 3, 4, 0, 1, 0, 5}, 2, 42, topProgram},
	} {
		t.Run(test.name, func(t *testing.T) {
			tr, _, err := v.instruction(test.cmd)
			if err != nil || tr.op != test.nav || v.register(test.dst) != test.want {
				t.Fatalf("result=%+v register=%d error=%v", tr, v.register(test.dst), err)
			}
		})
	}
}

func TestEngineTopMenuFallback(t *testing.T) {
	jumpTitleOne := Command{0x30, 2, 0, 0, 0, 1}
	for _, tc := range []struct {
		name string
		top  []byte
	}{
		{"empty", fixturePGC(nil, nil, nil, 0)},
		{"pre-command starts trailer", fixturePGC(nil, []Command{jumpTitleOne}, nil, 0)},
		{"buttonless video starts trailer", fixturePGC([]Cell{fixtureCell(0, 0, 0, 0)}, nil, []Command{jumpTitleOne}, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := fixtureFiles()
			vmg := files["VIDEO_TS/VIDEO_TS.IFO"].Data
			copy(fixtureSector(vmg, 0xc8, 2), fixtureMenus(0x82, tc.top))
			files["VIDEO_TS/VIDEO_TS.VOB"].Data = fixtureNAV(Command{})
			// Clear the highlight status on the first (buttonless) VOBU.
			be.PutUint16(files["VIDEO_TS/VIDEO_TS.VOB"].Data[21+96:], 0)
			fixtureFirstPlay(vmg, fixturePGC(nil, []Command{jumpTitleOne}, nil, 0))

			be.PutUint16(vmg[0x3e:], 2)
			titles := fixtureTable(vmg, 0xc4, 1, 32)
			be.PutUint16(titles, 2)
			copy(titles[20:], titles[8:20])
			titles[26] = 2 // main feature in VTS 2, after the trailer in VTS 1.
			feature := append([]byte(nil), files["VIDEO_TS/VTS_01_0.IFO"].Data...)
			files["VIDEO_TS/VTS_02_0.IFO"] = &fstest.MapFile{Data: feature}
			files["VIDEO_TS/VTS_02_0.VOB"] = files["VIDEO_TS/VTS_01_0.VOB"]
			// Give both title sets menus but make the main feature longer.
			feature[2*SectorSize+16+5] = 0x30
			copy(fixtureSector(feature, 0xd0, 3), fixtureMenus(0x83, fixturePGC(
				[]Cell{fixtureCell(0, 0, 0, 0)}, nil, nil, 0,
			)))
			// A masked DVD Title Menu call must not hide Vela's main-menu action.
			trailer := files["VIDEO_TS/VTS_01_0.IFO"].Data
			be.PutUint32(trailer[2*SectorSize+16+8:], uopTitleMenu)

			for _, currentRoot := range []bool{false, true} {
				if !currentRoot {
					be.PutUint32(files["VIDEO_TS/VTS_01_0.IFO"].Data[0xd0:], 0)
				} else {
					copy(fixtureSector(files["VIDEO_TS/VTS_01_0.IFO"].Data, 0xd0, 3),
						fixtureMenus(0x83, fixturePGC([]Cell{fixtureCell(0, 0, 0, 0)}, nil, nil, 0)))
				}
				var targets []disc.PlaybackTarget
				ctx := t.Context()
				session := disc.Disc{
					Source: fsSource{files},
					Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
						targets = append(targets, target)
						return disc.PlaybackPlan{"protocol": "http"}, nil
					},
					Asset: func(string, []byte) (string, error) { return "asset", nil },
				}
				assertFeatureMenu := func(state disc.DiscState, err error) {
					t.Helper()
					if err != nil || state.Mode != disc.Scene || len(state.Scene.Buttons) != 1 {
						t.Fatalf("expected interactive main menu, got %+v, %v", state, err)
					}
					if target := targets[len(targets)-1].DVD; !target.Menu || target.VTS != 2 {
						t.Fatalf("expected VTS 2 root menu, got %+v", target)
					}
				}
				menuSession := NewEngine()
				t.Cleanup(func() { menuSession.Close() })
				session.Request.Start = "topMenu"
				assertFeatureMenu(menuSession.Start(ctx, session))
				if len(targets) != 1 {
					t.Fatalf("startup requested skipped playback: %+v", targets)
				}

				playSession := NewEngine()
				t.Cleanup(func() { playSession.Close() })
				session.Request.Start = "firstPlay"
				state, err := playSession.Start(ctx, session)
				if err != nil || state.Mode != disc.Play || state.Menus == nil || !state.Menus.Top || state.Menus.Popup != currentRoot {
					t.Fatalf("expected trailer playback with top=true and popup=%t, got %+v, %v", currentRoot, state, err)
				}
				assertFeatureMenu(playSession.Input(ctx, disc.DiscInput{Action: "key", Key: "topMenu"}))
				if currentRoot {
					popupSession := NewEngine()
					t.Cleanup(func() { popupSession.Close() })
					if _, err := popupSession.Start(ctx, session); err != nil {
						t.Fatal(err)
					}
					state, err := popupSession.Input(ctx, disc.DiscInput{Action: "key", Key: "popupMenu"})
					if err != nil || state.Mode != disc.Scene || targets[len(targets)-1].DVD.VTS != 1 {
						t.Fatalf("expected current VTS root menu, got %+v, %v", state, err)
					}
				}
			}
		})
	}
}

func TestEngineTopMenuFirstPlayScan(t *testing.T) {
	for _, hasMenu := range []bool{true, false} {
		files := fixtureFiles()
		vmg, vts := files["VIDEO_TS/VIDEO_TS.IFO"].Data, files["VIDEO_TS/VTS_01_0.IFO"].Data
		be.PutUint32(vts[0xd0:], 0) // no VTS root
		if hasMenu {
			// This first-play PGC has a warning cell followed by a button cell.
			copy(fixtureSector(vmg, 0xc8, 2), fixtureMenus(0x82, fixturePGC(nil, nil, nil, 0)))
			fixtureFirstPlay(vmg, fixturePGC([]Cell{fixtureCell(0, 0, 0, 0), fixtureCell(1, 1, 0, 0)}, nil, nil, 0))
			blank := fixtureNAV(Command{})
			be.PutUint16(blank[21+96:], 0)
			files["VIDEO_TS/VIDEO_TS.VOB"].Data = append(blank, fixtureNAV(jumpRoot)...)
		} else {
			jump := Command{0x30, 2, 0, 0, 0, 1}
			fixtureFirstPlay(vmg, fixturePGC(nil, []Command{jump}, nil, 0))
			copy(fixtureSector(vmg, 0xc8, 2), fixtureMenus(0x82, fixturePGC(nil, []Command{jump}, nil, 0)))
		}
		var targets []disc.PlaybackTarget
		e := NewEngine()
		t.Cleanup(func() { e.Close() })
		state, err := e.Start(t.Context(), disc.Disc{
			Source:  fsSource{files},
			Request: disc.DiscSessionRequest{Start: "topMenu"},
			Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
				targets = append(targets, target)
				return disc.PlaybackPlan{"protocol": "http"}, nil
			},
			Asset: func(string, []byte) (string, error) { return "asset", nil },
		})
		if err != nil || len(targets) != 1 {
			t.Fatalf("has menu %t: unexpected targets or error: %+v, %v", hasMenu, targets, err)
		}
		if hasMenu {
			if state.Mode != disc.Scene || len(state.Scene.Buttons) != 1 || targets[0].DVD.FirstSector != 1 {
				t.Fatalf("expected menu after first-play warning, got %+v, %+v", state, targets[0].DVD)
			}
		} else if state.Mode != disc.Play || state.Menus == nil || state.Menus.Top || state.Menus.Popup {
			t.Fatalf("expected playback with no menu available, got %+v", state)
		}
	}
}
