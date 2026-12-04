package onair

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicyBlocksOnAirVideoProduction(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, operatorpolicy.VideoEncode)
	policy, _, err := operatorpolicy.Load()
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{o: Options{OperatorPolicy: policy}}
	ctx := context.Background()
	if _, err := s.UploadClip(ctx, "reel", "clip", nil); !errors.Is(err, operatorpolicy.ErrDisabled) {
		t.Errorf("reel upload: %v", err)
	}
	if err := s.execute(ctx, renderJob{}); !errors.Is(err, operatorpolicy.ErrDisabled) {
		t.Errorf("moment render: %v", err)
	}
	if allowed, _, _ := s.LiveRenderAllowed(core.ClipRequest{}); allowed {
		t.Fatal("live moment render advertised under policy")
	}
}
