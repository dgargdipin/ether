package core

import "time"

// SourceCooldownError carries a safe internal deadline and the account label.
type SourceCooldownError struct {
	Account string
	Until   time.Time
	Cause   error
}

func (e *SourceCooldownError) RetryAt() time.Time { return e.Until }
func (e *SourceCooldownError) Unwrap() error      { return e.Cause }
func (e *SourceCooldownError) Error() string {
	return e.Account + " asked Ether to slow down until " + e.Until.Local().Format("15:04")
}

// SourceRetryAt returns the earliest cooldown deadline in an error chain.
func SourceRetryAt(err error) time.Time {
	switch e := err.(type) {
	case interface{ RetryAt() time.Time }:
		return e.RetryAt()
	case interface{ Unwrap() error }:
		return SourceRetryAt(e.Unwrap())
	case interface{ Unwrap() []error }:
		var first time.Time
		for _, cause := range e.Unwrap() {
			if at := SourceRetryAt(cause); !at.IsZero() && (first.IsZero() || at.Before(first)) {
				first = at
			}
		}
		return first
	default:
		return time.Time{}
	}
}

// PlaybackCooldownError means source selection exhausted the usable choices
// and at least one will become eligible when its account cooldown expires.
type PlaybackCooldownError struct {
	*SourceCooldownError
}

// EarliestSourceCooldown retains only one deadline and a safe account label.
// It does not keep the failed release, transport or response attached.
type EarliestSourceCooldown struct {
	first *SourceCooldownError
}

func (c *EarliestSourceCooldown) Add(err error) {
	switch e := err.(type) {
	case *PlaybackCooldownError:
		c.Add(e.SourceCooldownError)
	case *SourceCooldownError:
		c.add(e.Account, e.Until)
	case *DebridThrottleError:
		c.add(e.Provider, e.Until)
	case interface{ Unwrap() error }:
		c.Add(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, err := range e.Unwrap() {
			c.Add(err)
		}
	}
}

func (c *EarliestSourceCooldown) add(account string, until time.Time) {
	if !until.IsZero() && (c.first == nil || until.Before(c.first.Until)) {
		c.first = &SourceCooldownError{Account: account, Until: until, Cause: ErrSourceUnavailable}
	}
}

func (c *EarliestSourceCooldown) Failure() *PlaybackCooldownError {
	if c.first == nil {
		return nil
	}
	return &PlaybackCooldownError{c.first}
}
