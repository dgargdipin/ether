//go:build !windows

package app

import "time"

// Unix host zones are loaded from /etc/localtime by checkTimezone.
func newHostZoneChecker() func() (*time.Location, bool) {
	return func() (*time.Location, bool) { return nil, false }
}
