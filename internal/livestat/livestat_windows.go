//go:build windows

package livestat

import (
	"io/fs"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// stat opens the file for its attributes alone, reads them from the handle
// and closes it. A handle with no data access is exempt from share-mode
// checks, and it shares read, write and delete besides, so it never stops
// SQLite (or anyone) from writing, truncating, renaming or deleting the
// file meanwhile.
func stat(path string) (fs.FileInfo, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "CreateFile", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	var d windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &d); err != nil {
		return nil, &fs.PathError{Op: "GetFileInformationByHandle", Path: path, Err: err}
	}
	mode := fs.FileMode(0o666)
	if d.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		mode = 0o444
	}
	if d.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		mode |= fs.ModeDir | 0o111
	}
	return &info{
		name:  filepath.Base(path),
		size:  int64(d.FileSizeHigh)<<32 | int64(d.FileSizeLow),
		mode:  mode,
		mtime: time.Unix(0, d.LastWriteTime.Nanoseconds()),
		sys:   d,
	}, nil
}

type info struct {
	name  string
	size  int64
	mode  fs.FileMode
	mtime time.Time
	sys   windows.ByHandleFileInformation
}

func (i *info) Name() string       { return i.name }
func (i *info) Size() int64        { return i.size }
func (i *info) Mode() fs.FileMode  { return i.mode }
func (i *info) ModTime() time.Time { return i.mtime }
func (i *info) IsDir() bool        { return i.mode.IsDir() }
func (i *info) Sys() any           { return &i.sys }

var _ fs.FileInfo = (*info)(nil)
