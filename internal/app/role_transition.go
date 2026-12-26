package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
)

const (
	rolePendingFile           = "role_pending.json"
	defaultRoleChangeMaxDrain = 5 * time.Minute
)

var (
	roleChangePollInterval     = time.Second
	roleChangePropagationGrace = 2 * time.Second
)

type rolePendingMarker struct {
	PreviousRoles config.NodeRoles `json:"previousRoles"`
	TargetRoles   config.NodeRoles `json:"targetRoles"`
	CreatedAt     time.Time        `json:"createdAt"`
}

func writeRolePendingMarker(dataDir string, prev, target config.NodeRoles) error {
	if strings.TrimSpace(dataDir) == "" {
		return errors.New("data directory is required")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("role pending marker: %w", err)
	}
	marker := rolePendingMarker{
		PreviousRoles: slices.Clone(prev),
		TargetRoles:   slices.Clone(target),
		CreatedAt:     time.Now().UTC(),
	}
	b, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return fmt.Errorf("role pending marker: %w", err)
	}
	path := filepath.Join(dataDir, rolePendingFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("role pending marker: write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("role pending marker: rename %s: %w", path, err)
	}
	return nil
}

func isAllowedAutoClusterRole(roles config.NodeRoles) bool {
	if roles.Validate() != nil {
		return false
	}
	if roles.FullServer() {
		return true
	}
	if len(roles) != 1 {
		return false
	}
	switch roles[0] {
	case config.RoleServer, config.RoleSource, config.RoleTranscode, config.RoleDelivery, config.RoleLiveTV:
		return true
	default:
		return false
	}
}

func rolesEqual(a, b config.NodeRoles) bool {
	if a.Validate() != nil || b.Validate() != nil {
		return false
	}
	if a.FullServer() && b.FullServer() {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	for _, r := range a {
		if !b.Has(r) {
			return false
		}
	}
	return true
}

func persistNodeDisplayName(dataDir, name string) error {
	if strings.TrimSpace(dataDir) == "" {
		return errors.New("data directory is required")
	}
	name = strings.TrimSpace(name)
	path := filepath.Join(dataDir, cluster.NodeFile)
	var id cluster.Identity
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &id); err != nil {
			return fmt.Errorf("node identity: %s: %w", path, err)
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("node identity: read %s: %w", path, err)
	}
	id.NodeID = strings.TrimSpace(id.NodeID)
	id.Name = name
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("node identity: %w", err)
	}
	out, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return fmt.Errorf("node identity: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return fmt.Errorf("node identity: write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("node identity: write %s: %w", path, err)
	}
	return nil
}

func hasOtherServingPeer(nodes []cluster.Node, excludeID string) bool {
	for _, n := range nodes {
		if n.ID == excludeID {
			continue
		}
		if n.Live && !n.Draining && n.ServerEligible() {
			return true
		}
	}
	return false
}

func (a *App) hasTranscodeBinaries(cfg config.Config) bool {
	if a.transcoder != nil || (a.deployment != nil && a.deployment.encoder != nil) {
		return true
	}
	return hasExecutableBinary(cfg.Transcode.FFmpegPath, "ffmpeg") &&
		hasExecutableBinary(cfg.Transcode.FFprobePath, "ffprobe")
}

func hasExecutableBinary(configured, fallback string) bool {
	if p := strings.TrimSpace(configured); p != "" {
		info, err := os.Stat(p)
		return err == nil && !info.IsDir()
	}
	_, err := exec.LookPath(fallback)
	return err == nil
}

func (a *App) checkRoleChangeSafety(ctx context.Context, target config.NodeRoles) (reasons []string) {
	var cfg config.Config
	if a.cfg != nil {
		if cur := a.cfg.Get(); cur != nil {
			cfg = *cur
		}
	}
	if a.deployment != nil && !a.deployment.autoManaged {
		reasons = append(reasons, "deployment_managed")
	}
	if a.cfg != nil && a.cfg.Locked("server.nodeRoles") {
		reasons = append(reasons, "env_locked")
	}
	if !isAllowedAutoClusterRole(target) {
		reasons = append(reasons, "invalid_role")
	}

	selfServing := cfg.Server.NodeRoles.Validate() == nil && cfg.Server.NodeRoles.Has(config.RoleServer)
	selfID := ""
	if a.cluster != nil {
		self := a.cluster.Self()
		selfID = self.ID
		selfServing = self.ServerEligible()
	}
	if selfServing && target.Validate() == nil && !target.Has(config.RoleServer) {
		if a.cluster == nil {
			reasons = append(reasons, "last_serving_node")
		} else if nodes, err := a.cluster.Nodes(ctx); err != nil || !hasOtherServingPeer(nodes, selfID) {
			reasons = append(reasons, "last_serving_node")
		}
	}

	if target.Validate() == nil && target.Has(config.RoleTranscode) && !target.FullServer() {
		if !a.hasTranscodeBinaries(cfg) {
			reasons = append(reasons, "ffmpeg_missing")
		}
	}

	if target.Validate() == nil && !target.FullServer() {
		autoManaged := a.deployment == nil || a.deployment.autoManaged
		loopbackBlocked := a.autoPrivateLoopbackBlocked(cfg) ||
			(autoManaged && strings.TrimSpace(cfg.Server.InternalAddress) == "" && isLoopbackBindAddress(cfg.Server.BindAddress))
		if loopbackBlocked {
			reasons = append(reasons, "loopback_bind_requires_internal_address")
		}
		if a.autoPrivatePortUnreachable() {
			reasons = append(reasons, "private_port_unreachable")
		}
	}

	return reasons
}

func (a *App) restartBound() bool {
	if a == nil {
		return false
	}
	a.restart.mu.Lock()
	defer a.restart.mu.Unlock()
	return a.restart.cancel != nil
}

func (a *App) restartContext() context.Context {
	if a == nil {
		return nil
	}
	a.restart.mu.Lock()
	defer a.restart.mu.Unlock()
	return a.restart.ctx
}

func (a *App) triggerRoleChangeRestart() {
	if a == nil {
		return
	}
	if a.log != nil {
		a.requestRestart("node role changed")
		return
	}
	a.restart.mu.Lock()
	a.restart.reason.Store("node role changed")
	cancel := a.restart.cancel
	if w := a.restart.waiting; w != nil {
		close(w.stop)
		a.restart.waiting = nil
	}
	a.restart.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *App) stepDownLeader() {
	if a == nil || a.cluster == nil {
		return
	}
	if _, ok := a.cluster.(*cluster.Postgres); ok {
		a.stepDownForShutdown()
		return
	}
	if stepper, ok := a.cluster.(interface{ StepDown(context.Context) }); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		stepper.StepDown(ctx)
	}
}

func (a *App) scheduleRoleChangeRestart() {
	if a == nil {
		return
	}
	a.setDrainOwner(drainOwnerRoleChange, true)
	a.applyDrainState("role_change")
	if a.cluster != nil && a.cluster.IsLeader() {
		a.stepDownLeader()
	}
	if !a.restartBound() {
		return
	}
	maxDrain := defaultRoleChangeMaxDrain
	if a.cfg != nil {
		if d := time.Duration(a.cfg.Get().Updates.MaxDrain); d > 0 {
			maxDrain = d
		}
	}
	runCtx := a.restartContext()
	if runCtx == nil {
		runCtx = context.Background()
	}
	poll := roleChangePollInterval
	if poll <= 0 {
		poll = time.Second
	}
	grace := roleChangePropagationGrace
	go func() {
		start := time.Now()
		if a.restartActive() == 0 && grace <= 0 {
			a.triggerRoleChangeRestart()
			return
		}
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				elapsed := time.Since(start)
				if elapsed >= maxDrain || (a.restartActive() == 0 && elapsed >= grace) {
					a.triggerRoleChangeRestart()
					return
				}
			}
		}
	}()
}
