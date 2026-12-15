package admin

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/logcategory"
)

// LogEntry is one captured log record.
type LogEntry struct {
	ID       uint64            `json:"id"`
	Time     time.Time         `json:"time"`
	Level    string            `json:"level"`
	Severity int               `json:"severity"`
	Category string            `json:"category"`
	Message  string            `json:"message"`
	Attrs    map[string]string `json:"attrs,omitempty"`
}

func (e LogEntry) clone() LogEntry {
	e.Attrs = maps.Clone(e.Attrs)
	return e
}

// LogBuffer is a concurrency-safe ring of recent log records. It backs the
// Logs page; install its Handler (usually teed with the console handler
// via TeeHandler) as the server logger.
type LogBuffer struct {
	mu         sync.Mutex
	entries    []LogEntry
	next       int
	full       bool
	cap        int
	sequence   uint64
	subs       map[chan LogEntry]struct{}
	categories logIndex
	components logIndex
}

type logIndex map[string]map[int]struct{}

func (idx logIndex) add(key string, slot int) {
	if key == "" {
		return
	}
	if idx[key] == nil {
		idx[key] = make(map[int]struct{})
	}
	idx[key][slot] = struct{}{}
}

func (idx logIndex) remove(key string, slot int) {
	delete(idx[key], slot)
	if len(idx[key]) == 0 {
		delete(idx, key)
	}
}

// NewLogBuffer creates a ring holding at most capacity entries
// (default 2000 when capacity <= 0).
func NewLogBuffer(capacity int) *LogBuffer {
	if capacity <= 0 {
		capacity = 2000
	}
	return &LogBuffer{entries: make([]LogEntry, capacity), cap: capacity, categories: make(logIndex), components: make(logIndex)}
}

// Add appends an entry, evicting the oldest when full.
func (b *LogBuffer) Add(e LogEntry) {
	if e.Severity == 0 {
		e.Severity = logSeverity(e.Level)
	}
	b.addOwned(e.clone())
}

// addOwned takes ownership of the entry's attribute map.
func (b *LogBuffer) addOwned(e LogEntry) {
	if e.Category == "" {
		e.Category = string(logcategory.Of(e.Message, e.Attrs))
	}
	b.mu.Lock()
	if b.full {
		old := b.entries[b.next]
		b.categories.remove(old.Category, b.next)
		b.components.remove(old.Attrs["component"], b.next)
	}
	b.sequence++
	e.ID = b.sequence
	b.entries[b.next] = e
	b.categories.add(e.Category, b.next)
	b.components.add(e.Attrs["component"], b.next)
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
			close(ch)
			delete(b.subs, ch)
		}
	}
	b.next++
	if b.next >= b.cap {
		b.next = 0
		b.full = true
	}
	b.mu.Unlock()
}

// Len reports how many entries are retained.
func (b *LogBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.full {
		return b.cap
	}
	return b.next
}

// Clear drops all entries and returns the first ID that can be added next.
func (b *LogBuffer) Clear() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next, b.full = 0, false
	clear(b.categories)
	clear(b.components)
	for ch := range b.subs {
		select {
		case ch <- LogEntry{}:
		default:
			close(ch)
			delete(b.subs, ch)
		}
	}
	clear(b.entries)
	return b.sequence + 1
}

// Entries returns up to limit entries, oldest first. level filters to that
// level or more severe ("info" includes warn+error); q is a
// case-insensitive substring over message and attrs. Empty filters match all.
func (b *LogBuffer) Entries(limit int, level, q string) []LogEntry {
	return b.query(limit, newLogFilter(level, q))
}

type logFacets struct {
	CategoryCounts  map[string]int `json:"categoryCounts"`
	ComponentCounts map[string]int `json:"componentCounts"`
}

type logSummary struct {
	logFacets
	Total      int      `json:"total"`
	Components []string `json:"components"`
	OldestID   uint64   `json:"oldestId"`
	NewestID   uint64   `json:"newestId"`
}

type logSnapshot struct {
	logSummary
	Entries []LogEntry `json:"entries"`
}

// snapshot takes one bounded copy of the ring and derives rows and facets
// from that same view. A zero limit requests only the summary.
func (b *LogBuffer) snapshot(limit int, filter logFilter) logSnapshot {
	b.mu.Lock()
	rows := b.retainedLocked()
	oldest := b.sequence + 1
	if len(rows) > 0 {
		oldest = rows[0].ID
	}
	result := logSnapshot{
		logSummary: logSummary{
			logFacets: logFacets{CategoryCounts: map[string]int{}, ComponentCounts: map[string]int{}},
			Total:     len(rows), OldestID: oldest, NewestID: b.sequence,
			Components: make([]string, 0, len(b.components)),
		},
		Entries: []LogEntry{},
	}
	for name := range b.components {
		result.Components = append(result.Components, name)
	}
	b.mu.Unlock()
	slices.Sort(result.Components)

	base := filter
	base.categories, base.components = nil, nil
	entries := rows[:0]
	for _, entry := range rows {
		if !base.matches(entry) {
			continue
		}
		component := entry.Attrs["component"]
		categoryMatches := len(filter.categories) == 0 || filter.categories[entry.Category]
		componentMatches := len(filter.components) == 0 || filter.components[component]
		if componentMatches {
			result.CategoryCounts[entry.Category]++
		}
		if component != "" && categoryMatches {
			result.ComponentCounts[component]++
		}
		if limit > 0 && categoryMatches && componentMatches {
			entries = append(entries, entry)
		}
	}
	if limit > 0 && len(entries) > 0 {
		result.Entries = cloneLogEntries(entries[max(0, len(entries)-limit):])
	}
	return result
}

func (b *LogBuffer) retainedLocked() []LogEntry {
	if !b.full {
		return slices.Clone(b.entries[:b.next])
	}
	ordered := make([]LogEntry, 0, b.cap)
	ordered = append(ordered, b.entries[b.next:]...)
	return append(ordered, b.entries[:b.next]...)
}

// The slice is private, but its maps still belong to the ring.
func cloneLogEntries(entries []LogEntry) []LogEntry {
	for i, entry := range entries {
		entries[i] = entry.clone()
	}
	return entries
}

func (b *LogBuffer) candidates(filter logFilter) []LogEntry {
	b.mu.Lock()
	if len(filter.categories) != 0 || len(filter.components) != 0 {
		idx, keys := b.categories, filter.categories
		if len(keys) == 0 || (len(filter.components) != 0 && b.components.count(filter.components) < idx.count(keys)) {
			idx, keys = b.components, filter.components
		}
		entries := make([]LogEntry, 0, idx.count(keys))
		for key := range keys {
			for slot := range idx[key] {
				entries = append(entries, b.entries[slot])
			}
		}
		b.mu.Unlock()
		slices.SortFunc(entries, func(first, second LogEntry) int { return cmp.Compare(first.ID, second.ID) })
		return entries
	}
	ordered := b.retainedLocked()
	b.mu.Unlock()
	return ordered
}

func (idx logIndex) count(keys map[string]bool) int {
	count := 0
	for key := range keys {
		count += len(idx[key])
	}
	return count
}

func (b *LogBuffer) query(limit int, filter logFilter) []LogEntry {
	entries := b.candidates(filter)
	out := entries[:0]
	for _, e := range entries {
		if filter.matches(e) {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return cloneLogEntries(out)
}

// Window returns the retained entries logged between from and to (inclusive),
// oldest first, that keep returns true for, at most limit of them (the most
// recent win). The callback receives a detached copy of any entry it checks.
func (b *LogBuffer) Window(from, to time.Time, limit int, keep func(LogEntry) bool) []LogEntry {
	if limit <= 0 {
		return nil
	}
	b.mu.Lock()
	n := b.next
	if b.full {
		n = b.cap
	}
	var out []LogEntry
	for i := 0; i < n; i++ {
		idx := i
		if b.full {
			idx = (b.next + i) % b.cap
		}
		e := b.entries[idx]
		if e.Time.Before(from) || e.Time.After(to) {
			continue
		}
		if keep != nil {
			e = e.clone()
			if !keep(e) {
				continue
			}
		}
		out = append(out, e)
	}
	b.mu.Unlock()
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	if keep == nil {
		return cloneLogEntries(out)
	}
	return out
}

func entryMatches(e LogEntry, qLower string) bool {
	if strings.Contains(strings.ToLower(e.Message), qLower) {
		return true
	}
	for k, v := range e.Attrs {
		if strings.Contains(strings.ToLower(k+"="+v), qLower) {
			return true
		}
	}
	return false
}

func logSeverity(level string) int {
	var parsed slog.Level
	if err := parsed.UnmarshalText([]byte(level)); err != nil {
		return int(slog.LevelInfo)
	}
	return int(parsed)
}

func parseLevel(level string) *int {
	if strings.TrimSpace(level) == "" {
		return nil
	}
	r := logSeverity(level)
	return &r
}

// Handler returns an slog.Handler that records into the buffer at
// slog.LevelDebug and above.
func (b *LogBuffer) Handler() slog.Handler {
	return &logHandler{buf: b, level: slog.LevelDebug}
}

type logHandler struct {
	buf   *LogBuffer
	level slog.Level
	attrs map[string]string
	group string
}

func (h *logHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *logHandler) Handle(_ context.Context, rec slog.Record) error {
	attrs := make(map[string]string, len(h.attrs)+rec.NumAttrs())
	maps.Copy(attrs, h.attrs)
	rec.Attrs(func(a slog.Attr) bool {
		flattenAttr(attrs, h.group, a)
		return true
	})
	h.buf.addOwned(LogEntry{
		Time:     rec.Time,
		Level:    rec.Level.String(),
		Severity: int(rec.Level),
		Message:  rec.Message,
		Attrs:    attrs,
	})
	return nil
}

func flattenAttr(dst map[string]string, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	key := a.Key
	if a.Equal(slog.Attr{}) {
		return
	}
	if prefix != "" {
		key = prefix + "." + key
	}
	if a.Value.Kind() == slog.KindGroup {
		if a.Key == "" {
			key = prefix
		}
		for _, child := range a.Value.Group() {
			flattenAttr(dst, key, child)
		}
		return
	}
	dst[key] = fmt.Sprint(a.Value.Any())
}

func (h *logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cloned := *h
	cloned.attrs = make(map[string]string, len(h.attrs)+len(attrs))
	maps.Copy(cloned.attrs, h.attrs)
	for _, attr := range attrs {
		flattenAttr(cloned.attrs, h.group, attr)
	}
	return &cloned
}

func (h *logHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	cloned := *h
	if cloned.group == "" {
		cloned.group = name
	} else {
		cloned.group = cloned.group + "." + name
	}
	return &cloned
}

// teeHandler forwards each record to several handlers.
type teeHandler struct{ handlers []slog.Handler }

// TeeHandler returns an slog.Handler that writes to next and records into
// buf (e.g. console + in-memory ring for the Logs page).
func TeeHandler(next slog.Handler, buf *LogBuffer) slog.Handler {
	hs := []slog.Handler{}
	if next != nil {
		hs = append(hs, next)
	}
	if buf != nil {
		hs = append(hs, buf.Handler())
	}
	return &teeHandler{handlers: hs}
}

func (t *teeHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range t.handlers {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (t *teeHandler) Handle(ctx context.Context, rec slog.Record) error {
	var firstErr error
	for _, h := range t.handlers {
		if h.Enabled(ctx, rec.Level) {
			if err := h.Handle(ctx, rec); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (t *teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	hs := make([]slog.Handler, len(t.handlers))
	for i, h := range t.handlers {
		hs[i] = h.WithAttrs(attrs)
	}
	return &teeHandler{handlers: hs}
}

func (t *teeHandler) WithGroup(name string) slog.Handler {
	hs := make([]slog.Handler, len(t.handlers))
	for i, h := range t.handlers {
		hs[i] = h.WithGroup(name)
	}
	return &teeHandler{handlers: hs}
}
