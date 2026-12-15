package subtitles

import (
	"container/heap"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// CachedSubtitle identifies a sidecar from its own metadata. Key is internal
// only; the app resolves it through the catalog. Legacy metadata without a key
// stays unknown, with no selection-index scan on the list request path.
type CachedSubtitle struct {
	ID        string    `json:"id"`
	Language  string    `json:"language"`
	Release   string    `json:"release"`
	FetchedAt time.Time `json:"fetchedAt"`
	Key       string    `json:"-"`
}

const cachedSubtitleLimit = 1000

// The heap's first row is the least recent one still in the result.
type cachedSubtitleHeap []CachedSubtitle

func (h cachedSubtitleHeap) Len() int           { return len(h) }
func (h cachedSubtitleHeap) Less(i, j int) bool { return newerCachedSubtitle(h[j], h[i]) }
func (h cachedSubtitleHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *cachedSubtitleHeap) Push(row any)      { *h = append(*h, row.(CachedSubtitle)) }
func (h *cachedSubtitleHeap) Pop() any {
	last := len(*h) - 1
	row := (*h)[last]
	(*h)[last] = CachedSubtitle{}
	*h = (*h)[:last]
	return row
}

func newerCachedSubtitle(a, b CachedSubtitle) bool {
	if a.FetchedAt.Equal(b.FetchedAt) {
		return a.ID < b.ID
	}
	return a.FetchedAt.After(b.FetchedAt)
}

func (s *Service) CachedSubtitles() ([]CachedSubtitle, error) {
	out := make(cachedSubtitleHeap, 0, cachedSubtitleLimit)
	dir, err := os.Open(s.dir)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()

	// Scan only the subtitle cache. Keep both directory batches and the
	// result bounded, independent of the number of library titles.
	for {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			row, ok := s.cachedSubtitleRow(entry.Name())
			if !ok {
				continue
			}
			if len(out) < cachedSubtitleLimit {
				heap.Push(&out, row)
			} else if newerCachedSubtitle(row, out[0]) {
				out[0] = row
				heap.Fix(&out, 0)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return newerCachedSubtitle(out[i], out[j]) })
	return out, nil
}

func (s *Service) cachedSubtitleRow(filename string) (CachedSubtitle, bool) {
	id := strings.TrimSuffix(filename, ".json")
	info, err := os.Stat(filepath.Join(s.dir, id+".srt"))
	if err != nil || !info.Mode().IsRegular() {
		return CachedSubtitle{}, false
	}
	file, err := os.Open(filepath.Join(s.dir, filename))
	if err != nil {
		return CachedSubtitle{}, false
	}
	defer file.Close()
	const metaLimit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(file, metaLimit+1))
	if err != nil || len(raw) > metaLimit {
		return CachedSubtitle{}, false
	}
	var meta struct {
		CachedSubtitle
		TitleKey string `json:"titleKey"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return CachedSubtitle{}, false
	}
	row := meta.CachedSubtitle
	row.Key = meta.TitleKey
	row.ID = id
	if row.FetchedAt.IsZero() {
		row.FetchedAt = info.ModTime().UTC()
	}
	return row, true
}
