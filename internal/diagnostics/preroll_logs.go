package diagnostics

import (
	"context"
	"log/slog"
)

// WrapServerLogs taps the same redacted records used by the console log.
func (r *Recorder) WrapServerLogs(next slog.Handler) slog.Handler {
	return serverLogHandler{Handler: next, recorder: r}
}

type serverLogHandler struct {
	slog.Handler
	recorder *Recorder
}

func (h serverLogHandler) Handle(ctx context.Context, rec slog.Record) error {
	if serverLogSignal(rec.Message) {
		attrs := make(map[string]string, 4)
		rec.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "duration", "wait", "phase", "outcome":
				attrs[a.Key] = a.Value.String()
			}
			return true
		})
		h.recorder.ObserveServerLog(LogRecord{Time: rec.Time, Message: rec.Message, Attrs: attrs})
	}
	return h.Handler.Handle(ctx, rec)
}

func (h serverLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h serverLogHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}
