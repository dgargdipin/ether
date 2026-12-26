//go:build !windows && !darwin && !linux

package transcode

import "errors"

func hardwareHostIdentity() ([]string, error) {
	return nil, errors.New("graphics inventory is unavailable on this platform")
}
