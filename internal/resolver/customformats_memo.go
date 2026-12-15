package resolver

import (
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// maxFormatMemo bounds one scorer's memo; a full memo is cleared.
const maxFormatMemo = 20000

type formatMemoMatch struct {
	index             int
	revisionCandidate bool
}

// formatMemo caches immutable match slices per release. Safe for concurrent
// use; the zero value is ready.
type formatMemo struct {
	mu sync.RWMutex
	m  map[string][]formatMemoMatch
}

func (c *formatMemo) get(key string) ([]formatMemoMatch, bool) {
	c.mu.RLock()
	v, ok := c.m[key]
	c.mu.RUnlock()
	return v, ok
}

func (c *formatMemo) put(key string, matches []formatMemoMatch) {
	c.mu.Lock()
	if c.m == nil || len(c.m) >= maxFormatMemo {
		c.m = make(map[string][]formatMemoMatch, 1024)
	}
	c.m[key] = matches
	c.mu.Unlock()
}

// formatMemoKey names every input matchFormats reads: specMatch uses Name,
// Info.Group, Info.Edition, Info.Height, Info.Source, Info.NativeSource, Size
// and Info.Languages. Radarr's titleInput also reads Info.Title, the Original
// language rule reads original, and revision checks read Info.Proper/Repack.
// Text fields are length-prefixed.
func formatMemoKey(r core.Release, original string) string {
	var b strings.Builder
	str := func(v string) {
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
	}
	str(r.Name)
	str(r.Info.Title)
	str(r.Info.Group)
	str(r.Info.Edition)
	str(string(r.Info.Source))
	str(string(r.Info.NativeSource))
	str(original)
	b.WriteString(strconv.FormatBool(r.Info.Proper))
	b.WriteByte('/')
	b.WriteString(strconv.FormatBool(r.Info.Repack))
	b.WriteByte('/')
	b.WriteString(strconv.Itoa(r.Info.Height))
	b.WriteByte('/')
	b.WriteString(strconv.FormatInt(r.Size, 10))
	b.WriteByte('/')
	b.WriteString(strconv.Itoa(len(r.Info.Languages)))
	for _, l := range r.Info.Languages {
		b.WriteByte(',')
		str(l)
	}
	return b.String()
}
