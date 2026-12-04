package bdj

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"

	"github.com/braedonsaunders/ether/internal/disc"
)

const (
	vfsOpenFrame byte = iota + 0x88
	vfsReadFrame
	vfsCloseFrame
	vfsDirFrame

	maxVFSReply = sectorSize * maxBlocks
	maxVFSPath  = 1024
	maxVFSFiles = 64
)

// DirectorySource can list a folder whose Source.Open only opens files.
// A Source can instead return an fs.ReadDirFile from Open for directory paths.
type DirectorySource interface {
	ReadDir(context.Context, string) ([]fs.DirEntry, error)
}

type virtualDisc struct {
	source disc.Source
	next   uint32
	files  map[uint32]virtualMember
}

type virtualMember struct {
	file disc.File
	size int64
}

func (v *virtualDisc) close() {
	for _, file := range v.files {
		_ = file.file.Close()
	}
}

func (v *virtualDisc) handle(ctx context.Context, kind byte, data []byte) ([]byte, error) {
	switch kind {
	case vfsOpenFrame, vfsDirFrame:
		// libbluray on Windows joins member paths with backslashes
		// (CERTIFICATE\id.bdmv). Disc member names never contain a
		// backslash, so treat it as a separator; fs.ValidPath below still
		// rejects "..", empty and rooted elements after the conversion.
		name := strings.ReplaceAll(string(data), "\\", "/")
		if kind == vfsDirFrame && name == "" {
			name = "."
		}
		if !fs.ValidPath(name) || strings.ContainsRune(name, 0) {
			return nil, errors.New("invalid BD-J disc member path")
		}
		if kind == vfsDirFrame {
			return v.list(ctx, name)
		}
		if name == "." {
			return nil, nil
		}
		return v.open(ctx, name)
	case vfsReadFrame:
		return v.read(data)
	case vfsCloseFrame:
		if len(data) != 4 {
			return nil, errors.New("invalid BD-J member close")
		}
		id := le.Uint32(data)
		if member, ok := v.files[id]; ok {
			_ = member.file.Close()
			delete(v.files, id)
		}
		return nil, nil
	default:
		return nil, errors.New("invalid BD-J virtual disc request")
	}
}

func (v *virtualDisc) open(ctx context.Context, name string) ([]byte, error) {
	if len(v.files) == maxVFSFiles || v.next == ^uint32(0) {
		return nil, errors.New("BD-J disc member limit reached")
	}
	f, err := v.source.Open(ctx, name)
	if err != nil {
		return nil, nil // Blu-ray metadata and backup paths are often optional.
	}
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() < 0 {
		_ = f.Close()
		return nil, nil
	}
	v.next++
	v.files[v.next] = virtualMember{file: f, size: stat.Size()}
	reply := make([]byte, 12)
	le.PutUint32(reply, v.next)
	le.PutUint64(reply[4:], uint64(stat.Size()))
	return reply, nil
}

func (v *virtualDisc) read(data []byte) ([]byte, error) {
	if len(data) != 16 {
		return nil, errors.New("invalid BD-J member read")
	}
	member, ok := v.files[le.Uint32(data)]
	offset, count := int64(le.Uint64(data[4:])), int64(le.Uint32(data[12:]))
	if !ok || offset < 0 || count < 1 || count > maxVFSReply {
		return nil, errors.New("invalid BD-J member read bounds")
	}
	if offset >= member.size {
		return nil, nil
	}
	result := make([]byte, min(count, member.size-offset))
	n, err := member.file.ReadAt(result, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.New("BD-J disc member read failed")
	}
	return result[:n], nil
}

func (v *virtualDisc) list(ctx context.Context, path string) ([]byte, error) {
	var entries []fs.DirEntry
	var err error
	if dirs, ok := v.source.(DirectorySource); ok {
		entries, err = dirs.ReadDir(ctx, path)
	} else {
		dir, openErr := v.source.Open(ctx, path)
		if openErr != nil {
			return nil, nil
		}
		defer dir.Close()
		if listing, ok := dir.(fs.ReadDirFile); ok {
			entries, err = listing.ReadDir(4097)
		} else {
			return nil, nil
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil
	}
	reply := []byte{1} // distinguish an empty directory from an absent one
	if len(entries) > 4096 {
		return nil, errors.New("BD-J disc directory entry limit reached")
	}
	for _, d := range entries {
		name := d.Name()
		if name == "." || len(name) >= 256 || !fs.ValidPath(name) || strings.ContainsAny(name, "/\\\x00") {
			return nil, errors.New("invalid BD-J disc directory entry")
		}
		if len(reply)+len(name)+1 > maxVFSReply {
			return nil, errors.New("BD-J disc directory byte limit reached")
		}
		reply = append(reply, name...)
		reply = append(reply, 0)
	}
	return reply, nil
}
