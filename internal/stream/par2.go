package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/par2"
)

// PAR2 metadata use. Optional bounded repair lives in repair.go. This path
// reads the release's small PAR2 index file to
//
//   - name obfuscated files: the MD5 of a file's first 16 KiB, taken from
//     its first article, identifies the file description carrying its real
//     name and exact length (a unique exact length is the fallback), which
//     classifies it and orders archive volumes without content sniffing;
//   - check integrity: the first article of the main video (or of the first
//     archive volume) must match the recorded length, first-16k MD5 and any
//     slice checksums it covers, catching wrong or damaged uploads a yEnc
//     CRC cannot.
//
// All of it is best-effort: no PAR2, a failed fetch, an oversize index or
// an unparseable or foreign one leave the engine on its normal path.

const (
	// maxPar2Bytes bounds the listed (encoded) size of the index file read.
	maxPar2Bytes = 4 << 20
	// maxPar2Parts bounds its article count.
	maxPar2Parts = 16
)

// par2State keeps independent outcomes for the bounded set of files tried.
type par2State struct {
	mu       sync.Mutex
	set      *par2.Set // index published for ordinary naming and verification
	attempts map[*postedFile]par2Attempt
	skipped  bool
}

type par2Attempt struct {
	set  *par2.Set
	wait chan struct{}
}

// par2IndexFile returns the release's PAR2 index file if it exists and is
// small enough to read.
func (r *release) par2IndexFile() *postedFile {
	r.infoMu.RLock()
	f := nzb.Par2Index(r.doc.Files)
	r.infoMu.RUnlock()
	if f == nil {
		return nil
	}
	var pf *postedFile
	for _, c := range r.files {
		if c.file == f {
			pf = c
			break
		}
	}
	if pf == nil {
		return nil
	}
	if !par2Readable(pf) {
		r.p2.mu.Lock()
		first := !r.p2.skipped
		r.p2.skipped = true
		r.p2.mu.Unlock()
		if first {
			r.e.par2Skipped.Add(1)
			if debuggate.Enabled(context.Background(), r.e.log) {
				r.e.log.Debug("par2 index too large; not read", "bytes", f.Bytes(), "parts", pf.numSlots())
			}
		}
		return nil
	}
	return pf
}

func par2Readable(pf *postedFile) bool {
	return pf.file.Bytes() <= maxPar2Bytes && pf.numSlots() <= maxPar2Parts
}

// par2Ready returns the loaded index, or nil if none is loaded (yet).
func (r *release) par2Ready() *par2.Set {
	r.p2.mu.Lock()
	defer r.p2.mu.Unlock()
	return r.p2.set
}

// loadPar2 reads and parses PAR2 file pf (joining a load in flight). It
// returns nil when the file is unusable. A settled result is kept; a load
// cut short by ctx or a transient fetch error is retried by the next caller.
func (r *release) loadPar2(ctx context.Context, prio core.Priority, fo fetchOpts, pf *postedFile) *par2.Set {
	set := r.loadPar2Candidate(ctx, prio, fo, pf)
	if set != nil {
		r.p2.mu.Lock()
		r.p2.set = set
		r.p2.mu.Unlock()
	}
	return set
}

func (r *release) loadPar2Candidate(ctx context.Context, prio core.Priority, fo fetchOpts, pf *postedFile) *par2.Set {
	if pf == nil {
		return nil
	}
	for {
		r.p2.mu.Lock()
		if attempt, ok := r.p2.attempts[pf]; ok {
			r.p2.mu.Unlock()
			if attempt.wait == nil {
				return attempt.set
			}
			select {
			case <-attempt.wait:
				continue
			case <-ctx.Done():
				return nil
			}
		}
		if ctx.Err() != nil {
			r.p2.mu.Unlock()
			return nil
		}
		ch := make(chan struct{})
		if r.p2.attempts == nil {
			r.p2.attempts = make(map[*postedFile]par2Attempt)
		}
		r.p2.attempts[pf] = par2Attempt{wait: ch}
		r.p2.mu.Unlock()

		set, final := r.fetchPar2(ctx, prio, fo, pf)
		r.p2.mu.Lock()
		if final {
			r.p2.attempts[pf] = par2Attempt{set: set}
		} else {
			delete(r.p2.attempts, pf)
		}
		close(ch)
		r.p2.mu.Unlock()
		return set
	}
}

// fetchPar2 fetches every article of pf in parallel (through the hot
// buffer and segment cache) and parses what arrived.
func (r *release) fetchPar2(ctx context.Context, prio core.Priority, fo fetchOpts, pf *postedFile) (*par2.Set, bool) {
	n := pf.numSlots()
	fo.noRepair = true
	if core.StreamKey(ctx) == nil {
		ctx = core.WithStreamKey(ctx, r)
	}
	segs := make([]*segData, n)
	errs := make([]error, n)
	switch {
	case n == 1:
		segs[0], errs[0] = r.e.segment(ctx, r, pf, 0, prio, fo)
	case n > 1:
		b := &builder{e: r.e, rel: r, prio: prio, fo: fo}
		_ = b.parallel(ctx, n, func(ctx context.Context, i int) error {
			segs[i], errs[i] = r.e.segment(ctx, r, pf, i, prio, fo)
			return nil // a lost article only loses the packets it held
		})
	}
	if ctx.Err() != nil {
		return nil, false
	}
	final := true
	var data []byte
	if n == 1 {
		if errs[0] != nil || segs[0] == nil {
			if !isMissing(errs[0]) {
				final = false
			}
		} else if len(segs[0].data) <= 2*maxPar2Bytes {
			data = segs[0].data
		}
	} else if n > 1 {
		total := 0
		limit := n
		for i, s := range segs {
			if errs[i] != nil || s == nil {
				if !isMissing(errs[i]) {
					final = false
				}
				continue
			}
			if total+len(s.data) > 2*maxPar2Bytes {
				limit = i
				break
			}
			total += len(s.data)
		}
		if total > 0 {
			data = make([]byte, 0, total)
			for i := 0; i < limit; i++ {
				if errs[i] != nil || segs[i] == nil {
					continue
				}
				data = append(data, segs[i].data...)
			}
		}
	}
	set, err := par2.ParseContext(ctx, data)
	if ctx.Err() != nil {
		return nil, false
	}
	if err != nil {
		if final {
			r.e.par2Failed.Add(1)
		}
		if debuggate.Enabled(ctx, r.e.log) {
			r.e.log.Debug("par2 index unusable", "bytes", len(data), "outcome", logredact.ErrorKind(err))
		}
		return nil, final
	}
	if final {
		r.e.par2Loaded.Add(1)
	}
	if debuggate.Enabled(ctx, r.e.log) {
		r.e.log.Debug("par2 index loaded", "files", len(set.Files), "packets", set.Packets, "skipped", set.Skipped)
	}
	return set, final
}

// isPar2Head reports whether a file's first bytes are a PAR2 packet.
func isPar2Head(head []byte) bool { return bytes.HasPrefix(head, []byte(par2.Magic)) }

// identifyByPar2 finds the PAR2 file description of a posted file from its
// first article.
func identifyByPar2(set *par2.Set, pf *postedFile, head *segData) *par2.File {
	if set == nil || head == nil || head.begin != 0 {
		return nil
	}
	var size int64
	if pf.SizeKnown() {
		size = pf.Size()
	}
	f, _ := set.Identify(head.data, size)
	return f
}

// nameFromPar2 gives a posted file the real name recorded in PAR2.
func (b *builder) nameFromPar2(pf *postedFile, f *par2.File) bool {
	isDisc := pf.rememberDiscName(f.Name)
	name := f.BaseName()
	info := nzb.Classify(name)
	if name == "" || name == "." || info.Kind == nzb.KindUnknown {
		return isDisc
	}
	if pf.Name() != name {
		b.e.par2Named.Add(1)
	}
	b.rel.identifyFile(pf, name, info, nzb.IsObfuscated(name))
	if !pf.SizeKnown() && f.Length > 0 {
		pf.setAssumed(f.Length)
	}
	return true
}

// verifyPar2 checks the plan's first file against the release's PAR2 index
// and keeps the verdict on the plan. With wait it loads the index (joining
// a load in flight); otherwise it only uses an index already loaded. It
// returns an error wrapping ErrPar2Mismatch when the content is not what
// the poster hashed, and nil when it matches or cannot be checked.
func (r *release) verifyPar2(ctx context.Context, p *plan, prio core.Priority, fo fetchOpts, wait bool) error {
	if done, err := p.par2Verdict(); done {
		return err
	}
	var set *par2.Set
	if wait {
		set = r.loadPar2(ctx, prio, fo, r.par2IndexFile())
	}
	if set == nil {
		set = r.par2Ready()
	}
	if set == nil {
		return nil
	}
	final, err := r.e.checkPar2(ctx, r, p, set, prio, fo)
	if final {
		p.setPar2Verdict(err)
	}
	return err
}

// checkPar2 verifies the head of the plan's first volume (the video itself
// for plain posts) against the PAR2 description carrying its name.
func (e *Engine) checkPar2(ctx context.Context, r *release, p *plan, set *par2.Set, prio core.Priority, fo fetchOpts) (final bool, err error) {
	pf := p.vols[0]
	head, ferr := e.segment(ctx, r, pf, 0, prio, fo)
	if ferr != nil {
		// Missing articles are reported by the plan and the sampler.
		return false, nil
	}
	cands := set.Named(pf.Name())
	if len(cands) == 0 && head.name != "" {
		cands = set.Named(head.name)
	}
	if len(cands) == 0 || head.begin != 0 {
		return true, nil
	}
	var size int64
	if pf.SizeKnown() {
		size = pf.Size()
	}
	prefix := head.data
	if int64(len(prefix)) < par2.Hash16kSize && size > int64(len(prefix)) {
		// Articles smaller than 16 KiB: read the rest of the hashed range.
		buf := make([]byte, min(size, par2.Hash16kSize))
		n, err := e.readFile(ctx, r, pf, buf, 0, prio, fo)
		if err != nil && n < len(buf) {
			return false, nil
		}
		prefix = buf[:n]
	}
	var first error
	for _, f := range cands {
		checks, err := f.Verify(prefix, size)
		if err == nil {
			if checks > 0 {
				e.par2Verified.Add(1)
			}
			return true, nil
		}
		if first == nil {
			first = err
		}
	}
	e.par2Mismatches.Add(1)
	e.log.Warn("release content does not match its par2", "outcome", logredact.ErrorKind(first))
	return true, fmt.Errorf("%w: %w", ErrPar2Mismatch, first)
}

// par2Verdict returns the kept verification result.
func (p *plan) par2Verdict() (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.par2Done, p.par2Err
}

func (p *plan) setPar2Verdict(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.par2Done {
		p.par2Done, p.par2Err = true, err
	}
}

// par2Reason is a short reason for a health trace.
func par2Reason(err error) string {
	var mm *par2.MismatchError
	if errors.As(err, &mm) {
		return mm.Error()
	}
	return err.Error()
}
