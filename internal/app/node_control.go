package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nodecontrol"
	"github.com/braedonsaunders/ether/internal/updater"
)

func (a *App) nodeControlService() *nodecontrol.Service {
	self := a.cluster.Self()
	return &nodecontrol.Service{Store: clusterconfig.NewNodeControls(a.db), Bus: a.clusterNode(), NodeID: self.ID, Boot: self.Incarnation, Target: nodeControlTarget{a}}
}
func (a *App) runNodeControl(ctx context.Context) {
	if a.clustered() {
		a.nodeControlService().Run(ctx)
	}
}

type nodeControlTarget struct{ a *App }

func (t nodeControlTarget) Observe() (nodecontrol.Observed, []nodecontrol.Capability) {
	a := t.a
	cfg := a.cfg.Get()
	fullServer := cfg.Server.NodeRoles.FullServer()
	workingHW := a.transcoder != nil && a.transcoder.WorkingHardwareEncoder()
	accepting := cfg.Transcode.AcceptRemoteTranscodes
	locked := a.cfg.Locked("transcode.acceptRemoteTranscodes")
	loopbackBlocked := a.autoPrivateLoopbackBlocked(*cfg)
	portUnreachable := a.autoPrivatePortUnreachable()
	acceptCap := nodecontrol.Capability{Key: "acceptRemoteTranscodes", Scope: "node"}
	switch {
	case !fullServer:
		acceptCap.Supported = false
		acceptCap.Reason = "specialist_node"
	case locked && accepting && loopbackBlocked:
		acceptCap.Supported = false
		acceptCap.Reason = "loopback_bind_requires_internal_address"
	case locked && accepting && portUnreachable:
		acceptCap.Supported = false
		acceptCap.Reason = "private_port_unreachable"
	case locked:
		acceptCap.Supported = false
		acceptCap.Reason = "env_locked"
	case loopbackBlocked && !accepting:
		acceptCap.Supported = false
		acceptCap.Reason = "loopback_bind_requires_internal_address"
	case loopbackBlocked && accepting:
		acceptCap.Supported = true
		acceptCap.Reason = "loopback_bind_requires_internal_address"
	case !workingHW && !accepting:
		acceptCap.Supported = false
		acceptCap.Reason = "hardware_encoder_required"
	case portUnreachable:
		acceptCap.Supported = true
		acceptCap.Reason = "private_port_unreachable"
	default:
		acceptCap.Supported = true
		acceptCap.Reason = "live_transcode_pool"
	}

	updaterDraining := false
	selfUpdateSupported := false
	updateState := ""
	if a.updates != nil && a.updates.mgr != nil {
		st := a.updates.mgr.Status()
		updaterDraining = st.Cluster != nil && st.Cluster.Draining
		selfUpdateSupported = st.Capability == updater.CapabilitySelfApply
		updateState = st.State
	}

	drainCap := nodecontrol.Capability{Key: "draining", Scope: "node"}
	switch {
	case updaterDraining || a.activeDrainOwners()&drainOwnerUpdater != 0:
		drainCap.Supported = false
		drainCap.Reason = "rolling_update_active"
	case a.hasOtherDrainOwner(drainOwnerManual):
		drainCap.Supported = false
		drainCap.Reason = "controlled_by_other_operation"
	default:
		drainCap.Supported = true
		drainCap.Reason = "manual_maintenance"
	}

	nameCap := nodecontrol.Capability{Key: "name", Scope: "node"}
	if strings.TrimSpace(os.Getenv("ETHER_NODE_NAME")) != "" {
		nameCap.Supported = false
		nameCap.Reason = "env_locked"
	} else {
		nameCap.Supported = true
		nameCap.Reason = "node_identity"
	}

	stepDownCap := nodecontrol.Capability{Key: "stepDown", Scope: "node"}
	if a.cluster != nil && a.cluster.IsLeader() {
		stepDownCap.Supported = true
		stepDownCap.Reason = "leader_handoff"
	} else {
		stepDownCap.Supported = false
		stepDownCap.Reason = "not_leader"
	}

	rolesCap := nodecontrol.Capability{Key: "roles", Scope: "node"}
	switch {
	case a.deployment != nil && !a.deployment.autoManaged:
		rolesCap.Supported = false
		rolesCap.Reason = "deployment_managed"
	case a.cfg.Locked("server.nodeRoles"):
		rolesCap.Supported = false
		rolesCap.Reason = "env_locked"
	default:
		rolesCap.Supported = true
		rolesCap.Reason = "auto_cluster_role"
	}

	updateCap := nodecontrol.Capability{Key: "triggerUpdate", Scope: "node"}
	if selfUpdateSupported {
		updateCap.Supported = true
		updateCap.Reason = "self_update"
	} else {
		updateCap.Supported = false
		updateCap.Reason = "manual_update_only"
	}

	caps := []nodecontrol.Capability{
		{Key: "weight", Scope: "node", Supported: true, Reason: "live_budget_weight"},
		drainCap,
		acceptCap,
		nameCap,
		stepDownCap,
		rolesCap,
		updateCap,
		{Key: "maxStreams", Scope: "fleet", Reason: "fleet_setting"},
		{Key: "defaultStreamLimit", Scope: "fleet", Reason: "fleet_setting"},
		{Key: "videoTranscoding", Scope: "node", Reason: "not_allowlisted"},
		{Key: "maxTranscodes", Scope: "node", Reason: "not_allowlisted"},
		{Key: "hwAccel", Scope: "node", Reason: "restart_required"},
		{Key: "pause", Scope: "node", Reason: "no_safe_setter"},
	}
	if a.deployment != nil && !a.deployment.autoManaged {
		for i := range caps {
			if caps[i].Key == "maxTranscodes" {
				caps[i].Reason = "restart_required"
			}
		}
	}

	var selfName string
	var selfRoles config.NodeRoles
	if a.cluster != nil {
		self := a.cluster.Self()
		selfName = self.Name
		selfRoles = slices.Clone(self.Caps.Roles)
	} else {
		selfRoles = slices.Clone(cfg.Server.NodeRoles)
	}

	return nodecontrol.Observed{
		Weight:                 cfg.Server.ClusterWeight,
		Draining:               a.nodeDraining(),
		DrainingReason:         a.drainReason(),
		AcceptRemoteTranscodes: accepting,
		HardwareEncoderWorking: workingHW,
		Name:                   selfName,
		Roles:                  selfRoles,
		RoleRestartPending:     a.activeDrainOwners()&drainOwnerRoleChange != 0,
		SelfUpdateSupported:    selfUpdateSupported,
		UpdateState:            updateState,
	}, caps
}

func (t nodeControlTarget) Apply(ctx context.Context, p nodecontrol.Patch) string {
	a := t.a
	if ctx.Err() != nil {
		return "cancelled"
	}
	if p.Weight != nil && (*p.Weight < 1 || *p.Weight > 100) {
		return "invalid_weight"
	}
	if p.AcceptRemoteTranscodes != nil {
		cfg := a.cfg.Get()
		if !cfg.Server.NodeRoles.FullServer() {
			return "specialist_node"
		}
		if a.cfg.Locked("transcode.acceptRemoteTranscodes") {
			return "env_locked"
		}
		if *p.AcceptRemoteTranscodes && a.autoPrivateLoopbackBlocked(*cfg) {
			return "loopback_bind_requires_internal_address"
		}
		if *p.AcceptRemoteTranscodes && (a.transcoder == nil || !a.transcoder.WorkingHardwareEncoder()) {
			return "hardware_encoder_required"
		}
	}
	if p.Draining != nil {
		updaterDraining := false
		if a.updates != nil && a.updates.mgr != nil {
			st := a.updates.mgr.Status()
			updaterDraining = st.Cluster != nil && st.Cluster.Draining
		}
		if !*p.Draining {
			if updaterDraining || a.hasOtherDrainOwner(drainOwnerManual) {
				return "controlled_by_other_operation"
			}
		} else if a.cluster != nil && a.cluster.Self().ServerEligible() {
			nodes, err := a.cluster.Nodes(ctx)
			if err != nil {
				return "membership_unavailable"
			}
			if othersNotServing(nodes, a.cluster.Self().ID) {
				return "last_serving_node"
			}
		}
	}
	if p.Name != nil {
		if strings.TrimSpace(os.Getenv("ETHER_NODE_NAME")) != "" {
			return "env_locked"
		}
		if !nodecontrol.ValidNodeName(*p.Name) {
			return "invalid_name"
		}
	}
	if p.StepDown != nil {
		if !*p.StepDown {
			return "invalid_request"
		}
		if a.cluster == nil || !a.cluster.IsLeader() {
			return "not_leader"
		}
		nodes, err := a.cluster.Nodes(ctx)
		if err != nil {
			return "membership_unavailable"
		}
		if !hasOtherServingPeer(nodes, a.cluster.Self().ID) {
			return "no_eligible_peer"
		}
	}
	var roleChangeNeeded bool
	var currentRoles config.NodeRoles
	if p.Roles != nil {
		if reasons := a.checkRoleChangeSafety(ctx, *p.Roles); len(reasons) > 0 {
			return reasons[0]
		}
		if a.cfg != nil {
			currentRoles = slices.Clone(a.cfg.Get().Server.NodeRoles)
		}
		roleChangeNeeded = !rolesEqual(currentRoles, *p.Roles)
	}
	if p.TriggerUpdate != nil {
		if !*p.TriggerUpdate {
			return "invalid_request"
		}
		if a.updates == nil || a.updates.mgr == nil || a.updates.mgr.Status().Capability != updater.CapabilitySelfApply {
			return "manual_update_only"
		}
	}

	if p.Weight != nil {
		if err := a.cfg.Update(func(c *config.Config) error { c.Server.ClusterWeight = *p.Weight; return nil }); err != nil {
			return "save_failed"
		}
	}
	if p.AcceptRemoteTranscodes != nil {
		if err := a.cfg.Update(func(c *config.Config) error {
			c.Transcode.AcceptRemoteTranscodes = *p.AcceptRemoteTranscodes
			return nil
		}); err != nil {
			return "save_failed"
		}
	}
	if p.Draining != nil {
		a.setDrainOwner(drainOwnerManual, *p.Draining)
		a.applyDrainState("manual")
		if *p.Draining && a.cluster != nil && a.cluster.IsLeader() {
			a.stepDownLeader()
		}
	}
	if p.Name != nil {
		name := strings.TrimSpace(*p.Name)
		if a.opts.DataDir != "" {
			if err := persistNodeDisplayName(a.opts.DataDir, name); err != nil {
				return "save_failed"
			}
		}
		if setter, ok := a.cluster.(interface{ SetName(string) }); ok {
			setter.SetName(name)
		}
	}
	if p.StepDown != nil {
		a.stepDownLeader()
	}
	if p.Roles != nil && roleChangeNeeded {
		targetRoles := slices.Clone(*p.Roles)
		if a.opts.DataDir != "" {
			if err := writeRolePendingMarker(a.opts.DataDir, currentRoles, targetRoles); err != nil {
				return "save_failed"
			}
		}
		if err := a.cfg.Update(func(c *config.Config) error {
			c.Server.NodeRoles = slices.Clone(targetRoles)
			return nil
		}); err != nil {
			return "save_failed"
		}
		a.scheduleRoleChangeRestart()
	}
	if p.TriggerUpdate != nil {
		if err := a.updates.mgr.UpdateNow(false); err != nil {
			if errors.Is(err, updater.ErrNotSelfApplicable) {
				return "manual_update_only"
			}
			if errors.Is(err, updater.ErrUpdatesDisabled) {
				return "updates_disabled"
			}
			if chkErr := a.updates.mgr.CheckNow(); chkErr != nil {
				return "update_trigger_failed"
			}
			if retryErr := a.updates.mgr.UpdateNow(false); retryErr != nil {
				return "update_trigger_failed"
			}
		}
	}

	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		pg.Beat()
	}
	if p.AcceptRemoteTranscodes != nil {
		a.publishPrivateOffloadState()
	}
	a.wakePrivateReconcile()
	obs, _ := t.Observe()
	if p.Weight != nil && obs.Weight != *p.Weight {
		return "observation_mismatch"
	}
	if p.AcceptRemoteTranscodes != nil && obs.AcceptRemoteTranscodes != *p.AcceptRemoteTranscodes {
		return "observation_mismatch"
	}
	if p.Draining != nil && !roleChangeNeeded && obs.Draining != *p.Draining {
		return "observation_mismatch"
	}
	return ""
}

// Mounted under the authenticated owner cluster extension, never a peer RPC.
func (a *App) nodeControlHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		fail := func(status int, code string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code}})
		}
		if access, ok := admin.RequestAccess(r.Context()); !ok || !access.Owner {
			fail(401, "owner_required")
			return
		}
		if !a.clustered() || !a.cfg.Get().SetupComplete {
			fail(409, "not_clustered")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		node := r.PathValue("id")
		boot := r.URL.Query().Get("boot")
		var req nodecontrol.Request
		if r.Method == http.MethodPost {
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			dec.DisallowUnknownFields()
			if dec.Decode(&req) != nil {
				fail(400, "invalid_request")
				return
			}
			var extra any
			if dec.Decode(&extra) != io.EOF {
				fail(400, "invalid_request")
				return
			}
			boot = req.Boot
		}
		if node == "" || boot == "" {
			fail(400, "target_required")
			return
		}
		nodes, err := a.cluster.Nodes(ctx)
		if err != nil {
			fail(503, "membership_unavailable")
			return
		}
		live := false
		for _, n := range nodes {
			if n.ID == node && n.Incarnation == boot && n.Live {
				live = true
			}
		}
		if !live {
			fail(409, "target_not_live")
			return
		}
		svc := a.nodeControlService()
		var out nodecontrol.Control
		if r.Method == http.MethodPost {
			out, err = svc.Submit(ctx, node, req)
		} else {
			out, err = svc.Get(ctx, node, boot)
		}
		if err != nil {
			switch {
			case errors.Is(err, sql.ErrNoRows):
				fail(404, "control_unavailable")
			case errors.Is(err, nodecontrol.ErrInvalid):
				fail(400, "invalid_request")
			case errors.Is(err, nodecontrol.ErrUnsupported):
				fail(422, "unsupported")
			case errors.Is(err, clusterconfig.ErrNodeControlConflict):
				fail(409, "control_conflict")
			default:
				fail(503, "control_unavailable")
			}
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
		}
		_ = json.NewEncoder(w).Encode(out)
	})
}
