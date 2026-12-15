package disc

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
)

// Engine instances are owned by one session. Calls are serialized, including
// Close. Returned state is immutable. A zero mode leaves the state unchanged
// on Input or Advance.
type Engine interface {
	Start(context.Context, Disc) (DiscState, error)
	Input(context.Context, DiscInput) (DiscState, error)
	Close() error
}

type Factory func() Engine

// FeatureAvailability lets a dynamic engine accept a session with a graceful
// fallback while staying out of the advertised menu formats until it is ready.
type FeatureAvailability interface {
	DiscMenuAvailable() bool
}

// Advancer handles asynchronous events. The engine queues events internally
// and calls Disc.Notify to arrange a serialized Advance call.
type Advancer interface {
	Advance(context.Context) (DiscState, error)
}

// File is a seekable disc member, backed by a folder or an image.
type File interface {
	fs.File
	io.ReaderAt
	io.Seeker
}

// Source opens paths relative to the disc root, using slash separators.
// OpenImage returns fs.ErrNotExist for a folder source.
type Source interface {
	Open(ctx context.Context, path string) (File, error)
	OpenImage(context.Context) (File, error)
}

type Disc struct {
	Format  DiscFormat
	Request DiscSessionRequest
	Source  Source
	// Context is cancelled when the session closes. Operation contexts may
	// have shorter deadlines. Use Context to supervise long-lived workers.
	Context context.Context
	// Logger records diagnostics scoped to this disc session.
	Logger *slog.Logger
	// Notify is nonblocking and coalesces calls. Advance drains queued events.
	Notify func()
	// Asset registers immutable bytes under a session-scoped URL.
	Asset func(contentType string, data []byte) (string, error)
	// Stream mounts a live handler beneath a session-scoped signed URL. The
	// base URL ends in a slash. The handler receives a path relative to it.
	Stream func(http.Handler) (string, error)
	// Playback admits an authored selection through the ordinary broker.
	Playback func(context.Context, PlaybackTarget) (PlaybackPlan, error)
	// MenuStill extracts a cached SDR still image near target.StartSeconds when
	// moving menu video cannot be admitted in real time. Optional.
	MenuStill func(context.Context, PlaybackTarget) (contentType string, data []byte, err error)
}

// PlaybackTarget selects one authored segment of the current disc. StartSeconds
// is relative to the selected segment. For Blu-ray, zero is the start of
// the playlist timeline, with play items summed in order.
type PlaybackTarget struct {
	// Menu requests a background plan without claiming the device playhead.
	Menu bool
	// AudioOnly requests only the menu background audio stream (paired with a
	// still background image when moving menu video cannot be admitted).
	AudioOnly bool
	DVD       *DVDTarget
	Playlist  *int
	// BluRayPlayItems comes from Ether's parsed MPLS for Playlist, when the
	// menu engine already read it. It is never supplied by a client.
	BluRayPlayItems []BluRayPlayItem
	StartSeconds    float64
}

type BluRayPlayItem struct {
	Clip            string
	STCID           uint8
	InTime, OutTime uint32 // 45 kHz
}

type DVDTarget struct {
	Title, Chapter, VTS, PGC int
	// FirstSector and LastSector are inclusive and relative to the VOB set.
	FirstSector, LastSector uint32
	// Menu selects the VTS menu VOB (or VIDEO_TS.VOB when VTS is zero).
	Menu bool
}

// PrimaryPlanURL returns the URL of the primary media path in a Vela wire
// PlaybackPlan, or "" when absent.
func PrimaryPlanURL(plan PlaybackPlan) string {
	if plan == nil {
		return ""
	}
	switch paths := plan["paths"].(type) {
	case []any:
		for _, entry := range paths {
			if m, ok := entry.(map[string]any); ok {
				if u, _ := m["url"].(string); u != "" {
					return u
				}
			}
		}
	case []map[string]any:
		for _, m := range paths {
			if u, _ := m["url"].(string); u != "" {
				return u
			}
		}
	}
	return ""
}
