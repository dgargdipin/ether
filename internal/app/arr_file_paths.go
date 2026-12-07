package app

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

type unreachableArrFile struct {
	path    string
	symlink bool
}

func (e unreachableArrFile) Error() string { return "Arr file is unreachable" }

type arrFileMapping struct {
	remote string
	local  string
}

type mappedArrPath struct {
	root     arrFileMapping
	relative string
}

func slashArrPath(raw string) string { return strings.ReplaceAll(raw, "\\", "/") }

func relativeArrPath(root, raw string) (string, bool) {
	if root == "" {
		return "", false
	}
	root = strings.TrimRight(slashArrPath(root), "/")
	var relative string
	if arrDrivePath(root) || strings.HasPrefix(root, "//") || filepath.Separator == '\\' {
		segments := strings.Count(root, "/") + 2
		parts := strings.SplitN(raw, "/", segments)
		if len(parts) != segments || !strings.EqualFold(strings.Join(parts[:segments-1], "/"), root) {
			return "", false
		}
		relative = parts[segments-1]
	} else {
		var ok bool
		relative, ok = strings.CutPrefix(raw, root+"/")
		if !ok {
			return "", false
		}
	}
	return relative, filepath.IsLocal(filepath.FromSlash(relative)) && path.Clean(relative) == relative
}

func arrDrivePath(raw string) bool {
	return len(raw) > 1 && raw[1] == ':'
}

func arrStreamLink(raw string) bool {
	return strings.EqualFold(path.Ext(slashArrPath(raw)), ".strm")
}

func openMappedArrFile(row config.ArrIntegration, raw string) (*os.File, error) {
	if raw == "" || row.ArrPath == "" || row.EtherPath == "" {
		return nil, core.ErrNotAvailable
	}
	library := arrFileMapping{remote: row.ArrPath, local: row.EtherPath}
	mount := arrFileMapping{remote: row.ArrMountPath, local: row.EtherMountPath}
	raw = slashArrPath(raw)
	relative, ok := relativeArrPath(library.remote, raw)
	if !ok {
		return nil, unreachableArrFile{path: raw}
	}
	media := mappedArrPath{root: library, relative: relative}
	for depth := 0; depth < 16; depth++ {
		hostPath := filepath.Join(media.root.local, filepath.FromSlash(media.relative))
		f, link, err := followArrLibraryPath(media)
		if err != nil {
			return nil, unreachableArrFile{path: hostPath, symlink: depth > 0}
		}
		if f != nil {
			return f, nil
		}
		media, ok = translateArrTarget(link, library, mount)
		if !ok {
			return nil, unreachableArrFile{path: link.local, symlink: true}
		}
	}
	return nil, unreachableArrFile{path: filepath.Join(media.root.local, media.relative), symlink: true}
}

// followArrLibraryPath recognizes a link at any component without letting
// os.Root follow it outside the mapped folder. Only a link read on this
// host can introduce a path outside the original library mapping.
func followArrLibraryPath(media mappedArrPath) (*os.File, arrFileMapping, error) {
	root, err := os.OpenRoot(media.root.local)
	if err != nil {
		return nil, arrFileMapping{}, err
	}
	defer root.Close()
	parts := strings.Split(media.relative, "/")
	var fi os.FileInfo
	for i := range parts {
		name := filepath.Join(parts[:i+1]...)
		fi, err = root.Lstat(name)
		if err != nil {
			return nil, arrFileMapping{}, err
		}
		mode := fi.Mode()
		// Go exposes Windows directory junctions as irregular reparse
		// points. Readlink handles both junctions and symbolic links.
		if mode&os.ModeSymlink == 0 && (filepath.Separator != '\\' || mode&os.ModeIrregular == 0) {
			continue
		}
		target, err := root.Readlink(name)
		if err != nil {
			return nil, arrFileMapping{}, err
		}
		target = slashArrPath(target)
		tail := strings.Join(parts[i+1:], "/")
		if strings.HasPrefix(target, "/") || arrDrivePath(target) {
			return nil, arrFileMapping{remote: appendArrTarget(target, tail), local: appendArrTarget(target, tail)}, nil
		}
		// A relative symlink was written relative to the Arr library. Also
		// account for a link created from the Ether side of the shared folder.
		parent := strings.Join(parts[:i], "/")
		return nil, arrFileMapping{
			remote: appendArrTarget(appendArrTarget(media.root.remote, parent), target+"/"+tail),
			local:  appendArrTarget(appendArrTarget(media.root.local, parent), target+"/"+tail),
		}, nil
	}
	if fi == nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
		return nil, arrFileMapping{}, core.ErrNotAvailable
	}
	f, err := root.Open(filepath.FromSlash(media.relative))
	if err != nil {
		return nil, arrFileMapping{}, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(fi, actual) {
		_ = f.Close()
		return nil, arrFileMapping{}, core.ErrNotAvailable
	}
	return f, arrFileMapping{}, nil
}

func appendArrTarget(base, tail string) string {
	base = slashArrPath(base)
	joined := path.Join(base, tail)
	// path.Clean collapses the leading slash of a Windows UNC share.
	if strings.HasPrefix(base, "//") && !strings.HasPrefix(joined, "//") {
		joined = "/" + joined
	}
	return joined
}

func translateArrTarget(link, library, mount arrFileMapping) (mappedArrPath, bool) {
	// Check the more specific mount first if its prefix overlaps the library.
	for _, mapping := range []arrFileMapping{mount, library} {
		if relative, ok := relativeArrPath(mapping.remote, link.remote); ok {
			return mappedArrPath{mapping, relative}, true
		}
		if relative, ok := relativeArrPath(mapping.local, link.local); ok {
			return mappedArrPath{mapping, relative}, true
		}
	}
	// Where both hosts mount the debrid filesystem at the same address, a
	// symlink already on Ether's filesystem can name the target directly.
	// Require a media filename for this implicit grant. A path supplied by
	// the Arr directly never enters this branch.
	local := filepath.FromSlash(link.local)
	ext := filepath.Ext(local)
	if filepath.IsAbs(local) && (nzb.IsVideoExt(strings.TrimPrefix(ext, ".")) || strings.EqualFold(ext, ".iso") || arrStreamLink(local)) {
		return mappedArrPath{
			root:     arrFileMapping{remote: path.Dir(link.remote), local: filepath.Dir(local)},
			relative: filepath.Base(local),
		}, true
	}
	return mappedArrPath{}, false
}
