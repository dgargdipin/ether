package segcache

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

type testMountPlatform struct{ unavailable, signInFailed bool }

func (p testMountPlatform) unavailableDrive(string) bool         { return p.unavailable }
func (p testMountPlatform) shareSignInFailed(string, error) bool { return p.signInFailed }

func TestMountPathError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform testMountPlatform
		err      error
		writing  bool
		want     error
	}{
		{name: "mapped or invisible drive", platform: testMountPlatform{unavailable: true}, want: errMappedDrive},
		{name: "UNC sign-in", platform: testMountPlatform{signInFailed: true}, err: os.ErrPermission, want: errShareSignIn},
		{name: "missing folder", err: fmt.Errorf("stat: %w", os.ErrNotExist), want: errMissingFolder},
		{name: "read failure", err: os.ErrPermission, want: errOpenFolder},
		{name: "write failure", err: os.ErrPermission, writing: true, want: errWriteFolder},
		{name: "available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mountPathError(tc.platform, "cache", tc.err, tc.writing); !errors.Is(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
