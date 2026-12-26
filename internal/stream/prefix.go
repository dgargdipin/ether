package stream

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Serving the decoded prefix of the article a live read waits on.
//
// A live read normally waits until its article has arrived and passed its
// CRC. A prefix fetch lets the head article of a live read hand out bytes as
// they are decoded (core.ArticleProgress), under three rules: the yEnc header
// alone must prove where the article sits before any byte is published; only
// the copy that proved it publishes; and the caller confirms afterwards that
// every byte it handed out equals the verified article, ending its response
// otherwise. The hot buffer, the disk cache and repair still see only the
// flight's verified result.

// articlePrefix receives one live flight's decoded prefix.
type articlePrefix struct {
	pf   *postedFile
	slot int

	mu      sync.Mutex
	data    []byte // published bytes of the copy that proved its place
	begin   int64  // file offset of data[0]
	size    int64  // the article's announced length
	header  core.ArticlePart
	refused bool // a report did not prove its place: publish nothing
	wake    chan struct{}
}

func newArticlePrefix(pf *postedFile, slot int) *articlePrefix {
	return &articlePrefix{pf: pf, slot: slot, wake: make(chan struct{})}
}

func (a *articlePrefix) progress() *core.ArticleProgress {
	return &core.ArticleProgress{Prefix: a.observe}
}

// observe is the flight's core.ArticleProgress.Prefix.
func (a *articlePrefix) observe(part core.ArticlePart, data []byte) {
	if len(data) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.refused:
		return
	case a.data == nil:
		if !a.pf.provesPlace(a.slot, part) {
			a.refused = true
			return
		}
		a.begin, a.size = part.Begin-1, part.End-part.Begin+1
		a.header = part
	case &data[0] != &a.data[0]:
		// Another copy (a retry or another provider). The caller compares
		// what it handed out with the verified article instead.
		return
	}
	a.data = data[:min(int64(len(data)), a.size)]
	close(a.wake)
	a.wake = make(chan struct{})
}

// at returns the published bytes from file offset off on, and a channel
// closed by the next publication.
func (a *articlePrefix) at(off int64) ([]byte, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if off >= a.begin && off < a.begin+int64(len(a.data)) {
		return a.data[off-a.begin:], a.wake
	}
	return nil, a.wake
}

// finish stops further publication, including from a losing provider
// canceled by a hedge, and says whether any bytes were made available.
func (a *articlePrefix) finish() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refused = true
	return len(a.data) > 0
}

// acceptReplacement stops prefix publication if a verified duplicate can
// also confirm any bytes already made available to the reader.
func (a *articlePrefix) acceptReplacement(seg *segData) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.data) > 0 && (!seg.crcChecked || !seg.rangeExact ||
		seg.begin != a.begin || int64(len(seg.data)) != a.size ||
		seg.name != a.header.Name || seg.fileSize != a.header.FileSize ||
		seg.total != a.header.Total || !bytes.HasPrefix(seg.data, a.data)) {
		return false
	}
	a.refused = true
	return true
}

// provesPlace reports whether an article header alone fixes where slot i's
// bytes go: it names this part of a file whose size is known, with the
// range the index holds for the slot (the conditions normalize marks
// rangeExact), under the name the index holds for the file. Wrappers,
// archive chunks and distrusted posts never qualify.
func (pf *postedFile) provesPlace(i int, part core.ArticlePart) bool {
	listed := pf.file.SegmentCount()
	begin, end, _ := pf.rangeOf(i)
	return pf.SizeKnown() && !pf.untrustedMeta() && pf.numSlots() == listed &&
		part.Part == i+1 && part.Total == listed && part.FileSize == pf.Size() &&
		part.Begin == begin+1 && part.End == end && part.End >= part.Begin &&
		part.Name != "" && part.Name == pf.Name()
}

// prefixFetch is a live fetch of one slot that may hand out its decoded
// prefix before the article completes.
type prefixFetch struct {
	prefix *articlePrefix
	done   chan struct{}
	seg    *segData
	err    error

	sent   []byte // bytes take handed out (a view of the published copy)
	sentAt int64  // file offset of sent[0]
}

// startPrefixFetch fetches slot i at live priority. Only a flight this
// fetch starts reports its prefix; joined work is waited on as usual.
func (e *Engine) startPrefixFetch(ctx context.Context, rel *release, pf *postedFile, i int, fo fetchOpts) *prefixFetch {
	f := &prefixFetch{prefix: newArticlePrefix(pf, i), done: make(chan struct{})}
	fo.prefix = f.prefix
	fo.progress = f.prefix.progress()
	go func() {
		defer close(f.done)
		f.seg, f.err = e.segmentRaw(ctx, rel, pf, i, core.PriorityLive, fo)
	}()
	return f
}

// take copies published bytes at file offset off into p as soon as there
// are any. It returns 0 and no error when the fetch ended first; the caller
// then reads the verified article as usual. Call it once per fetch.
func (f *prefixFetch) take(ctx context.Context, p []byte, off int64) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		select {
		case <-f.done:
			return 0, nil
		default:
		}
		data, wake := f.prefix.at(off)
		if len(data) > 0 {
			n := copy(p, data)
			f.sent, f.sentAt = data[:n], off
			return n, nil
		}
		select {
		case <-wake:
		case <-f.done:
			return 0, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// confirm waits for the verified article and checks that the bytes take
// handed out are exactly its bytes. Anything else is an error: those bytes
// have left and cannot be replaced.
func (f *prefixFetch) confirm(ctx context.Context) error {
	_, err := f.confirmRest(ctx)
	return err
}

// confirmRest is confirm, also returning the verified bytes that follow
// the ones handed out, to the end of the article.
func (f *prefixFetch) confirmRest(ctx context.Context) ([]byte, error) {
	select {
	case <-f.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if len(f.sent) == 0 {
		return nil, nil
	}
	a := f.prefix
	if f.err != nil {
		return nil, fmt.Errorf("stream: %s part %d failed after its first bytes were sent: %w", a.pf.Name(), a.slot+1, f.err)
	}
	seg := f.seg
	if !seg.rangeExact || seg.begin != a.begin || int64(len(seg.data)) != a.size ||
		seg.name != a.header.Name || seg.fileSize != a.header.FileSize || seg.total != a.header.Total {
		return nil, fmt.Errorf("stream: %s part %d: verified article differs from the prefix layout: %w", a.pf.Name(), a.slot+1, ErrCorrupt)
	}
	lo, n := f.sentAt-seg.begin, int64(len(f.sent))
	if lo < 0 || lo+n > int64(len(seg.data)) || !bytes.Equal(seg.data[lo:lo+n], f.sent) {
		return nil, fmt.Errorf("stream: %s part %d: verified article differs from bytes already sent: %w", a.pf.Name(), a.slot+1, ErrCorrupt)
	}
	if !seg.crcChecked {
		// The copy that won was accepted without a CRC that applies to
		// it: fine for an ordinary read, not to vouch for bytes that left
		// before the trailer.
		return nil, fmt.Errorf("stream: %s part %d: no checked CRC for bytes already sent: %w", a.pf.Name(), a.slot+1, ErrCorrupt)
	}
	return seg.data[lo+n:], nil
}

// UpdateArticlePrefix turns serving decoded article prefixes on or off for
// reads that start from now on.
func (e *Engine) UpdateArticlePrefix(on bool) {
	e.prefixOn.Store(on)
}

// ReadAtProvisional implements core.ProvisionalReaderAt. With
// Options.ArticlePrefix it may return the proven decoded prefix of the
// article the read starts in, before that article is checked, with a
// confirmation; otherwise, or when nothing early is ready before the
// article itself, it is ReadAtContext.
func (s *source) ReadAtProvisional(parent context.Context, p []byte, off int64) (int, func(context.Context) ([]byte, error), error) {
	pf, i, at, n, headEnd, ok := s.prefixSlot(parent, p, off)
	if !ok {
		n, err := s.ReadAtContext(parent, p, off)
		return n, nil, err
	}
	ctx := core.WithStreamKey(parent, s)
	if s.e.opts.BackoffHold > 0 {
		ctx = withBackoffHold(ctx, time.Now().Add(s.e.opts.BackoffHold))
	}
	ctx, cancel := context.WithTimeout(ctx, s.e.opts.ReadTimeout)
	stop := context.AfterFunc(s.ctx, cancel)
	end := func() { stop(); cancel() }
	fetch := s.e.startPrefixFetch(ctx, s.rel, pf, i, s.fo)
	got, err := fetch.take(ctx, p[:n], at)
	if got > 0 && !s.damaged() {
		// Read-ahead starts past this article: inside it, read-ahead
		// would join the article's fetch and keep it running for the
		// source after this response is gone.
		var c *cursor
		if !core.IsPlaybackProbe(parent) && core.UsenetReadAheadAllowed(parent) && !s.isTailProbe(off, int64(len(p)), s.plan.size) {
			tally := s.sessions.of(core.PlaybackReadFrom(parent).PlayID)
			c, _ = s.readAheadPast(off, int64(len(p)), headEnd, tally)
		}
		return got, func(cctx context.Context) ([]byte, error) {
			defer end()
			rest, err := fetch.confirmRest(cctx)
			if err == nil {
				s.noteDelivered(c, off, int64(got))
				s.growDeliveryWindow(c, int64(len(p)))
			}
			if err != nil && cctx.Err() == nil && parent.Err() == nil {
				// A player resuming inside this article must not be sent
				// more of the same copy: no early reads from this source.
				s.prefixFailed.Store(true)
			}
			return rest, err
		}, nil
	}
	end()
	if s.ctx.Err() != nil {
		return 0, nil, ErrClosed
	}
	if err != nil && parent.Err() != nil {
		return 0, nil, err
	}
	var failure *prefixFailure
	if got == 0 {
		// The early fetch ended (or timed out) without handing anything
		// out. Its failure is this read's fetch: the usual path below
		// handles it (repair, damage, classification) without fetching
		// the article again.
		if err == nil {
			// take observed completion before returning zero bytes.
			err = fetch.err
		}
		if err != nil {
			failure = &prefixFailure{pf: pf, slot: i, err: err}
		}
	}
	// Nothing went out early (the checked article was ready first, the
	// early fetch failed or damage was recorded meanwhile): the usual path
	// serves the read, with its retries and damage handling.
	// Read-ahead starts past the article this read began in: its fetch
	// is this read's.
	n, err = s.readAtWithPriority(parent, p, off, true, headEnd, core.PriorityLive, failure)
	return n, nil, err
}

// prefixFailure hands a failed early fetch of one slot to the ordinary
// read that follows it, which takes it as its own fetch's result once.
type prefixFailure struct {
	pf   *postedFile
	slot int
	err  error
	used atomic.Bool
}

func (s *source) damaged() bool {
	s.damage.mu.Lock()
	defer s.damage.mu.Unlock()
	return len(s.damage.spans) > 0
}

// prefixSlot picks what a provisional read may serve early: the article
// the read starts in, in a plain single-file layout, not in memory yet. at
// is the read's offset in the file, n how much of p it covers and headEnd
// where the article ends.
func (s *source) prefixSlot(ctx context.Context, p []byte, off int64) (pf *postedFile, i int, at int64, n int, headEnd int64, ok bool) {
	if !s.e.prefixOn.Load() || s.prefixFailed.Load() || len(p) == 0 || off < 0 || off >= s.plan.size || s.ctx.Err() != nil ||
		s.plan.kind != kindPlain || len(s.plan.vols) != 1 || s.plan.shiftedOffsets ||
		len(s.plan.spans) > 0 || len(s.plan.sub) > 0 || s.plan.encrypted != nil || s.fo.noRepair ||
		core.DownloadRange(ctx) || core.IsBackgroundCheck(ctx) || s.damaged() {
		return nil, 0, 0, 0, 0, false
	}
	if _, ok := s.e.fetcher.(core.ProgressiveArticleFetcher); !ok {
		return nil, 0, 0, 0, 0, false
	}
	pcs := s.plan.layout().pieces(off, min(int64(len(p)), s.plan.size-off))
	if len(pcs) == 0 || !s.plan.isVerified(pcs[0].vol) {
		return nil, 0, 0, 0, 0, false
	}
	pf = s.plan.vols[pcs[0].vol]
	i = pf.locate(pcs[0].off)
	_, end, _ := pf.rangeOf(i)
	if pf.msgID(i) == "" || s.e.hot.has(segKey{s.rel.digest, pf.cacheSlot(i)}) || end <= pcs[0].off {
		return nil, 0, 0, 0, 0, false
	}
	return pf, i, pcs[0].off, int(pcs[0].n), off + end - pcs[0].off, true
}

// A probe stays on its own lane; it never serves unchecked bytes.
func (s *probeSource) ReadAtProvisional(ctx context.Context, p []byte, off int64) (int, func(context.Context) ([]byte, error), error) {
	n, err := s.ReadAtContext(ctx, p, off)
	return n, nil, err
}
