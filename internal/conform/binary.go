package conform

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// ReferenceDefect records a known behavior of a reference, never an Ether requirement.
type ReferenceDefect struct {
	ID       string `json:"id"`
	Detail   string `json:"detail"`
	Observed string `json:"observed"`
}

// CompareBinary compares range semantics, not media bytes or cross-server hashes.
func CompareBinary(a, b Response) Report {
	var r Report
	add := func(path, kind string, ref, target any) {
		r.Differences = append(r.Differences, Difference{Path: path, Kind: kind, Reference: ref, Target: target, Blocking: true})
	}
	if a.Kind != "binary-range" || b.Kind != "binary-range" {
		add("$kind", KindType, a.Kind, b.Kind)
		return r
	}
	if a.RangeKind != b.RangeKind {
		add("$rangeKind", KindValue, a.RangeKind, b.RangeKind)
	}
	if a.Status != b.Status {
		add("$status", KindStatus, a.Status, b.Status)
	}
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Cache-Control"} {
		x, y := a.Headers.Get(name), b.Headers.Get(name)
		if (x == "") != (y == "") {
			add("$headers."+name, KindHeader, x != "", y != "")
		} else if name == "Content-Type" && x != y {
			add("$headers."+name, KindHeader, x, y)
		}
	}
	if a.ReferenceDefect != nil && knownDefect(a) {
		r.ReferenceDefects = append(r.ReferenceDefects, *a.ReferenceDefect)
	} else if err := checkRange(a); err != nil {
		add("$reference.range", KindHeader, "valid", err.Error())
	}
	if err := checkRange(b); err != nil {
		add("$target.range", KindHeader, "valid", err.Error())
	}
	return r
}
func knownDefect(r Response) bool {
	return r.ReferenceDefect != nil && r.ReferenceDefect.ID == "emby-suffix-range-ignored" && r.Truncated && IsEmbySuffixRangeDefect(r)
}

// IsEmbySuffixRangeDefect recognizes the exact response to Emby's suffix probe.
func IsEmbySuffixRangeDefect(r Response) bool {
	if r.RangeKind != "suffix" || r.Status != http.StatusPartialContent || r.BodyLength != 65537 || r.Headers.Get("Content-Length") != "65537" {
		return false
	}
	if r.RequestRange != "" && r.RequestRange != BinaryProbeRange("suffix", 0) {
		return false
	}
	first, last, total, err := ParseContentRange(r.Headers.Get("Content-Range"))
	return err == nil && first == 0 && last == 65536 && total > 65537
}

var contentRangePattern = regexp.MustCompile(`^(?i:bytes) ([0-9]+)-([0-9]+)/([0-9]+)$`)

// ParseContentRange parses a complete byte range with a known resource length.
func ParseContentRange(value string) (start, end, total int64, err error) {
	parts := contentRangePattern.FindStringSubmatch(value)
	if parts != nil {
		start, startErr := strconv.ParseInt(parts[1], 10, 64)
		end, endErr := strconv.ParseInt(parts[2], 10, 64)
		total, totalErr := strconv.ParseInt(parts[3], 10, 64)
		if startErr == nil && endErr == nil && totalErr == nil && start <= end && end < total {
			return start, end, total, nil
		}
	}
	return 0, 0, 0, fmt.Errorf("invalid Content-Range")
}

// BinaryProbeRange builds the Range header for a standard 64 KiB probe.
// The middle probe needs the resource length from preflight.
func BinaryProbeRange(kind string, total int64) string {
	switch kind {
	case "start":
		return "bytes=0-65535"
	case "middle":
		start := total / 2
		return fmt.Sprintf("bytes=%d-%d", start, min(start+65535, total-1))
	case "suffix":
		return "bytes=-65536"
	default:
		return ""
	}
}

// ValidateBinary checks a live response against strict byte-range semantics.
func ValidateBinary(r Response) error { return checkRange(r) }

func checkRange(r Response) error {
	if r.Status != http.StatusPartialContent {
		return fmt.Errorf("expected status 206, got %d", r.Status)
	}
	start, end, total, err := ParseContentRange(r.Headers.Get("Content-Range"))
	if err != nil {
		return err
	}
	if end-start+1 != r.BodyLength || r.BodyLength > 65536 {
		return fmt.Errorf("inconsistent Content-Range and body length")
	}
	if v := r.Headers.Get("Content-Length"); v != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || n != r.BodyLength {
			return fmt.Errorf("inconsistent Content-Length")
		}
	}
	requestRange := r.RequestRange
	switch r.RangeKind {
	case "start", "middle", "suffix":
		// Older fixtures only recorded the kind. Derive the same probe for them.
		if requestRange == "" {
			requestRange = BinaryProbeRange(r.RangeKind, total)
		}
	case "captured":
	default:
		return fmt.Errorf("unknown range kind")
	}
	return checkRequestedRange(requestRange, start, end, total)
}

func checkRequestedRange(value string, start, end, total int64) error {
	if !strings.HasPrefix(value, "bytes=") {
		return fmt.Errorf("missing captured Range")
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes="), "-")
	if len(parts) != 2 {
		return fmt.Errorf("invalid captured Range")
	}
	last := total - 1
	if parts[1] != "" {
		var err error
		last, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || last < 0 {
			return fmt.Errorf("invalid captured Range")
		}
	} else if parts[0] == "" {
		return fmt.Errorf("invalid captured Range")
	}
	if parts[0] == "" {
		expected := total - last
		if expected < 0 {
			expected = 0
		}
		if start != expected || end != total-1 {
			return fmt.Errorf("suffix response mismatch")
		}
		return nil
	}
	first, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return fmt.Errorf("invalid captured Range")
	}
	if last >= total {
		last = total - 1
	}
	if start != first || end != last {
		return fmt.Errorf("range response mismatch")
	}
	return nil
}
