package playback

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// One seek may need the container headers and index as well as the selected
// video packet. This byte budget applies across all FFmpeg range requests.
const previewReadBudget = 8 << 20

type previewInput struct {
	ctx       context.Context
	path      string
	remaining atomic.Int64
	reserved  atomic.Int64
}

// PreviewInput issues a bounded, expiring reader for a current loopback URL.
func (m *Manager) PreviewInput(ctx context.Context, input string) (string, func(), error) {
	path, ok := strings.CutPrefix(input, m.baseURL)
	if !ok || !strings.HasPrefix(path, "/src/") || strings.ContainsAny(path, "?#") {
		return "", nil, core.ErrNotAvailable
	}
	token := rand.Text()
	job := &previewInput{ctx: ctx, path: path}
	job.remaining.Store(previewReadBudget)
	m.previewInputs.Store(token, job)
	return input + "?background=1&preview=" + token, func() {
		m.previewInputs.Delete(token)
	}, nil
}

func (m *Manager) previewRead(r *http.Request) (*previewInput, bool) {
	token := r.URL.Query().Get("preview")
	if token == "" {
		return nil, true
	}
	value, ok := m.previewInputs.Load(token)
	if !ok {
		return nil, false
	}
	job := value.(*previewInput)
	return job, job.ctx.Err() == nil && r.URL.Path == job.path
}

func (p *previewInput) reserve(want int64) (int64, func()) {
	for {
		reserved := p.reserved.Load()
		n := min(want, max(0, p.remaining.Load()-reserved))
		if p.reserved.CompareAndSwap(reserved, reserved+n) {
			return n, func() { p.reserved.Add(-n) }
		}
	}
}

// PreviewPlaybackBusy protects sources while an opening is in flight or has
// yet to deliver its first meaningful bytes.
func (m *Manager) PreviewPlaybackBusy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingN > 0 {
		return true
	}
	now := m.now()
	for _, session := range m.sessions {
		if !session.closed && now.Sub(session.startedAt) < 8*time.Second && session.bytes.Load() == 0 {
			return true
		}
	}
	return false
}
