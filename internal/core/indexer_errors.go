package core

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// IndexersPausedError means no indexer answered during source resolution.
// Names contains only the owner-configured display labels. Keep them off
// Error so wrapped errors and operational logs never expose them.
type IndexersPausedError struct {
	Names []string
}

func (*IndexersPausedError) Error() string { return "indexer_paused" }
func (*IndexersPausedError) Unwrap() error { return ErrSourceUnavailable }

// IndexerBudgetError carries configured display names separately from the cause.
type IndexerBudgetError struct {
	Names   []string
	Waiting bool
	Cause   error
}

func (*IndexerBudgetError) Error() string   { return ErrBudgetExhausted.Error() }
func (e *IndexerBudgetError) Unwrap() error { return e.Cause }

// IndexerBudgetNames collects display labels across searches and grabs.
func IndexerBudgetNames(err error) []string {
	daily, waiting := indexerBudgetNames(err)
	names := append(daily, waiting...)
	slices.Sort(names)
	return slices.Compact(names)
}

func indexerBudgetNames(err error) (daily, waiting []string) {
	var visit func(error)
	visit = func(err error) {
		switch e := err.(type) {
		case *IndexerBudgetError:
			for _, name := range e.Names {
				if name = IndexerDisplayLabel(name); name != "" {
					if e.Waiting {
						waiting = append(waiting, name)
					} else {
						daily = append(daily, name)
					}
				}
			}
			visit(e.Cause)
		case interface{ Unwrap() []error }:
			for _, cause := range e.Unwrap() {
				visit(cause)
			}
		case interface{ Unwrap() error }:
			visit(e.Unwrap())
		}
	}
	visit(err)
	slices.Sort(daily)
	slices.Sort(waiting)
	return slices.Compact(daily), slices.Compact(waiting)
}

// PublicIndexerBudget keeps owner labels and retry classification without raw provider errors.
func PublicIndexerBudget(err error) error {
	daily, waiting := indexerBudgetNames(err)
	var cause error = ErrBudgetExhausted
	if len(waiting) > 0 {
		cause = &IndexerBudgetError{Names: waiting, Waiting: true, Cause: cause}
	}
	if len(daily) > 0 {
		cause = &IndexerBudgetError{Names: daily, Cause: cause}
	}
	return cause
}

func IndexerDisplayLabel(name string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
}

// IndexerBudgetDetail gives the owner the specific budget reason.
func IndexerBudgetDetail(err error) string {
	daily, waiting := indexerBudgetNames(err)
	reasons := make([]string, 0, len(daily)+len(waiting))
	for _, name := range daily {
		if !slices.Contains(waiting, name) {
			reasons = append(reasons, fmt.Sprintf("%s daily limit reached", name))
		}
	}
	for _, name := range waiting {
		reasons = append(reasons, fmt.Sprintf("%s asked Ether to wait before trying again", name))
	}
	return strings.Join(reasons, ", ")
}
