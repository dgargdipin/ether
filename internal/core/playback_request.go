package core

import (
	"context"
	"time"
)

type playbackRequestTraceKey struct{}

type playbackReadKey struct{}

type PlaybackRead struct {
	PlayID     string
	TitleKey   string
	TitleName  string
	ViewerID   int64
	ViewerName string
	DeviceID   string
	DeviceName string
}

func WithPlaybackRead(ctx context.Context, read PlaybackRead) context.Context {
	return context.WithValue(ctx, playbackReadKey{}, read)
}

func PlaybackReadFrom(ctx context.Context) PlaybackRead {
	read, _ := ctx.Value(playbackReadKey{}).(PlaybackRead)
	return read
}

// WithPlaybackRequestTrace attaches a frontend-sanitized request description.
// It must contain only known route names, safe flags and opaque references.
func WithPlaybackRequestTrace(ctx context.Context, trace string) context.Context {
	return context.WithValue(ctx, playbackRequestTraceKey{}, trace)
}

func PlaybackRequestTrace(ctx context.Context) string {
	trace, _ := ctx.Value(playbackRequestTraceKey{}).(string)
	return trace
}

// NotePlaybackMediaRequest records the first authorized media GET when the
// source might have been opened earlier by a different request.
func NotePlaybackMediaRequest(ctx context.Context, playback Playback, id string) {
	if trace := PlaybackRequestTrace(ctx); trace != "" {
		if observer, ok := playback.(interface{ NotePlaybackMediaRequest(string, string) }); ok {
			observer.NotePlaybackMediaRequest(id, trace)
		}
	}
}

type playbackRequestTimeKey struct{}

// WithPlaybackRequestTime records when the frontend received the play request.
func WithPlaybackRequestTime(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, playbackRequestTimeKey{}, at)
}

func PlaybackRequestTime(ctx context.Context) time.Time {
	at, _ := ctx.Value(playbackRequestTimeKey{}).(time.Time)
	return at
}
