package clusterplayback

import (
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDecisionTranscoderHWAccelReflectsLiveHardwareFunc(t *testing.T) {
	var current atomic.Value
	current.Store(core.HWAccel{Name: "none", Encoders: []string{"libx264"}})

	r := &Runtime{
		o: Options{
			Decide: func(core.MediaInfo, core.ClientCaps, core.DecideOptions) core.Decision {
				return core.Decision{Kind: core.DecisionDirectPlay}
			},
			Hardware: core.HWAccel{Name: "none", Encoders: []string{"libx264"}},
			HardwareFunc: func() core.HWAccel {
				return current.Load().(core.HWAccel)
			},
		},
	}

	dt, err := r.DecisionTranscoder()
	if err != nil {
		t.Fatalf("DecisionTranscoder: %v", err)
	}
	if got := dt.HWAccel(); got.Name != "none" {
		t.Fatalf("initial HWAccel() = %+v, want none", got)
	}

	updated := core.HWAccel{Name: "vaapi", Device: "/dev/dri/renderD128", Encoders: []string{"h264_vaapi"}}
	current.Store(updated)
	if got := dt.HWAccel(); got.Name != "vaapi" || got.Device != "/dev/dri/renderD128" {
		t.Fatalf("updated HWAccel() = %+v, want %+v", got, updated)
	}
}
