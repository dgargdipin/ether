package core

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
)

type releaseEvidenceKey struct{}

// ReleaseEvidence carries provider facts for one play-time check. Its missing
// verdict is set by the checker only after it selects the failing sample.
type ReleaseEvidence struct {
	mu      sync.Mutex
	success map[string]struct{}
	misses  map[string][]string
	failed  []string
}

func WithReleaseEvidence(ctx context.Context) (context.Context, *ReleaseEvidence) {
	e := &ReleaseEvidence{success: map[string]struct{}{}, misses: map[string][]string{}}
	return context.WithValue(ctx, releaseEvidenceKey{}, e), e
}

func ReleaseEvidenceFrom(ctx context.Context) *ReleaseEvidence {
	e, _ := ctx.Value(releaseEvidenceKey{}).(*ReleaseEvidence)
	return e
}

func (e *ReleaseEvidence) NoteHost(host string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.success[strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")] = struct{}{}
}

func (e *ReleaseEvidence) NoteAbsent(id string, hosts []string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.misses) < 128 {
		e.misses[strings.Trim(id, "<>")] = hosts
	}
}

func (e *ReleaseEvidence) ConfirmMissing(id string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failed = e.misses[strings.Trim(id, "<>")]
}

// HasConfirmedAbsence reports whether all configured providers explicitly
// rejected this message ID during the check.
func (e *ReleaseEvidence) HasConfirmedAbsence(id string) bool {
	if e == nil || id == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.misses[strings.Trim(id, "<>")]) != 0
}

func (e *ReleaseEvidence) Hosts() (success, missing []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Sorted(maps.Keys(e.success)), slices.Clone(e.failed)
}

type articleAbsenceError struct {
	error
	hosts []string
}

func (e articleAbsenceError) Unwrap() error { return e.error }

// WithConfirmedArticleAbsence attaches the provider answers to a BODY
// failure so errors from a source open retain the proof for that article.
func WithConfirmedArticleAbsence(err error, hosts []string) error {
	return articleAbsenceError{error: err, hosts: hosts}
}

func ConfirmedArticleAbsence(err error) []string {
	var e articleAbsenceError
	if errors.As(err, &e) {
		return e.hosts
	}
	return nil
}
