// Package plexprovider validates responses shared by Plex's metadata readers.
package plexprovider

import (
	"encoding/json"
	"errors"
	"io"
)

var ErrInvalidPage = errors.New("Plex metadata response invalid")

// ReadPage decodes a metadata response. An empty list or an explicit zero
// count can signal absence. A missing container or list without that signal
// leaves the result unknown.
func ReadPage[T any](r io.Reader) ([]T, int, error) {
	var envelope struct {
		Container *struct {
			Size      *int `json:"size"`
			TotalSize *int `json:"totalSize"`
			Metadata  []T  `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 4<<20)).Decode(&envelope); err != nil || envelope.Container == nil {
		return nil, 0, ErrInvalidPage
	}
	page := envelope.Container
	n := len(page.Metadata)
	total := 0
	if page.TotalSize != nil {
		total = *page.TotalSize
		if total < n {
			return nil, 0, ErrInvalidPage
		}
	}
	if page.Size != nil && *page.Size != n {
		return nil, 0, ErrInvalidPage
	}
	if page.Metadata == nil && page.Size == nil && page.TotalSize == nil {
		return nil, 0, ErrInvalidPage
	}
	if n == 0 && total > 0 {
		return nil, 0, ErrInvalidPage
	}
	return page.Metadata, total, nil
}

type TitleSelection int

const (
	TitleInconsistent TitleSelection = iota
	TitleAbsent
	TitleExact
	TitleFallback
)

// SelectTitle prefers a matching GUID regardless of row order. A row
// without a GUID can supply the result only when it is the only row.
func SelectTitle[T interface{ ProviderIdentity() (string, string) }](items []T, total int, guid, kind string) (T, TitleSelection) {
	var zero T
	if len(items) == 0 {
		return zero, TitleAbsent
	}
	for _, item := range items {
		id, itemKind := item.ProviderIdentity()
		if itemKind != "" && itemKind != kind {
			continue
		}
		if id == guid {
			return item, TitleExact
		}
		if id == "" && len(items) == 1 && total <= 1 {
			return item, TitleFallback
		}
	}
	return zero, TitleInconsistent
}
