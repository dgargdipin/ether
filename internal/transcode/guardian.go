package transcode

import (
	"encoding/binary"
	"io"
	"sync"

	"github.com/braedonsaunders/ether/internal/encguard"
)

// The guardian is the same executable in a minimal internal mode
// (internal/encguard, which also holds its protocol). It runs from that
// package's init, before almost all of Ether's package initialization.
const (
	guardianEnv         = encguard.Env
	guardianArg         = encguard.Arg
	guardianPriorityEnv = encguard.PriorityEnv
)

// encoderOutput strips the internal handshake before forwarding progress data.
type encoderOutput struct {
	dst    io.Writer
	header [8]byte
	n      int
	pid    chan int
	once   sync.Once
}

func (w *encoderOutput) Write(p []byte) (int, error) {
	total := len(p)
	if w.n < len(w.header) {
		n := copy(w.header[w.n:], p)
		w.n += n
		p = p[n:]
		if w.n == len(w.header) {
			w.once.Do(func() { w.pid <- int(binary.BigEndian.Uint64(w.header[:])) })
		}
	}
	if len(p) == 0 {
		return total, nil
	}
	n, err := w.dst.Write(p)
	return total - len(p) + n, err
}
