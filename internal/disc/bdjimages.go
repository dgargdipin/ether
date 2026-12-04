package disc

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// Bounds for the BD-J image census. Real discs carry a few dozen JAR
// directories and archives; the limits only stop a hostile layout.
const (
	bdjCensusMaxEntries = 8192
	bdjCensusMaxDepth   = 8
	bdjCensusMaxJars    = 256
)

// BDJImagesMissing reports whether a BD-J disc has no image resource its
// Xlets could draw: no image file anywhere under BDMV/JAR and no image entry
// in any BDMV/JAR archive. Archives are inspected through their zip central
// directory only; no member is extracted or decompressed.
//
// Any listing or archive error returns that error with missing false, so a
// disc the census cannot read completely keeps today's behaviour.
func BDJImagesMissing(ctx context.Context, src Source) (bool, error) {
	dirs, ok := src.(interface {
		ReadDir(context.Context, string) ([]fs.DirEntry, error)
	})
	if !ok {
		return false, errors.New("disc source cannot list directories")
	}
	var jars []string
	entries := 0
	var walk func(dir string, depth int) (bool, error)
	walk = func(dir string, depth int) (bool, error) {
		if depth > bdjCensusMaxDepth {
			return false, fmt.Errorf("%s: directory depth limit reached", dir)
		}
		list, err := dirs.ReadDir(ctx, dir)
		if err != nil {
			return false, fmt.Errorf("list %s: %w", dir, err)
		}
		for _, entry := range list {
			if entries++; entries > bdjCensusMaxEntries {
				return false, errors.New("BDMV/JAR entry limit reached")
			}
			name := path.Join(dir, entry.Name())
			if entry.IsDir() {
				found, err := walk(name, depth+1)
				if found || err != nil {
					return found, err
				}
				continue
			}
			if isBDJImageName(name) {
				return true, nil
			}
			if strings.EqualFold(path.Ext(name), ".jar") {
				jars = append(jars, name)
			}
		}
		return false, nil
	}
	found, err := walk("BDMV/JAR", 0)
	if found || err != nil {
		return false, err
	}
	if len(jars) > bdjCensusMaxJars {
		return false, errors.New("BDMV/JAR archive limit reached")
	}
	for _, name := range jars {
		found, err := jarHasImage(ctx, src, name)
		if found || err != nil {
			return false, err
		}
	}
	return true, nil
}

func jarHasImage(ctx context.Context, src Source, name string) (bool, error) {
	f, err := src.Open(ctx, name)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", name, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", name, err)
	}
	// zip.NewReader reads the end record and the central directory only.
	archive, err := zip.NewReader(f, info.Size())
	if errors.Is(err, zip.ErrInsecurePath) && archive != nil {
		err = nil // names are only compared, never used as paths
	}
	if err != nil {
		return false, fmt.Errorf("read %s directory: %w", name, err)
	}
	for _, member := range archive.File {
		if isBDJImageName(member.Name) {
			return true, nil
		}
	}
	return false, nil
}

func isBDJImageName(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".bmp":
		return true
	}
	return false
}
