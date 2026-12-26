package rangefile

import (
	"io"
	"sync"
)

const serveReadSize = 1 << 20

var serveBuffers = sync.Pool{New: func() any { return new([serveReadSize]byte) }}

// bufferedSeeker turns ServeContent's small copy reads into one larger read
// per refill. A SectionReader in src makes that one bounded ReadAt.
type bufferedSeeker struct {
	mu        sync.Mutex
	src       io.ReadSeeker
	buffer    *[serveReadSize]byte
	unread    []byte
	readErr   error
	onReadErr func(error)
}

func (s *bufferedSeeker) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.src == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(s.unread) == 0 && s.readErr == nil {
		if s.buffer == nil {
			s.buffer = serveBuffers.Get().(*[serveReadSize]byte)
		}
		n, err := s.src.Read(s.buffer[:])
		s.unread, s.readErr = s.buffer[:n], err
	}
	n := copy(p, s.unread)
	s.unread = s.unread[n:]
	// A bounded range can end before a read-ahead error. Report the error
	// only if the caller asks for bytes that the refill couldn't provide.
	if n < len(p) && s.readErr != nil {
		err := s.readErr
		s.readErr = nil
		if s.onReadErr != nil && err != io.EOF {
			s.onReadErr(err)
		}
		return n, err
	}
	return n, nil
}

func (s *bufferedSeeker) Seek(offset int64, whence int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.src == nil {
		return 0, io.ErrClosedPipe
	}
	if whence == io.SeekCurrent {
		offset -= int64(len(s.unread))
	}
	position, err := s.src.Seek(offset, whence)
	if err == nil {
		s.unread, s.readErr = nil, nil
	}
	return position, err
}

func (s *bufferedSeeker) release() {
	// A multipart producer can still be reading after ServeContent closes
	// its pipe. Join the read and prevent later reads before returning the buffer.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.src, s.unread, s.onReadErr = nil, nil, nil
	if s.buffer != nil {
		serveBuffers.Put(s.buffer)
		s.buffer = nil
	}
}
