package stats

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// TimelineCap bounds stored timeline rows per play: the opening steps
	// (resolve, candidates, initial decision) plus the tail leading into
	// stop or failure.
	TimelineCap      = 300
	timelineKeepHead = 60
	timelineKeepTail = TimelineCap - timelineKeepHead

	timelineQueueSize     = 2048
	timelineBatchMax      = 64
	timelineBatchWindow   = 25 * time.Millisecond
	timelineMaxTextRunes  = 512
	timelineOrphanMaxAge  = time.Hour
	maxTrackedLogSessions = 128
	maxBufferedDebugLines = 20
	maxSessionAliases     = 512
)

func init() {
	store.Register("stats", 14, `
CREATE TABLE stats_play_timeline (
	play_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	at_ms INTEGER NOT NULL,
	entry_type TEXT NOT NULL,
	kind TEXT NOT NULL DEFAULT '',
	level TEXT NOT NULL,
	message TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(play_id, seq)
);
CREATE INDEX stats_play_timeline_at ON stats_play_timeline(at_ms);
`)
}

// TimelineEntry is one event or session-scoped log line in a play's timeline.
type TimelineEntry struct {
	Seq          int64  `json:"seq"`
	AtMS         int64  `json:"atMs"`
	OffsetMS     int64  `json:"offsetMs"`
	Type         string `json:"type"`
	Kind         string `json:"kind,omitempty"`
	Level        string `json:"level"`
	Message      string `json:"message"`
	Detail       string `json:"detail,omitempty"`
	ReasonKind   string `json:"reasonKind,omitempty"`
	ReasonDetail string `json:"reasonDetail,omitempty"`
}

// PlayTimeline is the response payload of GET /api/activity/plays/{id}/timeline.
type PlayTimeline struct {
	PlayID    string          `json:"playId"`
	StartedMS int64           `json:"startedMs"`
	Failed    bool            `json:"failed"`
	Error     string          `json:"error"`
	Capped    bool            `json:"capped,omitempty"`
	Entries   []TimelineEntry `json:"entries"`
}

// TimelineWrite is one queued event or log line headed for stats_play_timeline.
type TimelineWrite struct {
	PlayID  string
	At      time.Time
	Type    string // "event" or "log"
	Kind    string
	Level   string // "debug", "info", "warn", "error"
	Message string
	Detail  string

	attribution context.Context
	finish      func()
}

type timelineCmd struct {
	write            *TimelineWrite
	aliasFrom        string
	aliasInto        string
	aliasAttribution context.Context
	finish           func()
	flush            chan struct{}
}

func (cmd timelineCmd) settle() {
	if cmd.finish != nil {
		cmd.finish()
	}
}

// Capture on the producer, before a long-lived writer or another request
// flushes this entry. Keep accounting values without holding the request.
func captureTimelineAttribution(ctx context.Context) context.Context {
	base := perftrace.WithOrigin(context.Background(), perftrace.Origin(ctx))
	return perftrace.CarryBackgroundWork(store.CarryQueryStats(base, ctx), ctx)
}

func timelineStatementContext(ctx, attribution context.Context) context.Context {
	if attribution == nil {
		return ctx
	}
	return store.CarryQueryStats(perftrace.WithOrigin(ctx, perftrace.Origin(attribution)), attribution)
}

func clampTimelineText(s string) string {
	s = strings.TrimSpace(logredact.String(s))
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) > timelineMaxTextRunes {
		return string(r[:timelineMaxTextRunes-1]) + "…"
	}
	return s
}

func normalizeTimelineLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return "debug"
	case "warn", "warning":
		return "warn"
	case "error":
		return "error"
	default:
		return "info"
	}
}

// SessionLogSink captures slog records carrying a "session" attribute and
// forwards them asynchronously to stats.Service. Info and above are always
// recorded; Debug records are buffered briefly per session and flushed if and
// while the session enters a failing state.
type SessionLogSink struct {
	mu       sync.Mutex
	sessions map[string]*sessionDebugState
	aliases  map[string]string
	aliasOrd []string
	resolve  func(string) string
	enqueue  func(TimelineWrite)
	pending  []TimelineWrite
}

type sessionDebugState struct {
	failing bool
	updated time.Time
	debug   []TimelineWrite
}

// NewSessionLogSink constructs a sink ready to wrap the application's slog.Handler.
func NewSessionLogSink() *SessionLogSink {
	return &SessionLogSink{
		sessions: make(map[string]*sessionDebugState),
		aliases:  make(map[string]string),
	}
}

// Wrap installs the session-capturing slog.Handler around next.
func (k *SessionLogSink) Wrap(next slog.Handler) slog.Handler {
	if k == nil {
		return next
	}
	return &sessionLogHandler{sink: k, next: next}
}

// SetResolver maps external/broker/encoder session IDs to their owning play ID.
func (k *SessionLogSink) SetResolver(fn func(string) string) {
	if k == nil {
		return
	}
	k.mu.Lock()
	k.resolve = fn
	k.mu.Unlock()
}

func (k *SessionLogSink) attach(enqueue func(TimelineWrite)) {
	if k == nil {
		return
	}
	k.mu.Lock()
	k.enqueue = enqueue
	pending := k.pending
	k.pending = nil
	k.mu.Unlock()
	for _, w := range pending {
		enqueue(w)
	}
}

func (k *SessionLogSink) canonicalLocked(id string) string {
	for range 4 {
		next, ok := k.aliases[id]
		if !ok || next == "" || next == id {
			break
		}
		id = next
	}
	return id
}

func (k *SessionLogSink) resolveID(raw string) string {
	if raw == "" {
		return ""
	}
	k.mu.Lock()
	fn := k.resolve
	mapped := k.canonicalLocked(raw)
	k.mu.Unlock()
	if mapped != raw {
		return mapped
	}
	if fn != nil {
		if playID := fn(raw); playID != "" && playID != raw {
			k.mu.Lock()
			playID = k.canonicalLocked(playID)
			k.mu.Unlock()
			return playID
		}
	}
	return raw
}

// AliasSession maps a coalesced playback session ID onto its history row ID.
func (k *SessionLogSink) AliasSession(from, into string) {
	if k == nil || from == "" || into == "" || from == into {
		return
	}
	var flushed []TimelineWrite
	var enqueue func(TimelineWrite)
	k.mu.Lock()
	into = k.canonicalLocked(into)
	if from == into {
		k.mu.Unlock()
		return
	}
	if _, exists := k.aliases[from]; !exists {
		if len(k.aliasOrd) >= maxSessionAliases {
			drop := k.aliasOrd[0]
			k.aliasOrd = k.aliasOrd[1:]
			delete(k.aliases, drop)
		}
		k.aliasOrd = append(k.aliasOrd, from)
	}
	k.aliases[from] = into
	if old, ok := k.sessions[from]; ok {
		dst := k.stateLocked(into, old.updated)
		if old.failing && !dst.failing {
			dst.failing = true
			flushed = append(flushed, dst.debug...)
			dst.debug = nil
		}
		for _, d := range old.debug {
			d.PlayID = into
			if dst.failing {
				flushed = append(flushed, d)
			} else {
				dst.debug = appendBoundedDebug(dst.debug, d)
			}
		}
		delete(k.sessions, from)
	}
	enqueue = k.enqueue
	k.mu.Unlock()
	if enqueue != nil {
		for _, w := range flushed {
			enqueue(w)
		}
	}
}

// MarkFailing enables Debug log capture for sessionID and flushes any buffered
// Debug lines that preceded the failure.
func (k *SessionLogSink) MarkFailing(sessionID string, now time.Time) {
	if k == nil || sessionID == "" {
		return
	}
	playID := k.resolveID(sessionID)
	if now.IsZero() {
		now = time.Now()
	}
	k.mu.Lock()
	st := k.stateLocked(playID, now)
	st.failing = true
	flushed := st.debug
	st.debug = nil
	enqueue := k.enqueue
	if enqueue == nil && len(flushed) > 0 {
		k.pending = appendBoundedPending(k.pending, flushed...)
		flushed = nil
	}
	k.mu.Unlock()
	if enqueue != nil {
		for _, w := range flushed {
			enqueue(w)
		}
	}
}

func (k *SessionLogSink) stateLocked(id string, now time.Time) *sessionDebugState {
	if st, ok := k.sessions[id]; ok {
		st.updated = now
		return st
	}
	if len(k.sessions) >= maxTrackedLogSessions {
		var oldestID string
		var oldestAt time.Time
		for sid, st := range k.sessions {
			if oldestID == "" || st.updated.Before(oldestAt) {
				oldestID, oldestAt = sid, st.updated
			}
		}
		if oldestID != "" {
			delete(k.sessions, oldestID)
		}
	}
	st := &sessionDebugState{updated: now}
	k.sessions[id] = st
	return st
}

func appendBoundedDebug(buf []TimelineWrite, w TimelineWrite) []TimelineWrite {
	buf = append(buf, w)
	if len(buf) > maxBufferedDebugLines {
		buf = slices.Clone(buf[len(buf)-maxBufferedDebugLines:])
	}
	return buf
}

func appendBoundedPending(buf []TimelineWrite, ws ...TimelineWrite) []TimelineWrite {
	buf = append(buf, ws...)
	if len(buf) > 256 {
		buf = slices.Clone(buf[len(buf)-256:])
	}
	return buf
}

func (k *SessionLogSink) ingestLog(ctx context.Context, at time.Time, rawSession string, level slog.Level, msg, detail string) {
	playID := k.resolveID(rawSession)
	if playID == "" {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	lvl := "info"
	switch {
	case level >= slog.LevelError:
		lvl = "error"
	case level >= slog.LevelWarn:
		lvl = "warn"
	case level < slog.LevelInfo:
		lvl = "debug"
	}
	entry := TimelineWrite{
		PlayID:  playID,
		At:      at,
		Type:    "log",
		Level:   lvl,
		Message: clampTimelineText(msg),
		Detail:  clampTimelineText(detail),
	}
	if entry.Message == "" {
		return
	}
	entry.attribution = captureTimelineAttribution(ctx)

	var toSend []TimelineWrite
	k.mu.Lock()
	st := k.stateLocked(playID, at)
	if level >= slog.LevelWarn && !st.failing {
		st.failing = true
		toSend = append(toSend, st.debug...)
		st.debug = nil
	}
	if level < slog.LevelInfo && !st.failing {
		st.debug = appendBoundedDebug(st.debug, entry)
		k.mu.Unlock()
		return
	}
	toSend = append(toSend, entry)
	enqueue := k.enqueue
	if enqueue == nil {
		k.pending = appendBoundedPending(k.pending, toSend...)
		k.mu.Unlock()
		return
	}
	k.mu.Unlock()
	for _, w := range toSend {
		enqueue(w)
	}
}

type sessionLogHandler struct {
	sink    *SessionLogSink
	next    slog.Handler
	session string
	group   string
	attrs   []string
}

// Enabled keeps Debug as cheap as before: a Debug record is built only when
// the server logs Debug anyway or the logger is already bound to a session.
// Otherwise every Debug call in the app would be formatted just to be
// checked for a session attribute.
func (h *sessionLogHandler) Enabled(ctx context.Context, l slog.Level) bool {
	if l >= slog.LevelInfo || h.session != "" {
		return true
	}
	return h.next != nil && h.next.Enabled(ctx, l)
}

func (h *sessionLogHandler) Handle(ctx context.Context, r slog.Record) error {
	session := h.session
	var parts []string
	if session == "" {
		r.Attrs(func(a slog.Attr) bool {
			if session == "" && h.group == "" && a.Key == "session" {
				if v := a.Value.Resolve(); v.Kind() == slog.KindString {
					session = v.String()
				}
			}
			return session == ""
		})
	}
	if session != "" && !core.PlexDecisionHEAD(ctx) {
		if len(h.attrs) > 0 {
			parts = append(parts, h.attrs...)
		}
		r.Attrs(func(a slog.Attr) bool {
			parts = appendFormattedAttr(parts, h.group, a)
			return true
		})
		detail := strings.Join(parts, " · ")
		if logs := core.PlexDecisionLogsFrom(ctx); logs != nil {
			sink := h.sink
			at, level, msg := r.Time, r.Level, clampTimelineText(r.Message)
			detail = clampTimelineText(detail)
			logs.Add(func(deliveryCtx context.Context, playID string) {
				sink.ingestLog(deliveryCtx, at, playID, level, msg, detail)
			})
		} else {
			h.sink.ingestLog(ctx, r.Time, session, r.Level, r.Message, detail)
		}
	}
	if h.next != nil && h.next.Enabled(ctx, r.Level) {
		return h.next.Handle(ctx, r)
	}
	return nil
}

func (h *sessionLogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	session := h.session
	parts := slices.Clone(h.attrs)
	for _, a := range as {
		if session == "" && h.group == "" && a.Key == "session" {
			if v := a.Value.Resolve(); v.Kind() == slog.KindString {
				session = v.String()
			}
		}
		parts = appendFormattedAttr(parts, h.group, a)
	}
	var next slog.Handler
	if h.next != nil {
		next = h.next.WithAttrs(as)
	}
	return &sessionLogHandler{sink: h.sink, next: next, session: session, group: h.group, attrs: parts}
}

func (h *sessionLogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	group := name
	if h.group != "" {
		group = h.group + "." + name
	}
	var next slog.Handler
	if h.next != nil {
		next = h.next.WithGroup(name)
	}
	return &sessionLogHandler{sink: h.sink, next: next, session: h.session, group: group, attrs: slices.Clone(h.attrs)}
}

func appendFormattedAttr(dst []string, group string, a slog.Attr) []string {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		sub := a.Key
		if group != "" && sub != "" {
			sub = group + "." + sub
		} else if group != "" {
			sub = group
		}
		for _, g := range v.Group() {
			dst = appendFormattedAttr(dst, sub, g)
		}
		return dst
	}
	key := a.Key
	if group != "" && key != "" {
		key = group + "." + key
	}
	if key == "" || key == "session" || key == "component" {
		return dst
	}
	if logredact.Sensitive(a.Key) || (group != "" && logredact.Sensitive(group)) {
		return append(dst, key+"="+logredact.Mask)
	}
	var val string
	switch v.Kind() {
	case slog.KindString:
		val = v.String()
	case slog.KindInt64:
		val = strconv.FormatInt(v.Int64(), 10)
	case slog.KindUint64:
		val = strconv.FormatUint(v.Uint64(), 10)
	case slog.KindFloat64:
		val = strconv.FormatFloat(v.Float64(), 'f', -1, 64)
	case slog.KindBool:
		val = strconv.FormatBool(v.Bool())
	case slog.KindDuration:
		d := v.Duration()
		if d >= time.Second {
			val = d.Round(100 * time.Millisecond).String()
		} else {
			val = d.Round(time.Millisecond).String()
		}
	case slog.KindTime:
		if !v.Time().IsZero() {
			val = v.Time().UTC().Format(time.RFC3339)
		}
	case slog.KindAny:
		switch x := v.Any().(type) {
		case nil:
			return dst
		case error:
			val = x.Error()
		case fmt.Stringer:
			val = x.String()
		default:
			val = fmt.Sprint(x)
		}
	default:
		val = v.String()
	}
	val = strings.TrimSpace(logredact.String(val))
	if val == "" || val == "<nil>" {
		return dst
	}
	return append(dst, key+"="+val)
}

// AttachLogSink connects a SessionLogSink to this Service's async timeline writer.
func (s *Service) AttachLogSink(sink *SessionLogSink) {
	if s == nil || sink == nil {
		return
	}
	s.timelineMu.Lock()
	s.logSink = sink
	s.timelineMu.Unlock()
	sink.attach(s.enqueueTimelineWrite)
}

// ObserveTimeline records structured playback lifecycle events asynchronously.
func (s *Service) ObserveTimeline(ev playback.TimelineEvent) {
	if s == nil || ev.SessionID == "" {
		return
	}
	at := ev.At
	if at.IsZero() {
		at = s.opts.Now()
	}
	s.timelineMu.Lock()
	sink := s.logSink
	s.timelineMu.Unlock()
	playID := ev.SessionID
	if sink != nil {
		playID = sink.resolveID(ev.SessionID)
		if ev.Failing || ev.Level == "error" || ev.Kind == "error" || ev.Kind == "failover" || ev.Kind == "stall" {
			sink.MarkFailing(playID, at)
		}
	}
	msg := clampTimelineText(ev.Message)
	if msg == "" {
		return
	}
	s.enqueueTimelineWrite(TimelineWrite{
		PlayID:      playID,
		At:          at,
		Type:        "event",
		Kind:        strings.TrimSpace(ev.Kind),
		Level:       normalizeTimelineLevel(ev.Level),
		Message:     msg,
		Detail:      clampTimelineText(ev.Detail),
		attribution: captureTimelineAttribution(ev.Context),
	})
}

func (s *Service) aliasTimelineSession(ctx context.Context, from, into string) {
	if from == "" || into == "" || from == into {
		return
	}
	s.timelineMu.Lock()
	sink := s.logSink
	s.timelineMu.Unlock()
	if sink != nil {
		sink.AliasSession(from, into)
	}
	attribution := captureTimelineAttribution(ctx)
	s.enqueueTimeline(timelineCmd{aliasFrom: from, aliasInto: into, aliasAttribution: attribution, finish: perftrace.BeginBackgroundWork(attribution)})
}

func (s *Service) enqueueTimelineWrite(w TimelineWrite) {
	if w.PlayID == "" || w.Message == "" {
		return
	}
	if w.At.IsZero() {
		w.At = s.opts.Now()
	}
	if w.attribution != nil {
		w.finish = perftrace.BeginBackgroundWork(w.attribution)
	}
	s.enqueueTimeline(timelineCmd{write: &w, finish: w.finish})
}

func (s *Service) startTimelineWriter() {
	// Start with the service so the worker has no request ancestry of its own.
	s.timelineCh = make(chan timelineCmd, timelineQueueSize)
	s.timelineDone = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	s.timelineCancel = cancel
	go s.runTimelineWriter(ctx)
}

func (s *Service) enqueueTimeline(cmd timelineCmd) {
	s.timelineMu.Lock()
	defer s.timelineMu.Unlock()
	if s.timelineClosed {
		cmd.settle()
		return
	}
	s.timelineActive = true
	select {
	case s.timelineCh <- cmd:
	default:
		select {
		case oldest := <-s.timelineCh:
			// Delay an outstanding flush until this newer entry lands, too.
			cmd.flush = oldest.flush
			oldest.settle()
			s.timelineDropped++
			if s.timelineDropped == 1 || s.timelineDropped%1024 == 0 {
				s.opts.Logger.Warn("playback timeline queue full; replaced an older entry", "dropped", s.timelineDropped)
			}
		default:
		}
		s.timelineCh <- cmd
	}
}

// FlushTimeline waits for queued timeline entries to be committed.
func (s *Service) FlushTimeline(ctx context.Context) error {
	flush := make(chan struct{})
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		s.timelineMu.Lock()
		if !s.timelineActive {
			s.timelineMu.Unlock()
			return nil
		}
		done := s.timelineDone
		ch := s.timelineCh
		if s.timelineClosed {
			ch = nil
		}
		if ch == nil {
			s.timelineMu.Unlock()
			if done == nil {
				return nil
			}
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case ch <- timelineCmd{flush: flush}:
			s.timelineMu.Unlock()
			select {
			case <-flush:
				return nil
			case <-done:
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			}
		default:
			s.timelineMu.Unlock()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (s *Service) closeTimeline(ctx context.Context) error {
	s.timelineMu.Lock()
	if !s.timelineClosed && s.timelineCh != nil {
		close(s.timelineCh)
	}
	s.timelineClosed = true
	done, cancel := s.timelineDone, s.timelineCancel
	s.timelineMu.Unlock()
	if done == nil {
		return nil
	}
	defer cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		cancel()
		<-done
		return ctx.Err()
	}
}

func (s *Service) runTimelineWriter(ctx context.Context) {
	defer close(s.timelineDone)
	seqByPlay := make(map[string]int64)
	aliases := make(map[string]string)
	canonical := func(id string) string {
		for range 4 {
			next, ok := aliases[id]
			if !ok || next == "" || next == id {
				break
			}
			id = next
		}
		return id
	}
	batch := make([]TimelineWrite, 0, timelineBatchMax)
	settleBatch := func() {
		for _, w := range batch {
			if w.finish != nil {
				w.finish()
			}
		}
		clear(batch)
		batch = batch[:0]
	}
	timer := time.NewTimer(timelineBatchWindow)
	timer.Stop()
	defer timer.Stop()
	var tick <-chan time.Time
	flushNow := func(alias timelineCmd) bool {
		timer.Stop()
		tick = nil
		if len(batch) == 0 {
			return false
		}
		moved, err := s.flushTimelineBatch(ctx, batch, seqByPlay, canonical, alias)
		if err != nil {
			s.opts.Logger.Warn("playback timeline batch unfinished", "entries", len(batch), "err", err)
		}
		settleBatch()
		return moved
	}
	for ctx.Err() == nil {
		select {
		case cmd, ok := <-s.timelineCh:
			if !ok {
				flushNow(timelineCmd{})
				return
			}
			if from, into := cmd.aliasFrom, canonical(cmd.aliasInto); from != "" && from != into {
				cmd.aliasInto = into
				moved := flushNow(cmd)
				aliases[from] = into
				if len(aliases) > maxSessionAliases {
					for k := range aliases {
						if k != from {
							delete(aliases, k)
							break
						}
					}
				}
				if !moved {
					err := store.RetryWrite(timelineStatementContext(ctx, cmd.aliasAttribution), time.Second, func(attempt context.Context) error {
						err := s.rekeyTimelineRows(attempt, from, into, seqByPlay)
						if err != nil {
							delete(seqByPlay, from)
							delete(seqByPlay, into)
						}
						return err
					})
					if err != nil {
						s.opts.Logger.Warn("playback timeline alias unfinished", "err", err)
					}
				}
			}
			if cmd.write != nil {
				batch = append(batch, *cmd.write)
			} else {
				cmd.settle()
			}
			if len(batch) >= timelineBatchMax || cmd.flush != nil {
				flushNow(timelineCmd{})
			} else if len(batch) > 0 && tick == nil {
				timer.Reset(timelineBatchWindow)
				tick = timer.C
			}
			if cmd.flush != nil {
				close(cmd.flush)
			}
		case <-tick:
			flushNow(timelineCmd{})
		case <-ctx.Done():
			s.opts.Logger.Warn("playback timeline closed with pending writes", "entries", len(batch)+len(s.timelineCh))
		}
	}
	// closeTimeline closes admission before it can cancel the writer.
	// Release abandoned measurements without replaying discarded work.
	settleBatch()
	for cmd := range s.timelineCh {
		cmd.settle()
	}
}

func (s *Service) nextTimelineSeq(ctx context.Context, tx *sql.Tx, seqByPlay map[string]int64, playID string) (int64, error) {
	if cur, ok := seqByPlay[playID]; ok {
		return cur, nil
	}
	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT CAST(COALESCE(MAX(seq),0) AS BIGINT) FROM stats_play_timeline WHERE play_id=?`, playID).Scan(&maxSeq); err != nil {
		return 0, err
	}
	if len(seqByPlay) >= 1024 {
		for k := range seqByPlay {
			delete(seqByPlay, k)
			break
		}
	}
	seqByPlay[playID] = maxSeq
	return maxSeq, nil
}

func (s *Service) insertTimelineRow(
	ctx context.Context,
	tx *sql.Tx,
	seqByPlay map[string]int64,
	playID string,
	atMS int64,
	entryType, kind, level, msg, detail string,
) (int64, error) {
	cur, err := s.nextTimelineSeq(ctx, tx, seqByPlay, playID)
	if err != nil {
		return 0, err
	}
	const maxConflictRetries = 8
	for attempt := 0; attempt < maxConflictRetries; attempt++ {
		cur++
		res, err := tx.ExecContext(ctx,
			`INSERT INTO stats_play_timeline(play_id,seq,at_ms,entry_type,kind,level,message,detail) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(play_id,seq) DO NOTHING`,
			playID, cur, atMS, entryType, kind, level, msg, detail,
		)
		if err != nil {
			delete(seqByPlay, playID)
			return 0, err
		}
		if n, rerr := res.RowsAffected(); rerr != nil || n > 0 {
			seqByPlay[playID] = cur
			return cur, nil
		}
		// Another cluster node or concurrent writer claimed this seq in a shared
		// database; refresh MAX(seq) and advance instead of aborting the batch.
		var maxSeq int64
		if err := tx.QueryRowContext(ctx, `SELECT CAST(COALESCE(MAX(seq),0) AS BIGINT) FROM stats_play_timeline WHERE play_id=?`, playID).Scan(&maxSeq); err != nil {
			delete(seqByPlay, playID)
			return 0, err
		}
		if maxSeq > cur {
			cur = maxSeq
		}
	}
	delete(seqByPlay, playID)
	if s.opts.Logger != nil {
		s.opts.Logger.Warn("playback timeline entry skipped after sequence conflicts", "play_id", playID, "seq", cur, "attempts", maxConflictRetries)
	}
	return cur, nil
}

func (s *Service) flushTimelineBatch(ctx context.Context, batch []TimelineWrite, seqByPlay map[string]int64, canonical func(string) string, alias timelineCmd) (bool, error) {
	// The alias is already decided. Write directly to it only when this
	// whole batch would move together and both operations have the same
	// accounting owner. Keep the existing two steps for mixed batches.
	if alias.aliasFrom != "" && seqByPlay[alias.aliasFrom] == 0 && canonical(alias.aliasFrom) == alias.aliasFrom && store.DialectOf(s.db) == store.SQLite {
		owner := store.CaptureQueryAttribution(alias.aliasAttribution)
		if !slices.ContainsFunc(batch, func(w TimelineWrite) bool {
			return w.PlayID != alias.aliasFrom || store.CaptureQueryAttribution(w.attribution) != owner
		}) {
			attempt, cancel := context.WithTimeout(ctx, time.Second)
			moved, err := s.writeTimelineBatch(attempt, batch, seqByPlay, canonical, alias.aliasInto)
			cancel()
			if err == nil {
				if moved {
					delete(seqByPlay, alias.aliasFrom)
				}
				return moved, nil
			}
			// A rejected destination must leave the source entries available
			// for the regular rekey. Retry the original batch under its own ID.
			delete(seqByPlay, alias.aliasFrom)
			delete(seqByPlay, alias.aliasInto)
		}
	}
	err := store.RetryWrite(ctx, time.Second, func(attempt context.Context) error {
		_, err := s.writeTimelineBatch(attempt, batch, seqByPlay, canonical, "")
		if err != nil {
			for _, w := range batch {
				delete(seqByPlay, canonical(w.PlayID))
			}
		}
		return err
	})
	return false, err
}

func (s *Service) writeTimelineBatch(ctx context.Context, batch []TimelineWrite, seqByPlay map[string]int64, canonical func(string) string, aliasInto string) (bool, error) {
	// The first entry opens the shared transaction. Each statement belongs
	// to the entry that drives it, including retention for that play.
	batchCtx := timelineStatementContext(ctx, batch[0].attribution)
	tx, err := s.db.BeginTx(batchCtx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	moved := false
	if aliasInto != "" {
		// Check inside the SQLite write transaction. Previously committed
		// source history still goes through the ordinary ordered rekey.
		var exists bool
		if err := tx.QueryRowContext(batchCtx, `SELECT EXISTS(SELECT 1 FROM stats_play_timeline WHERE play_id=?)`, batch[0].PlayID).Scan(&exists); err != nil {
			return false, err
		}
		if !exists {
			canonical = func(string) string { return aliasInto }
			moved = true
		}
	}

	type timelineTail struct {
		seq int64
		ctx context.Context
	}
	touched := make(map[string]timelineTail)
	for _, w := range batch {
		playID := canonical(w.PlayID)
		if playID == "" {
			continue
		}
		entryType := w.Type
		if entryType != "event" && entryType != "log" {
			entryType = "event"
		}
		entryCtx := timelineStatementContext(ctx, w.attribution)
		cur, err := s.insertTimelineRow(entryCtx, tx, seqByPlay, playID, w.At.UnixMilli(), entryType, w.Kind, normalizeTimelineLevel(w.Level), clampTimelineText(w.Message), clampTimelineText(w.Detail))
		if err != nil {
			return false, err
		}
		touched[playID] = timelineTail{seq: cur, ctx: entryCtx}
	}
	for playID, tail := range touched {
		if tail.seq > TimelineCap {
			if _, err := tx.ExecContext(tail.ctx,
				`DELETE FROM stats_play_timeline WHERE play_id=? AND seq>? AND seq<=?`,
				playID, timelineKeepHead, tail.seq-timelineKeepTail,
			); err != nil {
				return false, err
			}
		}
	}
	return moved, tx.Commit()
}

func (s *Service) rekeyTimelineRows(ctx context.Context, from, into string, seqByPlay map[string]int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT at_ms,entry_type,kind,level,message,detail FROM stats_play_timeline WHERE play_id=? ORDER BY seq ASC`, from)
	if err != nil {
		return err
	}
	type row struct {
		atMS                        int64
		entryType, kind, level, msg string
		detail                      string
	}
	var moved []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.atMS, &r.entryType, &r.kind, &r.level, &r.msg, &r.detail); err != nil {
			rows.Close()
			return err
		}
		moved = append(moved, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(moved) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stats_play_timeline WHERE play_id=?`, from); err != nil {
		return err
	}
	delete(seqByPlay, from)

	var cur int64
	if len(moved) > 1 {
		cur, err = s.nextTimelineSeq(ctx, tx, seqByPlay, into)
		if err != nil {
			return err
		}
		// A peer may have claimed a sequence in the proposed range. Undo any
		// partial inserts before replaying in order with the usual conflict retries.
		if _, err := tx.ExecContext(ctx, `SAVEPOINT timeline_rekey`); err != nil {
			return err
		}
		inserted := 0
		for chunk := range slices.Chunk(moved, timelineBatchMax) {
			// Eight parameters per row fit below SQLite's bind limit at this batch size.
			args := make([]any, 0, 8*len(chunk))
			for i, r := range chunk {
				seq := cur + int64(inserted+i+1)
				args = append(args, into, seq, r.atMS, r.entryType, r.kind, r.level, r.msg, r.detail)
			}
			res, err := tx.ExecContext(ctx,
				`INSERT INTO stats_play_timeline(play_id,seq,at_ms,entry_type,kind,level,message,detail) VALUES`+
					strings.Repeat(`(?,?,?,?,?,?,?,?),`, len(chunk)-1)+`(?,?,?,?,?,?,?,?) ON CONFLICT(play_id,seq) DO NOTHING`,
				args...,
			)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != int64(len(chunk)) {
				if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT timeline_rekey`); err != nil {
					return err
				}
				break
			}
			inserted += len(chunk)
		}
		if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT timeline_rekey`); err != nil {
			return err
		}
		if inserted == len(moved) {
			cur += int64(inserted)
			seqByPlay[into] = cur
			moved = nil
		}
	}
	for _, r := range moved {
		cur, err = s.insertTimelineRow(ctx, tx, seqByPlay, into, r.atMS, r.entryType, r.kind, r.level, r.msg, r.detail)
		if err != nil {
			return err
		}
	}
	if cur > TimelineCap {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM stats_play_timeline WHERE play_id=? AND seq>? AND seq<=?`,
			into, timelineKeepHead, cur-timelineKeepTail,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PlayTimeline returns the recorded timeline events and session logs for a play
// or live session; nil when the play does not exist. Plays recorded before
// timeline capture return an empty Entries slice rather than scanning log files.
func (s *Service) PlayTimeline(ctx context.Context, id string) (*PlayTimeline, error) {
	if id == "" {
		return nil, nil
	}
	now := s.opts.Now().UTC()
	live, isLive := s.liveSession(id)
	s.vmu.Lock()
	lv, hasViewing := s.viewings.lookup(id, live, now)
	s.vmu.Unlock()

	rowID := id
	if hasViewing && lv.row != "" {
		rowID = lv.row
	}

	var pending playSnapshot
	var hasPending bool
	if s.playObservations != nil {
		if entry, ok := s.playObservations.Pending(rowID); ok {
			pending, hasPending = entry.snapshot, s.playStillPending(entry)
		}
	}

	var (
		startedSec, endedSec                    int64
		errText                                 string
		attemptMS                               sql.NullInt64
		measured, played, pictured, startFailed int
		foundRow, deliveredAdapter              bool
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT started,ended,error,measured,played,pictured,start_failed,attempt_ms,`+adapterDelivery+` FROM stats_plays WHERE id=?`,
		rowID,
	).Scan(&startedSec, &endedSec, &errText, &measured, &played, &pictured, &startFailed, &attemptMS, &deliveredAdapter)
	switch {
	case err == nil:
		foundRow = true
	case errors.Is(err, sql.ErrNoRows):
		if !hasPending && (!isLive || live == nil) {
			return nil, nil
		}
	default:
		return nil, err
	}

	if hasPending {
		p := pending.historyPlay()
		startedSec, endedSec = p.Started, p.Ended
		deliveredAdapter = p.Bytes > 0 && strings.HasPrefix(string(pending.p.Client.Protocol), "plugin:")
		errText = cmp.Or(p.Error, errText)
		measured, played, pictured, startFailed = store.BoolInt(!pending.measure.unmeasured), pending.measure.played, pending.measure.pictured, pending.measure.startFailed
		if p := pending.p.Experience; p != nil && p.AttemptMS != nil {
			attemptMS = sql.NullInt64{Int64: *p.AttemptMS, Valid: true}
		}
		foundRow = true
	}

	out := &PlayTimeline{
		PlayID:  id,
		Entries: []TimelineEntry{},
	}
	if foundRow {
		out.StartedMS = startedSec * 1000
		out.Error = clampTimelineText(errText)
		measuredFailed := !deliveredAdapter && measured == 1 && played == 1 && endedSec > 0 && (pictured == 0 || startFailed != 0)
		out.Failed = !isLive && (out.Error != "" || measuredFailed)
	} else if isLive && live != nil {
		start := live.StartedAt
		if hasViewing && !lv.started.IsZero() && (start.IsZero() || lv.started.Before(start)) {
			start = lv.started
		}
		if start.IsZero() {
			start = now
		}
		out.StartedMS = start.UnixMilli()
	}

	if attemptMS.Valid && out.Failed && strings.HasPrefix(rowID, refusalRowPrefix) {
		out.Entries = []TimelineEntry{
			{Seq: 1, AtMS: out.StartedMS, Type: "event", Kind: "request", Level: "info", Message: "Playback requested"},
			{Seq: 2, AtMS: out.StartedMS + attemptMS.Int64, OffsetMS: attemptMS.Int64, Type: "event", Kind: "error", Level: "error", Message: "Playback failed", Detail: out.Error},
		}
		return out, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT seq,at_ms,entry_type,kind,level,message,detail FROM stats_play_timeline WHERE play_id=? ORDER BY at_ms ASC, seq ASC`,
		rowID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var maxSeq int64
	for rows.Next() {
		var e TimelineEntry
		if err := rows.Scan(&e.Seq, &e.AtMS, &e.Type, &e.Kind, &e.Level, &e.Message, &e.Detail); err != nil {
			return nil, err
		}
		e.Message = clampTimelineText(e.Message)
		e.Detail = clampTimelineText(e.Detail)
		if e.Type == "event" && (e.Kind == "decision" || e.Kind == "quality") &&
			!strings.HasPrefix(e.Message, "Delivery: Direct play") {
			e.ReasonKind, e.ReasonDetail = classifyTimelineReason(e.Message, e.Detail)
		}
		if e.Seq > maxSeq {
			maxSeq = e.Seq
		}
		out.Entries = append(out.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	baseMS := out.StartedMS
	if len(out.Entries) > 0 && (baseMS <= 0 || out.Entries[0].AtMS < baseMS) {
		baseMS = out.Entries[0].AtMS
		if out.StartedMS <= 0 {
			out.StartedMS = baseMS
		}
	}
	for i := range out.Entries {
		out.Entries[i].OffsetMS = max(0, out.Entries[i].AtMS-baseMS)
	}
	out.Capped = maxSeq > TimelineCap
	return out, nil
}

// ActivityHandler serves owner-authenticated activity endpoints under /api/activity/.
func (s *Service) ActivityHandler() http.Handler {
	m := &route.Mux{}
	m.HandleFunc("GET /plays/{id}/timeline", s.servePlayTimeline)
	return m
}

func (s *Service) servePlayTimeline(w http.ResponseWriter, r *http.Request) {
	tl, err := s.PlayTimeline(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, http.StatusInternalServerError, "Timeline unavailable")
		return
	}
	if tl == nil {
		fail(w, http.StatusNotFound, "Play not found")
		return
	}
	reply(w, http.StatusOK, tl)
}
