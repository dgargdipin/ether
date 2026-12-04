package nzb

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ReleaseHealthIDs reads the original segment elements before Parse folds
// alternate posts or drops unusable slots. It also returns the newest NZB
// file timestamp, so recent posts are never mistaken for takedowns.
func ReleaseHealthIDs(data []byte) ([]string, time.Time, bool) {
	if len(data) > 64<<20 {
		return nil, time.Time{}, false
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	dec.CharsetReader = charsetReader
	var doc struct {
		XMLName xml.Name `xml:"nzb"`
		Files   []struct {
			Date string   `xml:"date,attr"`
			IDs  []string `xml:"segments>segment"`
		} `xml:"file"`
	}
	if err := dec.Decode(&doc); err != nil {
		return nil, time.Time{}, false
	}
	for {
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, time.Time{}, false
		}
		switch value := token.(type) {
		case xml.Comment, xml.ProcInst:
		case xml.CharData:
			if len(bytes.TrimSpace(value)) != 0 {
				return nil, time.Time{}, false
			}
		default:
			return nil, time.Time{}, false
		}
	}
	var ids []string
	var newest time.Time
	for _, file := range doc.Files {
		if seconds, err := strconv.ParseInt(strings.TrimSpace(file.Date), 10, 64); err == nil && seconds > 0 {
			date := time.Unix(seconds, 0)
			if date.After(newest) {
				newest = date
			}
		}
		for _, id := range file.IDs {
			id = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(id), "<"), ">")
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), newest, len(ids) > 0
}
