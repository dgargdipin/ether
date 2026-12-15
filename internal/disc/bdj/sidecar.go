// Package bdj supervises the native libbluray process for one BD-J session.
package bdj

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/bdj/stream"
	"golang.org/x/text/language"
)

type Config struct {
	// Bundle is a trusted, verified installation. Defaults to bdj beside Ether.
	Bundle string
	// LocalPath is an optional trusted resolver for an ISO or a root containing
	// BDMV. An empty result uses the session's seekable ISO or virtual
	// BDMV source.
	LocalPath func(context.Context, disc.Disc) (string, error)
	// Stderr receives diagnostics. Leave nil for untrusted discs in production.
	Stderr io.Writer
}

// Available checks the installed runtime and sandbox launcher before Ether
// advertises BD-J. Startup still validates and launches the sandbox per disc.
func (cfg Config) Available() bool {
	return cfg.AvailabilityError() == nil
}

// AvailabilityError reports why the runtime cannot be advertised.
func (cfg Config) AvailabilityError() error {
	bundle, err := bundlePath(cfg.Bundle)
	if err != nil {
		return err
	}
	if !validBundle(bundle) {
		return errors.New("BD-J runtime bundle is incomplete")
	}
	return sandboxReady(bundle)
}

func Factory(cfg Config) stream.SidecarFactory {
	return func() stream.Sidecar { return &Sidecar{config: cfg} }
}

// Sidecar is a single-use stream.Sidecar.
type Sidecar struct {
	config  Config
	proc    *process
	pointer bool
}

var _ stream.Sidecar = (*Sidecar)(nil)

const (
	localStartupTimeout  = 20 * time.Second
	remoteStartupTimeout = 60 * time.Second
)

type event struct {
	overlay *stream.OverlayUpdate
	media   *stream.MediaEvent
	touch   *stream.TouchUpdate
}

type process struct {
	lifetime   context.Context
	ctx        context.Context
	cancel     context.CancelFunc
	in         *os.File
	writeMu    sync.Mutex
	ready      chan struct{}
	done       chan struct{}
	pong       chan struct{}
	events     chan event
	failure    error  // read after done closes
	peakRSS    uint64 // native high-water RSS in bytes, read after done closes
	closing    chan struct{}
	closeOnce  sync.Once
	source     disc.File
	sourceSize int64
	virtual    *virtualDisc
}

func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func bundlePath(path string) (string, error) {
	if path == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		path = filepath.Join(filepath.Dir(exe), "bdj")
	}
	return resolvePath(path)
}

func (s *Sidecar) Start(ctx context.Context, d disc.Disc, feed stream.Feed) error {
	if s.proc != nil || feed == nil {
		return errors.New("BD-J sidecar requires a fresh session and a stream feed")
	}
	if d.Format != disc.BDJ {
		return fmt.Errorf("unexpected BD-J disc format %q", d.Format)
	}
	var title uint32
	if d.Request.StartTitle != nil {
		title = uint32(*d.Request.StartTitle)
	} else {
		switch d.Request.Start {
		case "firstPlay":
			title = 0xffff
		case "topMenu":
			title = 0
		default:
			return fmt.Errorf("unexpected BD-J start mode %q", d.Request.Start)
		}
	}
	bundle, err := bundlePath(s.config.Bundle)
	if err != nil {
		return err
	}
	var local string
	if s.config.LocalPath != nil {
		local, err = s.config.LocalPath(ctx, d)
		if err != nil {
			return err
		}
	}
	if local != "" {
		local, err = resolvePath(local)
		if err != nil {
			return err
		}
		info, err := os.Stat(local)
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return errors.New("BD-J source must be an ISO file or a Blu-ray folder")
		}
	}

	session := d.Context
	if session == nil {
		session = context.Background()
	}
	lifetime := session
	session, cancel := context.WithCancel(lifetime)
	p := &process{
		lifetime: lifetime, ctx: session, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{}),
		pong: make(chan struct{}, 1), closing: make(chan struct{}), events: make(chan event, 8),
	}
	var temp string
	started := false
	defer func() {
		if !started {
			cancel()
			if p.source != nil {
				_ = p.source.Close()
			}
			if temp != "" {
				_ = os.RemoveAll(temp)
			}
		}
	}()
	mode := "path"
	if local == "" {
		if d.Source == nil {
			return errors.New("BD-J session has no disc source")
		}
		p.source, err = d.Source.OpenImage(session)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			mode = "vfs"
			p.virtual = &virtualDisc{source: d.Source, files: make(map[uint32]virtualMember)}
		case err != nil:
			return fmt.Errorf("BD-J open disc image: %w", err)
		default:
			mode = "blocks"
			stat, err := p.source.Stat()
			if err != nil {
				return err
			}
			p.sourceSize = stat.Size()
		}
	}
	// Both macOS sandbox-exec and the Linux Landlock fallback grant writes
	// only to this per-session directory. Bubblewrap uses its private /tmp,
	// but creating the directory here keeps Linux selection fail-safe: the
	// launcher can fall back without broadening filesystem access.
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		temp, err = os.MkdirTemp("", "ether-bdj-")
		if err != nil {
			return err
		}
		realTemp, err := resolvePath(temp)
		if err != nil {
			return err
		}
		temp = realTemp
	}
	run, err := sandbox(bundle, mode, local, temp)
	if err != nil {
		return err
	}
	stderr := s.config.Stderr
	if stderr == nil && d.Logger != nil && d.Logger.Enabled(ctx, slog.LevelDebug) {
		stderr = &touchTreeLog{ctx: ctx, log: d.Logger}
	}
	if err := p.start(run, stderr, feed, temp); err != nil {
		return err
	}
	started, s.proc = true, p

	startupBudget := localStartupTimeout
	if mode != "path" {
		// libbluray can fetch disc members and Java archives before sending READY.
		// A cached feature probe does not warm those startup reads.
		startupBudget = remoteStartupTimeout
	}
	startup, stopTimer := context.WithTimeout(ctx, startupBudget)
	defer stopTimer()
	start := make([]byte, 4, 7)
	le.PutUint32(start, title)
	if tag, parseErr := language.Parse(d.Request.Language); parseErr == nil {
		base, _ := tag.Base()
		if code := base.ISO3(); len(code) == 3 && code != "und" {
			start = append(start, code...)
		}
	}
	err = p.send(startup, startCommand, start)
	if err == nil {
		select {
		case <-p.ready:
			_, markerErr := os.Stat(filepath.Join(bundle, "pointer-input-v1"))
			s.pointer = markerErr == nil
			if _, touchErr := os.Stat(filepath.Join(bundle, "touch-state-v1")); touchErr == nil && d.Request.Pointer && s.pointer {
				if err = p.send(startup, touchEnableCommand, nil); err != nil {
					break
				}
			}
			go p.watch()
			return nil
		case <-startup.Done():
			err = startup.Err()
		case <-p.done:
			err = p.failure
			if err == nil {
				err = errors.New("BD-J sidecar exited during startup")
			}
		}
	}
	p.cancel()
	<-p.done
	return fmt.Errorf("BD-J startup: %w", err)
}

func (p *process) start(run launcher, stderr io.Writer, feed stream.Feed, temp string) error {
	stdin, stdout, wait, err := run.start(p.ctx, stderr)
	if err != nil {
		return err
	}
	p.in = stdin
	go p.dispatch(feed)
	go func() {
		err := p.read(bufio.NewReader(stdout))
		// Drain the protocol before Wait closes StdoutPipe. Give an orderly
		// stop a chance to exit, but kill on framing errors or feed overflow.
		if err != nil {
			p.cancel()
		}
		waitErr := wait()
		select {
		case <-p.closing:
			// EOF and signal termination also occur during requested shutdown.
		default:
			if p.ctx.Err() == nil || err != nil {
				p.failure = errors.Join(err, waitErr)
			}
		}
		p.cancel()
		if p.source != nil {
			_ = p.source.Close()
		}
		if temp != "" {
			_ = os.RemoveAll(temp)
		}
		if p.virtual != nil {
			p.virtual.close()
		}
		close(p.events)
		close(p.done)
	}()
	return nil
}

func (p *process) send(ctx context.Context, kind byte, data []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Second)
	if until, ok := ctx.Deadline(); ok && until.Before(deadline) {
		deadline = until
	}
	if err := p.in.SetWriteDeadline(deadline); err != nil {
		return err
	}
	err := writeFrame(p.in, kind, data)
	if err != nil {
		// After a partial write the wire stream cannot be reused.
		p.cancel()
	}
	return err
}

func (p *process) watch() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
			if p.send(p.ctx, pingCommand, nil) != nil {
				p.cancel()
				return
			}
			select {
			case <-p.pong:
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				p.cancel()
				return
			}
		}
	}
}

func (p *process) dispatch(feed stream.Feed) {
	for e := range p.events {
		var err error
		switch {
		case e.overlay != nil:
			err = feed.PushOverlay(p.ctx, *e.overlay)
		case e.media != nil:
			err = feed.PushMediaEvent(p.ctx, *e.media)
		case e.touch != nil:
			if touchFeed, ok := feed.(stream.TouchFeed); ok {
				err = touchFeed.PushTouch(p.ctx, *e.touch)
			}
		}
		if err != nil {
			p.cancel()
			break
		}
	}
	<-p.done
	if p.lifetime.Err() != nil {
		return
	}
	select {
	case <-p.closing:
		return
	default:
	}
	msg := "BD-J sidecar exited"
	if p.failure != nil {
		msg = p.failure.Error()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), time.Second)
	defer cancel()
	_ = feed.PushMediaEvent(ctx, stream.MediaEvent{Kind: stream.MediaEventExited, Error: msg, OccurredAt: time.Now()})
}

func (s *Sidecar) Close() error {
	p := s.proc
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		close(p.closing)
		ctx, cancel := context.WithTimeout(p.ctx, 500*time.Millisecond)
		defer cancel()
		if p.send(ctx, stopCommand, nil) == nil {
			select {
			case <-p.done:
				return
			case <-ctx.Done():
			}
		}
		p.cancel()
		<-p.done
	})
	return nil
}

func (s *Sidecar) send(ctx context.Context, kind byte, data []byte) error {
	if s.proc == nil {
		return errors.New("BD-J sidecar has not started")
	}
	return s.proc.send(ctx, kind, data)
}

// StartTitle requests a jump to a Blu-ray title number after session startup.
func (s *Sidecar) StartTitle(ctx context.Context, title uint16) error {
	var buf [4]byte
	le.PutUint32(buf[:], uint32(title))
	return s.send(ctx, startCommand, buf[:])
}

func (s *Sidecar) SendKey(ctx context.Context, ev stream.KeyEvent) error {
	keys := map[disc.DiscKey]uint32{
		"topMenu": 10, "popupMenu": 11, "up": 12, "down": 13, "left": 14, "right": 15, "ok": 16,
		"red": 403, "green": 404, "yellow": 405, "blue": 406,
		"back": 461, "next": 425, "previous": 424, "stop": 413, "play": 415, "pause": 19,
	}
	key, valid := keys[ev.Key]
	if k := string(ev.Key); len(k) == 6 && k[:5] == "digit" && k[5] >= '0' && k[5] <= '9' {
		key, valid = uint32(k[5]-'0'), true
	}
	if !valid {
		return fmt.Errorf("unsupported BD-J key %q", ev.Key)
	}
	switch ev.Action {
	case stream.KeyPress:
	case stream.KeyDown:
		key |= 0x80000000
	case stream.KeyUp:
		key |= 0x20000000
	default:
		return errors.New("invalid BD-J key action")
	}
	var buf [4]byte
	le.PutUint32(buf[:], key)
	if err := s.send(ctx, keyCommand, buf[:]); err != nil {
		return err
	}
	if ev.Action != stream.KeyUp && ev.Key == "play" {
		return s.send(ctx, rateCommand, []byte{1})
	}
	if ev.Action != stream.KeyUp && ev.Key == "pause" {
		return s.send(ctx, rateCommand, []byte{0})
	}
	return nil
}

// SupportsPointer reports whether the started runtime delivers BD-J mouse events.
func (s *Sidecar) SupportsPointer() bool { return s.pointer }

func (s *Sidecar) SendPointer(ctx context.Context, ev stream.PointerEvent) error {
	if ev.X < 0 || ev.X >= maxWidth || ev.Y < 0 || ev.Y >= maxHeight {
		return errors.New("BD-J pointer outside canvas")
	}
	var buf [5]byte
	le.PutUint16(buf[:], uint16(ev.X))
	le.PutUint16(buf[2:], uint16(ev.Y))
	switch ev.Kind {
	case stream.PointerMove:
	case stream.PointerPress:
		buf[4] = 1
	default:
		return errors.New("invalid BD-J pointer action")
	}
	return s.send(ctx, pointerCommand, buf[:])
}

func (s *Sidecar) NotifyPlayback(ctx context.Context, ev stream.PlaybackEvent) error {
	pos := ev.PositionSeconds
	if math.IsNaN(pos) || pos < 0 || pos >= float64(uint64(1)<<33)/90000 {
		return errors.New("invalid BD-J playback position")
	}
	tick := uint64(pos * 90000)
	switch ev.Event {
	case "ended":
		tick |= 1 << 63
	case "stopped":
	default:
		return errors.New("invalid BD-J playback event")
	}
	var buf [8]byte
	le.PutUint64(buf[:], tick)
	return s.send(ctx, clockCommand, buf[:])
}

// touchTreeLog forwards one bounded diagnostic line. Other Xlet stderr is discarded.
type touchTreeLog struct {
	ctx      context.Context
	log      *slog.Logger
	line     []byte
	overflow bool
	reported bool
}

func (l *touchTreeLog) Write(data []byte) (int, error) {
	size := len(data)
	for len(data) != 0 && !l.reported {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		if len(l.line)+len(line) > 8192 {
			l.overflow = true
		}
		if !l.overflow {
			l.line = append(l.line, line...)
		}
		if complete {
			if tree, ok := bytes.CutPrefix(l.line, []byte("ETHER_BDJ_TOUCH_TREE ")); ok && !l.overflow {
				l.log.DebugContext(l.ctx, "BD-J touch component tree", "tree", string(tree))
				l.reported = true
			}
			l.line = l.line[:0]
			l.overflow = false
		}
		data = rest
	}
	return size, nil
}
