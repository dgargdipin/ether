package app

import "github.com/braedonsaunders/ether/internal/cluster"

// drainOwner identifies an independent subsystem holding a node in drain mode.
// Multiple owners may hold drain concurrently; the node returns to rotation
// only once every active owner releases its bit.
type drainOwner uint32

const (
	drainOwnerManual drainOwner = 1 << iota
	drainOwnerUpdater
	drainOwnerCLI
	drainOwnerShutdown
	drainOwnerRoleChange
)

// setDrainOwner sets or clears a single owner's drain bit and synchronizes the
// aggregate draining flag read by heartbeats and readiness probes. It returns
// the resulting aggregate draining state.
//
// Holding drainMu keeps drainOwners and draining consistent under concurrent
// updates and preserves an untyped raw a.draining=true (such as private_drain's
// CLI/shutdown drain path) when clearing an owner bit that was not set.
func (a *App) setDrainOwner(owner drainOwner, active bool) bool {
	if a == nil {
		return false
	}
	a.drainMu.Lock()
	defer a.drainMu.Unlock()
	cur := a.drainOwners.Load()
	next := cur
	if active {
		next |= uint32(owner)
	} else {
		next &^= uint32(owner)
	}
	a.drainOwners.Store(next)
	if next != 0 {
		a.draining.Store(true)
		return true
	}
	if cur != 0 {
		a.draining.Store(false)
		return false
	}
	return a.draining.Load()
}

// activeDrainOwners returns the bitmask of all currently active drain owners.
func (a *App) activeDrainOwners() drainOwner {
	if a == nil {
		return 0
	}
	return drainOwner(a.drainOwners.Load())
}

// hasOtherDrainOwner reports whether any drain owner bit other than except is
// set, or whether a raw draining flag without a typed owner (for example from
// private_drain CLI/shutdown handling) is active.
func (a *App) hasOtherDrainOwner(except drainOwner) bool {
	if a == nil {
		return false
	}
	a.drainMu.Lock()
	defer a.drainMu.Unlock()
	owners := drainOwner(a.drainOwners.Load())
	if owners&^except != 0 {
		return true
	}
	return owners == 0 && a.draining.Load()
}

// drainReason returns the primary active reason this node is draining, or ""
// when the node is not draining.
func (a *App) drainReason() string {
	if a == nil || !a.draining.Load() {
		return ""
	}
	owners := a.activeDrainOwners()
	switch {
	case owners&drainOwnerUpdater != 0:
		return "updater"
	case owners&drainOwnerRoleChange != 0:
		return "role_change"
	case owners&drainOwnerShutdown != 0:
		return "shutdown"
	case owners&drainOwnerCLI != 0:
		return "cli"
	case owners&drainOwnerManual != 0:
		return "manual"
	default:
		return "cli"
	}
}

// applyDrainState propagates the effective draining flag to playback admission,
// cluster drain events, and the cluster heartbeat.
func (a *App) applyDrainState(reason string) {
	if a == nil {
		return
	}
	draining := a.draining.Load()
	if draining {
		a.emitClusterNodeDraining(reason)
	} else {
		a.resetClusterDrainingFlag()
	}
	if remote, ok := a.brokerPlayback.(interface{ SetDraining(bool) }); ok {
		remote.SetDraining(draining)
	}
	if a.playback != nil {
		a.playback.SetDraining(draining)
	}
	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		pg.Beat()
	}
}

func (a *App) drainConflictMessage(updaterDraining bool) string {
	owners := a.activeDrainOwners()
	switch {
	case updaterDraining || owners&drainOwnerUpdater != 0:
		return "A rolling update controls this node's maintenance state."
	case owners&drainOwnerRoleChange != 0:
		return "A role change controls this node's maintenance state."
	case owners&drainOwnerShutdown != 0:
		return "This node is draining for shutdown."
	case owners&drainOwnerCLI != 0:
		return "A CLI drain operation controls this node's maintenance state."
	default:
		return "Another operation controls this node's maintenance state."
	}
}
