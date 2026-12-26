package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

type pendingRoleRecovery struct {
	PreviousRoles config.NodeRoles `json:"previousRoles"`
	TargetRoles   config.NodeRoles `json:"targetRoles"`
	CreatedAt     time.Time        `json:"createdAt"`
}

func rolePendingPath(dataDir string) string {
	return filepath.Join(dataDir, rolePendingFile)
}

func readPendingRoleRecovery(dataDir string) (*pendingRoleRecovery, error) {
	if dataDir == "" {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(rolePendingPath(dataDir))
	if err != nil {
		return nil, err
	}
	var marker pendingRoleRecovery
	if err := json.Unmarshal(raw, &marker); err != nil {
		return nil, err
	}
	return &marker, nil
}

func nodeRolesEqual(a, b config.NodeRoles) bool {
	if a.FullServer() && b.FullServer() {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	ac := slices.Clone(a)
	bc := slices.Clone(b)
	slices.Sort(ac)
	slices.Sort(bc)
	return slices.Equal(ac, bc)
}

// rollbackPendingRoleChange reverts local config.json back to the previous
// working node roles when startup fails on a newly requested role change.
func (a *App) rollbackPendingRoleChange(cause error) bool {
	if a == nil || a.cfg == nil || a.opts.DataDir == "" {
		return false
	}
	marker, err := readPendingRoleRecovery(a.opts.DataDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && a.log != nil {
			a.log.Warn("role recovery: could not read pending role marker", "err", err)
		}
		return false
	}
	current := a.cfg.Read().Server.NodeRoles
	if !nodeRolesEqual(current, marker.TargetRoles) {
		return false
	}
	if a.log != nil {
		a.log.Warn("node role change failed during startup; reverting to previous roles for automatic recovery on next restart",
			"targetRoles", marker.TargetRoles,
			"previousRoles", marker.PreviousRoles,
			"err", cause,
		)
	}
	revert := func(c *config.Config) error {
		c.Server.NodeRoles = slices.Clone(marker.PreviousRoles)
		return nil
	}
	updateErr := a.cfg.Update(revert)
	if updateErr != nil {
		// If the shared database was closed or unreachable during failure
		// teardown, reopen the local config store directly to persist the
		// node-local role rollback.
		localCfg, openErr := config.Open(a.opts.DataDir)
		if openErr != nil {
			if a.log != nil {
				a.log.Warn("role recovery: failed to revert node roles in local config", "err", updateErr, "reopenErr", openErr)
			}
			return false
		}
		updateErr = localCfg.Update(revert)
		localCfg.Close()
		if updateErr != nil {
			if a.log != nil {
				a.log.Warn("role recovery: failed to persist reverted node roles", "err", updateErr)
			}
			return false
		}
	}
	if err := os.Remove(rolePendingPath(a.opts.DataDir)); err != nil && !errors.Is(err, os.ErrNotExist) && a.log != nil {
		a.log.Warn("role recovery: reverted roles but failed to remove pending role marker", "err", err)
	}
	return true
}

// confirmPendingRoleChange removes role_pending.json after New() completes
// cleanly, confirming the new node role booted without error.
func (a *App) confirmPendingRoleChange() {
	if a == nil || a.opts.DataDir == "" {
		return
	}
	path := rolePendingPath(a.opts.DataDir)
	if err := os.Remove(path); err == nil {
		if a.log != nil {
			a.log.Info("confirmed node role change startup; cleared pending role recovery marker")
		}
	} else if !errors.Is(err, os.ErrNotExist) && a.log != nil {
		a.log.Warn("role recovery: failed to remove confirmed role marker", "err", err)
	}
}
