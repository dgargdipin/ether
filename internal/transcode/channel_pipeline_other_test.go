//go:build !unix

package transcode

import "time"

// childCPU is not measured here; the operator records it.
func childCPU() time.Duration { return 0 }
