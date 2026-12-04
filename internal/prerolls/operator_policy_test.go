package prerolls

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicyBlocksPrerollVideoConversion(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, operatorpolicy.VideoEncode)
	policy, _, err := operatorpolicy.Load()
	if err != nil {
		t.Fatal(err)
	}
	ffmpeg := FFmpeg{OperatorPolicy: policy, Path: func() string {
		t.Fatal("preroll conversion tried to locate the encoder")
		return ""
	}}
	if err := ffmpeg.Convert(context.Background(), "", "", nil); !errors.Is(err, operatorpolicy.ErrDisabled) {
		t.Fatalf("preroll conversion: %v", err)
	}
}
