package bdj

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/disc"
)

type dirSource struct{ root string }

func (s dirSource) Open(_ context.Context, name string) (disc.File, error) {
	if !fs.ValidPath(name) {
		return nil, fs.ErrInvalid
	}
	return os.Open(filepath.Join(s.root, filepath.FromSlash(name)))
}

func (dirSource) OpenImage(context.Context) (disc.File, error) { return nil, fs.ErrNotExist }

func TestVirtualDiscAcceptsWindowsSeparators(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "CERTIFICATE"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CERTIFICATE", "id.bdmv"), []byte("BDID0200"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := &virtualDisc{source: dirSource{root}, files: map[uint32]virtualMember{}}
	defer v.close()
	for _, name := range []string{`CERTIFICATE\id.bdmv`, "CERTIFICATE/id.bdmv"} {
		out, err := v.handle(context.Background(), vfsOpenFrame, []byte(name))
		if err != nil || len(out) == 0 {
			t.Fatalf("open %q: out=%v err=%v", name, out, err)
		}
	}
	for _, name := range []string{`CERTIFICATE\..\..\etc\passwd`, `..\x`, `\CERTIFICATE\id.bdmv`, "a\x00b"} {
		if _, err := v.handle(context.Background(), vfsOpenFrame, []byte(name)); err == nil {
			t.Fatalf("open %q was accepted", name)
		}
	}
}
