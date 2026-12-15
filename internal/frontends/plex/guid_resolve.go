package plex

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// maxGUIDResolves bounds the number of plex.tv identities accepted into the
// background queue at once.
const maxGUIDResolves = 64

type guidResolution struct {
	started bool // Protected by guidResolveMu.
	done    chan struct{}
	key     frontend.RatingKey
	err     error
}

func (s *Server) resolveGUID(ctx context.Context, guid string) (frontend.RatingKey, error) {
	guidSrc := s.libraryGUIDs()
	if guidSrc == nil {
		return 0, frontend.ErrNotAvailable
	}
	s.guidResolveMu.Lock()
	if s.guidResolving == nil {
		s.guidResolving = map[string]*guidResolution{}
	}
	result := s.guidResolving[guid]
	if result == nil {
		if len(s.guidResolving) >= maxGUIDResolves {
			s.guidResolveMu.Unlock()
			return guidSrc.Lookup(ctx, guid)
		}
		result = &guidResolution{done: make(chan struct{})}
		s.guidResolving[guid] = result
	}
	if !result.started {
		// Claim a queued lookup before the batch reaches it, or start a
		// lookup of our own. Only a lookup already underway can make us wait.
		result.started = true
		s.guidResolveMu.Unlock()
		go s.lookupGUID(guidSrc, guid, result)
	} else {
		s.guidResolveMu.Unlock()
	}
	select {
	case <-result.done:
		return result.key, result.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (s *Server) lookupGUID(guidSrc frontend.LibraryGUIDs, guid string, result *guidResolution) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	key, err := guidSrc.Lookup(ctx, guid)
	cancel()
	if err != nil {
		s.log.Debug("plex identity unresolved", "guid", guid, "err", err)
	}
	s.guidResolveMu.Lock()
	defer s.guidResolveMu.Unlock()
	result.key, result.err = key, err
	delete(s.guidResolving, guid)
	close(result.done)
}

// resolveGUIDsLater verifies and stores missing mappings away from metadata
// requests. Batch reads can use the mappings the next time they ask.
func (s *Server) resolveGUIDsLater(guids []string) {
	guidSrc := s.libraryGUIDs()
	if guidSrc == nil || len(guids) == 0 {
		return
	}
	type job struct {
		guid   string
		result *guidResolution
	}
	s.guidResolveMu.Lock()
	if s.guidResolving == nil {
		s.guidResolving = map[string]*guidResolution{}
	}
	var queued []job
	for _, guid := range guids {
		if len(s.guidResolving) >= maxGUIDResolves {
			break
		}
		if s.guidResolving[guid] == nil {
			result := &guidResolution{done: make(chan struct{})}
			s.guidResolving[guid] = result
			queued = append(queued, job{guid, result})
		}
	}
	s.guidResolveMu.Unlock()
	if len(queued) == 0 {
		return
	}
	go func() {
		for _, j := range queued {
			s.guidResolveMu.Lock()
			if j.result.started {
				s.guidResolveMu.Unlock()
				continue
			}
			j.result.started = true
			s.guidResolveMu.Unlock()
			s.lookupGUID(guidSrc, j.guid, j.result)
		}
	}()
}
