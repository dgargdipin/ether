package playback

import (
	"context"
	"io"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// SubtitleSource is a lease of one exact playback generation. Its context is
// cancelled on source retirement or session teardown. Close must be called even
// when no subtitle is obtained. This is not playback admission or authorization;
// the caller must authorize the playback session first.
type SubtitleSource struct {
	Context    context.Context
	Session    *core.PlaySession
	InputURL   string
	manager    *Manager
	session    *session
	generation *generation
	revision   string
	once       sync.Once
}

// LeaseSubtitleSource never resolves, prepares, probes or reads source bytes.
func (m *Manager) LeaseSubtitleSource(ctx context.Context, id, revision string) (*SubtitleSource, error) {
	return m.leaseSubtitleSource(ctx, id, revision, "playing")
}

// LeaseStartingSubtitleSource also permits an opened source before the first
// playing report. Only the foreground playback subtitle worker uses it.
func (m *Manager) LeaseStartingSubtitleSource(ctx context.Context, id, revision string) (*SubtitleSource, error) {
	return m.leaseSubtitleSource(ctx, id, revision, "")
}

// LeaseManualSubtitleSource also permits a paused viewer to add a subtitle.
func (m *Manager) LeaseManualSubtitleSource(ctx context.Context, id, revision string) (*SubtitleSource, error) {
	return m.leaseSubtitleSource(ctx, id, revision, "paused")
}

func (m *Manager) leaseSubtitleSource(ctx context.Context, id, revision, allowedState string) (*SubtitleSource, error) {
	s := m.lookup(id)
	if s == nil || revision == "" {
		return nil, core.ErrSourceChanged
	}
	if err := lock(ctx, s.failSem); err != nil {
		return nil, err
	}
	defer unlock(s.failSem)
	ps := s.snapshot(m.now())
	if core.SourceRevision(ps) != revision {
		return nil, core.ErrSourceChanged
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.cur
	stateOK := s.viewerState == "playing" || s.viewerState == allowedState ||
		(allowedState == "" && s.viewerState == "buffering")
	if s.closed || !stateOK || g == nil || !g.acquire() {
		return nil, core.ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		g.release()
		return nil, err
	}
	return &SubtitleSource{Context: g.ctx, Session: ps, InputURL: m.urlFor(g), manager: m, session: s, generation: g, revision: revision}, nil
}

func (l *SubtitleSource) Close() {
	if l != nil {
		l.once.Do(func() { l.generation.release() })
	}
}

// Hold obtains a correction reader for this generation, never the session's
// replacement. Correction may call it later after waiting for a worker slot.
func (l *SubtitleSource) Hold() (io.ReaderAt, int64, func(), bool) {
	if l == nil || l.Context.Err() != nil || !l.generation.acquire() {
		return nil, 0, nil, false
	}
	g := l.generation
	if l.Context.Err() != nil {
		g.release()
		return nil, 0, nil, false
	}
	var once sync.Once
	return g.src, g.src.Size(), func() { once.Do(g.release) }, true
}

// Attach publishes a real cached text sidecar without restarting an encoder or
// changing a playback decision. Automatic callers must instead use WithPublication
// to acquire the source fence before their manual-intent database fence.
func (l *SubtitleSource) Attach(ctx context.Context, stream core.StreamInfo) (core.StreamInfo, error) {
	var out core.StreamInfo
	err := l.WithPublication(ctx, func(attach func(core.StreamInfo) (core.StreamInfo, error)) error {
		var err error
		out, err = attach(stream)
		return err
	})
	return out, err
}

// WithPublication acquires the source/failover fence BEFORE a caller opens its
// manual-intent database write fence. Lock order is source failSem -> intent DB
// row -> short session/generation mutexes. The callback must not do provider I/O
// or retain attach. This avoids holding SQLite's writer while awaiting failover.
func (l *SubtitleSource) WithPublication(ctx context.Context, fn func(func(core.StreamInfo) (core.StreamInfo, error)) error) error {
	if l == nil || fn == nil {
		return core.ErrSourceChanged
	}
	s := l.session
	if err := lock(ctx, s.failSem); err != nil {
		return err
	}
	defer unlock(s.failSem)
	if l.Context.Err() != nil || core.SourceRevision(s.snapshot(l.manager.now())) != l.revision {
		return core.ErrSourceChanged
	}
	return fn(func(stream core.StreamInfo) (core.StreamInfo, error) { return l.attachLocked(ctx, stream) })
}

func (l *SubtitleSource) attachLocked(ctx context.Context, stream core.StreamInfo) (core.StreamInfo, error) {
	if l == nil || stream.Type != "subtitle" || !stream.External || !strings.HasPrefix(stream.ExternalURL, "ether-subtitle:") || (stream.Codec != "srt" && stream.Codec != "vtt" && stream.Codec != "subrip" && stream.Codec != "webvtt") {
		return core.StreamInfo{}, core.ErrNotAvailable
	}

	s := l.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.cur != l.generation {
		return core.StreamInfo{}, core.ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		return core.StreamInfo{}, err
	}
	g := l.generation
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired || g.closed {
		return core.StreamInfo{}, core.ErrSourceChanged
	}
	merge := core.NewSidecarMerge(g.info.Streams)
	attached := merge.Add(stream)
	g.info.Streams = append(g.info.Streams, merge.Added...)
	return attached, nil
}

// SubtitleSourceEpoch is a cheap local enqueue key, not authorization or a
// source identity. It changes on replacement without reading media or storage.
func (m *Manager) SubtitleSourceEpoch(id string) uint64 {
	s := m.lookup(id)
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.cur == nil {
		return 0
	}
	return uint64(s.cur.n) + 1
}

// SearchFile identifies the file pinned by this lease, without opening a source.
func (l *SubtitleSource) SearchFile() (string, int64) {
	if l == nil || l.Context.Err() != nil {
		return "", 0
	}
	src := sharedInner(l.generation.src)
	return src.Name(), src.Size()
}

// ReadSearchAt reads only the requested range, with cancellation and without
// speculative read-ahead. Unsupported sources simply omit the search hash.
func (l *SubtitleSource) ReadSearchAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if l == nil || l.Context.Err() != nil {
		return 0, core.ErrSourceChanged
	}
	src := sharedInner(l.generation.src)
	ctx = core.WithReadOrigin(ctx, "playback.subtitle_search", "file hash")
	if r, ok := src.(core.PrefetchReaderAt); ok {
		return r.ReadAtPrefetchContext(ctx, p, off)
	}
	if r, ok := src.(core.MetadataReaderAt); ok {
		return r.ReadMetadataAtContext(ctx, p, off)
	}
	return 0, core.ErrNotAvailable
}
