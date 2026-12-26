package mediux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// TitleIndex is a job-local snapshot of the index. Chunks are read on demand,
// once per pass, and only their IDs with sets are retained.
type TitleIndex struct {
	client *Client
	size   int64
	paths  map[int64]string
	chunks map[int64]map[int64]bool
}

func (c *Client) TitleIndex(ctx context.Context, kind Kind) (*TitleIndex, error) {

	group, err := titleGroup(kind)
	if err != nil || kind == Collection {
		return nil, ErrInput
	}
	path := strings.TrimSuffix(group, "/")
	body, err := c.fetch(ctx, path, maxResponse)
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Data []struct {
			Chunk int64  `json:"chunk"`
			Path  string `json:"path"`
		} `json:"data"`
		Meta struct {
			Scheme string `json:"scheme"`
			Size   int64  `json:"chunkSize"`
		} `json:"meta"`
	}
	if json.Unmarshal(body, &manifest) != nil || manifest.Data == nil ||
		manifest.Meta.Scheme != "idRange" || manifest.Meta.Size <= 0 {
		return nil, ErrUnavailable
	}
	index := &TitleIndex{client: c, size: manifest.Meta.Size,
		paths: make(map[int64]string, len(manifest.Data)), chunks: make(map[int64]map[int64]bool)}
	for _, entry := range manifest.Data {
		if entry.Chunk < 0 || entry.Path != fmt.Sprintf("%s/chunks/%d", path, entry.Chunk) {
			return nil, ErrUnavailable
		}
		index.paths[entry.Chunk] = entry.Path
	}
	return index, nil
}

// HasSet checks a TMDB ID without issuing a request for the title itself.
func (i *TitleIndex) HasSet(ctx context.Context, id int64) (bool, error) {
	if id <= 0 {
		return false, nil
	}
	number := id / i.size
	path := i.paths[number]
	if path == "" {
		return false, nil
	}
	chunk, loaded := i.chunks[number]
	if !loaded {
		body, err := i.client.fetch(ctx, path, maxResponse)
		if errors.Is(err, ErrNotFound) {
			i.chunks[number] = nil
			return false, nil
		}
		if err != nil {
			return false, err
		}
		type entry struct {
			ID      int64 `json:"id"`
			HasSets bool  `json:"hasSets"`
		}
		items, err := decodeEnvelope[[]entry](body)
		if err != nil {
			return false, err
		}
		chunk = make(map[int64]bool, len(items))
		for _, item := range items {
			if item.ID <= 0 || item.ID/i.size != number {
				return false, ErrUnavailable
			}
			if item.HasSets {
				chunk[item.ID] = true
			}
		}
		i.chunks[number] = chunk
	}
	return chunk[id], nil
}

// LanguageCodes is the current set artwork language roster from provider config.
func (c *Client) LanguageCodes(ctx context.Context) ([]string, error) {
	body, err := c.fetch(ctx, "/config", maxResponse)
	if err != nil {
		return nil, err
	}
	data, err := decodeEnvelope[struct {
		Languages []struct {
			Code string `json:"code"`
		} `json:"languages"`
	}](body)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(data.Languages))
	for _, language := range data.Languages {
		out = append(out, language.Code)
	}
	return out, nil
}
