package transcode

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// continuousStore receives a continuous encoder's HLS output over loopback
// HTTP PUT. Publication never waits on storage: ffmpeg hands every finished
// segment, fragment, init section and playlist to this receiver, which keeps
// the newest window in memory and serves it from there. DVR history goes to
// disk on one background writer per encoder; a slow or stalled disk delays
// (and, past a bounded queue, drops) only history, never a live segment.
type continuousStore struct {
	dir      string
	token    string
	runs     int64  // guarded by mu
	run      string // the only upload path accepted now; guarded by mu
	ln       net.Listener
	srv      *http.Server
	keep     int // segment files retained in memory per container
	notify   func()
	dvr      *LiveDVRStore
	budgeted bool

	mu      sync.Mutex
	files   map[string]*storeFile
	order   []string // segment files in arrival order, for the memory window
	queue   chan storeJob
	closed  bool
	done    chan struct{}
	dropped int // DVR writes skipped because the disk fell behind
	// Readers may finish what an ended encoder published: its files go when
	// the store is closed and nothing retains it.
	retainers int
	destroyed bool
	onDestroy func()
	// writeFile persists DVR history (os.WriteFile; tests stall it).
	writeFile func(string, []byte, os.FileMode) error
}

type storeFile struct {
	data     []byte // nil once only the disk copy remains
	onDisk   bool
	dvr      *LiveDVRFile
	received time.Time
}

type storeJob struct {
	name   string
	data   []byte
	remove bool
}

// storeQueue bounds DVR writes waiting for the disk (about a minute of
// segments in both containers at 2 s).
const storeQueue = 64

// storeMaxBody bounds one PUT: a segment at the highest continuous bitrate.
const storeMaxBody = 64 << 20

func newContinuousStore(dir string, keep int, notify func()) (*continuousStore, error) {
	return newBudgetedContinuousStore(dir, keep, notify, nil, false)
}

func newBudgetedContinuousStore(dir string, keep int, notify func(), cache *LiveDVRCache, rewind bool) (*continuousStore, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		ln.Close()
		return nil, err
	}
	s := &continuousStore{dir: dir, token: hex.EncodeToString(b[:]), ln: ln, keep: max(keep, 4), notify: notify, files: map[string]*storeFile{}, queue: make(chan storeJob, storeQueue), done: make(chan struct{}), writeFile: os.WriteFile}
	// ffmpeg keeps its PUT connections open between segments; an idle
	// close would make it reconnect on the publication path.
	s.srv = &http.Server{Handler: http.HandlerFunc(s.serveHTTP), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 10 * time.Minute, ErrorLog: log.New(io.Discard, "", 0)}
	if cache != nil {
		s.budgeted = true
		if rewind {
			s.dvr = cache.Open()
		}
	} else {
		go s.write()
	}
	go s.srv.Serve(ln)
	return s, nil
}

// url is the base a new encoder run writes to; names below it are file names.
// Every run gets its own, and only the newest one is accepted: a late upload
// from a stopped run can never complete or replace the next run's media.
func (s *continuousStore) url() string {
	return "http://" + s.ln.Addr().String() + "/" + s.fence() + "/"
}

// fence refuses every further upload from the runs started so far.
func (s *continuousStore) fence() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs++
	s.run = s.token + "-" + strconv.FormatInt(s.runs, 10)
	return s.run
}

// discardFrom forgets segments from seq on, which a stopped run left behind
// unlisted.
func (s *continuousStore) discardFrom(seq int64) {
	s.mu.Lock()
	var names []string
	for name := range s.files {
		if n, ok := storeSequence(name); ok && n >= seq {
			names = append(names, name)
		}
	}
	s.order = slices.DeleteFunc(s.order, func(name string) bool { return slices.Contains(names, name) })
	s.mu.Unlock()
	for _, name := range names {
		s.remove(name)
	}
}

func storeSequence(name string) (int64, bool) {
	if !storeSegment(name) {
		return 0, false
	}
	_, number, _ := strings.Cut(name, "-")
	seq, err := strconv.ParseInt(strings.TrimSuffix(number, filepath.Ext(name)), 10, 64)
	return seq, err == nil
}

func (s *continuousStore) serveHTTP(w http.ResponseWriter, r *http.Request) {
	run, name, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if !ok || !strings.HasPrefix(run, s.token) || name == "" || strings.ContainsAny(name, "/\\") || name != filepath.Base(name) {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodPut, http.MethodPost:
		data, err := readContinuousBody(r.Body, r.ContentLength)
		if err != nil || len(data) > storeMaxBody {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if !s.putFrom(run, name, data) {
			http.Error(w, "ended", http.StatusGone)
			return
		}
		w.WriteHeader(http.StatusCreated)
	case http.MethodDelete:
		// ffmpeg's own window is not the DVR window; the index evicts.
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

// A known HTTP body size avoids allocation growth as compressed segments
// arrive. FFmpeg may use chunked uploads, which still need the bounded read.
func readContinuousBody(body io.Reader, length int64) ([]byte, error) {
	if length > storeMaxBody {
		return nil, errors.New("continuous upload exceeds maximum size")
	}
	if length > 0 {
		data := make([]byte, int(length))
		_, err := io.ReadFull(body, data)
		return data, err
	}
	return io.ReadAll(io.LimitReader(body, storeMaxBody+1))
}

func storeSegment(name string) bool {
	return strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".m4s")
}

func (s *continuousStore) put(name string, data []byte) {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	s.putFrom(run, name, data)
}

// putFrom stores one upload unless its run has been replaced. The check and
// the store are one step.
func (s *continuousStore) putFrom(run, name string, data []byte) bool {
	s.mu.Lock()
	if s.closed || run != s.run {
		s.mu.Unlock()
		return false
	}
	f := &storeFile{data: data, received: time.Now()}
	old := s.files[name]
	s.files[name] = f
	if storeSegment(name) {
		if s.budgeted && old != nil {
			old.dvr.Forget()
			for i, n := range s.order {
				if n == name {
					s.order = append(s.order[:i], s.order[i+1:]...)
					break
				}
			}
		}
		s.order = append(s.order, name)
		if s.dvr != nil {
			if seq, ok := storeSequence(name); ok {
				f.dvr = s.dvr.Save(seq, data)
			}
		} else if !s.budgeted {
			select {
			case s.queue <- storeJob{name: name, data: data}:
			default:
				s.dropped++
			}
		}
		s.trimLocked()
	} else if name == "init.mp4" && !s.budgeted {
		// The init section is tiny and needed for the whole DVR window.
		select {
		case s.queue <- storeJob{name: name, data: data}:
		default:
		}
	}
	notify := s.notify
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return true
}

// trimLocked releases memory beyond the live window once a disk copy exists.
func (s *continuousStore) trimLocked() {
	for len(s.order) > 2*s.keep {
		name := s.order[0]
		f := s.files[name]
		if s.budgeted && f != nil {
			if f.dvr != nil && !f.dvr.Ready() {
				s.dvr.DiscardThrough(f.dvr.seq)
			}
			f.data = nil
		} else if f != nil && f.data != nil && !f.onDisk {
			// Still queued for the disk: keep it until written or dropped.
			if len(s.order) <= 2*s.keep+storeQueue {
				return
			}
			delete(s.files, name)
		} else if f != nil {
			f.data = nil
		}
		s.order = s.order[1:]
	}
}

func (s *continuousStore) write() {
	defer close(s.done)
	for job := range s.queue {
		path := filepath.Join(s.dir, job.name)
		if job.remove {
			_ = os.Remove(path)
			continue
		}
		err := s.writeFile(path, job.data, 0o600)
		s.mu.Lock()
		if f := s.files[job.name]; f != nil && err == nil {
			f.onDisk = true
		}
		s.trimLocked()
		s.mu.Unlock()
	}
}

// has reports whether name was received.
func (s *continuousStore) has(name string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[name]
	if f == nil {
		return time.Time{}, false
	}
	return f.received, true
}

// retained reports whether a segment can be opened from the live tier or disk.
// size is a newly received file's length, or 0 once memory no longer holds it.
func (s *continuousStore) size(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.files[name]; f != nil {
		return len(f.data)
	}
	return 0
}
func (s *continuousStore) retained(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[name]
	return !s.destroyed && f != nil && (len(f.data) > 0 ||
		(f.data == nil && (f.dvr.Ready() || !s.budgeted && f.onDisk)))
}

// open returns name's body from memory, or its DVR copy from disk.
func (s *continuousStore) open(name string) (io.ReadSeeker, time.Time, func(), error) {
	s.mu.Lock()
	f := s.files[name]
	if f == nil {
		s.mu.Unlock()
		return nil, time.Time{}, nil, os.ErrNotExist
	}
	data, received, disk := f.data, f.received, f.dvr
	s.mu.Unlock()
	if data != nil {
		return bytes.NewReader(data), received, func() {}, nil
	}
	if s.budgeted {
		if disk == nil {
			return nil, time.Time{}, nil, os.ErrNotExist
		}
		file, err := disk.Open()
		if err != nil {
			return nil, time.Time{}, nil, err
		}
		return file, received, func() { file.Close() }, nil
	}
	file, err := os.Open(filepath.Join(s.dir, name))
	if err != nil {
		return nil, time.Time{}, nil, err
	}
	return file, f.received, func() { file.Close() }, nil
}

// read returns immutable bytes for a playlist, init section or DASH track
// extraction. Memory-backed segments can be shared with the caller.
func (s *continuousStore) read(name string) ([]byte, bool) {
	s.mu.Lock()
	f := s.files[name]
	if f != nil && f.data != nil {
		data := f.data
		s.mu.Unlock()
		return data[:len(data):len(data)], true
	}
	s.mu.Unlock()
	r, _, done, err := s.open(name)
	if err != nil {
		return nil, false
	}
	defer done()
	b, err := io.ReadAll(r)
	return b, err == nil
}

// remove forgets name; its disk copy is deleted in the background.
func (s *continuousStore) remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[name]
	delete(s.files, name)
	if f != nil {
		f.dvr.Forget()
	}
	if f != nil && f.onDisk && !s.closed {
		select {
		case s.queue <- storeJob{name: name, remove: true}:
		default:
		}
	}
}

func (s *continuousStore) droppedWrites() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

func (s *continuousStore) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	_ = s.srv.Close()
	if !s.budgeted {
		close(s.queue)
		<-s.done
	}
	s.mu.Lock()
	destroy := s.retainers == 0 && !s.destroyed
	s.destroyed = s.destroyed || destroy
	s.mu.Unlock()
	if destroy {
		s.destroy()
	}
}

// retain keeps published files readable after close until release is called.
// It reports false once they are gone.
func (s *continuousStore) retain() (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.destroyed {
		return nil, false
	}
	s.retainers++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		s.retainers--
		destroy := s.closed && s.retainers == 0 && !s.destroyed
		s.destroyed = s.destroyed || destroy
		s.mu.Unlock()
		if destroy {
			// Removal waits for disk writers; never make a viewer wait for it.
			go s.destroy()
		}
	}), true
}

func (s *continuousStore) destroy() {
	if s.dvr != nil {
		s.dvr.Close()
	}
	s.mu.Lock()
	clear(s.files)
	s.order = nil
	done := s.onDestroy
	s.mu.Unlock()
	if done != nil {
		done()
	}
}
