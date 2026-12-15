// Package stream implements BD-J stream mode for disc menus: compositing ARGB
// overlay frames from the BD-J sidecar over the disc's active playlist video,
// encoding a low-latency HLS/fMP4 stream through FFmpeg, relaying viewer key
// and pointer inputs with timing, and switching between stream mode and native
// play mode (direct play / transcode) when the Xlet starts the main feature or
// raises a popup menu.
package stream

import (
	"context"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

// PixelFormat describes the 4-byte-per-pixel memory layout of OverlayUpdate.Pixels.
type PixelFormat uint8

const (
	// PixelFormatBGRA matches libbluray BD_ARGB_OVERLAY on little-endian hosts
	// (uint32 (A<<24)|(R<<16)|(G<<8)|B laid out in memory as B, G, R, A).
	PixelFormatBGRA PixelFormat = iota
	// PixelFormatRGBA is standard Go image.RGBA byte order (R, G, B, A).
	PixelFormatRGBA
	// PixelFormatARGB is big-endian ARGB byte order (A, R, G, B).
	PixelFormatARGB
)

// OverlayCmd mirrors libbluray's BD_ARGB_OVERLAY_* commands.
type OverlayCmd uint8

const (
	// OverlayInit allocates or resizes the graphics plane to CanvasWidth x CanvasHeight
	// and clears it to transparent.
	OverlayInit OverlayCmd = iota
	// OverlayDraw blits Pixels into Rect on the plane's back buffer.
	OverlayDraw
	// OverlayFlush commits accumulated draws since the last flush to the visible
	// compositing buffer.
	OverlayFlush
	// OverlayClear clears Rect (or the entire plane when Rect is empty) to transparent.
	OverlayClear
	// OverlayClose hides and clears the plane (no overlay visible).
	OverlayClose
)

// OverlayUpdate carries one ARGB overlay command from the BD-J sidecar (DM6)
// into DM7's compositor.
type OverlayUpdate struct {
	Cmd           OverlayCmd
	Plane         uint8       // 0 = PG, 1 = IG / BD-J graphics plane
	PTS           int64       // 90 kHz presentation timestamp, or -1 if unspecified
	CanvasWidth   int         // plane width (required on OverlayInit; 0 preserves current)
	CanvasHeight  int         // plane height (required on OverlayInit; 0 preserves current)
	Rect          disc.Rect   // dirty rect in canvas coordinates for OverlayDraw / OverlayClear
	Format        PixelFormat // byte order of Pixels (default PixelFormatBGRA)
	Premultiplied bool        // true if RGB channels are premultiplied by alpha
	Stride        int         // bytes per row in Pixels; 0 means Rect.Width * 4
	Pixels        []byte      // 4-bpp pixel payload for OverlayDraw; copied by PushOverlay
	Seq           uint64      // optional monotonic sequence assigned by sidecar
	InputSeq      uint64      // optional echo of last processed input Seq for glass-to-glass timing
	ProducedAt    time.Time   // optional timestamp when the sidecar produced this update
}

// MediaEventKind identifies a non-overlay state transition emitted by the BD-J
// sidecar (mapped from libbluray BD_EVENT_* events).
type MediaEventKind uint8

const (
	// MediaEventPlaylist signals that the Xlet selected a Blu-ray playlist (MPLS).
	MediaEventPlaylist MediaEventKind = iota
	// MediaEventPlayItem signals that the active PlayItem within the playlist changed.
	MediaEventPlayItem
	// MediaEventTime reports playback clock progress.
	MediaEventTime
	// MediaEventStill signals still-frame entry or exit (StillSeconds: -1 infinite, 0 off, >0 duration).
	MediaEventStill
	// MediaEventPopup reports whether a popup menu can be invoked during playback.
	MediaEventPopup
	// MediaEventMenu reports top-menu / interactive-menu status.
	MediaEventMenu
	// MediaEventTitle reports the current disc title number and chapter count.
	MediaEventTitle
	// MediaEventPlaybackEnd signals that the active playlist reached its end.
	MediaEventPlaybackEnd
	// MediaEventExited signals that the sidecar terminated (cleanly or with Error).
	MediaEventExited
	MediaEventMenuControls // effective menu availability and user operation masks
	MediaEventMenuInput    // native result for an atomic menu key press
)

// MenuInputResult reports the result of dispatch, before any authored transition.
type MenuInputResult uint8

const (
	MenuInputDispatched MenuInputResult = iota
	MenuInputMasked
	MenuInputUnavailable
	MenuInputRejected
)

// MediaEvent carries playlist, timing, and menu-availability updates from the
// BD-J sidecar (DM6) into DM7. Time and PlayItem events with Playlist -1
// apply to the active playlist, if there is one. A nonnegative Playlist must
// match the active playlist.
type MediaEvent struct {
	Kind            MediaEventKind
	Playlist        int     // MPLS playlist number (e.g. 800 for 00800.mpls), -1 if none
	PlayItem        int     // PlayItem index within Playlist
	ClipName        string  // optional 5-char clip name (e.g. "00001")
	Title           int     // 1-based title number (0 if top menu / first play / unknown)
	Chapters        int     // chapter count when known
	TitleName       string  // optional display name
	DurationSeconds float64 // playlist duration in seconds when known
	PositionSeconds float64 // current playback position in seconds, or -1 if unspecified
	PTS             int64   // 90 kHz PTS, or -1 if unspecified
	StillSeconds    int     // -1 infinite still, 0 still off, >0 seconds
	MenuActive      bool    // true while in an interactive menu
	TopMenu         bool    // true if top menu can be called up during playback
	PopupAvailable  bool    // true if popup menu can be called up during playback
	TopMenuMasked   bool
	PopupMasked     bool
	MenuKey         disc.DiscKey
	MenuResult      MenuInputResult
	MainFeature     bool      // optional hint that Playlist is the disc's main feature
	Error           string    // non-empty on fatal sidecar failure (MediaEventExited)
	OccurredAt      time.Time // optional timestamp when the event occurred
	Seek            bool      // MediaEventTime carries an authored navigation seek
}

// KeyAction distinguishes atomic key presses from explicit down/up edges.
type KeyAction uint8

const (
	KeyPress KeyAction = iota
	KeyDown
	KeyUp
)

// KeyEvent is a timed viewer key event relayed to the BD-J sidecar.
type KeyEvent struct {
	Seq    uint64
	Key    disc.DiscKey
	Action KeyAction
	PTS    int64     // 90 kHz media PTS at input time, or -1
	SentAt time.Time // timestamp when Ether accepted the input
}

// PointerKind matches DiscInput.kind for pointer actions.
type PointerKind string

const (
	PointerMove  PointerKind = "move"
	PointerPress PointerKind = "press"
)

// PointerEvent is a timed pointer event relayed to the BD-J sidecar in both
// canvas pixel coordinates and normalized [0,1] coordinates.
type PointerEvent struct {
	Seq    uint64
	X      int         // canvas pixel X in [0, CanvasWidth-1]
	Y      int         // canvas pixel Y in [0, CanvasHeight-1]
	NormX  float64     // normalized [0,1] X from Vela
	NormY  float64     // normalized [0,1] Y from Vela
	Kind   PointerKind // "move" or "press"
	SentAt time.Time
}

// PlaybackEvent notifies the BD-J sidecar that native play-mode playback ended
// or was stopped by the viewer at PositionSeconds.
type PlaybackEvent struct {
	Event           string // "ended" or "stopped"
	PositionSeconds float64
	SentAt          time.Time
}

// InputSink receives relayed viewer inputs destined for the BD-J sidecar (DM6).
type InputSink interface {
	SendKey(ctx context.Context, ev KeyEvent) error
	SendPointer(ctx context.Context, ev PointerEvent) error
	NotifyPlayback(ctx context.Context, ev PlaybackEvent) error
}

// TouchUpdate carries the current authored bounds and an optional tap result.
type TouchUpdate struct {
	Strategy disc.DiscTapStrategy
	Targets  []disc.Rect
}

// TouchFeed is optional for feeds using the touch-state sidecar protocol.
type TouchFeed interface {
	PushTouch(context.Context, TouchUpdate) error
}

// Feed is the push-side API that DM6's BD-J sidecar supervisor feeds into DM7.
type Feed interface {
	PushOverlay(ctx context.Context, upd OverlayUpdate) error
	PushMediaEvent(ctx context.Context, ev MediaEvent) error
}

// Sidecar represents a supervised BD-J runtime (DM6's JVM sidecar or a test fake)
// that pushes overlay/media events into Feed and consumes viewer input via InputSink.
type Sidecar interface {
	InputSink
	Start(ctx context.Context, d disc.Disc, feed Feed) error
	Close() error
}

// SidecarFactory constructs a fresh Sidecar for one disc session.
type SidecarFactory func() Sidecar

// StreamMounter mounts a live HTTP handler (serving index.m3u8, init.mp4, and
// fMP4 segments) and returns the base URL prefix (without trailing slash) that
// Vela clients can request.
type StreamMounter func(h http.Handler) (baseURL string, err error)

// LatencyMetrics captures glass-to-glass latency telemetry for stream mode.
type LatencyMetrics struct {
	InputsSent           uint64
	FramesRendered       uint64
	SegmentsPublished    uint64
	LastInputToOverlay   time.Duration // input accepted -> overlay flush received
	LastOverlayToSegment time.Duration // overlay flush received -> fMP4 segment published
	LastGlassToGlass     time.Duration // input accepted -> fMP4 segment published
	P50GlassToGlass      time.Duration
	P95GlassToGlass      time.Duration
	Samples              int
}
