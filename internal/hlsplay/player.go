package hlsplay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/splicecheck"
)

// Control owns the frontend HTTP contract for one measurement session.
type Control interface {
	Open(context.Context) (string, []byte, error)
	Progress(context.Context, string, float64, bool) error
	Finish(context.Context, float64)
	Session() string
	Headers(*http.Request)
}

// Transport supplies bounded, measured HTTP requests and credential-free events.
type Transport struct {
	Request func(context.Context, string, string, int, bool, string, []byte) ([]byte, error)
	Event   func(any)
}
type Config struct {
	// NewControl is supplied by frontend wiring and must return a non-nil control.
	NewControl                                                      func(Config, Transport) Control
	PinControlOrigins                                               bool
	ReportStarted                                                   bool
	SegmentBarrierDir                                               string
	PauseBeforeIndex                                                int
	ReencodedAudio                                                  bool
	DecisionOrigin, StartOrigin, StopOrigin                         string
	ReferenceTimeline                                               []time.Duration
	Protocol, Prefix, CredentialsFile, DeviceID                     string
	DirectPlay, DirectStream                                        bool
	SkipDecision                                                    bool
	PrivateHTTP                                                     bool
	MaxVideoBitrate                                                 int
	VideoResolution                                                 string
	ProducerEvidence                                                string
	BaseURL, Token, RatingKey, Output, Session, Host                string
	Window, ForwardBuffer, RequestTimeout, Backoff, SegmentDuration time.Duration
	Tries                                                           int
	FFmpeg, FFprobe                                                 string
	Reference                                                       []splicecheck.Segment
}
type Attempt struct {
	Origin                         string // scheme and host only; excludes credentials, path and query
	Kind                           string
	Index                          int
	RequestedAt                    time.Time
	ElapsedSeconds                 float64
	Status, Bytes                  int
	SHA256                         string
	FirstByteSeconds, TotalSeconds float64
	Try                            int
	Error                          string `json:",omitempty"`
}
type Segment struct {
	Index                  int
	Path                   string
	DurationSeconds        float64
	ReceivedAt             time.Time
	Status, Bytes, Retries int
	SHA256                 string
	FirstByteSeconds       float64
	// Generation is unknown unless a trusted server observer supplies it.
	Generation uint64
}
type Continuity struct {
	Verified bool
	Error    string
	Report   splicecheck.Report
}
type Report struct {
	ProducerEvidence                             *ProducerSnapshot `json:",omitempty"`
	Barrier                                      *SegmentBarrier   `json:",omitempty"`
	PlaybackStarted                              bool
	ReencodedAudio                               bool
	ControlOriginsPinned                         bool
	InitialTimeline                              []time.Duration
	ReferenceTimeline                            []time.Duration `json:",omitempty"`
	InitialPlaylistSHA256                        string
	Protocol                                     string
	DecisionSkipped                              bool
	Session                                      string
	StartedAt                                    time.Time
	StartupSeconds, ElapsedSeconds               float64
	StartedCallbackSeconds                       float64 `json:",omitempty"`
	Outcome, Error                               string
	WindowComplete, IndicesExact, PlaybackPassed bool
	Segments                                     []Segment
	Attempts                                     []Attempt
	Buffer                                       []Sample
	Stalls                                       []Stall
	Retries                                      int
	Continuity                                   Continuity
}
type player struct {
	control  Control
	c        Config
	client   *http.Client
	start    time.Time
	mu       sync.Mutex
	attempts []Attempt
	events   *os.File
}

func (p *player) elapsed() float64 { return time.Since(p.start).Seconds() }
func (p *player) event(v any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = json.NewEncoder(p.events).Encode(v)
}
func (p *player) fetch(ctx context.Context, raw, kind string, index int, retry bool) ([]byte, error) {
	return p.request(ctx, raw, kind, index, retry, "GET", nil)
}
func (p *player) request(ctx context.Context, raw, kind string, index int, retry bool, method string, body []byte) ([]byte, error) {
	u, e := resolve(p.c.BaseURL, raw)
	if e != nil {
		return nil, e
	}
	if p.c.PinControlOrigins {
		pin := ""
		switch kind {
		case "decision":
			pin = p.c.DecisionOrigin
		case "master":
			pin = p.c.StartOrigin
		case "stop":
			pin = p.c.StopOrigin
		}
		if pin != "" {
			original, _ := url.Parse(u)
			target, _ := url.Parse(pin)
			target.Path = original.Path
			target.RawPath = original.RawPath
			target.RawQuery = original.RawQuery
			u = target.String()
		}
	}
	tries := 1
	if retry {
		tries = p.c.Tries
	}
	for n := 1; n <= tries; n++ {
		a := Attempt{Kind: kind, Index: index, RequestedAt: time.Now().UTC(), ElapsedSeconds: p.elapsed(), Try: n, FirstByteSeconds: -1}
		begin := time.Now()
		req, e := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
		if e != nil {
			return nil, fmt.Errorf("request construction failed")
		}
		a.Origin = req.URL.Scheme + "://" + req.URL.Host
		p.control.Headers(req)
		if method == "POST" {
			req.Header.Set("Content-Type", "application/json")
		}

		req.Header.Set("Accept", "application/json")
		if p.c.Host != "" {
			req.Host = p.c.Host
		}
		var first time.Time
		trace := &httptrace.ClientTrace{GotFirstResponseByte: func() { first = time.Now() }}
		resp, err := p.client.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
		var data []byte
		if err == nil {
			a.Status = resp.StatusCode
			data, err = io.ReadAll(io.LimitReader(resp.Body, (32<<20)+1))
			resp.Body.Close()
			if len(data) > 32<<20 {
				err = fmt.Errorf("response bound")
			}
			if len(data) == 0 && kind == "segment" {
				err = fmt.Errorf("empty segment")
			}
		}
		if !first.IsZero() {
			a.FirstByteSeconds = first.Sub(begin).Seconds()
		}
		a.TotalSeconds = time.Since(begin).Seconds()
		a.Bytes = len(data)
		if err != nil {
			a.Error = "transport or body failure"
		}
		sum := sha256.Sum256(data)
		a.SHA256 = hex.EncodeToString(sum[:])
		p.mu.Lock()
		p.attempts = append(p.attempts, a)
		ordinal := len(p.attempts)
		p.mu.Unlock()
		p.event(a)
		if p.c.PrivateHTTP && (kind == "master" || kind == "variant" || a.Status >= 400 || a.Error != "") {
			if e := p.savePrivateHTTP(ordinal, a, req, resp, data); e != nil {
				return nil, fmt.Errorf("save private HTTP evidence: %w", e)
			}
		}
		if err == nil && (a.Status == 200 || method == "POST" && a.Status == 204) {
			return data, nil
		}
		retriable := err != nil || a.Status == 404 || a.Status >= 500
		if !retriable || n == tries {
			return nil, fmt.Errorf("%s request failed (HTTP %d)", kind, a.Status)
		}
		delay := p.c.Backoff * time.Duration(1<<min(n-1, 4))
		if !sleep(ctx, delay) {
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("request exhausted")
}

func (p *player) savePrivateHTTP(ordinal int, a Attempt, req *http.Request, resp *http.Response, body []byte) error {
	redacted := func(h http.Header) http.Header {
		copy := h.Clone()
		// Header identities are redacted regardless of the selected frontend.
		for _, name := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "X-Plex-Token", "X-Emby-Token", "X-Emby-Authorization"} {
			if _, ok := copy[http.CanonicalHeaderKey(name)]; ok {
				copy.Set(name, "[redacted]")
			}
		}
		return copy
	}
	meta := struct {
		Attempt         Attempt
		URL, Method     string
		Host            string
		RequestHeaders  http.Header
		ResponseHeaders http.Header
		BodyTruncated   bool
	}{Attempt: a, URL: req.URL.String(), Method: req.Method, Host: req.Host, RequestHeaders: redacted(req.Header), BodyTruncated: len(body) > 64<<10}
	if resp != nil {
		meta.ResponseHeaders = redacted(resp.Header)
	}
	encoded, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	base := filepath.Join(p.c.Output, fmt.Sprintf("http-%06d-%s.private", ordinal, a.Kind))
	if err = os.WriteFile(base+".json", append(encoded, '\n'), 0600); err != nil {
		return err
	}
	return os.WriteFile(base+".body", body[:min(len(body), 64<<10)], 0600)
}
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Run writes durable, credential-free events and JSON/Markdown outcomes, including
// failed sessions. The output directory must be new. Callers supply a lab token.
func Run(ctx context.Context, c Config) (r Report, err error) {
	if c.Window <= 0 || c.ForwardBuffer <= 0 || c.RequestTimeout <= 0 || c.Tries < 1 || c.Backoff <= 0 || c.SegmentDuration <= 0 {
		return r, fmt.Errorf("positive timing and retry settings required")
	}
	if c.SegmentBarrierDir != "" && c.PauseBeforeIndex < 1 {
		return r, fmt.Errorf("positive barrier segment index required")
	}
	base, e := url.Parse(c.BaseURL)
	if e != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return r, fmt.Errorf("invalid origin")
	}
	if (c.Token == "" && c.CredentialsFile == "") || c.RatingKey == "" {
		return r, fmt.Errorf("viewer token and rating key required")
	}
	for _, pin := range []string{c.DecisionOrigin, c.StartOrigin, c.StopOrigin} {
		if pin == "" {
			continue
		}
		u, e := url.Parse(pin)
		if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
			return r, fmt.Errorf("invalid pinned control origin")
		}
	}
	if c.NewControl == nil {
		return r, fmt.Errorf("frontend control factory required")
	}

	if c.Session == "" {
		var nonce [12]byte
		if _, e = rand.Read(nonce[:]); e != nil {
			return r, e
		}
		c.Session = "hlsplay-" + hex.EncodeToString(nonce[:])
	}
	if c.DeviceID == "" {
		c.DeviceID = c.Session
	}
	if e = os.Mkdir(c.Output, 0700); e != nil {
		return r, e
	}
	events, e := os.OpenFile(filepath.Join(c.Output, "events.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return r, e
	}
	defer events.Close()
	p := &player{c: c, start: time.Now(), events: events, client: &http.Client{Timeout: c.RequestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	p.control = c.NewControl(c, Transport{Request: p.request, Event: p.event})
	r = Report{ReferenceTimeline: c.ReferenceTimeline, ReencodedAudio: c.ReencodedAudio, ControlOriginsPinned: c.DecisionOrigin != "" || c.StartOrigin != "" || c.StopOrigin != "", Protocol: c.Protocol, Session: c.Session, StartedAt: p.start.UTC(), DecisionSkipped: c.SkipDecision, IndicesExact: true, Outcome: "failed"}
	b := Buffer{}
	defer func() {
		if p.control.Session() != "" {
			r.Session = p.control.Session()
		}
		r.Stalls = b.Stalls
		p.mu.Lock()
		r.Attempts = append([]Attempt(nil), p.attempts...)
		p.mu.Unlock()
		for _, a := range r.Attempts {
			if a.Try > 1 {
				r.Retries++
			}
		}
		barrierOK := c.SegmentBarrierDir == ""
		if r.Barrier != nil && !r.Barrier.ReleasedAt.IsZero() {
			for _, segment := range r.Segments {
				barrierOK = barrierOK || segment.Index == r.Barrier.Index
			}
		}
		if !barrierOK && err == nil {
			err = fmt.Errorf("requested segment pause did not complete")
		}
		evidenceOK := true
		if c.ProducerEvidence != "" {
			r.ProducerEvidence = p.captureProducerEvidence(&r)
			evidenceOK = r.ProducerEvidence.Error == ""
			if !evidenceOK && err == nil {
				err = fmt.Errorf("%s", r.ProducerEvidence.Error)
			}
		}
		if err != nil {
			r.Error = err.Error()
		}
		segs := make([]splicecheck.Segment, 0, len(r.Segments))
		for _, s := range r.Segments {
			segs = append(segs, splicecheck.Segment{Index: s.Index, Path: filepath.Join(c.Output, s.Path), Generation: s.Generation})
		}
		if len(segs) > 0 {
			checkCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			expectedTimeline := p.expectedTimeline(&r)
			cr, ce := splicecheck.Check(checkCtx, segs, splicecheck.Options{ReencodedAudio: c.ReencodedAudio, Timeline: expectedTimeline, SegmentDuration: c.SegmentDuration, Reference: matchingReference(c.Reference, segs), FFprobe: c.FFprobe, FFmpeg: c.FFmpeg})
			r.Continuity.Report = cr
			r.Continuity.Verified = cr.ReferenceComparison.Pass && cr.Operational.Pass && evidenceOK
			if ce != nil {
				r.Continuity.Error = ce.Error()
			}
			if r.Continuity.Verified && c.ReencodedAudio && c.SegmentBarrierDir != "" {
				measured := false
				for _, boundary := range cr.PCMBoundaries {
					measured = measured || boundary.Index == c.PauseBeforeIndex
				}
				if !measured {
					r.Continuity.Verified = false
					r.Continuity.Error = "audio handoff was not measured at the requested segment"
				}
			}
		}
		r.PlaybackStarted = b.Started
		r.PlaybackPassed = b.Started && r.WindowComplete && r.IndicesExact && barrierOK && evidenceOK && len(r.Stalls) == 0 && len(r.Segments) > 0
		if c.SkipDecision && r.PlaybackPassed {
			r.Outcome = "diagnostic-only"
		} else if r.PlaybackPassed && r.Continuity.Verified {
			r.Outcome = "passed"
		} else if r.PlaybackPassed {
			r.Outcome = "continuity-unverified"
		}
		data, je := json.MarshalIndent(r, "", "  ")
		if je == nil {
			je = os.WriteFile(filepath.Join(c.Output, "report.json"), append(data, '\n'), 0600)
		}
		if je != nil && err == nil {
			err = je
		}
		md := fmt.Sprintf("# HLS playback measurement\n\nOutcome: **%s**\n\nSegments: %d; retries: %d; stalls: %d; startup: %.3fs.\n\nPlayback window complete: %t. Indices exact: %t. Continuity verified: %t.\n\n%s\n", r.Outcome, len(r.Segments), r.Retries, len(r.Stalls), r.StartupSeconds, r.WindowComplete, r.IndicesExact, r.Continuity.Verified, r.Error)
		if me := os.WriteFile(filepath.Join(c.Output, "report.md"), []byte(md), 0600); me != nil && err == nil {
			err = me
		}
	}()
	runCtx, cancel := context.WithDeadline(ctx, p.start.Add(c.Window))
	defer cancel()
	defer func() {
		r.ElapsedSeconds = min(p.elapsed(), c.Window.Seconds())
		b.Advance(r.ElapsedSeconds)
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		p.control.Finish(cleanup, b.Played)
	}()
	absolute, data, openErr := p.control.Open(runCtx)
	if openErr != nil {
		err = openErr
		return
	}
	pl, e := parsePlaylist(absolute, data)
	if e != nil {
		err = e
		return
	}
	if pl.variant == "" {
		if err = p.inspectPlaylist(&r, pl, data); err != nil {
			return
		}
	}
	variant := absolute
	if pl.variant != "" {
		variant = pl.variant
		pl = playlist{}
	}
	var next *int
	seen := map[int]bool{}
	nextTimeline := 0.0
	ended := false
	for runCtx.Err() == nil {
		now := min(p.elapsed(), c.Window.Seconds())
		b.Advance(now)
		sample := Sample{now, b.Level, b.Played}
		r.Buffer = append(r.Buffer, sample)
		p.event(sample)
		// Do not begin a progress call that the bounded window will cancel.
		deadline, _ := runCtx.Deadline()
		if b.Started && now >= nextTimeline && time.Until(deadline) >= c.RequestTimeout {
			nextTimeline = now + 5
			state := "playing"
			if b.Level == 0 {
				state = "buffering"
			}
			_ = p.control.Progress(runCtx, state, b.Played, false)
			b.Advance(min(p.elapsed(), c.Window.Seconds()))
		}
		if b.Started && b.Level >= c.ForwardBuffer.Seconds() {
			sleep(runCtx, 100*time.Millisecond)
			continue
		}
		if ended {
			if b.Level <= 0 {
				err = fmt.Errorf("title ended before bounded window")
				return
			}
			sleep(runCtx, 100*time.Millisecond)
			continue
		}
		if len(pl.entries) == 0 {
			data, err = p.fetch(runCtx, variant, "variant", -1, true)
			if err != nil {
				break
			}
			pl, err = parsePlaylist(variant, data)
			if err != nil {
				return
			}
			if pl.variant != "" {
				err = fmt.Errorf("nested master unsupported")
				return
			}
			if err = p.inspectPlaylist(&r, pl, data); err != nil {
				return
			}
		}
		progressed := false
		for _, en := range pl.entries {
			if seen[en.index] {
				continue
			}
			if b.Started && b.Level >= c.ForwardBuffer.Seconds() {
				break
			}
			if next != nil && en.index != *next {
				r.IndicesExact = false
				err = fmt.Errorf("missing segment index %d", *next)
				return
			}
			if err = p.waitForSegment(runCtx, &b, &r, en.index); err != nil {
				return
			}
			data, err = p.fetch(runCtx, en.url, "segment", en.index, true)
			if err != nil {
				break
			}
			path := fmt.Sprintf("segment-%06d.ts", en.index)
			if err = os.WriteFile(filepath.Join(c.Output, path), data, 0600); err != nil {
				return
			}
			sum := sha256.Sum256(data)
			s := Segment{Index: en.index, Path: path, DurationSeconds: en.duration, ReceivedAt: time.Now().UTC(), Status: 200, Bytes: len(data), SHA256: hex.EncodeToString(sum[:])}
			p.mu.Lock()
			for _, a := range p.attempts {
				if a.Kind == "segment" && a.Index == en.index {
					s.FirstByteSeconds = a.FirstByteSeconds
					s.Retries = a.Try - 1
				}
			}
			p.mu.Unlock()
			r.Segments = append(r.Segments, s)
			p.event(s)
			seen[en.index] = true
			n := en.index + 1
			next = &n
			span, spanErr := splicecheck.VideoSpan(runCtx, filepath.Join(c.Output, path), c.FFprobe)
			if runCtx.Err() != nil {
				break
			}
			if spanErr != nil {
				err = fmt.Errorf("cannot measure video in segment %d", en.index)
				return
			}
			expected := p.expectedTimeline(&r)
			b.Add(min(p.elapsed(), c.Window.Seconds()), min(en.duration, span, interval(expected, en.index)))
			progressed = true
			if b.Level >= c.ForwardBuffer.Seconds() {
				p.startPlayback(runCtx, &b, &r)
			}
		}
		if err != nil {
			break
		}
		all := true
		for _, en := range pl.entries {
			if !seen[en.index] {
				all = false
				break
			}
		}
		if all && pl.end {
			ended = true
			p.startPlayback(runCtx, &b, &r)
		}
		if all {
			pl.entries = nil
		}
		if !progressed {
			sleep(runCtx, 100*time.Millisecond)
		}
	}
	// Continue consuming the forward buffer after terminal fetch exhaustion so the
	// report measures whether an outage actually reaches the client's playhead.
	for err != nil && b.Started && runCtx.Err() == nil {
		now := min(p.elapsed(), c.Window.Seconds())
		b.Advance(now)
		r.Buffer = append(r.Buffer, Sample{now, b.Level, b.Played})
		sleep(runCtx, 100*time.Millisecond)
	}
	r.WindowComplete = ctx.Err() == nil && b.Started && p.elapsed() >= c.Window.Seconds()
	if r.WindowComplete {
		err = nil
	}
	return
}

// The clock and playing event describe the transition, even if the frontend
// notification blocks while playback is already consuming the buffer.
func (p *player) startPlayback(ctx context.Context, b *Buffer, r *Report) {
	now := time.Now()
	elapsed := now.Sub(p.start).Seconds()
	if b.Started || b.Level <= 0 || ctx.Err() != nil || elapsed >= p.c.Window.Seconds() {
		return
	}
	b.Advance(elapsed)
	b.Started = true
	r.StartupSeconds = elapsed
	p.event(map[string]any{"kind": "playing", "elapsedSeconds": elapsed, "wallTime": now.UTC(), "session": p.control.Session()})
	if p.c.ReportStarted {
		before := time.Now()
		_ = p.control.Progress(ctx, "playing", b.Played, true)
		r.StartedCallbackSeconds = time.Since(before).Seconds()
	}
}

func (p *player) expectedTimeline(r *Report) []time.Duration {
	if len(p.c.ReferenceTimeline) > 0 {
		return p.c.ReferenceTimeline
	}
	return r.InitialTimeline
}

func interval(timeline []time.Duration, index int) float64 {
	return (timeline[index+1] - timeline[index]).Seconds()
}

func (p *player) inspectPlaylist(r *Report, pl playlist, data []byte) error {
	if err := p.captureInitial(r, pl, data); err != nil {
		return err
	}
	expected := p.expectedTimeline(r)
	for _, en := range pl.entries {
		if en.index < 0 || en.index >= len(expected)-1 {
			return fmt.Errorf("missing independent timing for segment %d", en.index)
		}
		want := interval(expected, en.index)
		if want <= 0 || math.Abs(en.duration-want) > time.Microsecond.Seconds() {
			return fmt.Errorf("playlist duration for segment %d differs from expected timing", en.index)
		}
		// A complete independent timeline can supply future intervals. It
		// cannot authorize rewriting any of the initially advertised prefix.
		if en.index < len(r.InitialTimeline)-1 &&
			math.Abs(en.duration-interval(r.InitialTimeline, en.index)) > time.Microsecond.Seconds() {
			return fmt.Errorf("playlist changed initial duration for segment %d", en.index)
		}
	}
	return nil
}

// LoadReference reads a prior hlsplay report and resolves its artifact paths.
func LoadReference(path string) ([]splicecheck.Segment, []time.Duration, error) {
	data, e := os.ReadFile(path)
	if e != nil {
		return nil, nil, e
	}
	var r Report
	if e = json.Unmarshal(data, &r); e != nil {
		return nil, nil, e
	}
	if !r.PlaybackPassed {
		return nil, nil, fmt.Errorf("reference capture did not pass playback")
	}
	if !r.Continuity.Report.IndependentValidation.Pass || !r.Continuity.Report.Operational.Pass {
		return nil, nil, fmt.Errorf("reference capture did not pass independent media checks")
	}
	var out []splicecheck.Segment
	for _, s := range r.Segments {
		out = append(out, splicecheck.Segment{Index: s.Index, Path: filepath.Join(filepath.Dir(path), s.Path), Generation: s.Generation})
	}
	timeline := r.ReferenceTimeline
	if len(timeline) == 0 {
		timeline = r.InitialTimeline
	}
	return out, timeline, nil
}

// Match the reference to the fetched bounded window; never compare a shorter
// client observation against an unrelated tail from a longer reference run.
func matchingReference(ref, segs []splicecheck.Segment) []splicecheck.Segment {
	if len(segs) == 0 {
		return nil
	}
	var out []splicecheck.Segment
	for _, s := range ref {
		if s.Index >= segs[0].Index && s.Index <= segs[len(segs)-1].Index {
			out = append(out, s)
		}
	}
	return out
}

// Freeze expected boundaries before any loss. A later replacement playlist
// cannot redefine the initial plan and conceal a changed FastStart ramp.
func (p *player) captureInitial(r *Report, pl playlist, data []byte) error {
	index := p.c.PauseBeforeIndex
	if p.c.SegmentBarrierDir != "" && pl.end &&
		(len(pl.entries) == 0 || index > pl.entries[len(pl.entries)-1].index) {
		return fmt.Errorf("requested segment pause is outside the playlist")
	}
	if r.InitialPlaylistSHA256 != "" || len(pl.entries) == 0 {
		return nil
	}
	if pl.entries[0].index != 0 {
		return fmt.Errorf("initial title timeline must start at index zero")
	}
	timeline := []time.Duration{0}
	var at time.Duration
	for i, en := range pl.entries {
		if en.index != i {
			return fmt.Errorf("initial playlist index gap")
		}
		at += time.Duration(math.Round(en.duration * float64(time.Second)))
		timeline = append(timeline, at)
	}
	if e := os.WriteFile(filepath.Join(p.c.Output, "initial-variant.private.m3u8"), data, 0600); e != nil {
		return e
	}
	sum := sha256.Sum256(data)
	r.InitialPlaylistSHA256 = hex.EncodeToString(sum[:])
	r.InitialTimeline = timeline
	metadata, _ := json.Marshal(struct {
		Session        string          `json:"session"`
		PlaylistSHA256 string          `json:"playlistSHA256"`
		Timeline       []time.Duration `json:"timelineNS"`
	}{p.control.Session(), r.InitialPlaylistSHA256, timeline})
	if e := os.WriteFile(filepath.Join(p.c.Output, "initial-timeline.json"), append(metadata, '\n'), 0600); e != nil {
		return e
	}
	return nil
}
