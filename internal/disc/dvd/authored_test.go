package dvd

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/disc"
)

func authoredFixture(t *testing.T) string {
	t.Helper()
	if root := os.Getenv("ETHER_DVD_FIXTURE"); root != "" {
		return root
	}
	root := filepath.Join("..", "..", "..", "testdata", "disc", "dvd")
	if _, err := os.Stat(filepath.Join(root, "fixture.iso")); errors.Is(err, fs.ErrNotExist) {
		t.Skip("DVD authoring fixture is not present in this worktree")
	}
	return root
}

func TestAuthoredDVD(t *testing.T) {
	root := authoredFixture(t)
	ctx := context.Background()
	folder, err := Load(ctx, os.DirFS(root))
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.Open(filepath.Join(root, "fixture.iso"))
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	info, err := image.Stat()
	if err != nil {
		t.Fatal(err)
	}
	iso, err := OpenISO(ctx, image, info.Size())
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]*Disc{"folder": folder, "ISO9660": iso} {
		t.Run(name, func(t *testing.T) {
			vm := NewVM(d, Options{})
			if err := vm.Start(false); err != nil {
				t.Fatal(err)
			}
			s := vm.State()
			if s.Domain != VMGM || s.PGC == 0 || s.Cell != 1 || s.Still != 255 || len(d.Titles) != 2 {
				t.Fatalf("authored first play should reach the infinite-still top menu: %+v", s)
			}
		})
	}
}

func TestAuthoredMenuToPlayback(t *testing.T) {
	root := authoredFixture(t)
	var last disc.PlaybackTarget
	assetCount := 0
	ctx := context.Background()
	engine := NewEngine()
	defer engine.Close()
	state, err := engine.Start(ctx, disc.Disc{
		Source:  fsSource{os.DirFS(root)},
		Request: disc.DiscSessionRequest{Start: "firstPlay"},
		Asset: func(contentType string, data []byte) (string, error) {
			if contentType != "image/png" || len(data) < 8 || string(data[:8]) != "\x89PNG\r\n\x1a\n" {
				t.Fatal("expected PNG menu assets")
			}
			assetCount++
			return "asset.png", nil
		},
		Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			last = target
			return disc.PlaybackPlan{"protocol": "http"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.Mode != disc.Scene || len(state.Scene.Buttons) != 2 || state.Scene.Focus != "button-1" ||
		state.Scene.Buttons[0].Neighbours.Down != "button-2" || state.Scene.Buttons[0].Selected == nil || assetCount == 0 {
		t.Fatalf("authored top menu scene has incorrect PCI or SPU: %+v", state.Scene)
	}
	first := state.Scene.Buttons[0]
	if first.Rect.X < 110 || first.Rect.X > 130 || first.Rect.Y < 150 || first.Rect.Y > 170 ||
		first.Rect.Width < 225 || first.Rect.Width > 255 || first.Rect.Height < 50 || first.Rect.Height > 75 {
		t.Fatalf("authored menu button rectangle is wrong: %+v", first.Rect)
	}
	state, err = engine.Input(ctx, disc.DiscInput{Action: "activate", Button: "button-2"})
	if err != nil {
		t.Fatal(err)
	}
	if state.Mode != disc.Scene || len(state.Scene.Buttons) != 3 {
		t.Fatalf("authored VTSM scene: %+v", state)
	}
	state, err = engine.Input(ctx, disc.DiscInput{Action: "activate", Button: "button-2"})
	if err != nil {
		t.Fatal(err)
	}
	if state.Mode != disc.Play || state.Title.Number != 2 || last.DVD.Title != 2 || last.DVD.Menu {
		t.Fatalf("authored title selection did not reach title 2: %+v, %+v", state, last.DVD)
	}
	state, err = engine.Input(ctx, disc.DiscInput{Action: "playback", Event: "ended"})
	if err != nil {
		t.Fatal(err)
	}
	if state.Mode != disc.Scene || len(state.Scene.Buttons) != 2 {
		t.Fatalf("post command did not return to VMGM: %+v", state)
	}
}
