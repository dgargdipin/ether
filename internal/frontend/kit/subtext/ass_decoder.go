package subtext

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ASSDecoder reads a script one line at a time, so streamed and complete
// reads use the same dialogue framing and text conversion.
type ASSDecoder struct {
	Styled bool

	PlayResX int
	PlayResY int

	scriptInfo bool
	events     bool
	fields     []string
	lastStart  time.Duration
	repeats    map[[sha256.Size]byte]int
}

// HasFormat reports whether the script has declared its dialogue fields.
func (d *ASSDecoder) HasFormat() bool {
	return len(d.fields) > 0
}

func (d *ASSDecoder) Line(line string) (Cue, bool) {
	line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
	if strings.HasPrefix(line, "[") {
		d.scriptInfo = strings.EqualFold(line, "[Script Info]")
		d.events = strings.EqualFold(line, "[Events]")
		if d.events {
			d.fields = nil
		}
		return Cue{}, false
	}
	name, value, ok := strings.Cut(line, ":")
	if !ok {
		return Cue{}, false
	}
	if d.scriptInfo {
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "playresx":
			if n, err := strconv.Atoi(value); err == nil && n > 0 {
				d.PlayResX = n
			}
		case "playresy":
			if n, err := strconv.Atoi(value); err == nil && n > 0 {
				d.PlayResY = n
			}
		}
		return Cue{}, false
	}
	if !d.events {
		return Cue{}, false
	}
	value = strings.TrimSpace(value)
	if strings.EqualFold(name, "Format") {
		fields := strings.Split(strings.ToLower(value), ",")
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
		}
		d.fields = nil
		if assEventFields(fields) {
			d.fields = fields
		}
		return Cue{}, false
	}
	if !strings.EqualFold(name, "Dialogue") || !d.HasFormat() {
		return Cue{}, false
	}
	parts := strings.SplitN(value, ",", len(d.fields))
	if len(parts) != len(d.fields) {
		return Cue{}, false
	}
	var cue Cue
	var style [7]string
	for i, field := range d.fields {
		switch field {
		case "start":
			cue.Start = ParseASSTimestamp(parts[i])
			parts[i] = ""
		case "end":
			cue.End = ParseASSTimestamp(parts[i])
			parts[i] = ""
		case "text":
			cue.Text = ASSDialogueText(parts[i], d.Styled)
			cue.Settings = PlacementSettings(parts[i], d.PlayResX, d.PlayResY)
			if d.Styled {
				style[6] = assExtraOverrides(parts[i])
			}
		case "style":
			style[0] = strings.TrimSpace(parts[i])
		case "layer", "marked":
			style[1] = strings.TrimSpace(parts[i])
		case "marginl":
			style[2] = strings.TrimSpace(parts[i])
		case "marginr":
			style[3] = strings.TrimSpace(parts[i])
		case "marginv":
			style[4] = strings.TrimSpace(parts[i])
		case "effect":
			style[5] = strings.TrimSpace(parts[i])
		}
	}
	if cue.Start < 0 || cue.End <= cue.Start || strings.TrimSpace(cue.Text) == "" {
		return Cue{}, false
	}
	if d.Styled {
		cue.ASSStyle = strings.Join(style[:], ",")
		// FFmpeg's ASS script muxer drops packet ReadOrder. Use the raw
		// event fields and the occurrence among identical simultaneous
		// records. The cue's title-clock interval is also part of its key.
		hash := sha256.Sum256([]byte(strings.Join(parts, ",")))
		if cue.Start != d.lastStart {
			clear(d.repeats)
			d.lastStart = cue.Start
		}
		if d.repeats == nil {
			d.repeats = make(map[[sha256.Size]byte]int)
		}
		cue.SourceID = hex.EncodeToString(hash[:]) + ":" + strconv.Itoa(d.repeats[hash])
		d.repeats[hash]++
	}
	return cue, true
}

var assKaraokeOrDrawingMode = regexp.MustCompile(`^(?:[kK][fto]?|p)\d+\s*$`)

// Keep author overrides that are lost in WebVTT, including where in the
// line they apply. Karaoke timing can vary between otherwise matching cues.
func assExtraOverrides(body string) string {
	hasExtra := false
	body = tagRe.ReplaceAllStringFunc(StripASSDrawings(body), func(block string) string {
		tags := strings.Split(block[2:len(block)-1], "\\")
		tags = slices.DeleteFunc(tags, func(tag string) bool {
			tag = strings.TrimSpace(tag)
			return tag == "" || assStyleTag.MatchString(tag) || assKaraokeOrDrawingMode.MatchString(tag)
		})
		if len(tags) == 0 {
			return ""
		}
		hasExtra = true
		return "{\\" + strings.Join(tags, "\\") + "}"
	})
	if !hasExtra {
		return ""
	}
	return assLineBreaks.Replace(body)
}
