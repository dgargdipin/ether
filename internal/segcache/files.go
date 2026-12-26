package segcache

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

type cacheFile interface {
	io.Reader
	io.Writer
	io.Closer
	Stat() (fs.FileInfo, error)
	Sync() error
}

type fileStore interface {
	OpenFile(context.Context, string, int, fs.FileMode) (cacheFile, error)
	ReadFile(context.Context, string) ([]byte, error)
	Stat(context.Context, string) (fs.FileInfo, error)
	Lstat(context.Context, string) (fs.FileInfo, error)
	ReadDir(context.Context, string) ([]fs.DirEntry, error)
	MkdirAll(context.Context, string, fs.FileMode) error
	Remove(context.Context, string) error
}

type localFiles struct{}

func (localFiles) OpenFile(_ context.Context, name string, flags int, mode fs.FileMode) (cacheFile, error) {
	return os.OpenFile(name, flags, mode)
}
func (localFiles) ReadFile(_ context.Context, name string) ([]byte, error)  { return os.ReadFile(name) }
func (localFiles) Stat(_ context.Context, name string) (fs.FileInfo, error) { return os.Stat(name) }
func (localFiles) Lstat(_ context.Context, name string) (fs.FileInfo, error) {
	return os.Lstat(name)
}
func (localFiles) ReadDir(_ context.Context, name string) ([]fs.DirEntry, error) {
	return os.ReadDir(name)
}
func (localFiles) MkdirAll(_ context.Context, name string, mode fs.FileMode) error {
	return os.MkdirAll(name, mode)
}
func (localFiles) Remove(_ context.Context, name string) error { return os.Remove(name) }

func checkPoolFolder(ctx context.Context, files fileStore, dir string) error {
	if _, local := files.(localFiles); local {
		return checkSharedFolder(dir)
	}
	info, err := files.Stat(ctx, dir)
	if errors.Is(err, fs.ErrNotExist) && dir == "." {
		err = files.MkdirAll(ctx, dir, 0755)
		if err != nil {
			return poolPathError(files, dir, err)
		}
		info, err = files.Stat(ctx, dir)
	}
	if err != nil {
		return poolPathError(files, dir, err)
	}
	if !info.IsDir() {
		return errNotFolder
	}
	return nil
}

func poolPathError(files fileStore, dir string, err error) error {
	if smb, ok := files.(*smbFiles); ok {
		if errors.Is(err, fs.ErrPermission) {
			return errWriteFolder
		}
		if smbStatus(err) != 0 {
			return errNASOpen
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return smb.unreachable()
		}
		return err
	}
	return mountPathError(systemMountPlatform{}, dir, err, false)
}

func writePoolProbe(ctx context.Context, files fileStore, dir string) error {
	if _, local := files.(localFiles); local {
		return checkMountWrite(dir)
	}
	name := filepath.Join(dir, ".ether-write-check-"+randomName())
	f, err := files.OpenFile(ctx, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return poolPathError(files, dir, err)
	}
	_, writeErr := io.WriteString(f, "Ether")
	if err := errors.Join(writeErr, f.Close(), files.Remove(ctx, name)); err != nil {
		return poolPathError(files, dir, err)
	}
	return nil
}
