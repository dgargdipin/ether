package artwork

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// The asset folder listing follows files the owner adds outside Ether: by the
// folder's own modification time for names in the folder, and on disk for a
// poster inside a title folder.
func TestLocalAssetsFollowFolder(t *testing.T) {
	// Temporary folders can sit behind a linked ancestor (macOS /var).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	touch := func() {
		stamp = stamp.Add(time.Minute)
		if err := os.Chtimes(root, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte("jpg"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	flat := &core.Title{Key: core.MovieKey(550), Type: core.TypeMovie, Title: "Fight Club", Year: 1999}
	nested := &core.Title{Key: core.MovieKey(680), Type: core.TypeMovie, Title: "Pulp Fiction", Year: 1994}
	added := &core.Title{Key: core.ShowKey(1399), Type: core.TypeShow, Title: "Game of Thrones", Year: 2011}
	write("550.jpg")
	write("Pulp Fiction (1994)/poster.jpg")
	if err := os.MkdirAll(filepath.Join(root, "Game of Thrones (2011)"), 0o700); err != nil {
		t.Fatal(err)
	}
	touch()

	var assets LocalAssets
	look := func(title *core.Title) string { return assets.Path(reqmemo.With(context.Background()), root, title) }
	if got := look(flat); got != filepath.Join(root, "550.jpg") {
		t.Fatalf("flat poster = %q", got)
	}
	if got := look(nested); got != filepath.Join(root, "Pulp Fiction (1994)", "poster.jpg") {
		t.Fatalf("title folder poster = %q", got)
	}
	if got := look(added); got != "" {
		t.Fatalf("empty title folder = %q", got)
	}

	// A poster put into an existing title folder leaves the folder's time alone.
	write("Game of Thrones (2011)/poster.jpg")
	if err := os.Chtimes(root, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if got := look(added); got != filepath.Join(root, "Game of Thrones (2011)", "poster.jpg") {
		t.Fatalf("poster added to a title folder = %q", got)
	}

	// Removing a file from the folder changes the folder's time.
	if err := os.Remove(filepath.Join(root, "550.jpg")); err != nil {
		t.Fatal(err)
	}
	touch()
	if got := look(flat); got != "" {
		t.Fatalf("removed poster still found: %q", got)
	}
	write("550.jpg")
	touch()
	if got := look(flat); got != filepath.Join(root, "550.jpg") {
		t.Fatalf("added poster = %q", got)
	}

	// A title folder that is a symbolic link is never followed.
	elsewhere := t.TempDir()
	if err := os.WriteFile(filepath.Join(elsewhere, "poster.jpg"), []byte("jpg"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(root, "Alien (1979)")); err != nil {
		t.Skip("symbolic links unavailable:", err)
	}
	touch()
	if got := look(&core.Title{Key: core.MovieKey(348), Type: core.TypeMovie, Title: "Alien", Year: 1979}); got != "" {
		t.Fatalf("followed a linked title folder: %q", got)
	}
}

func TestMediUXKometaAssetFolderSpecialsAndCollections(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	show := &core.Title{Key: core.ShowKey(4), Type: core.TypeShow, Title: "Series", Year: 2022}
	for _, tc := range []struct {
		title *core.Title
		kind  string
		file  string
	}{
		{&core.Title{Key: core.SeasonKey(4, 0), Type: core.TypeSeason}, "poster", "Series (2022)/Season00.png"},
		{&core.Title{Key: core.EpisodeKey(4, 0, 2), Type: core.TypeEpisode, Episode: 2}, "still", "Series (2022)/S00E02.webp"},
		{&core.Title{Key: core.CollectionKey(44), Title: "My collection"}, "backdrop", "My collection/background.jpg"},
		{show, "logo", "Series (2022)/logo.png"},
	} {
		path := filepath.Join(root, tc.file)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("art"), 0o600); err != nil {
			t.Fatal(err)
		}
		var assets LocalAssets
		if got := assets.PathFor(t.Context(), root, tc.title, show, tc.kind); got != path {
			t.Errorf("%s resolved to %q, want %s", tc.kind, got, tc.file)
		}
	}
}
