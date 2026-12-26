package collections

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
)

// Cluster cache coherence. Hints published after local writes:
//
//	index            the browsable-title index changed: re-check it now
//	collection:<id[,id...]>  collection definitions or members changed
//
// Member caches also validate themselves against the stored build hash, so
// a missed event costs at most a stale read until the next check.

// SetBus connects the cluster bus (nil disconnects). A standalone server
// never calls it.
func (s *Service) SetBus(bus clusterbus.Bus) {
	iv := clusterbus.NewInvalidator(bus, "collections", s.log, s.applyRemote)
	s.invalMu.Lock()
	old := s.inval
	s.inval = iv
	s.invalMu.Unlock()
	old.Close()
}

func (s *Service) notify(hint string) {
	s.invalMu.Lock()
	iv := s.inval
	s.invalMu.Unlock()
	iv.Notify(hint)
}

// changed drops a collection's cached members here and on other nodes.
func (s *Service) changed(id int64) {
	s.invalidate(id)
	s.notify("collection:" + strconv.FormatInt(id, 10))
}

// changedCollections drops the affected caches and sends one cluster notification.
func (s *Service) changedCollections(ids map[int64]struct{}) {
	s.invalidateMany(ids)
	var hint strings.Builder
	hint.WriteString("collection:")
	sep := ""
	for id := range ids {
		hint.WriteString(sep)
		hint.WriteString(strconv.FormatInt(id, 10))
		sep = ","
	}
	s.notify(hint.String())
}

// TitleMatchesChanged invalidates the affected collection memberships.
func (s *Service) TitleMatchesChanged(ids []int64) {
	for _, id := range ids {
		s.changed(id)
	}
}

func (s *Service) applyRemote(_ context.Context, hints []string, all bool) {
	if all {
		s.mu.Lock()
		s.members = map[int64]*memberSet{}
		s.personal = map[string]personalEntry{}
		s.failed = map[buildKey]time.Time{}
		s.scan.resetLocked()
		s.mu.Unlock()
		return
	}
	ids := make(map[int64]struct{})
	for _, h := range hints {
		kind, arg, _ := strings.Cut(h, ":")
		if kind != "collection" {
			continue
		}
		for value := range strings.SplitSeq(arg, ",") {
			if id, err := strconv.ParseInt(value, 10, 64); err == nil {
				ids[id] = struct{}{}
			}
		}
	}
	if len(ids) > 0 {
		s.invalidateMany(ids)
	}
}
