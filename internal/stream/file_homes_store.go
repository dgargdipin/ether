package stream

import (
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// homeStore keeps file homes in a small log in this node's data folder, so
// a listing cached before a restart is still found after it. The log is
// node-local even when the disk cache is shared: only this process writes it.
//
// A line is appended when a listing's file is first registered. The log is
// read once, on the first lookup (never at startup); reading it is local
// file work only, and homes whose release has gone are dropped when a lookup
// misses them. Once the log grows past twice what memory keeps (or past
// maxUnloadedHomeLog before it was ever read), a background compaction
// rewrites it from memory. Memory stays bounded by maxFileHomes, so the log
// does too.
//
// Each line carries a CRC of the rest of the line, so a torn or damaged line
// is skipped. A wrong home could still never serve wrong bytes: a shared hit
// must carry the article tag of one of the reader's own messages.
type homeStore struct {
	dir string
	log *slog.Logger

	loadOnce sync.Once
	wg       sync.WaitGroup // a running compaction

	mu         sync.Mutex // the log file and the fields below; taken before fileHomes.mu
	closed     bool
	loaded     bool  // the log was read into memory
	sized      bool  // size is known
	size       int64 // bytes in the log
	limit      int64 // size that starts a compaction
	compacting bool
	pending    []byte // lines appended while a compaction runs
}

const (
	homeLogName = "homes"
	// maxUnloadedHomeLog bounds a log that is only ever appended to (a node
	// whose reads all hit its own cache never reads it).
	maxUnloadedHomeLog = 8 << 20
	// homeLogSlack is the growth allowed past twice a compacted log.
	homeLogSlack = 256 << 10
)

type storedHome struct {
	id   fileIdentity
	home fileHome
}

func newHomeStore(dir string, log *slog.Logger) *homeStore {
	return &homeStore{dir: dir, log: log, limit: maxUnloadedHomeLog}
}

func (s *homeStore) path() string { return filepath.Join(s.dir, homeLogName) }

// appendHomeLine appends "<identity hex> <slot base> <quoted cache ID> <crc>".
func appendHomeLine(b []byte, r storedHome) []byte {
	start := len(b)
	b = hex.AppendEncode(b, r.id[:])
	b = append(b, ' ')
	b = strconv.AppendInt(b, int64(r.home.segBase), 10)
	b = append(b, ' ')
	b = strconv.AppendQuote(b, r.home.cacheID)
	sum := crc32.ChecksumIEEE(b[start:])
	b = fmt.Appendf(b, " %08x", sum)
	return append(b, '\n')
}

func parseHomeLine(line string) (storedHome, bool) {
	var r storedHome
	body, sumHex, ok := cutLast(line, ' ')
	if !ok || len(sumHex) != 8 {
		return r, false
	}
	sum, err := strconv.ParseUint(sumHex, 16, 32)
	if err != nil || uint32(sum) != crc32.ChecksumIEEE([]byte(body)) {
		return r, false
	}
	idHex, rest, ok := strings.Cut(body, " ")
	if !ok || hex.DecodedLen(len(idHex)) != len(r.id) {
		return r, false
	}
	if _, err := hex.Decode(r.id[:], []byte(idHex)); err != nil {
		return r, false
	}
	base, quoted, ok := strings.Cut(rest, " ")
	if !ok {
		return r, false
	}
	n, err := strconv.Atoi(base)
	if err != nil || n < 0 {
		return r, false
	}
	id, err := strconv.Unquote(quoted)
	if err != nil || id == "" {
		return r, false
	}
	r.home = fileHome{cacheID: id, segBase: n}
	return r, true
}

func cutLast(s string, sep byte) (before, after string, found bool) {
	if i := strings.LastIndexByte(s, sep); i >= 0 {
		return s[:i], s[i+1:], true
	}
	return s, "", false
}

func (s *homeStore) warn(msg string, err error) {
	if s.log != nil {
		s.log.Warn(msg, "err", err)
	}
}

// append adds newly registered homes to the log. It never rewrites the log
// itself: a log grown past its limit is compacted in the background.
func (s *homeStore) append(add []storedHome, h *fileHomes) {
	var b []byte
	for _, r := range add {
		b = appendHomeLine(b, r)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if err := s.appendLocked(b); err != nil {
		s.mu.Unlock()
		s.warn("stream: file homes log", err)
		return
	}
	if s.compacting {
		s.pending = append(s.pending, b...)
	}
	start := !s.compacting && s.size > s.limit
	if start {
		s.compacting = true
		s.wg.Add(1)
	}
	s.mu.Unlock()
	if start {
		go s.compact(h)
	}
}

func (s *homeStore) appendLocked(b []byte) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.path(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if !s.sized && err == nil {
		var info os.FileInfo
		if info, err = f.Stat(); err == nil {
			s.size, s.sized = info.Size(), true
		}
	} else {
		s.size += int64(len(b))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// load merges the log into h once. Homes registered in memory since start
// stay the most recent.
func (s *homeStore) load(h *fileHomes) {
	s.loadOnce.Do(func() {
		s.mu.Lock()
		data, err := os.ReadFile(s.path())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.warn("stream: file homes log", err)
		}
		s.size, s.sized, s.loaded = int64(len(data)), true, true
		s.mu.Unlock()

		// A later line is the more recent home of its file.
		files := map[fileIdentity][]fileHome{}
		last := map[fileIdentity]int{}
		lines := 0
		for line := range strings.SplitSeq(string(data), "\n") {
			r, ok := parseHomeLine(line)
			if !ok {
				continue // a torn last line, or a damaged one
			}
			lines++
			files[r.id] = withHome(files[r.id], r.home)
			last[r.id] = lines
		}
		order := make([]fileIdentity, 0, len(files))
		for id := range files {
			order = append(order, id)
		}
		slices.SortFunc(order, func(a, b fileIdentity) int { return last[a] - last[b] })

		h.mu.Lock()
		for _, id := range order {
			list := files[id]
			current, live := h.homes.Peek(id)
			if !live && h.homes.Len() >= maxFileHomes {
				continue // files registered since start keep their places
			}
			for _, home := range slices.Backward(current) {
				list = withHome(list, home)
			}
			h.homes.Add(id, list)
		}
		held := 0
		for _, list := range h.homes.All() {
			held += len(list)
		}
		h.mu.Unlock()

		s.mu.Lock()
		perLine := int64(160)
		if lines > 0 {
			perLine = max(1, int64(len(data))/int64(lines))
		}
		s.limit = 2*int64(held)*perLine + homeLogSlack
		start := !s.closed && !s.compacting && s.size > s.limit
		if start {
			s.compacting = true
			s.wg.Add(1)
		}
		s.mu.Unlock()
		if start {
			go s.compact(h)
		}
	})
}

// compact rewrites the log from memory, least recent first, without homes
// of releases the cache is known to have evicted. It runs in the
// background; lines appended meanwhile are kept.
func (s *homeStore) compact(h *fileHomes) {
	defer s.wg.Done()
	s.load(h)
	var snapshot []storedHome
	h.mu.Lock()
	for id, list := range h.homes.All() {
		// Most recent file first and, per file, most recent home first:
		// reversed below so replaying the log restores both orders.
		for _, home := range list {
			snapshot = append(snapshot, storedHome{id, home})
		}
	}
	h.mu.Unlock()
	slices.Reverse(snapshot)
	gone := map[string]bool{}
	var b []byte
	for _, r := range snapshot {
		evicted, seen := gone[r.home.cacheID]
		if !seen {
			evicted = h.evicted(r.home.cacheID)
			gone[r.home.cacheID] = evicted
		}
		if !evicted {
			b = appendHomeLine(b, r)
		}
	}
	err := s.replace(b)
	if err != nil {
		s.warn("stream: file homes rewrite", err)
	}
}

// replace swaps the log for b plus the lines appended since the compaction
// started.
func (s *homeStore) replace(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.compacting, s.pending = false, nil }()
	if s.closed {
		return nil
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, homeLogName+".*.tmp")
	if err != nil {
		return err
	}
	// The pending lines are written under s.mu, so none can be appended to
	// the old log between this write and the rename.
	b = append(b, s.pending...)
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.path())
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	s.size, s.sized = int64(len(b)), true
	s.limit = 2*s.size + homeLogSlack
	return nil
}

// close stops appends and waits for a running compaction.
func (s *homeStore) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.wg.Wait()
}
