package hdmv

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

const (
	jumpTitle  = 0x21810000
	jumpObject = 0x21800000
	callObject = 0x21820000
	callTitle  = 0x21830000
	resume     = 0x01040000
	playList   = 0x22800000
	playMark   = 0x42c20000
	linkMark   = 0x22850000
	timerOp    = 0x51c00002
)

func rawCommand(op, a, b uint32) [12]byte {
	var raw [12]byte
	binary.BigEndian.PutUint32(raw[:4], op)
	binary.BigEndian.PutUint32(raw[4:8], a)
	binary.BigEndian.PutUint32(raw[8:], b)
	return raw
}

func fixtureIndex() []byte {
	header := make([]byte, 80)
	copy(header, "INDX0200")
	binary.BigEndian.PutUint32(header[8:], 80)
	// First play object 0, top menu object 1, title 1 object 2.
	entry := func(id byte) []byte { return []byte{0x40, 0, 0, 0, 0, 0, 0, id, 0, 0, 0, 0} }
	body := append(entry(0), entry(1)...)
	body = append(body, 0, 1)
	body = append(body, entry(2)...)
	return append(header, block32(body)...)
}

func fixtureObjects(flags []byte, objects ...[][12]byte) []byte {
	header := make([]byte, 40)
	copy(header, "MOBJ0200")
	body := []byte{0, 0, 0, 0, 0, byte(len(objects))}
	for i, commands := range objects {
		body = append(body, flags[i], 0, 0, byte(len(commands)))
		for _, c := range commands {
			body = append(body, c[:]...)
		}
	}
	return append(header, block32(body)...)
}

func block32(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}

func fixturePlaylist(ids ...int) []byte {
	header := make([]byte, 40)
	copy(header, "MPLS0200")
	binary.BigEndian.PutUint32(header[8:], 40)
	body := []byte{0, 0, 0, byte(len(ids)), 0, 0}
	for _, id := range ids {
		item := make([]byte, 32)
		copy(item, fmt.Sprintf("%05dM2TS", id))
		item[10] = 1
		binary.BigEndian.PutUint32(item[12:], 45000)
		binary.BigEndian.PutUint32(item[16:], 135000)
		stn := make([]byte, 14)
		switch id {
		case 1:
			stn[5] = 1
			// Entry type 1, in-mux PID 0x1400 and English IG attributes.
			stn = append(stn, 3, 1, 0x14, 0, 4, 0x91, 'e', 'n', 'g')
		case 2:
			stn[5] = 1
			// Entry type 2, SubPath 0, SubPlayItem 1.
			stn = append(stn, 5, 2, 0, 1, 0x14, 0, 4, 0x91, 'e', 'n', 'g')
		}
		item = append(binary.BigEndian.AppendUint16(item, uint16(len(stn))), stn...)
		body = append(binary.BigEndian.AppendUint16(body, uint16(len(item))), item...)
	}
	if ids[0] == 2 {
		body[5] = 1
		subpath := []byte{0, 3, 0, 0, 0, 2}
		for _, clip := range []string{"01001M2TS", "01002M2TS"} {
			item := make([]byte, 28)
			copy(item, clip)
			item[12] = 2
			binary.BigEndian.PutUint32(item[14:], 45000)
			binary.BigEndian.PutUint32(item[18:], 135000)
			subpath = append(binary.BigEndian.AppendUint16(subpath, uint16(len(item))), item...)
		}
		body = append(body, block32(subpath)...)
	}
	file := append(header, block32(body)...)
	binary.BigEndian.PutUint32(file[12:], uint32(len(file)))
	var marks []byte
	marks = append(marks, 0, byte(len(ids)))
	for i := range ids {
		mark := []byte{0, 1, 0, byte(i)}
		mark = binary.BigEndian.AppendUint32(mark, 90000)
		marks = append(marks, append(mark, 0xff, 0xff, 0, 0, 0, 0)...)
	}
	return append(file, block32(marks)...)
}

func fixtureIG(popup bool, c [12]byte) []byte {
	// An ICS with page zero, a single overlap group and one button.
	ui := byte(0x80)
	if popup {
		ui |= 0x40
	}
	body := []byte{ui, 0, 0, 0, 1}
	body = append(body, make([]byte, 10)...) // page ID, version and UO mask
	body = append(body, 0, 0, 0, 0, 0, 0, 1, 0xff, 0xff, 0, 1, 0, 1, 1)
	body = append(body, 0, 1, 0, 1, 0, 0, 40, 0, 80)
	for range 4 {
		body = append(body, 0xff, 0xff)
	}
	body = append(body, 0, 1, 0, 1, 0, 0xff, 0, 1, 0, 1, 0, 0xff, 0, 1, 0, 1, 0, 1)
	body = append(body, c[:]...)
	ics := []byte{0x07, 0x80, 0x04, 0x38, 0x20, 0, 0, 0x80, 0xc0, 0, 0, byte(len(body))}
	ics = append(ics, body...)
	pes := []byte{0, 0, 1, 0xbd, 0, 0, 0x80, 0, 0}
	add := func(typ byte, b []byte) {
		pes = append(pes, typ, byte(len(b)>>8), byte(len(b)))
		pes = append(pes, b...)
	}
	add(0x18, ics)
	add(0x14, []byte{0, 0, 1, 235, 128, 128, 255})
	add(0x15, []byte{0, 1, 0, 0xc0, 0, 0, 5, 0, 1, 0, 1, 1})
	add(0x80, nil)
	binary.BigEndian.PutUint16(pes[4:], uint16(len(pes)-6))
	packet := make([]byte, 192)
	copy(packet[4:], []byte{0x47, 0x54, 0, 0x30})
	packet[8] = byte(183 - len(pes))
	copy(packet[192-len(pes):], pes)
	return packet
}

type fixtureSource fstest.MapFS
type seekFile struct {
	fs.File
	*bytes.Reader
}

func (f seekFile) Read(p []byte) (int, error) { return f.Reader.Read(p) }

func (s fixtureSource) Open(_ context.Context, path string) (disc.File, error) {
	f, err := fstest.MapFS(s).Open(path)
	if err != nil {
		return nil, err
	}
	return seekFile{f, bytes.NewReader(s[path].Data)}, nil
}
func (fixtureSource) OpenImage(context.Context) (disc.File, error) { return nil, fs.ErrNotExist }

func TestEngineAuthoredNavigation(t *testing.T) {
	objects := fixtureObjects([]byte{0, 0, 0x80},
		[][12]byte{rawCommand(jumpTitle, 0, 0)},
		[][12]byte{rawCommand(playList, 0, 0)},
		[][12]byte{rawCommand(playList, 1, 0)},
	)
	src := fixtureSource{
		"BDMV/index.bdmv":          {Data: fixtureIndex()},
		"BDMV/MovieObject.bdmv":    {Data: objects},
		"BDMV/PLAYLIST/00000.mpls": {Data: fixturePlaylist(1)},
		"BDMV/PLAYLIST/00001.mpls": {Data: fixturePlaylist(2, 3)},
		"BDMV/STREAM/00001.m2ts":   {Data: fixtureIG(false, rawCommand(jumpTitle, 1, 0))},
		"BDMV/STREAM/01002.m2ts":   {Data: fixtureIG(true, rawCommand(linkMark, 1, 0))},
	}
	e := New()
	t.Cleanup(func() { _ = e.Close() })
	ctx := context.Background()
	var targets []disc.PlaybackTarget
	d := disc.Disc{Source: src,
		Asset: func(typ string, data []byte) (string, error) {
			if typ != "image/png" || !bytes.HasPrefix(data, []byte("\x89PNG")) {
				t.Fatalf("unexpected asset %q", typ)
			}
			return "/png", nil
		},
		Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			targets = append(targets, target)
			return disc.PlaybackPlan{"playlist": *target.Playlist}, nil
		},
	}
	menu, err := e.Start(ctx, d)
	if err != nil || menu.Mode != disc.Scene || menu.Scene.Overlay || menu.Scene.Background == nil || menu.Scene.Focus != "b1" || menu.Scene.Buttons[0].Selected.Atlas != "/png" {
		t.Fatalf("top menu: %+v, %v", menu, err)
	}
	play, err := e.Input(ctx, disc.DiscInput{Action: "activate", Button: "b1"})
	if err != nil || play.Mode != disc.Play || !play.Menus.Popup || !play.Menus.Top || play.Title.Chapters != 2 || len(targets) != 2 || !targets[0].Menu || targets[1].Menu {
		t.Fatalf("play: %+v, %v", play, err)
	}
	popup, err := e.Input(ctx, disc.DiscInput{Action: "key", Key: "popupMenu"})
	if err != nil || popup.Mode != disc.Scene || !popup.Scene.Overlay || popup.Scene.Background != nil || len(targets) != 2 {
		t.Fatalf("popup: %+v, %v, targets: %v", popup, err, targets)
	}
	play, err = e.Input(ctx, disc.DiscInput{Action: "key", Key: "ok"})
	if err != nil || play.Mode != disc.Play || play.Menus.Popup || len(targets) != 3 || *targets[2].Playlist != 1 || targets[2].StartSeconds != 3 {
		t.Fatalf("mark link: %+v, %v, targets: %v", play, err, targets)
	}
	if chapters := play.Plan["chapters"].([]map[string]any); chapters[1]["startSeconds"] != float64(3) {
		t.Fatalf("unexpected chapters: %v", chapters)
	}
	end, err := e.Input(ctx, disc.DiscInput{Action: "playback", Event: "ended"})
	if err != nil || end.Mode != disc.Ended {
		t.Fatalf("end: %+v, %v", end, err)
	}
}

func TestEngineMenuBackgroundStillFallback(t *testing.T) {
	newSrc := func() fixtureSource {
		objects := fixtureObjects([]byte{0, 0, 0x80},
			[][12]byte{rawCommand(jumpTitle, 0, 0)},
			[][12]byte{rawCommand(playList, 0, 0)},
			[][12]byte{rawCommand(playList, 1, 0)},
		)
		return fixtureSource{
			"BDMV/index.bdmv":          {Data: fixtureIndex()},
			"BDMV/MovieObject.bdmv":    {Data: objects},
			"BDMV/PLAYLIST/00000.mpls": {Data: fixturePlaylist(1)},
			"BDMV/PLAYLIST/00001.mpls": {Data: fixturePlaylist(2, 3)},
			"BDMV/STREAM/00001.m2ts":   {Data: fixtureIG(false, rawCommand(jumpTitle, 1, 0))},
			"BDMV/STREAM/01002.m2ts":   {Data: fixtureIG(true, rawCommand(linkMark, 1, 0))},
		}
	}

	t.Run("falls back to cached still and looping menu audio while keeping IG", func(t *testing.T) {
		e := New()
		t.Cleanup(func() { _ = e.Close() })
		ctx := t.Context()

		var targets []disc.PlaybackTarget
		stillCalls := 0
		d := disc.Disc{
			Source: newSrc(),
			Asset: func(typ string, data []byte) (string, error) {
				switch typ {
				case "image/png":
					return "/ig.png", nil
				case "image/jpeg":
					if !bytes.Equal(data, []byte("\xff\xd8still-jpeg\xff\xd9")) {
						t.Fatalf("unexpected still payload: %x", data)
					}
					return "/still.jpg", nil
				default:
					t.Fatalf("unexpected asset content type %q", typ)
					return "", nil
				}
			},
			MenuStill: func(_ context.Context, target disc.PlaybackTarget) (string, []byte, error) {
				stillCalls++
				if !target.Menu || target.Playlist == nil || *target.Playlist != 0 {
					t.Fatalf("unexpected MenuStill target: %+v", target)
				}
				return "image/jpeg", []byte("\xff\xd8still-jpeg\xff\xd9"), nil
			},
			Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
				targets = append(targets, target)
				if target.Menu && !target.AudioOnly {
					return nil, fmt.Errorf("%w: vaapi tone-map below real-time", disc.ErrBackgroundUnavailable)
				}
				if target.Menu && target.AudioOnly {
					return disc.PlaybackPlan{
						"sessionId": "menu-audio-1",
						"paths": []any{
							map[string]any{"id": "primary", "url": "/sessions/media/menu-audio-1/grant/stream.m4a"},
						},
					}, nil
				}
				return disc.PlaybackPlan{"playlist": *target.Playlist}, nil
			},
		}

		menu, err := e.Start(ctx, d)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if menu.Mode != disc.Scene || menu.Scene == nil || menu.Scene.Overlay {
			t.Fatalf("expected full menu scene, got %+v", menu)
		}
		if menu.Scene.Background == nil || menu.Scene.Background.Kind != "still" || menu.Scene.Background.URL != "/still.jpg" || menu.Scene.Background.Plan != nil {
			t.Fatalf("expected still background, got %+v", menu.Scene.Background)
		}
		if menu.Scene.Audio == nil || menu.Scene.Audio.URL != "/sessions/media/menu-audio-1/grant/stream.m4a" || !menu.Scene.Audio.Loop {
			t.Fatalf("expected looping menu audio, got %+v", menu.Scene.Audio)
		}
		if menu.Scene.Focus != "b1" || len(menu.Scene.Buttons) != 1 || menu.Scene.Buttons[0].Selected.Atlas != "/ig.png" {
			t.Fatalf("IG buttons lost during still fallback: %+v", menu.Scene)
		}
		if stillCalls != 1 || len(targets) != 2 || !targets[0].Menu || targets[0].AudioOnly || !targets[1].Menu || !targets[1].AudioOnly {
			t.Fatalf("unexpected calls: stillCalls=%d targets=%+v", stillCalls, targets)
		}

		// Activating the IG button starts normal authored playback (not still).
		play, err := e.Input(ctx, disc.DiscInput{Action: "activate", Button: "b1"})
		if err != nil {
			t.Fatalf("activate b1: %v", err)
		}
		if play.Mode != disc.Play || play.Plan["playlist"] != 1 || stillCalls != 1 {
			t.Fatalf("authored play = %+v (stillCalls=%d)", play, stillCalls)
		}
	})

	t.Run("still fallback succeeds silently when menu audio is unavailable", func(t *testing.T) {
		e := New()
		t.Cleanup(func() { _ = e.Close() })
		d := disc.Disc{
			Source: newSrc(),
			Asset: func(typ string, _ []byte) (string, error) {
				if typ == "image/jpeg" {
					return "/still.jpg", nil
				}
				return "/ig.png", nil
			},
			MenuStill: func(_ context.Context, _ disc.PlaybackTarget) (string, []byte, error) {
				return "image/jpeg", []byte("\xff\xd8silent\xff\xd9"), nil
			},
			Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
				if target.Menu && !target.AudioOnly {
					return nil, disc.ErrBackgroundUnavailable
				}
				return nil, errors.New("no playable audio track")
			},
		}

		menu, err := e.Start(t.Context(), d)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if menu.Mode != disc.Scene || menu.Scene.Background == nil || menu.Scene.Background.Kind != "still" || menu.Scene.Background.URL != "/still.jpg" {
			t.Fatalf("expected still background, got %+v", menu)
		}
		if menu.Scene.Audio != nil {
			t.Fatalf("expected nil audio on silent menu, got %+v", menu.Scene.Audio)
		}
	})

	t.Run("authored playback errors never fall back to a still", func(t *testing.T) {
		e := New()
		t.Cleanup(func() { _ = e.Close() })
		stillCalls := 0
		authoredErr := errors.New("no_compatible_path")
		d := disc.Disc{
			Source: newSrc(),
			Asset:  func(string, []byte) (string, error) { return "/ig.png", nil },
			MenuStill: func(_ context.Context, _ disc.PlaybackTarget) (string, []byte, error) {
				stillCalls++
				return "image/jpeg", []byte("unused"), nil
			},
			Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
				if target.Menu {
					// Moving video is preferred whenever available.
					return disc.PlaybackPlan{"playlist": *target.Playlist}, nil
				}
				return nil, authoredErr
			},
		}

		menu, err := e.Start(t.Context(), d)
		if err != nil || menu.Mode != disc.Scene || menu.Scene.Background == nil || menu.Scene.Background.Kind != "video" {
			t.Fatalf("expected moving video menu when admitted, got %+v, %v", menu, err)
		}
		if _, err := e.Input(t.Context(), disc.DiscInput{Action: "activate", Button: "b1"}); !errors.Is(err, authoredErr) {
			t.Fatalf("authored playback error = %v, want %v", err, authoredErr)
		}
		if stillCalls != 0 {
			t.Fatalf("MenuStill called %d times on admitted video menu + failing authored title", stillCalls)
		}
	})
}

func TestVMCallResumeAndTimer(t *testing.T) {
	index, err := ParseIndex(fixtureIndex())
	if err != nil {
		t.Fatal(err)
	}
	objects, err := ParseMovieObjects(fixtureObjects([]byte{0, 0, 0xe0, 0},
		[][12]byte{rawCommand(callTitle, 1, 0), rawCommand(playMark, 7, 2)},
		[][12]byte{rawCommand(callObject, 3, 0)},
		[][12]byte{rawCommand(0x50400001, 4095, 0xfffffffe), rawCommand(0x50400003, 4095, 2), rawCommand(resume, 0, 0)},
		[][12]byte{rawCommand(timerOp, 2, 4), rawCommand(playList, 9, 0)},
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	vm := NewVM(index, objects)
	if err := vm.Start(ctx, FirstPlayTitle); err != nil {
		t.Fatal(err)
	}
	if play, ok := vm.Playback(); !ok || play.Playlist != 7 || play.Kind != MarkStart || play.Index != 2 || vm.GPR[4095] != 0xffffffff {
		t.Fatalf("resume: %+v, GPR4095: %x", play, vm.GPR[4095])
	}
	if !objects[2].TitleSearchMasked || !objects[2].MenuCallMasked || !objects[2].ResumeIntention {
		t.Fatal("movie object flags were not parsed")
	}
	if err := vm.Start(ctx, TopMenuTitle); err != nil {
		t.Fatal(err)
	}
	if vm.PSR[psrTimer] != 4 {
		t.Fatalf("timer was not armed")
	}
	if err := vm.Advance(ctx, vm.deadline.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if vm.PSR[psrTimer] != 0 || vm.GPR[4095] != 0xffffffff {
		t.Fatal("timer did not execute its object")
	}
}

func TestIndexBdjAndSectionBounds(t *testing.T) {
	data := fixtureIndex()
	data[110] = 0xb0
	copy(data[116:], "01234")
	index, err := ParseIndex(data)
	if err != nil || !index.HasBDJ() || index.Titles[0].BDJO != "01234" || index.Titles[0].AccessType != 3 {
		t.Fatalf("index=%+v, err=%v", index, err)
	}
	for i := range len(data) {
		if _, err := ParseIndex(data[:i]); err == nil {
			t.Fatalf("accepted truncated index with %d bytes", i)
		}
	}
}

func TestTopMenuResumesPlaybackOrHonorsMask(t *testing.T) {
	index, err := ParseIndex(fixtureIndex())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, flags := range []byte{0x80, 0xc0} {
		objects, err := ParseMovieObjects(fixtureObjects([]byte{flags, 0},
			[][12]byte{rawCommand(playList, 7, 0)},
			[][12]byte{rawCommand(resume, 0, 0)},
		))
		if err != nil {
			t.Fatal(err)
		}
		vm := NewVM(index, objects)
		if err := vm.Start(ctx, FirstPlayTitle); err != nil {
			t.Fatal(err)
		}
		if err := vm.TopMenu(ctx, 225000); err != nil {
			t.Fatal(err)
		}
		play, ok := vm.Playback()
		if !ok || play.Playlist != 7 || vm.PSR[psrTitle] != FirstPlayTitle {
			t.Fatalf("play=%+v ok=%v PSR4=%d", play, ok, vm.PSR[psrTitle])
		}
		if flags&0x40 != 0 {
			if play.Kind != PlaylistStart || vm.CanTopMenu() {
				t.Fatalf("masked menu call changed playback: %+v", play)
			}
		} else if play.Kind != ResumeStart || play.Ticks != 225000 {
			t.Fatalf("unmasked menu call failed to resume: %+v", play)
		}
	}
}

func TestGraphicsSystemCommands(t *testing.T) {
	index, err := ParseIndex(fixtureIndex())
	if err != nil {
		t.Fatal(err)
	}
	objects, err := ParseMovieObjects(fixtureObjects([]byte{0}, [][12]byte{rawCommand(playList, 7, 0)}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	vm := NewVM(index, objects)
	if err := vm.Start(ctx, FirstPlayTitle); err != nil {
		t.Fatal(err)
	}
	e := &Engine{vm: vm, menu: &menuState{visible: true, composition: &menuComposition{
		popup: true,
		pages: []menuPage{
			{id: 0, focus: 1, groups: []buttonGroup{{initial: 1, buttons: []menuButton{{id: 1}}}}},
			{id: 2, focus: 3, groups: []buttonGroup{{initial: 3, buttons: []menuButton{{id: 3}, {id: 4}}}}},
		},
	}}}
	e.openMenu()
	run := func(raw ...[12]byte) {
		t.Helper()
		commands := make([]Command, len(raw))
		for i, r := range raw {
			commands[i] = DecodeCommand(r)
		}
		if err := vm.ExecuteButton(ctx, commands, 0); err != nil {
			t.Fatal(err)
		}
		e.updateGraphics()
	}
	run(rawCommand(0x51c00003, 0x80000003, 0x80000002))
	if vm.PSR[PSRButton] != 3 || vm.PSR[PSRPage] != 2 {
		t.Fatalf("BUTTON_PAGE: focus=%d page=%d", vm.PSR[PSRButton], vm.PSR[PSRPage])
	}
	run(rawCommand(0x31800004, 4, 0), rawCommand(0x31800005, 3, 0), rawCommand(0x11000008, 0, 0))
	if e.menu.button(3) != nil || e.menu.button(4) == nil || !e.still || vm.PSR[PSRButton] != 4 {
		t.Fatalf("enable/disable/still: focus=%d valid=%v still=%v", vm.PSR[PSRButton], e.menu.valid, e.still)
	}
	run(rawCommand(0x11000009, 0, 0), rawCommand(0x11000007, 0, 0))
	if e.menu.visible || e.still {
		t.Fatalf("popup off/still off: visible=%v still=%v", e.menu.visible, e.still)
	}
}

func TestVMRegisterAddressingAndConditionalSkip(t *testing.T) {
	index, err := ParseIndex(fixtureIndex())
	if err != nil {
		t.Fatal(err)
	}
	objects, err := ParseMovieObjects(fixtureObjects([]byte{0, 0},
		[][12]byte{
			rawCommand(0x51c00001, 0x8004c003, 0x80028001), // audio 4, subtitle 3 on, IG 2, angle 1
			rawCommand(0x51c00006, 0xc0840003, 0x80050000), // secondary video 3 size 4, audio 5
			rawCommand(0x50000001, 4095, 0x80000000),       // copy PSR0 to GPR4095
			rawCommand(0x48400200, 4095, 3),                // false equality skips jump
			rawCommand(jumpObject, 1, 0),
			rawCommand(playList, 7, 0),
		},
		[][12]byte{rawCommand(playList, 8, 0)},
	))
	if err != nil {
		t.Fatal(err)
	}
	vm := NewVM(index, objects)
	if err := vm.Start(t.Context(), FirstPlayTitle); err != nil {
		t.Fatal(err)
	}
	play, ok := vm.Playback()
	if !ok || play.Playlist != 7 || vm.GPR[4095] != 2 ||
		vm.PSR[psrAudio] != 4 || vm.PSR[psrPG]&0xfff != 3 || vm.PSR[psrAngle] != 1 ||
		vm.PSR[psrSecond] != 0x84000305 {
		t.Fatalf("play=%+v GPR4095=%d PSR=%#x", play, vm.GPR[4095], vm.PSR[:15])
	}
}
