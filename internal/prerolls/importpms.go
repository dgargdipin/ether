package prerolls

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ImportPMS creates pre-rolls from a Plex Media Server
// CinemaTrailersPrerollID value. PMS plays semicolon-separated paths in
// order and picks one of comma-separated paths at random. Ether plays one
// pre-roll per play, so each semicolon group gets a lower priority than
// the one before it (the first group wins) and the paths inside a group
// share a priority (ties are chosen at random). Every path is validated
// before anything is created.
func (s *Service) ImportPMS(ctx context.Context, value string) ([]Preroll, error) {
	type item struct {
		path  string
		group int
	}
	var items []item
	seen := map[string]bool{}
	groupCount := 0
	for _, group := range strings.Split(value, ";") {
		start := len(items)
		for _, raw := range strings.Split(group, ",") {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			path, err := checkSourcePath(raw, s.maxFile)
			if err != nil {
				return nil, invalid("paths", "%s: %s", raw, err.(*ValidationError).Message)
			}
			if seen[path] {
				continue
			}
			seen[path] = true
			items = append(items, item{path: path, group: groupCount})
		}
		if len(items) > start {
			groupCount++
		}
	}
	if len(items) == 0 {
		return nil, invalid("paths", "paste the CinemaTrailersPrerollID value from Plex")
	}
	if len(items) > 100 {
		return nil, invalid("paths", "import at most 100 videos at once")
	}
	if s.conv == nil {
		return nil, ErrConverterUnavailable
	}
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	if s.usedBytes() >= s.maxTotal {
		return nil, ErrStorageFull
	}
	drafts := make([]prerollDraft, 0, len(items))
	for _, it := range items {
		name := strings.TrimSuffix(filepath.Base(it.path), filepath.Ext(it.path))
		drafts = append(drafts, prerollDraft{
			input: Input{Name: clip(name, maxNameLen), Priority: (groupCount - it.group) * 10, Order: core.PrerollBeforeTrailers},
			path:  it.path,
		})
	}
	created, err := s.createBatch(ctx, drafts)
	if err != nil {
		return nil, err
	}
	s.signal()
	return created, nil
}
