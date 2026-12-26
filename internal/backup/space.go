package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"syscall"

	"github.com/braedonsaunders/ether/internal/datafs"
	"modernc.org/sqlite/lib"
)

type insufficientSpaceError struct {
	operation string
	mib       float64
}

func (e *insufficientSpaceError) Error() string {
	return fmt.Sprintf("not enough free disk space to %s: it needs about %.0f MiB more. Free up space and try again", e.operation, e.mib)
}

// IsInsufficientSpace covers the preflight and writes that fill the disk
// after the preflight, including SQLite's own copy.
func IsInsufficientSpace(err error) bool {
	var space *insufficientSpaceError
	var sqliteErr interface{ Code() int }
	const windowsDiskFull, windowsHandleDiskFull = syscall.Errno(112), syscall.Errno(39)
	return errors.As(err, &space) || errors.Is(err, syscall.ENOSPC) ||
		(runtime.GOOS == "windows" && (errors.Is(err, windowsDiskFull) || errors.Is(err, windowsHandleDiskFull))) ||
		(errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_FULL)
}

const stageSpaceInterval = 4 << 20

// stageFloor is the free space a staging operation leaves on its volume:
// 5% of it, at least 2 GiB and at most 20 GiB, so a large array is not
// refused a restore while hundreds of gigabytes are free.
var stageFloor = func(total int64) int64 { return max(2<<30, min(total/20, 20<<30)) }

// DisableStageFloorForTests turns the free-space floor off for the rest of
// the process. Tests in other packages stage tiny bundles on whatever volume
// the machine has; real servers never call it.
func DisableStageFloorForTests() { stageFloor = func(int64) int64 { return 0 } }

// stageSpace shares one disk budget across all files in a staging operation.
type stageSpace struct {
	ctx             context.Context
	path, operation string
	allowance       int64
}

func (s *stageSpace) check(need int64) error {
	if s.ctx != nil && s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	total, free, err := datafs.Usage(s.path)
	if err != nil {
		return fmt.Errorf("could not check free disk space to %s: %w", s.operation, err)
	}
	available := max(0, free) - stageFloor(total)
	if available < need {
		mib := float64(need-available) / (1 << 20)
		return &insufficientSpaceError{operation: s.operation, mib: max(1, mib)}
	}
	s.allowance = min(available, stageSpaceInterval)
	return nil
}

func (s *stageSpace) writer(dst io.Writer) io.Writer {
	return stageWriter{space: s, dst: dst}
}

type stageWriter struct {
	space *stageSpace
	dst   io.Writer
}

func (w stageWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		if w.space.ctx != nil && w.space.ctx.Err() != nil {
			return written, w.space.ctx.Err()
		}
		if w.space.allowance == 0 {
			if err := w.space.check(min(int64(len(p)), stageSpaceInterval)); err != nil {
				return written, err
			}
		}
		chunk := p[:min(int64(len(p)), w.space.allowance)]
		n, err := w.dst.Write(chunk)
		w.space.allowance -= int64(n)
		written += n
		if err != nil {
			return written, err
		}
		if n != len(chunk) {
			return written, io.ErrShortWrite
		}
		p = p[n:]
	}
	return written, nil
}
