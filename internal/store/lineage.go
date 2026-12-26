package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// Request lineage.
//
// A request's QueryStats count the statements whose context carries them.
// Work the request starts on a context without them (context.Background, a
// timeout of its own, DetachQueryStats, a goroutine started with a fresh
// context) still runs because of the request, and a gate that misses it
// misses the request's cost: a restricted viewer's Home once ran thousands
// of policy lookups on context.Background that no request counted.
//
// While the performance harness tracks lineage, each measured request runs
// its handler on a goroutine bound to its QueryStats (BindRequestLineage).
// A statement with no QueryStats in its context is traced through its
// goroutine's ancestry, the runtime's "created by ... in goroutine N", to a
// bound request goroutine, and recorded into that request's QueryStats as
// detached work. A statement no bound request started and no origin names
// (perftrace.WithOrigin) is unattributed: every request in flight on the
// same database records it so the gate can fail on it. Requests on another
// database (another App in the same process) are not its concern. Nothing
// here runs unless tracking is on.

var activeLineage atomic.Pointer[requestLineage]

type requestLineage struct {
	mu sync.Mutex
	// goroutines maps each goroutine resolved so far to the binding it
	// belongs to; nil records one that belongs to no bound request.
	goroutines map[uint64]*lineageBinding
	bindings   map[*lineageBinding]struct{}
	// background counts statements no request ran, by database and origin.
	background map[backgroundKey]*BackgroundWork
}

type lineageBinding struct {
	rec recorder
	// domain names the database the request runs on (LineageDomain).
	domain string
	mu     sync.Mutex
	// detached and unattributed are keyed by SQL text.
	detached     map[string]*StatementStat
	unattributed map[string]*StatementStat
}

// TrackRequestLineage turns lineage tracking on or off for the process.
// Only the performance harness turns it on.
func TrackRequestLineage(on bool) {
	if !on {
		activeLineage.Store(nil)
		return
	}
	activeLineage.CompareAndSwap(nil, &requestLineage{goroutines: map[uint64]*lineageBinding{}, bindings: map[*lineageBinding]struct{}{}, background: map[backgroundKey]*BackgroundWork{}})
}

// TracebackAncestors reports whether the process started with
// GODEBUG=tracebackancestors, under which a goroutine's stack names every
// ancestor. Without it, work whose starting goroutine has exited before it
// ran a statement cannot be traced to its request.
func TracebackAncestors() bool {
	for _, setting := range strings.Split(os.Getenv("GODEBUG"), ",") {
		if n, ok := strings.CutPrefix(strings.TrimSpace(setting), "tracebackancestors="); ok && n != "0" {
			return true
		}
	}
	return false
}

// RequestLineageTracked reports whether lineage tracking is on.
func RequestLineageTracked() bool { return activeLineage.Load() != nil }

// RequestLineage is what one bound request's lineage collected.
type RequestLineage struct {
	// Detached are statements its goroutines ran without its QueryStats;
	// they are also in its QueryStats.
	Detached []StatementStat
	// Unattributed are statements that ran while it was bound which no
	// bound request started and no origin names.
	Unattributed []StatementStat
}

// BindRequestLineage binds the calling goroutine, and every goroutine it
// starts from now on, to the QueryStats ctx carries, for a request on the
// database domain names (LineageDomain). release unbinds them and returns
// what the lineage collected; call it once the request's background work
// has settled. Without tracking it does nothing.
func BindRequestLineage(ctx context.Context, domain string) (release func() RequestLineage) {
	l := activeLineage.Load()
	rec := recorderFrom(ctx)
	if l == nil || rec == nil {
		return func() RequestLineage { return RequestLineage{} }
	}
	b := &lineageBinding{rec: rec, domain: domain, detached: map[string]*StatementStat{}, unattributed: map[string]*StatementStat{}}
	id, _ := currentGoroutine()
	l.mu.Lock()
	l.goroutines[id] = b
	l.bindings[b] = struct{}{}
	l.mu.Unlock()
	var once sync.Once
	var out RequestLineage
	return func() RequestLineage {
		once.Do(func() {
			l.mu.Lock()
			delete(l.bindings, b)
			for g, owner := range l.goroutines {
				if owner == b {
					delete(l.goroutines, g)
				}
			}
			l.mu.Unlock()
			b.mu.Lock()
			out.Detached = statementList(b.detached)
			out.Unattributed = statementList(b.unattributed)
			b.mu.Unlock()
		})
		return out
	}
}

func statementList(m map[string]*StatementStat) []StatementStat {
	out := make([]StatementStat, 0, len(m))
	for _, st := range m {
		out = append(out, *st)
	}
	return out
}

func (b *lineageBinding) note(m map[string]*StatementStat, query string, rows int64, d time.Duration) {
	b.mu.Lock()
	st := m[query]
	if st == nil {
		st = &StatementStat{SQL: query, Site: callSite()}
		m[query] = st
	}
	st.Count++
	st.Rows += rows
	st.Time += d
	b.mu.Unlock()
}

// lineageRecorder is the recorder for a statement whose context carries no
// QueryStats: the bound request its goroutine descends from, or nil.
func lineageRecorder() recorder {
	l := activeLineage.Load()
	if l == nil {
		return nil
	}
	if b := l.resolve(); b != nil {
		return &detachedRecorder{binding: b}
	}
	return nil
}

// statementRecorder is the recorder for a statement on the database domain
// names: its context's, or its lineage's. A statement with neither is
// background work: counted by origin for the domain (LineageBackground) and,
// when no origin names it, noted as unattributed in every request in flight
// there.
func statementRecorder(ctx context.Context, domain string) recorder {
	if rec := recorderFrom(ctx); rec != nil {
		return rec
	}
	l := activeLineage.Load()
	if l == nil {
		return nil
	}
	origin := ""
	if ctx != nil {
		origin = perftrace.Origin(ctx)
	}
	return &backgroundRecorder{lineage: l, domain: domain, origin: origin}
}

// BackgroundWork is the background statements one origin ran on a database
// while lineage was tracked. Unnamed work is keyed by its call site.
type BackgroundWork struct {
	Origin     string
	Named      bool
	Statements int64
	Rows       int64
}

type backgroundKey struct {
	domain, origin string
	named          bool
}

// LineageBackground returns and resets the background work counted on the
// database domain names.
func LineageBackground(domain string) []BackgroundWork {
	l := activeLineage.Load()
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []BackgroundWork
	for key, work := range l.background {
		if key.domain == domain {
			out = append(out, *work)
			delete(l.background, key)
		}
	}
	slices.SortFunc(out, func(a, b BackgroundWork) int { return cmp.Compare(b.Statements, a.Statements) })
	return out
}

// LineageDomain names the database db opens for request lineage.
func LineageDomain(ctx context.Context, db *sql.DB) (string, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var domain string
	err = conn.Raw(func(c any) error {
		switch c := c.(type) {
		case *stmtConn:
			domain = c.fileGate().lineageDomain()
		case *pgConn:
			domain = c.domain
		default:
			return fmt.Errorf("store: no lineage domain for %T", c)
		}
		return nil
	})
	return domain, err
}

// resolve finds the binding of the calling goroutine.
func (l *requestLineage) resolve() *lineageBinding {
	l.mu.Lock()
	bound := len(l.bindings) != 0
	l.mu.Unlock()
	if !bound {
		return nil
	}
	id, ancestors := currentGoroutine()
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.goroutines[id]; ok {
		return b
	}
	// With GODEBUG=tracebackancestors the stack names every ancestor, live
	// or not. Without it, only the parent is named; walk on through the
	// live goroutines, where an ancestor that has exited ends the walk.
	chain := []uint64{id}
	var found *lineageBinding
	resolved := false
	for _, g := range ancestors {
		if b, ok := l.goroutines[g]; ok {
			found, resolved = b, true
			break
		}
		chain = append(chain, g)
	}
	if !resolved && len(ancestors) == 1 {
		parents := allGoroutineParents()
		for g := parents[ancestors[0]]; g != 0 && len(chain) <= 64; g = parents[g] {
			if b, ok := l.goroutines[g]; ok {
				found = b
				break
			}
			chain = append(chain, g)
		}
	}
	for _, g := range chain {
		l.goroutines[g] = found
	}
	return found
}

// detachedRecorder records into a bound request's QueryStats and notes the
// statement as detached work.
type detachedRecorder struct{ binding *lineageBinding }

func (r *detachedRecorder) record(query, site string, rows int64, d time.Duration) {
	r.binding.rec.record(query, site, rows, d)
	r.binding.note(r.binding.detached, query, rows, d)
}
func (r *detachedRecorder) addSQLCounts(reads, writes, transactions int64) {
	r.binding.rec.addSQLCounts(reads, writes, transactions)
}
func (r *detachedRecorder) waited(d time.Duration) { r.binding.rec.waited(d) }
func (r *detachedRecorder) beganWrite()            { r.binding.rec.beganWrite() }

// backgroundRecorder counts a background statement by origin and, when no
// origin names it, notes it in every request in flight on its database.
type backgroundRecorder struct {
	lineage *requestLineage
	domain  string
	origin  string
}

func (r *backgroundRecorder) record(query, site string, rows int64, d time.Duration) {
	key := backgroundKey{domain: r.domain, origin: r.origin, named: r.origin != ""}
	if !key.named {
		if site == "" {
			site = callSite()
		}
		key.origin, _, _ = strings.Cut(site, " < ")
	}
	r.lineage.mu.Lock()
	work := r.lineage.background[key]
	if work == nil {
		work = &BackgroundWork{Origin: key.origin, Named: key.named}
		r.lineage.background[key] = work
	}
	work.Statements++
	work.Rows += rows
	var bindings []*lineageBinding
	if !key.named {
		for b := range r.lineage.bindings {
			if b.domain == r.domain {
				bindings = append(bindings, b)
			}
		}
	}
	r.lineage.mu.Unlock()
	for _, b := range bindings {
		b.note(b.unattributed, query, rows, d)
	}
}
func (r *backgroundRecorder) addSQLCounts(int64, int64, int64) {}
func (r *backgroundRecorder) waited(time.Duration)             {}
func (r *backgroundRecorder) beganWrite()                      {}

var (
	goroutineHeader = []byte("goroutine ")
	createdIn       = []byte(" in goroutine ")
	originatingFrom = []byte("[originating from goroutine ")
)

// currentGoroutine returns the calling goroutine's ID and its ancestors',
// nearest first: the goroutine that started it and, under
// GODEBUG=tracebackancestors, the ones that started that one in turn.
func currentGoroutine() (id uint64, ancestors []uint64) {
	held := stackBuffers.Get().(*[]byte)
	defer stackBuffers.Put(held)
	for {
		buf := *held
		if n := runtime.Stack(buf, false); n < len(buf) {
			return parseGoroutine(buf[:n])
		}
		*held = make([]byte, 2*len(buf))
	}
}

var stackBuffers = sync.Pool{New: func() any { buf := make([]byte, 8<<10); return &buf }}

// parseGoroutine reads one goroutine's ID and its ancestors' from its stack.
func parseGoroutine(stack []byte) (id uint64, ancestors []uint64) {
	if rest, ok := bytes.CutPrefix(stack, goroutineHeader); ok {
		if end := bytes.IndexByte(rest, ' '); end > 0 {
			id, _ = strconv.ParseUint(string(rest[:end]), 10, 64)
		}
	}
	own := stack
	if i := bytes.Index(stack, originatingFrom); i >= 0 {
		own = stack[:i]
	}
	if i := bytes.LastIndex(own, createdIn); i >= 0 {
		if parent := leadingNumber(own[i+len(createdIn):]); parent != 0 {
			ancestors = append(ancestors, parent)
		}
	}
	for rest := stack; ; {
		i := bytes.Index(rest, originatingFrom)
		if i < 0 {
			break
		}
		rest = rest[i+len(originatingFrom):]
		if g := leadingNumber(rest); g != 0 && !slices.Contains(ancestors, g) {
			ancestors = append(ancestors, g)
		}
	}
	return id, ancestors
}

func leadingNumber(b []byte) uint64 {
	end := 0
	for end < len(b) && b[end] >= '0' && b[end] <= '9' {
		end++
	}
	n, _ := strconv.ParseUint(string(b[:end]), 10, 64)
	return n
}

// allGoroutineParents maps every live goroutine to the goroutine that
// started it.
func allGoroutineParents() map[uint64]uint64 {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	out := map[uint64]uint64{}
	for _, stack := range bytes.Split(buf, []byte("\n\n")) {
		if id, ancestors := parseGoroutine(stack); id != 0 && len(ancestors) != 0 {
			out[id] = ancestors[0]
		}
	}
	return out
}
