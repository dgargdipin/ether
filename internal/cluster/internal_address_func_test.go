package cluster

import (
	"sync/atomic"
	"testing"
)

func TestLocalInternalAddressFunc(t *testing.T) {
	var dynamic atomic.Value
	dynamic.Store("")

	local := Local{
		Identity:        Identity{NodeID: "node-1", Name: "alpha"},
		InternalAddress: "https://static.internal:8443",
		InternalAddressFunc: func() string {
			v, _ := dynamic.Load().(string)
			return v
		},
	}

	solo := NewSolo(local, nil)
	if got := solo.Self().InternalAddress; got != "https://static.internal:8443" {
		t.Fatalf("Self().InternalAddress fallback = %q, want static address", got)
	}

	dynamic.Store("https://10.0.0.5:49152")
	if got := solo.Self().InternalAddress; got != "https://10.0.0.5:49152" {
		t.Fatalf("Self().InternalAddress dynamic = %q, want https://10.0.0.5:49152", got)
	}
}
