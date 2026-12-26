package nodecontrol

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

type actionsTarget struct {
	obs      Observed
	caps     []Capability
	applyErr string
	calls    int
	last     Patch
}

func (t *actionsTarget) Observe() (Observed, []Capability) {
	return t.obs, t.caps
}

func (t *actionsTarget) Apply(_ context.Context, p Patch) string {
	t.calls++
	t.last = p
	if t.applyErr != "" {
		return t.applyErr
	}
	if p.Draining != nil {
		t.obs.Draining = *p.Draining
		if *p.Draining {
			t.obs.DrainingReason = "manual"
		} else {
			t.obs.DrainingReason = ""
		}
	}
	if p.Name != nil {
		t.obs.Name = strings.TrimSpace(*p.Name)
	}
	if p.Roles != nil {
		t.obs.Roles = *p.Roles
		t.obs.RoleRestartPending = true
	}
	if p.TriggerUpdate != nil && *p.TriggerUpdate {
		t.obs.UpdateState = "downloading"
	}
	return ""
}

func allSupportedCaps() []Capability {
	return []Capability{
		{Key: "weight", Scope: "node", Supported: true, Reason: "live_budget_weight"},
		{Key: "draining", Scope: "node", Supported: true, Reason: "manual_maintenance"},
		{Key: "acceptRemoteTranscodes", Scope: "node", Supported: true, Reason: "live_transcode_pool"},
		{Key: "name", Scope: "node", Supported: true, Reason: "node_identity"},
		{Key: "stepDown", Scope: "node", Supported: true, Reason: "leader_handoff"},
		{Key: "roles", Scope: "node", Supported: true, Reason: "auto_cluster_role"},
		{Key: "triggerUpdate", Scope: "node", Supported: true, Reason: "self_update"},
	}
}

func TestPatchValidationActions(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	tgt := &actionsTarget{
		obs:  Observed{Weight: 1, Name: "node-1", SelfUpdateSupported: true, UpdateState: "idle"},
		caps: allSupportedCaps(),
	}
	svc := &Service{
		Store:  clusterconfig.NewNodeControls(db),
		NodeID: "node-1",
		Boot:   "boot-1",
		Target: tgt,
	}
	svc.reconcile(ctx)

	boolPtr := func(b bool) *bool { return &b }
	strPtr := func(s string) *string { return &s }
	rolesPtr := func(r config.NodeRoles) *config.NodeRoles { return &r }

	invalidPatches := []struct {
		name  string
		patch Patch
	}{
		{"empty", Patch{}},
		{"name_empty", Patch{Name: strPtr("")}},
		{"name_spaces", Patch{Name: strPtr("   ")}},
		{"name_too_long", Patch{Name: strPtr(strings.Repeat("a", 65))}},
		{"name_newline", Patch{Name: strPtr("node\n1")}},
		{"name_null", Patch{Name: strPtr("node\x001")}},
		{"stepDown_false", Patch{StepDown: boolPtr(false)}},
		{"triggerUpdate_false", Patch{TriggerUpdate: boolPtr(false)}},
		{"roles_unknown", Patch{Roles: rolesPtr(config.NodeRoles{"invalid"})}},
		{"roles_duplicate", Patch{Roles: rolesPtr(config.NodeRoles{config.RoleTranscode, config.RoleTranscode})}},
	}
	for _, tc := range invalidPatches {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Submit(ctx, "node-1", Request{
				RequestID:       "req-" + tc.name,
				Boot:            "boot-1",
				ExpectedVersion: 0,
				Patch:           tc.patch,
			})
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("Submit(%s) err = %v, want ErrInvalid", tc.name, err)
			}
		})
	}
	if tgt.calls != 0 {
		t.Fatalf("Apply called %d times for invalid patches, want 0", tgt.calls)
	}

	// Valid 64-char trimmed name succeeds and reconciles.
	validName := " " + strings.Repeat("n", 64) + " "
	if _, err := svc.Submit(ctx, "node-1", Request{
		RequestID:       "rename-1",
		Boot:            "boot-1",
		ExpectedVersion: 0,
		Patch:           Patch{Name: &validName},
	}); err != nil {
		t.Fatalf("Submit valid name: %v", err)
	}
	svc.reconcile(ctx)
	got, err := svc.Get(ctx, "node-1", "boot-1")
	if err != nil {
		t.Fatalf("Get after rename: %v", err)
	}
	if got.State != "applied" || got.Observed.Name != strings.Repeat("n", 64) {
		t.Fatalf("after rename = %+v", got)
	}

	// Valid stepDown, draining, roles, triggerUpdate patches succeed in sequence.
	steps := []struct {
		id    string
		ver   int64
		patch Patch
		check func(Control) bool
	}{
		{
			id:    "drain-on",
			ver:   1,
			patch: Patch{Draining: boolPtr(true)},
			check: func(c Control) bool { return c.Observed.Draining && c.Observed.DrainingReason == "manual" },
		},
		{
			id:    "step-down",
			ver:   2,
			patch: Patch{StepDown: boolPtr(true)},
			check: func(c Control) bool { return c.State == "applied" },
		},
		{
			id:    "roles-transcode",
			ver:   3,
			patch: Patch{Roles: rolesPtr(config.NodeRoles{config.RoleTranscode})},
			check: func(c Control) bool {
				return len(c.Observed.Roles) == 1 && c.Observed.Roles[0] == config.RoleTranscode && c.Observed.RoleRestartPending
			},
		},
		{
			id:    "trigger-update",
			ver:   4,
			patch: Patch{TriggerUpdate: boolPtr(true)},
			check: func(c Control) bool { return c.Observed.UpdateState == "downloading" && c.Observed.SelfUpdateSupported },
		},
	}
	for _, st := range steps {
		if _, err := svc.Submit(ctx, "node-1", Request{
			RequestID:       st.id,
			Boot:            "boot-1",
			ExpectedVersion: st.ver,
			Patch:           st.patch,
		}); err != nil {
			t.Fatalf("Submit(%s): %v", st.id, err)
		}
		svc.reconcile(ctx)
		ctrl, err := svc.Get(ctx, "node-1", "boot-1")
		if err != nil {
			t.Fatalf("Get(%s): %v", st.id, err)
		}
		if ctrl.State != "applied" || !st.check(ctrl) {
			t.Fatalf("step %s unexpected control: %+v", st.id, ctrl)
		}
	}
}

func TestActionCapabilitiesEnforced(t *testing.T) {
	ctx := context.Background()
	boolPtr := func(b bool) *bool { return &b }
	strPtr := func(s string) *string { return &s }
	rolesPtr := func(r config.NodeRoles) *config.NodeRoles { return &r }

	cases := []struct {
		key    string
		reason string
		patch  Patch
	}{
		{"draining", "rolling_update_active", Patch{Draining: boolPtr(false)}},
		{"name", "env_locked", Patch{Name: strPtr("media-2")}},
		{"stepDown", "not_leader", Patch{StepDown: boolPtr(true)}},
		{"roles", "deployment_managed", Patch{Roles: rolesPtr(config.NodeRoles{config.RoleTranscode})}},
		{"triggerUpdate", "manual_update_only", Patch{TriggerUpdate: boolPtr(true)}},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			db := store.OpenTest(t)
			tgt := &actionsTarget{
				obs:  Observed{Weight: 1},
				caps: []Capability{{Key: tc.key, Scope: "node", Supported: false, Reason: tc.reason}},
			}
			svc := &Service{
				Store:  clusterconfig.NewNodeControls(db),
				NodeID: "node-x",
				Boot:   "boot-x",
				Target: tgt,
			}
			svc.reconcile(ctx)
			_, err := svc.Submit(ctx, "node-x", Request{
				RequestID:       "req-" + tc.key,
				Boot:            "boot-x",
				ExpectedVersion: 0,
				Patch:           tc.patch,
			})
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("Submit unsupported %s err = %v, want ErrUnsupported", tc.key, err)
			}
			if tgt.calls != 0 {
				t.Fatalf("Apply called %d times, want 0", tgt.calls)
			}
		})
	}
}
