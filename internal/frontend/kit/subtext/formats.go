package subtext

import (
	"errors"
	"slices"
	"strings"
)

type inputFormat struct {
	extensions []string
	recognizes func(string) bool
	decode     func(string) ([]Cue, error)
}

var inputFormats = []inputFormat{
	{[]string{"ass", "ssa"}, recognizesASS, ParseASS},
	{[]string{"vtt"}, hasVTTHeader, parseVTT},
	{[]string{"smi"}, recognizesSAMI, parseSAMI},
	{[]string{"psb"}, recognizesPowerDivX, parsePowerDivX},
	{[]string{"srt"}, nil, parseSRT},
	// TXT is a generic container for any of the supported text formats.
	{[]string{"txt"}, nil, nil},
}

var errNoCues = errors.New("no subtitle cues found")

// AcceptsUploadFormat checks the case-sensitive extension used on the wire.
func AcceptsUploadFormat(extension string) bool {
	return formatForExtension(extension) != nil
}

func formatForExtension(extension string) *inputFormat {
	for i := range inputFormats {
		if slices.Contains(inputFormats[i].extensions, extension) {
			return &inputFormats[i]
		}
	}
	return nil
}

func normalizeText(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "\ufeff"))
}

// Decode reads UTF-8 subtitles. A specific extension selects the decoder.
// With no extension or with TXT, recognize containers before trying SubRip.
func Decode(text, extension string) ([]Cue, error) {
	text = normalizeText(text)
	declared := formatForExtension(extension)
	if extension != "" && declared == nil {
		return nil, errors.New("unsupported subtitle format")
	}
	for i := range inputFormats {
		f := &inputFormats[i]
		if f.recognizes == nil || !f.recognizes(text) {
			continue
		}
		if declared != nil && declared.decode != nil && declared != f {
			return nil, errors.New("subtitle does not match its file format")
		}
		return f.decode(text)
	}
	if declared != nil && declared.decode != nil {
		return declared.decode(text)
	}
	return parseSRT(text)
}
