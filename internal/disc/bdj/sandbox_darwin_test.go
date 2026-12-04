//go:build darwin

package bdj

import (
	"strings"
	"testing"
)

func TestDarwinSandboxRuntimePaths(t *testing.T) {
	const (
		bundle = "/opt/ether/bdj"
		disc   = "/Users/viewer/discs/movie"
		temp   = "/private/tmp/ether-bdj-session"
	)
	run, err := sandbox(bundle, "path", disc, temp)
	if err != nil {
		t.Fatal(err)
	}
	if run.dir != temp {
		t.Fatalf("working directory = %q, want %q", run.dir, temp)
	}
	profile := run.args[1]
	for _, rule := range []string{
		`(allow file-read-data file-read-metadata (literal "/"))`,
		`(allow file-read-metadata (literal "/opt/ether"))`,
		`(allow file-read-metadata (literal "/Users/viewer/discs"))`,
		`(allow file-read-metadata (literal "/private/tmp"))`,
		`(allow file-read* (subpath "` + disc + `"))`,
		`(allow file-write* (subpath "` + temp + `") (literal "/dev/null"))`,
	} {
		if !strings.Contains(profile, rule) {
			t.Errorf("profile lacks %s", rule)
		}
	}
	if strings.Contains(profile, "(allow network") {
		t.Fatal("profile permits network access")
	}
	if strings.Count(profile, "(allow file-write") != 1 {
		t.Fatal("profile permits writes beyond its confined temp rule")
	}
}
