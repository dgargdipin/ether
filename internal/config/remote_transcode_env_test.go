package config

import (
	"errors"
	"strings"
	"testing"
)

func TestAcceptRemoteTranscodesDefaultAndScope(t *testing.T) {
	t.Setenv(AcceptRemoteTranscodesEnv, "")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s.Get().Transcode.AcceptRemoteTranscodes {
		t.Fatal("default Transcode.AcceptRemoteTranscodes = true, want false")
	}
	if s.Locked("transcode.acceptRemoteTranscodes") {
		t.Fatal("transcode.acceptRemoteTranscodes reported locked without env override")
	}
	if got := ScopeOf("transcode.acceptRemoteTranscodes"); got != Local {
		t.Fatalf("ScopeOf(transcode.acceptRemoteTranscodes) = %v, want Local (%v)", got, Local)
	}
}

func TestAcceptRemoteTranscodesEnvParity(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"true", true},
		{"false", false},
		{"on", true},
		{"off", false},
		{"1", true},
		{"0", false},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(AcceptRemoteTranscodesEnv, tc.raw)
			s, err := Open(dir)
			if err != nil {
				t.Fatalf("Open(%q): %v", tc.raw, err)
			}
			if got := s.Get().Transcode.AcceptRemoteTranscodes; got != tc.want {
				t.Fatalf("AcceptRemoteTranscodes(%q) = %v, want %v", tc.raw, got, tc.want)
			}
			if got := s.EnvironmentLock("transcode.acceptRemoteTranscodes"); got != AcceptRemoteTranscodesEnv {
				t.Fatalf("EnvironmentLock = %q, want %q", got, AcceptRemoteTranscodesEnv)
			}
			if !s.Locked("transcode.acceptRemoteTranscodes") {
				t.Fatal("Locked(transcode.acceptRemoteTranscodes) = false, want true")
			}
			err = s.Update(func(c *Config) error {
				c.Transcode.AcceptRemoteTranscodes = !tc.want
				return nil
			})
			var lock *OperatorLockError
			if !errors.As(err, &lock) || lock.Path != "transcode.acceptRemoteTranscodes" {
				t.Fatalf("Update locked setting returned %v, want OperatorLockError for transcode.acceptRemoteTranscodes", err)
			}
		})
	}
}

func TestAcceptRemoteTranscodesEnvInvalid(t *testing.T) {
	for _, raw := range []string{"maybe", "yes", "2", "invalid"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(AcceptRemoteTranscodesEnv, raw)
			_, err := Open(t.TempDir())
			if err == nil {
				t.Fatalf("Open(%q) succeeded, want error", raw)
			}
			if !strings.Contains(err.Error(), AcceptRemoteTranscodesEnv) {
				t.Fatalf("Open(%q) error = %v, want mention of %s", raw, err, AcceptRemoteTranscodesEnv)
			}
		})
	}
}

func TestPrivatePortDefaultScopeAndEnvParity(t *testing.T) {
	t.Setenv(PrivatePortEnv, "")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Get().Server.PrivatePort; got != 0 {
		t.Fatalf("default Server.PrivatePort = %d, want 0", got)
	}
	if s.Locked("server.privatePort") {
		t.Fatal("server.privatePort reported locked without env override")
	}
	if got := ScopeOf("server.privatePort"); got != Local {
		t.Fatalf("ScopeOf(server.privatePort) = %v, want Local (%v)", got, Local)
	}

	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"0", 0},
		{"32455", 32455},
		{"65535", 65535},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv(PrivatePortEnv, tc.raw)
			st, err := Open(t.TempDir())
			if err != nil {
				t.Fatalf("Open(%q): %v", tc.raw, err)
			}
			if got := st.Get().Server.PrivatePort; got != tc.want {
				t.Fatalf("PrivatePort(%q) = %d, want %d", tc.raw, got, tc.want)
			}
			if got := st.EnvironmentLock("server.privatePort"); got != PrivatePortEnv {
				t.Fatalf("EnvironmentLock = %q, want %q", got, PrivatePortEnv)
			}
			if !st.Locked("server.privatePort") {
				t.Fatal("Locked(server.privatePort) = false, want true")
			}
			err = st.Update(func(c *Config) error {
				c.Server.PrivatePort = 32499
				return nil
			})
			var lock *OperatorLockError
			if !errors.As(err, &lock) || lock.Path != "server.privatePort" {
				t.Fatalf("Update locked server.privatePort returned %v, want OperatorLockError", err)
			}
		})
	}
}

func TestPrivatePortEnvInvalid(t *testing.T) {
	for _, raw := range []string{"-1", "65536", "70000", "abc"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(PrivatePortEnv, raw)
			_, err := Open(t.TempDir())
			if err == nil {
				t.Fatalf("Open(%q) succeeded, want error", raw)
			}
			if !strings.Contains(err.Error(), PrivatePortEnv) {
				t.Fatalf("Open(%q) error = %v, want mention of %s", raw, err, PrivatePortEnv)
			}
		})
	}
}
