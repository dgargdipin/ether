package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ProbeLive accepts complete audio/video parameters without a finite duration.
// Requiring a duration on an endless feed always forces the expensive retry.
// This optional capability leaves ordinary file probing unchanged.
func (m *Manager) ProbeLive(ctx context.Context, inputURL string) (*core.MediaInfo, error) {
	// Live URLs (Xtream, tokenized M3U) carry account credentials.
	r := redactingRunner{Runner: m.runner, input: inputURL}
	info, err := probeMode(ctx, r, m.currentHardware().ffprobe, inputURL, true)
	return info, r.liveProbeError(err)
}

// redactingRunner removes the input URL and secret header values from a
// command's stderr before anything truncates it: a secret cut in half by
// a tail no longer matches a later replace.
type redactingRunner struct {
	Runner
	input   string
	secrets []string
}

func (r redactingRunner) Run(ctx context.Context, c Command) error {
	if c.Stderr == nil {
		return r.Runner.Run(ctx, c)
	}
	var buf bytes.Buffer
	orig := c.Stderr
	c.Stderr = &buf
	err := r.Runner.Run(ctx, c)
	_, _ = io.WriteString(orig, r.redact(buf.String()))
	return err
}

func (r redactingRunner) redact(s string) string {
	if r.input != "" {
		s = strings.ReplaceAll(s, r.input, "[source]")
	}
	for _, v := range r.secrets {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return s
}

func (r redactingRunner) liveProbeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	default:
		return fmt.Errorf("live probe: %s", r.redact(err.Error()))
	}
}
