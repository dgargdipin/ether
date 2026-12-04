package bdj

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func withBwrapTest(t *testing.T, find func() (string, error), probe func(string) error) {
	t.Helper()
	oldFind, oldProbe := findBwrap, probeBwrap
	findBwrap, probeBwrap = find, probe
	t.Cleanup(func() { findBwrap, probeBwrap = oldFind, oldProbe })
}

func TestLinuxSandboxUsesBubblewrapAfterSuccessfulProbe(t *testing.T) {
	withBwrapTest(t, func() (string, error) { return "/usr/bin/bwrap", nil }, func(path string) error {
		if path != "/usr/bin/bwrap" {
			t.Fatalf("probed %q", path)
		}
		return nil
	})
	run, err := linuxSandbox("/opt/ether/bdj", "path", "/media/movie/BDMV", "/tmp/session")
	if err != nil {
		t.Fatal(err)
	}
	if run.path != "/usr/bin/bwrap" || len(run.env) != 0 {
		t.Fatalf("bubblewrap launcher = %#v", run)
	}
	joined := strings.Join(run.args, " ")
	for _, want := range []string{"--unshare-all", "--ro-bind /opt/ether/bdj /runtime", "--dir /disc", "--ro-bind /media/movie/BDMV /disc/BDMV", "/runtime/ether-bdj-sidecar path /disc"} {
		if !strings.Contains(joined, want) {
			t.Errorf("launcher missing %q: %s", want, joined)
		}
	}
}

func TestLinuxSandboxFallsBackToLandlock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		find  func() (string, error)
		probe func(string) error
	}{
		{"missing", func() (string, error) { return "", errors.New("missing") }, func(string) error { t.Fatal("unexpected probe"); return nil }},
		{"blocked", func() (string, error) { return "/usr/bin/bwrap", nil }, func(string) error { return errors.New("operation not permitted") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withBwrapTest(t, tc.find, tc.probe)
			run, err := linuxSandbox("/opt/ether/bdj", "vfs", "", "/tmp/session")
			if err != nil {
				t.Fatal(err)
			}
			if run.path != filepath.Join("/opt/ether/bdj", "ether-bdj-sidecar") || !slices.Equal(run.args, []string{"vfs", ""}) {
				t.Fatalf("Landlock launcher = %#v", run)
			}
			env := strings.Join(run.env, "\n")
			for _, want := range []string{"ETHER_BDJ_LANDLOCK=1", "ETHER_BDJ_SANDBOX_BUNDLE=/opt/ether/bdj", "TMPDIR=/tmp/session", "JAVA_HOME=/opt/ether/bdj/jre"} {
				if !strings.Contains(env, want) {
					t.Errorf("environment missing %q: %s", want, env)
				}
			}
		})
	}
}
