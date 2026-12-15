package remotetranscode

import (
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAdapterHWAccelReflectsLiveHardwareFunc(t *testing.T) {
	var current atomic.Value
	current.Store(core.HWAccel{Name: "none", Encoders: []string{"libx264"}})

	a := &Adapter{
		opts: AdapterOptions{
			Hardware: core.HWAccel{Name: "none", Encoders: []string{"libx264"}},
			HardwareFunc: func() core.HWAccel {
				return current.Load().(core.HWAccel)
			},
		},
	}

	if got := a.HWAccel(); got.Name != "none" {
		t.Fatalf("initial HWAccel() = %+v, want none", got)
	}

	updated := core.HWAccel{Name: "vaapi", Device: "/dev/dri/renderD128", Encoders: []string{"h264_vaapi"}}
	current.Store(updated)
	if got := a.HWAccel(); got.Name != "vaapi" || got.Device != "/dev/dri/renderD128" {
		t.Fatalf("updated HWAccel() = %+v, want %+v", got, updated)
	}

	// Nil HardwareFunc preserves static Hardware fallback.
	static := &Adapter{opts: AdapterOptions{Hardware: updated}}
	if got := static.HWAccel(); got.Name != "vaapi" || got.Device != "/dev/dri/renderD128" {
		t.Fatalf("static HWAccel() = %+v, want %+v", got, updated)
	}
}
