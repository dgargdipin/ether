package stream

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

const (
	defaultStreamFPS          = 24
	defaultPartDuration       = 250 * time.Millisecond
	defaultPartsPerSegment    = 2
	defaultPlaySwitchDebounce = 250 * time.Millisecond
	defaultMinPlayHandoffDur  = 60 * time.Second
	defaultInputStateWait     = 30 * time.Millisecond
)

// Config tunes BD-J stream-mode compositing, encoding, and play-mode handoff.
type Config struct {
	FFmpegPath             string
	HWAccel                string        // "", "none", "videotoolbox", "nvenc", "qsv"
	FPS                    int           // default 24
	PartDuration           time.Duration // default 250ms (LL-HLS part / GOP duration)
	PartsPerSegment        int           // default 2 (500ms full fMP4 HLS segments)
	WindowSize             int           // default 12 rolling segments
	BitrateKbps            int           // default auto-selected from output resolution
	CompositeMode          CompositeMode // CompositeAuto (default) or CompositeOverlayOnly
	PlaySwitchDebounce     time.Duration // default 250ms overlay-clear debounce before switching to play mode
	MinPlayHandoffDuration time.Duration // default 60s playlist duration for implicit main-feature handoff
	InputStateWait         time.Duration // default 30ms grace wait after play-mode menu/playback input
	Mount                  StreamMounter // optional override; defaults to disc.Disc.Stream
	BaseURL                string        // optional fallback base URL when Mount and Disc.Stream are nil
	DisableEncoder         bool          // disables spawning FFmpeg (for pure state-machine unit tests)
}

// Option mutates a Config.
type Option func(*Config)

func WithFFmpegPath(path string) Option       { return func(c *Config) { c.FFmpegPath = path } }
func WithHWAccel(accel string) Option         { return func(c *Config) { c.HWAccel = accel } }
func WithFPS(fps int) Option                  { return func(c *Config) { c.FPS = fps } }
func WithPartDuration(d time.Duration) Option { return func(c *Config) { c.PartDuration = d } }
func WithPartsPerSegment(n int) Option        { return func(c *Config) { c.PartsPerSegment = n } }
func WithBitrateKbps(kbps int) Option         { return func(c *Config) { c.BitrateKbps = kbps } }
func WithCompositeMode(m CompositeMode) Option {
	return func(c *Config) { c.CompositeMode = m }
}
func WithPlaySwitchDebounce(d time.Duration) Option {
	return func(c *Config) { c.PlaySwitchDebounce = d }
}
func WithMinPlayHandoffDuration(d time.Duration) Option {
	return func(c *Config) { c.MinPlayHandoffDuration = d }
}
func WithStreamMounter(m StreamMounter) Option { return func(c *Config) { c.Mount = m } }
func WithBaseURL(u string) Option              { return func(c *Config) { c.BaseURL = u } }
func WithEncoderDisabled(off bool) Option      { return func(c *Config) { c.DisableEncoder = off } }

func defaultConfig(opts ...Option) Config {
	cfg := Config{
		FPS:                    defaultStreamFPS,
		PartDuration:           defaultPartDuration,
		PartsPerSegment:        defaultPartsPerSegment,
		WindowSize:             defaultWindowSize,
		PlaySwitchDebounce:     defaultPlaySwitchDebounce,
		MinPlayHandoffDuration: defaultMinPlayHandoffDur,
		InputStateWait:         defaultInputStateWait,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.FPS <= 0 {
		cfg.FPS = defaultStreamFPS
	}
	if cfg.PartDuration <= 0 {
		cfg.PartDuration = defaultPartDuration
	}
	if cfg.PartsPerSegment <= 0 {
		cfg.PartsPerSegment = defaultPartsPerSegment
	}
	if cfg.WindowSize <= 0 {
		cfg.WindowSize = defaultWindowSize
	}
	if cfg.PlaySwitchDebounce < 0 {
		cfg.PlaySwitchDebounce = 0
	}
	if cfg.MinPlayHandoffDuration <= 0 {
		cfg.MinPlayHandoffDuration = defaultMinPlayHandoffDur
	}
	return cfg
}

// Session manages one BD-J stream-mode session: ARGB canvas compositing,
// playlist video feeding, low-latency fMP4 HLS encoding, timed input relay,
// glass-to-glass latency telemetry, and stream<->play mode handoff.
//
// It implements Feed so DM6's BD-J sidecar supervisor can push overlay and
// media events directly into it.
type Session struct {
	cfg     Config
	disc    disc.Disc
	sink    InputSink
	ctx     context.Context
	cancel  context.CancelFunc
	id      string
	outW    int
	outH    int
	baseURL string

	canvas  *Canvas
	hls     *liveHLSBuffer
	metrics *latencyTracker
	encoder *encoderPipeline
	log     *slog.Logger

	inputSeq atomic.Uint64

	mu               sync.Mutex
	mode             disc.Mode
	planRevision     uint64
	state            disc.DiscState
	stateDirty       bool
	stateSignal      chan struct{}
	closed           bool
	feeder           *playlistFeeder
	currentPlaylist  int
	playlistInfo     *PlaylistInfo
	playlistDur      float64
	playlistMainHint bool
	positionSec      float64
	seekPosition     *float64 // authored seek in the current playlist, until handoff
	currentPTS       int64
	stillActive      bool
	menuActive       bool
	topMenuAvail     bool
	popupAvail       bool
	title            *disc.DiscTitle

	handoffTimer   *time.Timer
	pendingHandoff bool
	handoffPl      int
	handoffPos     float64
	handoffFailed  int // playlist number that failed Playback() so we don't retry-loop
	startingTitle  bool
	playlistEpoch  uint64
	menuRequested  bool
}

var _ Feed = (*Session)(nil)

// NewSession constructs and starts a BD-J stream-mode Session wired to d and
// the sidecar InputSink.
func NewSession(d disc.Disc, sink InputSink, opts ...Option) (*Session, error) {
	cfg := defaultConfig(opts...)

	parentCtx := d.Context
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)

	outW, outH := negotiateStreamSize(d.Request.Viewport)
	canvas := NewCanvas(defaultCanvasWidth, defaultCanvasHeight)
	hls := newLiveHLSBuffer(cfg.PartDuration, cfg.PartsPerSegment, cfg.WindowSize)
	metrics := newLatencyTracker()

	s := &Session{
		cfg:             cfg,
		disc:            d,
		sink:            sink,
		ctx:             ctx,
		cancel:          cancel,
		id:              "bdj-" + randomHex(8),
		outW:            outW,
		outH:            outH,
		canvas:          canvas,
		hls:             hls,
		metrics:         metrics,
		mode:            disc.Stream,
		planRevision:    1,
		stateSignal:     make(chan struct{}),
		currentPlaylist: -1,
		currentPTS:      -1,
		handoffPl:       -1,
		handoffFailed:   -1,
	}
	if d.Logger != nil {
		s.log = d.Logger.With("component", "bdj", "menu_session", s.id)
		metrics.log = s.log
		hls.log = s.log
	}

	// Mount live HLS handler under session-scoped signed URL.
	var baseURL string
	var err error
	switch {
	case cfg.Mount != nil:
		baseURL, err = cfg.Mount(hls)
	case d.Stream != nil:
		baseURL, err = d.Stream(hls)
	default:
		baseURL = cfg.BaseURL
	}
	if err != nil {
		cancel()
		hls.Close()
		return nil, fmt.Errorf("bdj/stream: mount live stream: %w", err)
	}
	if baseURL != "" && !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}
	s.baseURL = baseURL

	if !cfg.DisableEncoder {
		s.encoder = newEncoderPipeline(ctx, encoderConfig{
			FFmpegPath:    cfg.FFmpegPath,
			HWAccel:       cfg.HWAccel,
			OutWidth:      outW,
			OutHeight:     outH,
			FPS:           cfg.FPS,
			PartDuration:  cfg.PartDuration,
			BitrateKbps:   cfg.BitrateKbps,
			CompositeMode: cfg.CompositeMode,
		}, canvas, hls, metrics)
	}

	canvas.SetOnChange(s.onCanvasChange)
	s.state = s.buildStreamStateLocked()

	if s.encoder != nil {
		if err := s.encoder.Start(); err != nil {
			cancel()
			hls.Close()
			return nil, err
		}
	}
	return s, nil
}

// Handler returns the live HLS HTTP handler serving index.m3u8, init-*.mp4,
// seg-*.m4s, and part-*.m4s.
func (s *Session) Handler() http.Handler {
	return s.hls
}

// WaitStreamReady blocks until the encoder has published init.mp4 and at least
// one fMP4 media fragment, or ctx expires.
func (s *Session) WaitStreamReady(ctx context.Context) error {
	return s.hls.WaitReady(ctx)
}

// State returns an immutable snapshot of the current DiscState.
func (s *Session) State() disc.DiscState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneDiscState(s.state)
}

// Metrics returns the current glass-to-glass latency telemetry.
func (s *Session) Metrics() LatencyMetrics {
	return s.metrics.Snapshot()
}

// PushOverlay receives an ARGB overlay command from DM6's BD-J sidecar.
func (s *Session) PushOverlay(ctx context.Context, upd OverlayUpdate) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return errors.New("bdj/stream: session closed")
	}
	_, _, err := s.canvas.Apply(upd)
	return err
}

func (s *Session) onCanvasChange(gen uint64, visible bool, inputSeq uint64, flushedAt time.Time) {
	matchedSeq, sentAt := s.metrics.RecordOverlayFlush(inputSeq, flushedAt)
	if s.log != nil && matchedSeq != 0 {
		s.log.Debug("BD-J menu overlay flushed", "input", matchedSeq, "canvas_generation", gen, "flushed_at", flushedAt)
	}
	if s.encoder != nil {
		s.encoder.NoteFlush(gen, matchedSeq, sentAt, flushedAt)
	}

	var shouldNotify bool
	var startEnc bool

	s.mu.Lock()
	if s.closed || s.mode == disc.Ended {
		s.mu.Unlock()
		return
	}
	if visible {
		if !s.startingTitle {
			s.cancelHandoffTimerLocked("visible overlay")
		}
		if s.mode == disc.Play && s.menuRequested && !s.startingTitle {
			// Overlay reappeared during playback (popup or top menu): switch back to stream mode.
			s.mode = disc.Stream
			s.planRevision++
			s.state = s.buildStreamStateLocked()
			s.stateDirty = true
			s.signalStateLocked()
			shouldNotify = true
			startEnc = true
		}
	} else {
		// Overlay became invisible: check whether an eligible main-feature
		// playlist is already running and schedule debounced handoff to play mode.
		s.maybeScheduleHandoffLocked()
	}
	s.mu.Unlock()

	if startEnc && s.encoder != nil {
		_ = s.encoder.Start()
	}
	if shouldNotify {
		s.notifyHost()
	}
}

// PushMediaEvent receives a playlist, clock, popup, menu, title, or exit event
// from DM6's BD-J sidecar.
func (s *Session) PushMediaEvent(ctx context.Context, ev MediaEvent) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("bdj/stream: session closed")
	}
	s.mu.Unlock()

	switch ev.Kind {
	case MediaEventPlaylist:
		return s.handlePlaylistEvent(ctx, ev)
	case MediaEventPlayItem:
		s.mu.Lock()
		if ev.PTS >= 0 {
			s.currentPTS = ev.PTS
		}
		s.mu.Unlock()
		return nil
	case MediaEventTime:
		s.mu.Lock()
		if ev.Seek && ev.Playlist != s.currentPlaylist {
			s.mu.Unlock()
			return nil
		}
		if ev.PositionSeconds >= 0 {
			s.positionSec = ev.PositionSeconds
			if ev.Seek && s.mode == disc.Stream {
				s.seekPosition = &ev.PositionSeconds
			}
		}
		if ev.PTS >= 0 {
			s.currentPTS = ev.PTS
		}
		s.mu.Unlock()
		return nil
	case MediaEventStill:
		s.mu.Lock()
		s.stillActive = ev.StillSeconds != 0
		if s.stillActive && !s.startingTitle {
			s.cancelHandoffTimerLocked("still frame")
		} else {
			s.maybeScheduleHandoffLocked()
		}
		s.mu.Unlock()
		return nil
	case MediaEventPopup:
		s.mu.Lock()
		changed := s.popupAvail != ev.PopupAvailable
		s.popupAvail = ev.PopupAvailable
		notify := false
		if changed && s.mode == disc.Play && s.state.Menus != nil {
			s.state.Menus = &disc.DiscMenus{Top: s.topMenuAvail, Popup: s.popupAvail}
			s.stateDirty = true
			s.signalStateLocked()
			notify = true
		}
		s.mu.Unlock()
		if notify {
			s.notifyHost()
		}
		return nil
	case MediaEventMenu:
		var notify, startEnc bool
		s.mu.Lock()
		topChanged := s.topMenuAvail != ev.TopMenu
		s.topMenuAvail = ev.TopMenu
		s.menuActive = ev.MenuActive
		if ev.MenuActive {
			if !s.startingTitle {
				s.cancelHandoffTimerLocked("menu active")
			}
			if s.mode == disc.Play && s.menuRequested && !s.startingTitle {
				s.mode = disc.Stream
				s.planRevision++
				s.state = s.buildStreamStateLocked()
				s.stateDirty = true
				s.signalStateLocked()
				notify = true
				startEnc = true
			}
		} else {
			if topChanged && s.mode == disc.Play && s.state.Menus != nil {
				s.state.Menus = &disc.DiscMenus{Top: s.topMenuAvail, Popup: s.popupAvail}
				s.stateDirty = true
				s.signalStateLocked()
				notify = true
			}
			s.maybeScheduleHandoffLocked()
		}
		s.mu.Unlock()
		if startEnc && s.encoder != nil {
			_ = s.encoder.Start()
		}
		if notify {
			s.notifyHost()
		}
		return nil
	case MediaEventTitle:
		s.mu.Lock()
		if ev.Title > 0 || ev.Chapters > 0 || ev.TitleName != "" {
			s.title = &disc.DiscTitle{
				Number:   ev.Title,
				Chapters: ev.Chapters,
				Name:     ev.TitleName,
			}
			s.state.Title = cloneTitle(s.title)
		}
		s.mu.Unlock()
		return nil
	case MediaEventPlaybackEnd:
		s.mu.Lock()
		s.cancelHandoffTimerLocked("playback ended")
		s.currentPlaylist = -1
		s.playlistEpoch++
		s.startingTitle = false
		s.playlistDur = 0
		s.playlistMainHint = false
		s.positionSec = 0
		s.seekPosition = nil
		s.mu.Unlock()
		s.stopFeeder()
		if s.encoder != nil {
			_ = s.encoder.SetVideo(videoSpec{})
		}
		return nil
	case MediaEventExited:
		s.stopFeeder()
		if s.encoder != nil {
			s.encoder.Stop()
		}
		s.mu.Lock()
		s.cancelHandoffTimerLocked("sidecar exited")
		s.mode = disc.Ended
		reason := "stopped"
		if ev.Error != "" {
			reason = "error"
		}
		s.state = disc.DiscState{
			Mode:    disc.Ended,
			Reason:  reason,
			Message: ev.Error,
		}
		s.stateDirty = true
		s.signalStateLocked()
		s.mu.Unlock()
		s.notifyHost()
		return nil
	default:
		return fmt.Errorf("bdj/stream: unknown media event kind %d", ev.Kind)
	}
}

func (s *Session) handlePlaylistEvent(ctx context.Context, ev MediaEvent) error {
	var probed *PlaylistInfo
	if ev.Playlist >= 0 && s.disc.Source != nil {
		if info, err := ProbePlaylist(ctx, s.disc.Source, ev.Playlist); err == nil {
			probed = info
		}
	}

	dur := ev.DurationSeconds
	if dur <= 0 && probed != nil {
		dur = probed.DurationSeconds
	}
	s.mu.Lock()
	s.cancelHandoffTimerLocked("playlist changed")
	s.currentPlaylist = ev.Playlist
	s.playlistEpoch++
	s.playlistInfo = probed
	s.playlistDur = dur
	s.playlistMainHint = ev.MainFeature
	s.positionSec = ev.PositionSeconds
	s.seekPosition = nil
	s.stillActive = false
	if ev.PTS >= 0 {
		s.currentPTS = ev.PTS
	}
	if ev.Title > 0 || ev.Chapters > 0 || ev.TitleName != "" {
		s.title = &disc.DiscTitle{
			Number:   ev.Title,
			Chapters: ev.Chapters,
			Name:     ev.TitleName,
		}
		s.state.Title = cloneTitle(s.title)
	}
	if ev.TopMenu {
		s.topMenuAvail = true
	}
	if ev.PopupAvailable {
		s.popupAvail = true
	}
	s.handoffFailed = -1

	inStream := s.mode == disc.Stream
	eligible := s.isTitlePlaylistLocked()
	s.startingTitle = eligible
	if s.log != nil {
		s.log.InfoContext(ctx, "BD-J playlist selected", "playlist", ev.Playlist, "duration_seconds", dur, "position_seconds", ev.PositionSeconds,
			"canvas_visible", s.canvas.Visible(), "menu_active", s.menuActive, "nav_menu_active", ev.MenuActive, "still_active", s.stillActive, "title_handoff", s.startingTitle, "eligible", eligible)
	}
	if eligible {
		s.maybeScheduleHandoffLocked()
	}
	s.mu.Unlock()

	// If we are in stream mode and have readable M2TS clips for this playlist,
	// attach the playlist video feeder to FFmpeg's overlay filter (unless we're
	// about to hand off directly to native play mode).
	if inStream && s.encoder != nil && s.cfg.CompositeMode != CompositeOverlayOnly {
		if probed != nil && len(probed.ClipNames) > 0 && !eligible {
			loopMenu := dur > 0 && dur < s.cfg.MinPlayHandoffDuration.Seconds()
			feeder, err := startPlaylistFeeder(s.ctx, s.disc.Source, probed, loopMenu)
			if err == nil {
				s.replaceFeeder(feeder)
				_ = s.encoder.SetVideo(feeder.Video())
			} else {
				s.stopFeeder()
				_ = s.encoder.SetVideo(videoSpec{})
			}
		} else if ev.Playlist < 0 {
			s.stopFeeder()
			_ = s.encoder.SetVideo(videoSpec{})
		}
	}
	return nil
}

func (s *Session) isTitlePlaylistLocked() bool {
	if s.currentPlaylist < 0 || s.disc.Playback == nil {
		return false
	}
	if s.currentPlaylist == s.handoffFailed {
		return false
	}
	if s.playlistMainHint {
		return true
	}
	if s.playlistInfo != nil && s.playlistInfo.RepeatedLoop {
		return false
	}
	return s.playlistDur >= s.cfg.MinPlayHandoffDuration.Seconds()
}

func (s *Session) canHandoffLocked() bool {
	if s.closed || !s.isTitlePlaylistLocked() {
		return false
	}
	// A new title selection is authoritative. The Xlet may keep its
	// graphics or menu flag active while transitioning into the feature.
	if s.startingTitle {
		return s.mode == disc.Stream || s.mode == disc.Play
	}
	return s.mode == disc.Stream && !s.canvas.Visible() && !s.menuActive && !s.stillActive
}

func (s *Session) maybeScheduleHandoffLocked() {
	if !s.canHandoffLocked() {
		return
	}
	if s.handoffTimer != nil || s.pendingHandoff {
		return
	}

	pl := s.currentPlaylist
	pos := s.positionSec
	delay := s.cfg.PlaySwitchDebounce
	reason := "popup dismissed"
	if s.startingTitle {
		reason = "title playlist selected"
	}
	if s.log != nil {
		s.log.Info("BD-J handoff armed", "playlist", pl, "reason", reason, "debounce", delay)
	}
	if delay == 0 {
		s.pendingHandoff = true
		s.handoffPl = pl
		s.handoffPos = pos
		s.signalStateLocked()
		go s.notifyHost()
		return
	}

	// Debounce the first eligible title start or popup dismissal.
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		if s.handoffTimer != timer {
			s.mu.Unlock()
			return
		}
		s.handoffTimer = nil
		eligible := s.currentPlaylist == pl && s.canHandoffLocked()
		if s.log != nil {
			s.log.Info("BD-J handoff timer fired", "playlist", pl, "eligible", eligible, "reason", reason,
				"canvas_visible", s.canvas.Visible(), "menu_active", s.menuActive, "still_active", s.stillActive)
		}
		if !eligible {
			s.mu.Unlock()
			return
		}
		s.pendingHandoff = true
		s.handoffPl = pl
		s.handoffPos = pos
		if !s.startingTitle && s.positionSec > 0 {
			s.handoffPos = s.positionSec
		}
		s.signalStateLocked()
		s.mu.Unlock()
		s.notifyHost()
	})
	s.handoffTimer = timer
}

func (s *Session) cancelHandoffTimerLocked(reason string) {
	if s.log != nil && (s.handoffTimer != nil || s.pendingHandoff) {
		s.log.Info("BD-J handoff canceled", "playlist", s.currentPlaylist, "reason", reason)
	}
	if s.handoffTimer != nil {
		s.handoffTimer.Stop()
		s.handoffTimer = nil
	}
	s.pendingHandoff = false
	s.handoffPl = -1
}

// Advance processes queued asynchronous transitions (stream->play handoff via
// Disc.Playback, play->stream popup return, or sidecar exit) and returns the
// new DiscState, or a zero DiscState if nothing changed.
func (s *Session) Advance(ctx context.Context) (disc.DiscState, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return disc.DiscState{}, nil
	}
	doHandoff := s.pendingHandoff && s.canHandoffLocked()
	epoch := s.playlistEpoch
	pl := s.handoffPl
	pos := s.handoffPos
	var items []disc.BluRayPlayItem
	if doHandoff {
		if s.playlistInfo != nil && s.playlistInfo.Number == pl {
			items = s.playlistInfo.PlayItems
		}
		if s.seekPosition != nil {
			pos = *s.seekPosition
		}
		s.pendingHandoff = false
		s.handoffPl = -1
		if s.log != nil {
			s.log.InfoContext(ctx, "BD-J title handoff admitted", "playlist", pl, "start_seconds", pos,
				"canvas_visible", s.canvas.Visible(), "menu_active", s.menuActive, "still_active", s.stillActive)
		}
	}
	s.mu.Unlock()

	if doHandoff && s.disc.Playback != nil {
		plNum := pl
		plan, err := s.disc.Playback(ctx, disc.PlaybackTarget{
			Playlist:        &plNum,
			BluRayPlayItems: items,
			StartSeconds:    pos,
		})
		if s.log != nil {
			s.log.InfoContext(ctx, "BD-J title handoff", "playlist", pl, "start_seconds", pos, "play_session", plan["sessionId"], "err", err)
		}
		if err != nil {
			// Direct play handoff failed; stay in stream mode and attach video if possible.
			s.mu.Lock()
			var info *PlaylistInfo
			if s.playlistEpoch == epoch {
				s.handoffFailed = pl
				s.startingTitle = false
				info = s.playlistInfo
			}
			s.mu.Unlock()
			if s.encoder != nil && info != nil && len(info.ClipNames) > 0 && s.cfg.CompositeMode != CompositeOverlayOnly {
				if feeder, ferr := startPlaylistFeeder(s.ctx, s.disc.Source, info, false); ferr == nil {
					s.replaceFeeder(feeder)
					_ = s.encoder.SetVideo(feeder.Video())
				}
			}
			// Fall through to report any other dirty state change.
		} else {
			s.mu.Lock()
			if s.playlistEpoch == epoch && s.canHandoffLocked() {
				s.mode = disc.Play
				s.startingTitle = false
				s.menuRequested = false
				s.seekPosition = nil
				s.state = disc.DiscState{
					Mode:  disc.Play,
					Plan:  plan,
					Menus: &disc.DiscMenus{Top: s.topMenuAvail, Popup: s.popupAvail},
					Title: cloneTitle(s.title),
				}
				s.stateDirty = false
				out := cloneDiscState(s.state)
				s.mu.Unlock()

				// Suspend encoder & menu feeder while native play mode runs (no transcode).
				s.stopFeeder()
				if s.encoder != nil {
					s.encoder.Stop()
				}
				return out, nil
			}
			s.mu.Unlock()
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stateDirty {
		return disc.DiscState{}, nil
	}
	s.stateDirty = false
	return cloneDiscState(s.state), nil
}

// HandleInput relays a Vela DiscInput (key, pointer, playback, or button
// fallback) to the BD-J sidecar with timing and latency tracking.
func (s *Session) HandleInput(ctx context.Context, in disc.DiscInput) (disc.DiscState, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return disc.DiscState{}, errors.New("bdj/stream: session closed")
	}
	curMode := s.mode
	if curMode == disc.Play && (in.Action == "playback" ||
		(in.Action == "key" && (in.Key == "popupMenu" || in.Key == "topMenu" || in.Key == "back"))) {
		s.menuRequested = true
	}
	pts := s.currentPTS
	sigCh := s.stateSignal
	s.mu.Unlock()

	now := time.Now()
	var err error
	waitForStateChange := false

	switch in.Action {
	case "key":
		seq := s.inputSeq.Add(1)
		if curMode == disc.Stream {
			s.metrics.RecordInput(seq, now)
		}
		if s.sink != nil {
			err = s.sink.SendKey(ctx, KeyEvent{
				Seq:    seq,
				Key:    in.Key,
				Action: KeyPress,
				PTS:    pts,
				SentAt: now,
			})
		}
		if curMode == disc.Play && (in.Key == "popupMenu" || in.Key == "topMenu" || in.Key == "back" || in.Key == "stop") {
			waitForStateChange = true
		}

	case "pointer":
		// libbluray tells Xlets there is no mouse (HMouseCapabilities), and
		// disc frameworks drive focus from the remote only: a forwarded tap
		// is acknowledged and changes nothing. Streams advertise no pointer.
		return disc.DiscState{}, fmt.Errorf("bdj/stream: BD-J menus take no pointer input: %w", disc.ErrInvalid)

	case "playback":
		pos := 0.0
		if in.PositionSeconds != nil {
			pos = *in.PositionSeconds
		}
		s.mu.Lock()
		s.positionSec = pos
		s.mu.Unlock()
		if s.sink != nil {
			err = s.sink.NotifyPlayback(ctx, PlaybackEvent{
				Event:           in.Event,
				PositionSeconds: pos,
				SentAt:          now,
			})
		}
		waitForStateChange = true

	case "activate":
		seq := s.inputSeq.Add(1)
		if curMode == disc.Stream {
			s.metrics.RecordInput(seq, now)
		}
		if s.sink != nil {
			err = s.sink.SendKey(ctx, KeyEvent{
				Seq:    seq,
				Key:    "ok",
				Action: KeyPress,
				PTS:    pts,
				SentAt: now,
			})
		}

	case "select":
		// Scene-mode focus notification; harmless no-op in stream mode.
		return disc.DiscState{}, nil

	default:
		return disc.DiscState{}, fmt.Errorf("bdj/stream: unsupported input action %q", in.Action)
	}

	if err != nil {
		return disc.DiscState{}, err
	}

	// If an input may trigger an immediate mode transition (e.g. popupMenu during
	// play mode, or playback ended), allow a brief grace window so POST /input
	// can return the new state directly without waiting for the long-poll.
	if waitForStateChange && s.cfg.InputStateWait > 0 {
		timer := time.NewTimer(s.cfg.InputStateWait)
		select {
		case <-sigCh:
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}

	return s.Advance(ctx)
}

// Close releases all stream resources: FFmpeg process tree, loopback playlist
// feeder, live HLS ring buffer, and timers.
func (s *Session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.cancelHandoffTimerLocked("session closed")
	s.signalStateLocked()
	s.mu.Unlock()

	s.cancel()
	s.stopFeeder()
	if s.encoder != nil {
		_ = s.encoder.Close()
	}
	s.hls.Close()
	return nil
}

func (s *Session) replaceFeeder(next *playlistFeeder) {
	s.mu.Lock()
	old := s.feeder
	s.feeder = next
	s.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func (s *Session) stopFeeder() {
	s.replaceFeeder(nil)
}

func (s *Session) signalStateLocked() {
	close(s.stateSignal)
	s.stateSignal = make(chan struct{})
}

func (s *Session) notifyHost() {
	if s.disc.Notify != nil {
		s.disc.Notify()
	}
}

func (s *Session) buildStreamStateLocked() disc.DiscState {
	msn, winStart, liveEdge, edgeAt := s.hls.liveSnapshot()
	manifestURL := s.baseURL + "index.m3u8"
	targetLatency := s.hls.partHoldBack
	if s.cfg.PartsPerSegment == 1 {
		targetLatency = s.hls.holdBack
	}

	path := map[string]any{
		"id":                    "primary",
		"kind":                  "transcode",
		"transport":             "hls",
		"url":                   manifestURL,
		"mimeType":              "application/vnd.apple.mpegurl",
		"readiness":             "ready",
		"timelineOriginSeconds": float64(0),
		"qualities":             []map[string]any{},
		"boundaries":            []map[string]any{},
	}

	plan := disc.PlaybackPlan{
		"sessionId":               s.id,
		"revision":                s.planRevision,
		"sourceGeneration":        s.planRevision,
		"seekGeneration":          uint64(1),
		"state":                   "ready",
		"positionSeconds":         liveEdge,
		"paths":                   []map[string]any{path},
		"selectedPathId":          "primary",
		"audioTracks":             []map[string]any{},
		"subtitleTracks":          []map[string]any{},
		"selectedSubtitleTrackId": nil,
		"chapters":                []map[string]any{},
		"fallback":                map[string]any{"state": "unsupported"},
		"livePolicy": map[string]any{
			"latencyProfile":       "low",
			"targetLatencySeconds": targetLatency,
		},
		"live": map[string]any{
			"mode": "low-delay",
			"anchor": map[string]any{
				"mediaSequence":      msn,
				"windowStartSeconds": winStart,
			},
			"windowStartSeconds": winStart,
			"liveEdgeSeconds":    liveEdge,
			"edgeAt":             edgeAt.UTC().Format(time.RFC3339Nano),
		},
	}
	if s.disc.Request.TitleID != "" {
		plan["titleId"] = s.disc.Request.TitleID
	}

	return disc.DiscState{
		Mode: disc.Stream,
		Stream: &disc.DiscStream{
			Plan:   plan,
			Width:  s.outW,
			Height: s.outH,
		},
		Title: cloneTitle(s.title),
	}
}

func negotiateStreamSize(vp disc.Viewport) (int, int) {
	if vp.Width <= 0 || vp.Height <= 0 {
		return 1280, 720
	}
	// Fit 16:9 inside viewport, clamped to [320x180, 1920x1080] with even dimensions.
	w := min(vp.Width, 1920)
	h := min(vp.Height, 1080)
	if w*9 > h*16 {
		w = h * 16 / 9
	} else {
		h = w * 9 / 16
	}
	if w < 320 {
		w = 320
	}
	if h < 180 {
		h = 180
	}
	return evenDim(w), evenDim(h)
}

func cloneTitle(t *disc.DiscTitle) *disc.DiscTitle {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func cloneDiscState(st disc.DiscState) disc.DiscState {
	cp := st
	if st.Stream != nil {
		sc := *st.Stream
		cp.Stream = &sc
	}
	if st.Menus != nil {
		mc := *st.Menus
		cp.Menus = &mc
	}
	cp.Title = cloneTitle(st.Title)
	return cp
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// Engine adapts a SidecarFactory + Session into a disc.Engine + disc.Advancer.
type Engine struct {
	factory SidecarFactory
	opts    []Option

	mu      sync.Mutex
	sidecar Sidecar
	session *Session
}

var (
	_ disc.Engine   = (*Engine)(nil)
	_ disc.Advancer = (*Engine)(nil)
)

// NewEngine creates a disc.Engine for BD-J stream mode backed by factory
// (either DM6's real JVM sidecar or FakeSidecar).
func NewEngine(factory SidecarFactory, opts ...Option) *Engine {
	return &Engine{
		factory: factory,
		opts:    opts,
	}
}

// Session returns the active stream Session (or nil before Start / after Close).
func (e *Engine) Session() *Session {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.session
}

func (e *Engine) Start(ctx context.Context, d disc.Disc) (disc.DiscState, error) {
	if e.factory == nil {
		return disc.DiscState{}, errors.New("bdj/stream: nil SidecarFactory")
	}
	sc := e.factory()
	if sc == nil {
		return disc.DiscState{}, errors.New("bdj/stream: SidecarFactory returned nil")
	}
	sess, err := NewSession(d, sc, e.opts...)
	if err != nil {
		_ = sc.Close()
		return disc.DiscState{}, err
	}
	if err := sc.Start(ctx, d, sess); err != nil {
		_ = sess.Close()
		_ = sc.Close()
		return disc.DiscState{}, fmt.Errorf("bdj/stream: start sidecar: %w", err)
	}
	e.mu.Lock()
	e.sidecar = sc
	e.session = sess
	e.mu.Unlock()
	return sess.State(), nil
}

func (e *Engine) Input(ctx context.Context, in disc.DiscInput) (disc.DiscState, error) {
	e.mu.Lock()
	sess := e.session
	e.mu.Unlock()
	if sess == nil {
		return disc.DiscState{}, errors.New("bdj/stream: engine not started")
	}
	return sess.HandleInput(ctx, in)
}

func (e *Engine) Advance(ctx context.Context) (disc.DiscState, error) {
	e.mu.Lock()
	sess := e.session
	e.mu.Unlock()
	if sess == nil {
		return disc.DiscState{}, nil
	}
	return sess.Advance(ctx)
}

func (e *Engine) Close() error {
	e.mu.Lock()
	sess := e.session
	sc := e.sidecar
	e.session = nil
	e.sidecar = nil
	e.mu.Unlock()

	var firstErr error
	if sc != nil {
		if err := sc.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if sess != nil {
		if err := sess.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
