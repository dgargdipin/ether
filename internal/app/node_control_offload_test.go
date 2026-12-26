package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nodecontrol"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type fakeHWRunner struct {
	allowHW bool
}

func (f fakeHWRunner) Start(transcode.Command) (transcode.Process, error) {
	return nil, errors.New("not implemented")
}

func (f fakeHWRunner) Run(_ context.Context, cmd transcode.Command) error {
	switch {
	case slices.Contains(cmd.Args, "-version"):
		if cmd.Stdout != nil {
			_, _ = io.WriteString(cmd.Stdout, "ffmpeg version 7.1\n")
		}
		return nil
	case slices.Contains(cmd.Args, "-encoders"):
		if cmd.Stdout != nil {
			_, _ = io.WriteString(cmd.Stdout, "Encoders:\n ------\n V....D libx264 H.264\n V....D h264_videotoolbox VT H.264\n V....D hevc_videotoolbox VT HEVC\n V....D h264_nvenc NVENC H.264\n V....D hevc_nvenc NVENC HEVC\n A....D aac AAC\n")
		}
		return nil
	case slices.Contains(cmd.Args, "-hwaccels"):
		if cmd.Stdout != nil {
			_, _ = io.WriteString(cmd.Stdout, "Hardware acceleration methods:\nvideotoolbox\ncuda\n\n")
		}
		return nil
	case slices.Contains(cmd.Args, "-filters"):
		if cmd.Stdout != nil {
			_, _ = io.WriteString(cmd.Stdout, "Filters:\n .. scale V->V Scale\n .. zscale V->V Zscale\n")
		}
		return nil
	default:
		if !f.allowHW && (slices.Contains(cmd.Args, "h264_videotoolbox") || slices.Contains(cmd.Args, "hevc_videotoolbox") || slices.Contains(cmd.Args, "h264_nvenc") || slices.Contains(cmd.Args, "hevc_nvenc")) {
			return errors.New("hardware encoder unavailable")
		}
		return nil
	}
}

func newTestTranscodeManagerForNodeControl(t *testing.T, allowHW bool) *transcode.Manager {
	t.Helper()
	dir := t.TempDir()
	ff := filepath.Join(dir, "ffmpeg")
	fp := filepath.Join(dir, "ffprobe")
	for _, p := range []string{ff, fp} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Transcode{
		FFmpegPath:  ff,
		FFprobePath: fp,
		HWAccel:     "auto",
		TempDir:     filepath.Join(dir, "tmp"),
	}
	if !allowHW {
		cfg.HWAccel = transcode.AccelNone
	}
	tc, err := transcode.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithRunner(fakeHWRunner{allowHW: allowHW}))
	if err != nil {
		t.Fatalf("transcode.New: %v", err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	return tc
}

func findNodeCap(t *testing.T, caps []nodecontrol.Capability, key string) nodecontrol.Capability {
	t.Helper()
	for _, c := range caps {
		if c.Key == key {
			return c
		}
	}
	t.Fatalf("capability %q not found in %+v", key, caps)
	return nodecontrol.Capability{}
}

func TestNodeControlAcceptRemoteTranscodesWithWorkingHW(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tc := newTestTranscodeManagerForNodeControl(t, true)
	if !tc.WorkingHardwareEncoder() {
		t.Fatal("expected working hardware encoder in test manager")
	}

	a := &App{cfg: cfg, transcoder: tc, egress: &egressIP{}}
	tgt := nodeControlTarget{a}

	obs, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "acceptRemoteTranscodes")
	if !cap.Supported || cap.Reason != "live_transcode_pool" {
		t.Fatalf("initial cap = %+v, want supported live_transcode_pool", cap)
	}
	if obs.AcceptRemoteTranscodes || !obs.HardwareEncoderWorking {
		t.Fatalf("initial obs = %+v, want accepting=false workingHW=true", obs)
	}

	// Toggle ON.
	on := true
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{AcceptRemoteTranscodes: &on}); code != "" {
		t.Fatalf("Apply(true) error code = %q, want empty", code)
	}
	if !cfg.Get().Transcode.AcceptRemoteTranscodes {
		t.Fatal("config Transcode.AcceptRemoteTranscodes = false after Apply(true)")
	}
	obs, _ = tgt.Observe()
	if !obs.AcceptRemoteTranscodes || !obs.HardwareEncoderWorking {
		t.Fatalf("obs after Apply(true) = %+v, want accepting=true workingHW=true", obs)
	}
	nc := a.nodeCaps()
	if !nc.AcceptRemoteTranscodes || !nc.HardwareEncoderWorking {
		t.Fatalf("nodeCaps() = %+v, want AcceptRemoteTranscodes=true HardwareEncoderWorking=true", nc)
	}

	// If hardware encoder fails at runtime while enabled, turning it OFF is still allowed,
	// while re-enabling is rejected with hardware_encoder_required.
	tc.RecordHardwareFailure(tc.HWAccel())
	obs, caps = tgt.Observe()
	cap = findNodeCap(t, caps, "acceptRemoteTranscodes")
	if !cap.Supported || obs.HardwareEncoderWorking || !obs.AcceptRemoteTranscodes {
		t.Fatalf("while enabled without working HW: cap=%+v obs=%+v", cap, obs)
	}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{AcceptRemoteTranscodes: &on}); code != "hardware_encoder_required" {
		t.Fatalf("Apply(true) without working HW = %q, want hardware_encoder_required", code)
	}

	off := false
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{AcceptRemoteTranscodes: &off}); code != "" {
		t.Fatalf("Apply(false) while HW failed = %q, want empty", code)
	}
	if cfg.Get().Transcode.AcceptRemoteTranscodes {
		t.Fatal("config Transcode.AcceptRemoteTranscodes = true after Apply(false)")
	}
}

func TestNodeControlAcceptRemoteTranscodesRejectsWithoutWorkingHW(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tc := newTestTranscodeManagerForNodeControl(t, false)
	if tc.WorkingHardwareEncoder() {
		t.Fatal("expected WorkingHardwareEncoder() == false on CPU-only manager")
	}

	a := &App{cfg: cfg, transcoder: tc, egress: &egressIP{}}
	tgt := nodeControlTarget{a}

	obs, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "acceptRemoteTranscodes")
	if cap.Supported || cap.Reason != "hardware_encoder_required" {
		t.Fatalf("cap = %+v, want unsupported hardware_encoder_required", cap)
	}
	if obs.HardwareEncoderWorking || obs.AcceptRemoteTranscodes {
		t.Fatalf("obs = %+v, want both false", obs)
	}

	on := true
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{AcceptRemoteTranscodes: &on}); code != "hardware_encoder_required" {
		t.Fatalf("Apply(true) = %q, want hardware_encoder_required", code)
	}
	if cfg.Get().Transcode.AcceptRemoteTranscodes {
		t.Fatal("config mutated after hardware_encoder_required rejection")
	}
}

func TestNodeControlAcceptRemoteTranscodesRejectsWhenEnvLocked(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "true")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tc := newTestTranscodeManagerForNodeControl(t, true)
	a := &App{cfg: cfg, transcoder: tc, egress: &egressIP{}}
	tgt := nodeControlTarget{a}

	obs, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "acceptRemoteTranscodes")
	if cap.Supported || cap.Reason != "env_locked" {
		t.Fatalf("cap = %+v, want unsupported env_locked", cap)
	}
	if !obs.AcceptRemoteTranscodes {
		t.Fatalf("obs = %+v, want AcceptRemoteTranscodes=true from env", obs)
	}

	off := false
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{AcceptRemoteTranscodes: &off}); code != "env_locked" {
		t.Fatalf("Apply(false) = %q, want env_locked", code)
	}
}

func TestNodeControlAcceptRemoteTranscodesRejectsOnSpecialistNode(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.NodeRoles = config.NodeRoles{config.RoleTranscode}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tc := newTestTranscodeManagerForNodeControl(t, true)
	a := &App{cfg: cfg, transcoder: tc, egress: &egressIP{}}
	tgt := nodeControlTarget{a}

	_, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "acceptRemoteTranscodes")
	if cap.Supported || cap.Reason != "specialist_node" {
		t.Fatalf("cap = %+v, want unsupported specialist_node", cap)
	}

	on := true
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{AcceptRemoteTranscodes: &on}); code != "specialist_node" {
		t.Fatalf("Apply(true) = %q, want specialist_node", code)
	}
}

func TestNodeControlAcceptRemoteTranscodesLoopbackGuard(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.BindAddress = "127.0.0.1"
		c.Server.InternalAddress = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tc := newTestTranscodeManagerForNodeControl(t, true)
	a := &App{cfg: cfg, transcoder: tc, egress: &egressIP{}}
	tgt := nodeControlTarget{a}

	_, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "acceptRemoteTranscodes")
	if cap.Supported || cap.Reason != "loopback_bind_requires_internal_address" {
		t.Fatalf("cap = %+v, want unsupported loopback_bind_requires_internal_address", cap)
	}
	on := true
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{AcceptRemoteTranscodes: &on}); code != "loopback_bind_requires_internal_address" {
		t.Fatalf("Apply(true) = %q, want loopback_bind_requires_internal_address", code)
	}
	if nc := a.nodeCaps(); nc.AcceptRemoteTranscodes {
		t.Fatal("nodeCaps().AcceptRemoteTranscodes = true while loopback-blocked")
	}

	// Configuring an explicit internalAddress lifts the loopback guard.
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.InternalAddress = "https://127.0.0.1:32455"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, caps = tgt.Observe()
	cap = findNodeCap(t, caps, "acceptRemoteTranscodes")
	if !cap.Supported || cap.Reason != "live_transcode_pool" {
		t.Fatalf("after internalAddress set, cap = %+v, want supported live_transcode_pool", cap)
	}
}

func TestNodeControlAcceptRemoteTranscodesPrivatePortUnreachable(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Transcode.AcceptRemoteTranscodes = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tc := newTestTranscodeManagerForNodeControl(t, true)
	c := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "node-b"}}, nil)
	self := c.Self()
	dep := &deploymentRuntime{autoManaged: true}
	dep.setBoundInternalAddr("https://192.168.1.20:32455")
	now := time.Now()
	dep.recordPeerReachability(self.ID, self.Incarnation, "https://192.168.1.20:32455", privateReachabilityReport{
		TargetNodeID: self.ID,
		TargetBoot:   self.Incarnation,
		Address:      "https://192.168.1.20:32455",
		FromNodeID:   "node-a",
		FromBoot:     "boot-a",
		Reachable:    false,
		AtUnix:       now.Unix(),
	}, now)

	a := &App{cfg: cfg, transcoder: tc, cluster: c, deployment: dep, egress: &egressIP{}}
	tgt := nodeControlTarget{a}

	_, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "acceptRemoteTranscodes")
	if !cap.Supported || cap.Reason != "private_port_unreachable" {
		t.Fatalf("cap = %+v, want supported private_port_unreachable", cap)
	}

	// A reachable report from a peer clears the unreachable reason.
	dep.recordPeerReachability(self.ID, self.Incarnation, "https://192.168.1.20:32455", privateReachabilityReport{
		TargetNodeID: self.ID,
		TargetBoot:   self.Incarnation,
		Address:      "https://192.168.1.20:32455",
		FromNodeID:   "node-a",
		FromBoot:     "boot-a",
		Reachable:    true,
		AtUnix:       now.Unix(),
	}, now)
	_, caps = tgt.Observe()
	cap = findNodeCap(t, caps, "acceptRemoteTranscodes")
	if !cap.Supported || cap.Reason != "live_transcode_pool" {
		t.Fatalf("after peer reachable, cap = %+v, want supported live_transcode_pool", cap)
	}
}
