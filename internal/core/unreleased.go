package core

import "time"

// UnreleasedError carries authorized title metadata across playback adapters.
type UnreleasedError struct {
	Title string
	Date  time.Time
	// ExpectedDigital is a forecast after a source search found nothing.
	ExpectedDigital bool
}

func (e *UnreleasedError) Error() string { return ErrUnreleased.Error() }
func (e *UnreleasedError) Unwrap() error { return ErrUnreleased }
