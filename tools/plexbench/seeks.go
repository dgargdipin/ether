package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type seekOp struct {
	Raw      string
	Relative bool
	Delta    time.Duration
}

// parseSeekOps parses comma-separated seek actions like "+5m,+15m,-10m,1800s".
// Leading '+' or '-' indicates a relative skip-forward or rewind; otherwise it
// is an absolute timestamp (Go duration or bare integer seconds).
func parseSeekOps(spec string) ([]seekOp, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	parts := strings.Split(spec, ",")
	ops := make([]seekOp, 0, len(parts))
	for _, raw := range parts {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		rel := false
		sign := time.Duration(1)
		body := s
		if strings.HasPrefix(body, "+") {
			rel = true
			body = body[1:]
		} else if strings.HasPrefix(body, "-") {
			rel = true
			sign = -1
			body = body[1:]
		}
		d, err := parseDurationOrSeconds(body)
		if err != nil {
			return nil, fmt.Errorf("invalid seek %q: %w", s, err)
		}
		ops = append(ops, seekOp{
			Raw:      s,
			Relative: rel,
			Delta:    sign * d,
		})
	}
	return ops, nil
}

func parseDurationOrSeconds(s string) (time.Duration, error) {
	if secs, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Duration(secs * float64(time.Second)), nil
	}
	return time.ParseDuration(s)
}

// applySeek clamps the new playback position into [0, durMS - 5000] (when durMS > 5000).
func applySeek(curMS, durMS int64, op seekOp) int64 {
	var next int64
	if op.Relative {
		next = curMS + op.Delta.Milliseconds()
	} else {
		next = op.Delta.Milliseconds()
	}
	if next < 0 {
		next = 0
	}
	if durMS > 5000 && next > durMS-5000 {
		next = durMS - 5000
	}
	return next
}

// byteOffsetForTime maps a playback timestamp (ms) to a byte offset in a media file.
func byteOffsetForTime(posMS, durMS, fileSize int64) int64 {
	if fileSize <= 0 || durMS <= 0 || posMS <= 0 {
		return 0
	}
	ratio := float64(posMS) / float64(durMS)
	if ratio >= 0.99 {
		ratio = 0.99
	}
	off := int64(ratio * float64(fileSize))
	// Align to 4 KiB boundary for clean range reads.
	off = (off / 4096) * 4096
	if off >= fileSize {
		off = fileSize - 1
	}
	if off < 0 {
		off = 0
	}
	return off
}
