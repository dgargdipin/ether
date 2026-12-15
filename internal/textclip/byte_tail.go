package textclip

import "sync"

// ByteTail retains a bounded suffix of a byte stream. It is safe for concurrent
// writers and readers. The zero value is ready to use.
type ByteTail struct {
	mu  sync.Mutex
	buf []byte
}

// Write keeps at most limit bytes, including the end of p. Use the same
// positive limit for every write to a given tail.
func (t *ByteTail) Write(p []byte, limit int) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.buf == nil {
		t.buf = make([]byte, 0, limit)
	}
	if len(p) >= limit {
		t.buf = append(t.buf[:0], p[len(p)-limit:]...)
		return len(p), nil
	}
	if drop := len(t.buf) + len(p) - limit; drop > 0 {
		t.buf = t.buf[:copy(t.buf, t.buf[drop:])]
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

// String returns a snapshot of the retained bytes.
func (t *ByteTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
