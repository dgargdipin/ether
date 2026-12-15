//go:build !darwin && !linux && !windows

package transcode

import "os"

func outputFileIdentity(_ *os.File, _ os.FileInfo) ([4]uint64, bool) {
	return [4]uint64{}, false
}
