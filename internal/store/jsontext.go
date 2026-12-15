package store

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

// Keep JSON in TEXT columns for logical backups and compatibility with
// existing rows. The prefix distinguishes compressed data from plain JSON.
const CompressedJSONPrefix = "gzip:"

var errJSONTextTooLarge = errors.New("stored JSON exceeds its size limit")

// PackJSONText returns an empty string if the document cannot fit. Small
// documents stay plain so most reads need no decompressor.
func PackJSONText(raw []byte, storedLimit, decodedLimit int) string {
	if len(raw) > decodedLimit {
		return ""
	}
	if len(raw) <= min(8<<10, storedLimit) {
		return string(raw)
	}
	var buf bytes.Buffer
	w, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	_, _ = w.Write(raw)
	_ = w.Close()
	size := len(CompressedJSONPrefix) + base64.StdEncoding.EncodedLen(buf.Len())
	if size <= storedLimit && size < len(raw) {
		return CompressedJSONPrefix + base64.StdEncoding.EncodeToString(buf.Bytes())
	}
	if len(raw) <= storedLimit {
		return string(raw)
	}
	return ""
}

// UnpackJSONText also accepts the plain JSON written by older versions.
func UnpackJSONText(text string, decodedLimit int) ([]byte, error) {
	payload, compressed := strings.CutPrefix(text, CompressedJSONPrefix)
	if !compressed {
		if len(text) > decodedLimit {
			return nil, errJSONTextTooLarge
		}
		return []byte(text), nil
	}
	reader, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload)))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	raw, err := io.ReadAll(io.LimitReader(reader, int64(decodedLimit)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > decodedLimit {
		return nil, errJSONTextTooLarge
	}
	return raw, nil
}
