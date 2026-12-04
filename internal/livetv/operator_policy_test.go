package livetv

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicyBlocksContinuousLiveVideoAndSlates(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, operatorpolicy.VideoEncode)
	policy, _, err := operatorpolicy.Load()
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{o: Options{OperatorPolicy: policy}}
	ctx := context.Background()
	if err := s.startBroadcast(ctx, &session{}); !errors.Is(err, core.ErrVideoTranscodingDisabled) {
		t.Errorf("broadcast: %v", err)
	}
	input := &session{info: SessionInfo{Channel: Channel{Kind: "iptv"}}}
	if err := s.startBroadcast(ctx, input); !errors.Is(err, errSteadyRefused) {
		t.Errorf("IPTV must fall back to relay: %v", err)
	}
	if _, err := s.encodeSlate(ctx, Channel{}, slateProfile{}); !errors.Is(err, operatorpolicy.ErrDisabled) {
		t.Errorf("slate: %v", err)
	}
}
