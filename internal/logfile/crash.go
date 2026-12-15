package logfile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

// Crash log file names inside the logs directory.
const (
	CrashLogName    = "crash.log"
	crashMarkerName = ".last-start"
	// DefaultCrashMaxSize caps crash.log; larger logs are moved to
	// crash.log.1 at startup.
	DefaultCrashMaxSize int64 = 5 << 20
)

// CrashLog is the result of PrepareCrashLog.
type CrashLog struct {
	// File is open for appending; hand it to debug.SetCrashOutput (which
	// duplicates the descriptor) and then close it.
	File *os.File
	// Path is the active crash log path.
	Path string
	// PreviousTracePath points to the trace when Changed is true.
	PreviousTracePath string
	// Changed reports that the crash log was written since the previous
	// start, i.e. the previous run died with a fatal error.
	Changed bool
}

// PrepareCrashLog opens <dir>/crash.log for appending, rotating it to
// crash.log.1 first when it exceeds maxSize (<= 0: DefaultCrashMaxSize),
// and reports whether it changed since the previous call (tracked by a
// snapshot saved after opening the active file).
func PrepareCrashLog(dir string, maxSize int64) (*CrashLog, error) {
	if maxSize <= 0 {
		maxSize = DefaultCrashMaxSize
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("logfile: %w", err)
	}
	path := filepath.Join(dir, CrashLogName)
	marker := filepath.Join(dir, crashMarkerName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, fileMode)
	if err != nil {
		return nil, fmt.Errorf("logfile: %w", err)
	}
	current, err := snapshotCrashFile(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("logfile: %w", err)
	}

	var tracePath string
	if current.Size > 0 && current.changedSince(marker) {
		tracePath = path
	}
	if current.Size > maxSize {
		f.Close()
		archive := path + ".1"
		if err := os.Rename(path, archive); err != nil {
			return nil, fmt.Errorf("logfile: could not rotate crash log: %w", err)
		}
		if tracePath != "" {
			tracePath = archive
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, fileMode)
		if err != nil {
			return nil, fmt.Errorf("logfile: %w", err)
		}
		current, err = snapshotCrashFile(f)
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("logfile: %w", err)
		}
	}
	data, err := json.Marshal(current)
	if err == nil {
		err = atomicfile.Write(marker, data, fileMode)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("logfile: could not save crash log marker: %w", err)
	}
	return &CrashLog{File: f, Path: path, PreviousTracePath: tracePath, Changed: tracePath != ""}, nil
}

type crashSnapshot struct {
	Modified time.Time
	Size     int64
	Volume   uint64
	Index    uint64
}

func snapshotCrashFile(f *os.File) (crashSnapshot, error) {
	st, err := f.Stat()
	if err != nil {
		return crashSnapshot{}, err
	}
	volume, index := crashFileID(f, st)
	return crashSnapshot{Modified: st.ModTime().UTC(), Size: st.Size(), Volume: volume, Index: index}, nil
}

func (current crashSnapshot) changedSince(marker string) bool {
	data, err := os.ReadFile(marker)
	if err != nil {
		return true
	}
	if len(data) == 0 {
		// Older versions used an empty marker and compared its mtime.
		st, err := os.Stat(marker)
		return err != nil || current.Modified.After(st.ModTime())
	}
	var previous crashSnapshot
	return json.Unmarshal(data, &previous) != nil || current != previous
}
