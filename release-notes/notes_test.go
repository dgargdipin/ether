package releasenotes

import (
	_ "embed"
	"testing"

	"github.com/braedonsaunders/ether/internal/updater"
)

//go:embed unreleased.md
var unreleased string

func TestReleaseNotesSize(t *testing.T) {
	checkSize := func(name string, size int) {
		if size > updater.MaxReleaseNotesBytes {
			t.Errorf("%s is %d bytes (limit %d); trim the release notes before tagging", name, size, updater.MaxReleaseNotesBytes)
		}
	}

	entries, err := files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		checkSize(entry.Name(), int(info.Size()))
	}
	checkSize("unreleased.md", len(unreleased))
}
