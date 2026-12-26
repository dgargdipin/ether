package nodecontrol

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/store"
)

type acceptRemoteTarget struct {
	obs      Observed
	cap      Capability
	applyErr string
	calls    int
}

func (t *acceptRemoteTarget) Observe() (Observed, []Capability) {
	return t.obs, []Capability{
		{Key: "weight", Scope: "node", Supported: true, Reason: "live_budget_weight"},
		t.cap,
	}
}

func (t *acceptRemoteTarget) Apply(_ context.Context, p Patch) string {
	t.calls++
	if t.applyErr != "" {
		return t.applyErr
	}
	if p.AcceptRemoteTranscodes != nil {
		t.obs.AcceptRemoteTranscodes = *p.AcceptRemoteTranscodes
	}
	return ""
}

func TestAcceptRemoteTranscodesSubmitAndReconcile(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	tgt := &acceptRemoteTarget{
		obs: Observed{Weight: 1, HardwareEncoderWorking: true},
		cap: Capability{Key: "acceptRemoteTranscodes", Scope: "node", Supported: true, Reason: "live_transcode_pool"},
	}
	svc := &Service{
		Store:  clusterconfig.NewNodeControls(db),
		NodeID: "node-a",
		Boot:   "boot-1",
		Target: tgt,
	}
	svc.reconcile(ctx)

	// Empty patch must still be rejected as invalid.
	if _, err := svc.Submit(ctx, "node-a", Request{RequestID: "empty", Boot: "boot-1"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty patch err = %v, want ErrInvalid", err)
	}

	// Toggle ON.
	on := true
	got, err := svc.Submit(ctx, "node-a", Request{
		RequestID:       "enable-1",
		Boot:            "boot-1",
		ExpectedVersion: 0,
		Patch:           Patch{AcceptRemoteTranscodes: &on},
	})
	if err != nil {
		t.Fatalf("Submit enable: %v", err)
	}
	if got.State != "pending" || got.RequestedVersion != 1 {
		t.Fatalf("after submit enable: %+v", got)
	}
	svc.reconcile(ctx)
	got, err = svc.Get(ctx, "node-a", "boot-1")
	if err != nil {
		t.Fatalf("Get after enable: %v", err)
	}
	if got.State != "applied" || got.AppliedVersion != 1 || !got.Observed.AcceptRemoteTranscodes || !got.Observed.HardwareEncoderWorking {
		t.Fatalf("unexpected state after enable reconcile: %+v", got)
	}

	// Toggle OFF.
	off := false
	if _, err := svc.Submit(ctx, "node-a", Request{
		RequestID:       "disable-1",
		Boot:            "boot-1",
		ExpectedVersion: 1,
		Patch:           Patch{AcceptRemoteTranscodes: &off},
	}); err != nil {
		t.Fatalf("Submit disable: %v", err)
	}
	svc.reconcile(ctx)
	got, err = svc.Get(ctx, "node-a", "boot-1")
	if err != nil {
		t.Fatalf("Get after disable: %v", err)
	}
	if got.State != "applied" || got.AppliedVersion != 2 || got.Observed.AcceptRemoteTranscodes {
		t.Fatalf("unexpected state after disable reconcile: %+v", got)
	}
}

func TestAcceptRemoteTranscodesRejectedWhenUnsupported(t *testing.T) {
	ctx := context.Background()
	for _, reason := range []string{"hardware_encoder_required", "env_locked", "specialist_node"} {
		t.Run(reason, func(t *testing.T) {
			db := store.OpenTest(t)
			tgt := &acceptRemoteTarget{
				obs: Observed{Weight: 1, HardwareEncoderWorking: false},
				cap: Capability{Key: "acceptRemoteTranscodes", Scope: "node", Supported: false, Reason: reason},
			}
			svc := &Service{
				Store:  clusterconfig.NewNodeControls(db),
				NodeID: "node-b",
				Boot:   "boot-2",
				Target: tgt,
			}
			svc.reconcile(ctx)
			on := true
			_, err := svc.Submit(ctx, "node-b", Request{
				RequestID:       "enable-unsupported",
				Boot:            "boot-2",
				ExpectedVersion: 0,
				Patch:           Patch{AcceptRemoteTranscodes: &on},
			})
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("Submit unsupported (%s) err = %v, want ErrUnsupported", reason, err)
			}
			if tgt.calls != 0 {
				t.Fatalf("Apply called %d times for unsupported setting, want 0", tgt.calls)
			}
		})
	}
}
