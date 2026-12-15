package kindstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Leaf describes one part/page/chapter in a multi-part Sequence (spec §4.4, §5.1).
type Leaf struct {
	Name string
	MIME string
	Size int64
	Open func(ctx context.Context) (ByteSource, error)
}

const sequenceOpenLimit = 2

var errSequenceClosed = errors.New("kindstream: sequence closed")

type openLeafEntry struct {
	index int
	ready chan struct{}
	src   ByteSource
	err   error
	users int
}

// Sequence presents an ordered list of Leaf sources both as discrete addressable
// leaves (Leaf(i)) and as a single concatenated ByteSource (ReadAt) when every
// leaf has a known positive Size (spec §4.4, §5.1).
//
// Sequence opens leaves lazily on demand, holds at most 2 leaves open at a time
// (current + next), and prefetches the next leaf when a read crosses 90% of the
// current leaf.
type Sequence struct {
	leaves    []Leaf
	starts    []int64 // cumulative start offsets (len == len(leaves)+1)
	totalSize int64
	concatOK  bool
	concatErr error
	name      string
	mime      string

	mu          sync.Mutex
	lifetime    context.Context
	cancel      context.CancelFunc
	changed     chan struct{}
	open        []*openLeafEntry // least recently used first, including reserved opens
	prefetching bool
}

// NewSequence constructs a Sequence over leaves.
func NewSequence(leaves []Leaf) *Sequence {
	cp := slices.Clone(leaves)

	starts := make([]int64, len(cp)+1)
	concatOK := len(cp) > 0
	var concatErr error
	var total int64
	for i, l := range cp {
		if l.Size <= 0 {
			concatOK = false
			if concatErr == nil {
				concatErr = fmt.Errorf("kindstream: sequence leaf %d (%q) has unknown size %d; concatenated ReadAt requires known sizes", i, l.Name, l.Size)
			}
		} else if l.Size > math.MaxInt64-total {
			concatOK = false
			if concatErr == nil {
				concatErr = errors.New("kindstream: sequence size is too large")
			}
		} else {
			total += l.Size
		}
		starts[i+1] = total
	}
	if len(cp) == 0 {
		concatErr = errors.New("kindstream: empty sequence")
	}

	name := "sequence"
	mime := "application/octet-stream"
	if len(cp) > 0 {
		if cp[0].Name != "" {
			name = cp[0].Name
		}
		if cp[0].MIME != "" {
			mime = cp[0].MIME
		}
	}

	lifetime, cancel := context.WithCancel(context.Background())
	return &Sequence{
		lifetime:  lifetime,
		cancel:    cancel,
		changed:   make(chan struct{}),
		leaves:    cp,
		starts:    starts,
		totalSize: total,
		concatOK:  concatOK,
		concatErr: concatErr,
		name:      name,
		mime:      mime,
	}
}

// NewSequenceWithFirst transfers ownership of an already-open first leaf to
// the sequence. Its description must use the source's size.
func NewSequenceWithFirst(leaves []Leaf, first ByteSource) *Sequence {
	s := NewSequence(leaves)
	s.open = append(s.open, &openLeafEntry{src: first})
	return s
}

// Len returns the number of leaves in the sequence.
func (s *Sequence) Len() int { return len(s.leaves) }

// Leaf opens leaf i (0-based). The handle remains usable until Sequence.Close.
// Each read reacquires the source if it was evicted. Closing a handle is a no-op.
func (s *Sequence) Leaf(i int) (ByteSource, error) {
	return s.LeafContext(context.Background(), i)
}

// LeafContext is Leaf with an explicit context for opening the leaf on cache miss.
func (s *Sequence) LeafContext(ctx context.Context, i int) (ByteSource, error) {
	if i < 0 || i >= len(s.leaves) {
		return nil, fmt.Errorf("kindstream: leaf index %d out of range [0,%d)", i, len(s.leaves))
	}
	entry, err := s.acquireLeaf(ctx, i, -1)
	if err != nil {
		return nil, err
	}
	src := entry.src
	handle := &sequenceLeaf{s: s, index: i, size: src.Size(), name: src.Name(), mime: src.MIME()}
	s.releaseLeaf(entry)
	return handle, nil
}

func (s *Sequence) signalChange() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// reserveLeaf must run under mu. The replacement holds the slot while the
// evicted source closes and while the new one opens.
func (s *Sequence) reserveLeaf(idx, keep int) (*openLeafEntry, ByteSource) {
	var victim ByteSource
	if len(s.open) == sequenceOpenLimit {
		pos := slices.IndexFunc(s.open, func(entry *openLeafEntry) bool {
			return entry.users == 0 && entry.ready == nil && entry.index != keep
		})
		if pos < 0 {
			return nil, nil
		}
		victim = s.open[pos].src
		s.open = slices.Delete(s.open, pos, pos+1)
	}
	entry := &openLeafEntry{index: idx, ready: make(chan struct{}), users: 1}
	s.open = append(s.open, entry)
	return entry, victim
}

func (s *Sequence) acquireLeaf(ctx context.Context, idx, keep int) (*openLeafEntry, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if s.lifetime.Err() != nil {
			s.mu.Unlock()
			return nil, errSequenceClosed
		}
		for pos, entry := range s.open {
			if entry.index != idx {
				continue
			}
			s.open = append(slices.Delete(s.open, pos, pos+1), entry)
			entry.users++
			ready := entry.ready
			s.mu.Unlock()
			if ready != nil {
				select {
				case <-ready:
				case <-ctx.Done():
					s.releaseLeaf(entry)
					return nil, ctx.Err()
				case <-s.lifetime.Done():
					s.releaseLeaf(entry)
					return nil, errSequenceClosed
				}
			}
			return s.checkLease(ctx, entry)
		}

		entry, victim := s.reserveLeaf(idx, keep)
		if entry == nil && keep >= 0 {
			entry, victim = s.reserveLeaf(idx, -1)
		}
		changed := s.changed
		s.mu.Unlock()
		if entry != nil {
			s.openLeaf(ctx, entry, victim)
			return s.checkLease(ctx, entry)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.lifetime.Done():
			return nil, errSequenceClosed
		}
	}
}

// checkLease runs after the entry is ready, with one user already reserved.
func (s *Sequence) checkLease(ctx context.Context, entry *openLeafEntry) (*openLeafEntry, error) {
	err := entry.err
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if s.lifetime.Err() != nil {
		err = errSequenceClosed
	}
	if err != nil {
		s.releaseLeaf(entry)
		return nil, err
	}
	return entry, nil
}

func (s *Sequence) openLeaf(ctx context.Context, entry *openLeafEntry, victim ByteSource) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.lifetime, cancel)
	defer stop()
	defer cancel()
	if victim != nil {
		_ = victim.Close()
	}

	leaf := s.leaves[entry.index]
	var src ByteSource
	err := ctx.Err()
	switch {
	case s.lifetime.Err() != nil:
		err = errSequenceClosed
	case err != nil:
	case leaf.Open == nil:
		err = fmt.Errorf("kindstream: sequence leaf %d has nil Open callback", entry.index)
	default:
		src, err = leaf.Open(ctx)
		if err == nil {
			if src == nil {
				err = errors.New("kindstream: media part is unavailable")
			} else if leaf.Size > 0 && src.Size() != leaf.Size {
				err = errors.New("kindstream: media part size changed")
			}
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil && src != nil {
		_ = src.Close()
		src = nil
	}

	s.mu.Lock()
	entry.src, entry.err = src, err
	close(entry.ready)
	entry.ready = nil
	if err != nil {
		s.removeLeaf(entry)
	}
	s.signalChange()
	s.mu.Unlock()
}

func (s *Sequence) removeLeaf(entry *openLeafEntry) {
	if pos := slices.Index(s.open, entry); pos >= 0 {
		s.open = slices.Delete(s.open, pos, pos+1)
	}
}

func (s *Sequence) releaseLeaf(entry *openLeafEntry) {
	s.mu.Lock()
	entry.users--
	closeSource := entry.users == 0 && entry.src != nil && s.lifetime.Err() != nil
	if entry.users == 0 {
		if closeSource {
			s.removeLeaf(entry)
		}
		s.signalChange()
	}
	s.mu.Unlock()
	if closeSource {
		_ = entry.src.Close()
	}
}

func (s *Sequence) prefetchNext(ctx context.Context, idx int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if idx >= len(s.leaves) || s.prefetching || s.lifetime.Err() != nil {
		return
	}
	for _, entry := range s.open {
		if entry.index == idx {
			return
		}
	}
	entry, victim := s.reserveLeaf(idx, idx-1)
	if entry == nil {
		return
	}
	s.prefetching = true
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		s.openLeaf(ctx, entry, victim)
		s.releaseLeaf(entry)
		s.mu.Lock()
		s.prefetching = false
		s.mu.Unlock()
	}()
}

// ReadAt reads len(p) bytes at offset off across the concatenated leaves.
func (s *Sequence) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), p, off)
}

// ReadAtContext reads len(p) bytes at offset off across the concatenated leaves using ctx.
func (s *Sequence) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if !s.concatOK {
		return 0, s.concatErr
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, fmt.Errorf("kindstream: negative sequence read offset %d", off)
	}
	if off >= s.totalSize {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}

	want := len(p)
	hitEOF := false
	if rem := s.totalSize - off; int64(want) > rem {
		want = int(rem)
		hitEOF = true
	}

	// Find first leaf whose end offset > off.
	leafIdx := sort.Search(len(s.leaves), func(i int) bool {
		return s.starts[i+1] > off
	})

	totalRead := 0
	for totalRead < want && leafIdx < len(s.leaves) {
		leafStart := s.starts[leafIdx]
		leafSize := s.leaves[leafIdx].Size
		relOff := (off + int64(totalRead)) - leafStart
		avail := leafSize - relOff
		chunk := want - totalRead
		if int64(chunk) > avail {
			chunk = int(avail)
		}

		entry, err := s.acquireLeaf(ctx, leafIdx, leafIdx+1)
		if err != nil {
			return totalRead, err
		}

		n, rerr := readSequenceLeaf(ctx, entry.src, p[totalRead:totalRead+chunk], relOff)
		s.releaseLeaf(entry)
		totalRead += n
		if n < chunk {
			if rerr == nil || errors.Is(rerr, io.EOF) {
				rerr = io.ErrUnexpectedEOF
			}
			return totalRead, rerr
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return totalRead, rerr
		}
		// Only speculate after a successful read that needs no more parts.
		if totalRead == want && ctx.Err() == nil && relOff+int64(n) >= leafSize-leafSize/10 {
			s.prefetchNext(ctx, leafIdx+1)
		}
		leafIdx++
	}

	if hitEOF || totalRead < len(p) {
		return totalRead, io.EOF
	}
	return totalRead, nil
}

// Size returns the sum of all leaf sizes when known, or 0 if any leaf has
// unknown size.
func (s *Sequence) Size() int64 {
	if !s.concatOK {
		return 0
	}
	return s.totalSize
}

// Name returns the sequence's display name.
func (s *Sequence) Name() string { return s.name }

// MIME returns the sequence's MIME type.
func (s *Sequence) MIME() string { return s.mime }

// OpenLeafCount returns the number of currently open leaves (at most 2).
func (s *Sequence) OpenLeafCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, entry := range s.open {
		if entry.src != nil {
			count++
		}
	}
	return count
}

// IsLeafOpen reports whether leaf i is currently open in the sequence pool.
func (s *Sequence) IsLeafOpen(i int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.open {
		if entry.index == i && entry.src != nil {
			return true
		}
	}
	return false
}

// Close cancels pending opens and closes idle leaves. Active reads retain their
// sources until they release them.
func (s *Sequence) Close() error {
	s.mu.Lock()
	s.cancel()
	var idle []ByteSource
	s.open = slices.DeleteFunc(s.open, func(entry *openLeafEntry) bool {
		if entry.users > 0 {
			return false
		}
		idle = append(idle, entry.src)
		return true
	})
	s.mu.Unlock()

	var firstErr error
	for _, src := range idle {
		if err := src.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type sequenceLeaf struct {
	s     *Sequence
	index int
	size  int64
	name  string
	mime  string
}

func (l *sequenceLeaf) Size() int64  { return l.size }
func (l *sequenceLeaf) Name() string { return l.name }
func (l *sequenceLeaf) MIME() string { return l.mime }
func (l *sequenceLeaf) Close() error { return nil }

func (l *sequenceLeaf) ReadAt(p []byte, off int64) (int, error) {
	return l.ReadAtContext(context.Background(), p, off)
}

func (l *sequenceLeaf) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	entry, err := l.s.acquireLeaf(ctx, l.index, -1)
	if err != nil {
		return 0, err
	}
	defer l.s.releaseLeaf(entry)
	return readSequenceLeaf(ctx, entry.src, p, off)
}

func readSequenceLeaf(ctx context.Context, src ByteSource, p []byte, off int64) (int, error) {
	if cr, ok := src.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	return src.ReadAt(p, off)
}
