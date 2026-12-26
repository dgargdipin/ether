//go:build !darwin && !linux

package app

import "errors"

// cloneFileNative has no copy-on-write clone on this system.
func cloneFileNative(string, string) error { return errors.ErrUnsupported }
