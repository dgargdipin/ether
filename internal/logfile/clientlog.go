package logfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// Limits for the logs client apps upload. Any signed-in viewer can send
// them, so all three hold for the directory as a whole.
const (
	ClientLogKeep           = 20
	ClientLogMaxTotal int64 = 10 << 20
	ClientLogMaxAge         = 30 * 24 * time.Hour
	// clientLogMaxSize caps one stored file; masking can lengthen a log.
	clientLogMaxSize = 1 << 20
)

var clientLogName = regexp.MustCompile(`^clientlog-[a-z0-9-]{1,40}-[0-9]{14}(?:-[0-9]{1,2})?\.log$`)

// ClientLogs keeps the most recent logs uploaded by client apps beside the
// server's own logs.
type ClientLogs struct {
	dir string
	now func() time.Time
	mu  sync.Mutex
}

// NewClientLogs stores uploads in dir, which is created on the first Save.
func NewClientLogs(dir string) *ClientLogs {
	return &ClientLogs{dir: dir, now: time.Now}
}

// Save writes body without its credentials and drops the oldest uploads over
// the limits. It returns the file name used: name, or name with a number when
// that file exists. A failed write leaves no file and drops nothing.
func (c *ClientLogs) Save(name string, body []byte) (string, error) {
	if !clientLogName.MatchString(name) {
		return "", fmt.Errorf("logfile: invalid client log name %q", name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	text := redactClientLog(string(body))
	if err := os.MkdirAll(c.dir, dirMode); err != nil {
		return "", fmt.Errorf("logfile: %w", err)
	}
	f, name, err := c.create(name)
	if err != nil {
		return "", fmt.Errorf("logfile: %w", err)
	}
	_, err = f.WriteString(text)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(filepath.Join(c.dir, name))
		return "", fmt.Errorf("logfile: %w", err)
	}
	_, err = c.pruneLocked(name)
	return name, err
}

// Prune drops uploads over the limits and reports how many it removed.
func (c *ClientLogs) Prune() (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pruneLocked("")
}

// create never opens an existing file, so an upload cannot replace another.
func (c *ClientLogs) create(name string) (*os.File, string, error) {
	base := strings.TrimSuffix(name, ".log")
	for n := 2; ; n++ {
		f, err := os.OpenFile(filepath.Join(c.dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
		if err == nil || !errors.Is(err, fs.ErrExist) || n > ClientLogKeep+1 {
			return f, name, err
		}
		name = fmt.Sprintf("%s-%d.log", base, n)
	}
}

// pruneLocked keeps the newest uploads within the limits. saved is the file
// just written: it counts as the newest whatever the clock says.
func (c *ClientLogs) pruneLocked(saved string) (int64, error) {
	entries, err := os.ReadDir(c.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("logfile: %w", err)
	}
	var files []os.FileInfo
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !clientLogName.MatchString(entry.Name()) {
			continue
		}
		if info, err := entry.Info(); err == nil {
			files = append(files, info)
		}
	}
	sort.SliceStable(files, func(i, j int) bool {
		if a, b := files[i].Name() == saved, files[j].Name() == saved; a != b {
			return a
		}
		return files[i].ModTime().After(files[j].ModTime())
	})
	cutoff := c.now().Add(-ClientLogMaxAge)
	var total, removed int64
	var failures []error
	for i, info := range files {
		total += info.Size()
		if info.Name() == saved || i < ClientLogKeep && total <= ClientLogMaxTotal && info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(c.dir, info.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, fmt.Errorf("logfile: %w", err))
			continue
		}
		removed++
	}
	return removed, errors.Join(failures...)
}

// redactClientLog masks credentials line by line, as the log download does.
func redactClientLog(body string) string {
	var b strings.Builder
	for line := range strings.Lines(body) {
		b.WriteString(logredact.String(line))
		if b.Len() > clientLogMaxSize {
			return textclip.Bytes(b.String(), clientLogMaxSize)
		}
	}
	return b.String()
}
