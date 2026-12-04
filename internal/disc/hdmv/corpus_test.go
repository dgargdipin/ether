package hdmv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/iso"
)

type folderSource string

func (s folderSource) Open(_ context.Context, name string) (disc.File, error) {
	return os.Open(filepath.Join(string(s), filepath.FromSlash(name)))
}

func (folderSource) OpenImage(context.Context) (disc.File, error) { return nil, fs.ErrNotExist }

// TestCorpus runs the authored flows against the same fixture in folder and
// ISO forms. The ordinary focused unit tests also run without the corpus.
func TestCorpus(t *testing.T) {
	root := os.Getenv("ETHER_HDMV_CORPUS")
	if root == "" {
		root = filepath.Join("..", "..", "..", "testdata", "disc", "hdmv")
	}
	image, err := os.Open(filepath.Join(root, "fixture.iso"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("HDMV corpus fixture is unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	info, err := image.Stat()
	if err != nil {
		t.Fatal(err)
	}
	analysis, err := iso.Analyze(t.Context(), image, info.Size(), nil)
	if err != nil {
		t.Fatal(err)
	}
	isoSource := make(fixtureSource)
	for _, member := range analysis.Files {
		if !strings.HasPrefix(strings.ToUpper(member.Path), "BDMV/") {
			continue
		}
		data := make([]byte, 0, member.Size)
		for _, extent := range member.Extents {
			buf, err := io.ReadAll(io.NewSectionReader(image, extent.Offset, extent.Length))
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, buf...)
		}
		// Match the normal case-insensitive disc binding.
		isoSource[canonicalMember(member.Path)] = &fstest.MapFile{Data: data[:member.Size]}
	}
	for _, source := range []struct {
		name string
		disc.Source
	}{
		{"folder", folderSource(root)},
		{"iso", isoSource},
	} {
		t.Run(source.name, func(t *testing.T) {
			testCorpusNavigation(t, source.Source)
		})
	}
}

func canonicalMember(name string) string {
	name = strings.ToUpper(name)
	switch name {
	case "BDMV/INDEX.BDMV":
		return "BDMV/index.bdmv"
	case "BDMV/MOVIEOBJECT.BDMV":
		return "BDMV/MovieObject.bdmv"
	case "BDMV/AUXDATA/SOUND.BDMV":
		return "BDMV/AUXDATA/sound.bdmv"
	}
	base, ext, _ := strings.Cut(name, ".")
	return base + "." + strings.ToLower(ext)
}

func testCorpusNavigation(t *testing.T, source disc.Source) {
	e := New()
	t.Cleanup(func() { _ = e.Close() })
	var targets []disc.PlaybackTarget
	var pngs, sounds int
	ctx := t.Context()
	state, err := e.Start(ctx, disc.Disc{
		Source: source,
		Asset: func(contentType string, data []byte) (string, error) {
			switch {
			case contentType == "image/png" && bytes.HasPrefix(data, []byte("\x89PNG")):
				pngs++
			case contentType == "audio/wav" && bytes.HasPrefix(data, []byte("RIFF")):
				sounds++
			default:
				return "", fmt.Errorf("unexpected asset %q", contentType)
			}
			return fmt.Sprintf("/asset/%d", pngs+sounds), nil
		},
		Playback: func(_ context.Context, target disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			targets = append(targets, target)
			return disc.PlaybackPlan{"playlist": *target.Playlist}, nil
		},
	})
	if err != nil || state.Mode != disc.Scene || state.Scene.Focus != "b1" ||
		len(state.Scene.Buttons) != 2 || state.Scene.Buttons[0].Neighbours.Down != "b2" || pngs == 0 || sounds == 0 {
		t.Fatalf("first play: %+v, err=%v, assets=(%d PNGs, %d WAVs)", state, err, pngs, sounds)
	}
	input := func(action, value string) disc.DiscState {
		t.Helper()
		state, err := e.Input(ctx, disc.DiscInput{Action: action, Button: value, Key: disc.DiscKey(value), Event: value})
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	page := input("activate", "b2")
	if page.Mode != disc.Scene || page.Scene.ID == state.Scene.ID || len(targets) != 1 {
		t.Fatalf("page switch: %+v, playback targets=%d", page, len(targets))
	}
	home := input("activate", "b2")
	if home.Mode != disc.Scene || home.Scene.ID != state.Scene.ID {
		t.Fatalf("page return: %+v", home)
	}
	play := input("activate", "b1")
	if play.Mode != disc.Play || !play.Menus.Popup || play.Title.Chapters != 2 || *targets[len(targets)-1].Playlist != 1 {
		t.Fatalf("play: %+v", play)
	}
	popup := input("key", "popupMenu")
	if popup.Mode != disc.Scene || !popup.Scene.Overlay || popup.Scene.Background != nil {
		t.Fatalf("popup: %+v", popup)
	}
	if closed := input("activate", "b1"); closed.Mode != disc.Play || len(targets) != 2 {
		t.Fatalf("popup close: %+v, playback targets=%d", closed, len(targets))
	}
	if returned := input("playback", "ended"); returned.Mode != disc.Scene {
		t.Fatalf("playback end: %+v", returned)
	}
}
