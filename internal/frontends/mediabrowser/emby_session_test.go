package mediabrowser

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type embyDeviceAllocator struct{ fail bool }

func (embyDeviceAllocator) Compact(context.Context, string, string, string) (int32, error) {
	panic("a session list must not allocate a compact device ID")
}

func (a embyDeviceAllocator) LookupBatch(_ context.Context, surface, kind string, refs []string) (map[string]int32, error) {
	if a.fail || surface != "emby" || kind != "device" || len(refs) != 1 || refs[0] != "tv" {
		return nil, errors.New("unavailable")
	}
	return map[string]int32{"tv": 7}, nil
}

func (embyDeviceAllocator) Resolve(context.Context, string, string, int32) (string, error) {
	return "", errors.New("unused")
}

func TestEmbySessionUsesDurableDeviceID(t *testing.T) {
	ctx := context.Background()
	d := frontend.Device{ID: "tv"}
	v := &frontend.Viewer{ID: 1}
	i := &instance{protocol: "emby", host: frontend.Host{
		IDs: ids.Codecs{Allocator: embyDeviceAllocator{}},
		Sessions: frontendtest.Sessions{SessionsFunc: func(context.Context, frontend.SessionAccess) ([]frontend.Session, error) {
			return []frontend.Session{{ViewerID: v.ID, Device: d}}, nil
		}},
	}}
	read := func() map[string]any {
		rows, err := i.sessionRows(ctx, v, d, "")
		if err != nil || len(rows) != 1 {
			t.Fatalf("session rows: %v, %v", rows, err)
		}
		return rows[0].(map[string]any)
	}
	if got := read()["InternalDeviceId"]; got != int32(7) {
		t.Fatalf("device ID: %#v", got)
	}
	i.host.IDs.Allocator = embyDeviceAllocator{fail: true}
	if _, ok := read()["InternalDeviceId"]; ok {
		t.Fatal("invented device ID after lookup failure")
	}
}
