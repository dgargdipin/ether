//go:build linux

package encguard

import (
	"syscall"
	"testing"
)

func TestEncoderDiesWithGuardian(t *testing.T) {
	attr := encoderAttr()
	if attr == nil || !attr.Setpgid || attr.Pdeathsig != syscall.SIGKILL {
		t.Fatal("ffmpeg must die with the guardian")
	}
}
