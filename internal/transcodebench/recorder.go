package transcodebench

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/textclip"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Launch is one recorded Runner invocation. PID/CPU are present only when
// the underlying Process implements the optional interfaces
// interface{ PID() int } / interface{ CPUTime() (time.Duration, time.Duration) };
// they are never invented when the API does not expose them.
type Launch struct {
	ID           int       `json:"id"`
	Kind         string    `json:"kind"` // "start" (long-running) or "run" (to completion)
	Path         string    `json:"path"`
	Args         []string  `json:"args"` // redacted
	StartedAt    time.Time `json:"startedAt"`
	DurationMs   int64     `json:"durationMs,omitempty"`
	ExitError    string    `json:"exitError,omitempty"`
	PID          int       `json:"pid,omitempty"`
	CPUUserMs    *int64    `json:"cpuUserMs,omitempty"`
	CPUSystemMs  *int64    `json:"cpuSystemMs,omitempty"`
	PeakRSSBytes *uint64   `json:"peakRssBytes,omitempty"` // individual encoder peak, not aggregate tree RSS
	Encoder      string    `json:"encoder,omitempty"`      // -c:v value, when present
	HWEncoder    bool      `json:"hwEncoder,omitempty"`
	LogTail      string    `json:"logTail,omitempty"`
}

const maxLaunchLog = 4000

type tailBuf struct {
	textclip.ByteTail
}

func (t *tailBuf) Write(p []byte) (int, error) {
	return t.ByteTail.Write(p, maxLaunchLog)
}

type launchRec struct {
	mu      sync.Mutex
	launch  Launch
	buf     tailBuf
	process *recProcess
	done    bool
}

// Recorder wraps a transcode.Runner (ExecRunner by default) and records
// every launch: redacted argv, timing, exit error, captured log tail, and
// PID/CPU when the process exposes them.
type Recorder struct {
	inner transcode.Runner
	mu    sync.Mutex
	next  int
	recs  []*launchRec
}

func NewRecorder() *Recorder { return &Recorder{inner: transcode.ExecRunner{}} }

// NewRecorderWith wraps a specific inner runner (tests).
func NewRecorderWith(inner transcode.Runner) *Recorder {
	if inner == nil {
		inner = transcode.ExecRunner{}
	}
	return &Recorder{inner: inner}
}

func (r *Recorder) add(kind, path string, args []string) *launchRec {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	rec := &launchRec{
		launch: Launch{ID: r.next, Kind: kind, Path: path, Args: RedactArgs(args),
			StartedAt: time.Now(), Encoder: VideoEncoderFromArgs(args)},
	}
	if rec.launch.Encoder != "" {
		rec.launch.HWEncoder = IsHWEncoder(rec.launch.Encoder)
	}
	r.recs = append(r.recs, rec)
	return rec
}

func tee(w io.Writer, buf *tailBuf) io.Writer {
	if w == nil {
		return buf
	}
	return io.MultiWriter(w, buf)
}

// Start implements transcode.Runner.
func (r *Recorder) Start(cmd transcode.Command) (transcode.Process, error) {
	rec := r.add("start", cmd.Path, cmd.Args)
	cmd.Stdout = tee(cmd.Stdout, &rec.buf)
	cmd.Stderr = tee(cmd.Stderr, &rec.buf)
	proc, err := r.inner.Start(cmd)
	if err != nil {
		rec.finish(time.Now(), nil, err)
		return nil, err
	}

	p := &recProcess{Process: proc, exited: proc.Done(), recorded: make(chan struct{})}
	rec.mu.Lock()
	rec.process = p
	if identity, ok := proc.(core.ProcessIdentity); ok {
		rec.launch.PID = max(0, identity.PID())
	}
	rec.mu.Unlock()

	recordExit := func() {
		finished := time.Now()
		rec.finish(finished, proc, proc.Err())
		close(p.recorded)
	}
	select {
	case <-p.exited:
		recordExit()
	default:
		go func() {
			<-p.exited
			recordExit()
		}()
	}
	return p, nil
}

// Run implements transcode.Runner.
func (r *Recorder) Run(ctx context.Context, cmd transcode.Command) error {
	rec := r.add("run", cmd.Path, cmd.Args)
	cmd.Stdout = tee(cmd.Stdout, &rec.buf)
	cmd.Stderr = tee(cmd.Stderr, &rec.buf)
	err := r.inner.Run(ctx, cmd)
	rec.finish(time.Now(), nil, err)
	return err
}

type recProcess struct {
	transcode.Process
	exited   <-chan struct{}
	recorded chan struct{}
}

func (p *recProcess) Done() <-chan struct{} { return p.recorded }

func (p *recProcess) Stop() {
	p.Process.Stop()
	<-p.recorded
}

func (rec *launchRec) finish(finished time.Time, proc transcode.Process, err error) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.launch.DurationMs = finished.Sub(rec.launch.StartedAt).Milliseconds()
	if err != nil {
		rec.launch.ExitError = err.Error()
	}
	if rec.launch.PID == 0 {
		if p, ok := proc.(core.ProcessIdentity); ok {
			rec.launch.PID = max(0, p.PID())
		}
	}
	if p, ok := proc.(core.ProcessCPUTime); ok {
		user, sys := p.CPUTime()
		u, s := user.Milliseconds(), sys.Milliseconds()
		rec.launch.CPUUserMs = &u
		rec.launch.CPUSystemMs = &s
	}
	if p, ok := proc.(core.ProcessPeakMemory); ok {
		if peak, available := p.PeakRSSBytes(); available {
			rec.launch.PeakRSSBytes = &peak
		}
	}
	rec.launch.LogTail = rec.buf.String()
	rec.done = true
}

// Snapshot returns a copy of all launches. Completed launches keep their exit
// measurements, while running launches show their elapsed time and current log.
func (r *Recorder) Snapshot() []Launch {
	r.mu.Lock()
	recs := append([]*launchRec(nil), r.recs...)
	r.mu.Unlock()
	out := make([]Launch, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec.snapshot())
	}
	return out
}

func (rec *launchRec) snapshot() Launch {
	rec.mu.Lock()
	if p := rec.process; p != nil && !rec.done {
		select {
		case <-p.exited:
			rec.mu.Unlock()
			<-p.recorded
			rec.mu.Lock()
		default:
		}
	}
	defer rec.mu.Unlock()
	l := rec.launch
	l.Args = slices.Clone(l.Args)
	if l.CPUUserMs != nil {
		user, system := *l.CPUUserMs, *l.CPUSystemMs
		l.CPUUserMs, l.CPUSystemMs = &user, &system
	}
	if l.PeakRSSBytes != nil {
		peak := *l.PeakRSSBytes
		l.PeakRSSBytes = &peak
	}
	if !rec.done {
		l.LogTail = rec.buf.String()
		l.DurationMs = time.Since(l.StartedAt).Milliseconds()
	}
	return l
}

// RedactArgs returns args with credentials removed: values following
// -headers/-user_agent/-referer, Authorization/token material anywhere,
// and sensitive URL query values. The -i input itself is kept (it is a
// loopback bench URL) except for sensitive query parameters.
func RedactArgs(args []string) []string {
	out := append([]string(nil), args...)
	for i := 0; i < len(out); i++ {
		a := out[i]
		switch a {
		case "-headers", "-user_agent", "-referer":
			if i+1 < len(out) {
				out[i+1] = "[redacted]"
				i++
			}
			continue
		}
		lower := strings.ToLower(a)
		if strings.Contains(lower, "authorization:") || strings.Contains(lower, "bearer ") {
			out[i] = "[redacted]"
			continue
		}
		out[i] = redactURLQuery(a)
		// key=value style secrets.
		if idx := strings.IndexByte(out[i], '='); idx > 0 {
			key := strings.ToLower(out[i][:idx])
			if key == "token" || key == "api_key" || key == "apikey" || key == "password" || key == "secret" {
				out[i] = out[i][:idx+1] + "[redacted]"
			}
		}
	}
	return out
}

func redactURLQuery(s string) string {
	i := strings.IndexByte(s, '?')
	if i < 0 {
		return s
	}
	base, query := s[:i], s[i+1:]
	parts := strings.Split(query, "&")
	for j, p := range parts {
		key, _, _ := strings.Cut(p, "=")
		switch strings.ToLower(key) {
		case "token", "api_key", "apikey", "key", "password", "secret", "signature", "x-plex-token":
			parts[j] = key + "=[redacted]"
		}
	}
	return base + "?" + strings.Join(parts, "&")
}

// VideoEncoderFromArgs returns the -c:v (or -c:v:0) encoder name, or "".
func VideoEncoderFromArgs(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-c:v" || args[i] == "-c:v:0" {
			return args[i+1]
		}
	}
	return ""
}

// IsHWEncoder reports whether an encoder name is a hardware encoder rather
// than a software libx* encoder or stream copy.
func IsHWEncoder(enc string) bool {
	switch enc {
	case "", "copy", "libx264", "libx265", "libxvid", "mpeg4":
		return false
	}
	for _, suf := range []string{"_nvenc", "_qsv", "_vaapi", "_videotoolbox", "_amf", "_v4l2m2m", "_mf"} {
		if strings.HasSuffix(enc, suf) {
			return true
		}
	}
	return false
}

// recordedVideoEncoder returns the encoder of the last long-running launch
// that has one (session ffmpeg runs, not probe/test Run calls).
func recordedVideoEncoder(ls []Launch) (enc string, hw bool, seen bool) {
	for _, l := range ls {
		if l.Kind == "start" && l.Encoder != "" {
			enc, hw, seen = l.Encoder, l.HWEncoder, true
		}
	}
	return enc, hw, seen
}

// softwareFallbackEncoders returns every distinct non-hardware encoder used
// by ANY long-running launch. Hardware verification must inspect all
// launches: with concurrent sessions one software session can otherwise be
// masked by a hardware session that happens to be recorded last.
func softwareFallbackEncoders(ls []Launch) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range ls {
		if l.Kind != "start" || l.Encoder == "" || l.HWEncoder {
			continue
		}
		if !seen[l.Encoder] {
			seen[l.Encoder] = true
			out = append(out, l.Encoder)
		}
	}
	return out
}
