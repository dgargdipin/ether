package playback

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRawAdapterTicketProgress(t *testing.T) {
	h := newHarness(t, nil, nil)
	title := &core.Title{Key: core.PluginKey(1), Title: "Sample video"}
	const prefix = "ticket/sample/"
	caps := core.ClientCaps{ClientID: prefix + "raw", Protocol: "plugin:fixture", DeviceName: "Original device", NoPlaybackTelemetry: true}
	write, done := h.m.TrackRawAdapterDelivery(owner, title, caps, time.Minute)
	write(7)
	done()
	ps, ok := h.m.SessionForSurfaceClient(string(caps.Protocol), owner.ID, caps.ClientID, title.Key)
	if !ok || ps.BytesServed != 7 || ps.Experience != nil || ps.Client.DeviceName != "Original device" {
		t.Fatalf("raw playback before telemetry = %+v", ps)
	}
	if h.m.SessionActive(ps.ID) {
		t.Fatal("raw ticket occupied a source admission slot")
	}
	if _, err := h.m.ReportAdapterTicketProgress(owner.ID+1, title.Key, caps.Protocol, prefix, 0, 0, "playing", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("wrong viewer: %v", err)
	}
	if _, err := h.m.ReportAdapterTicketProgress(owner.ID, title.Key, caps.Protocol, prefix, 45*time.Second, 0, "playing", "Living room"); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(15 * time.Second)
	got, err := h.m.ReportAdapterTicketProgress(owner.ID, title.Key, caps.Protocol, prefix, time.Minute, 0, "stopped", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != ps.ID || got.Client.NoPlaybackTelemetry || got.Experience == nil || !got.Experience.Pictured ||
		got.Client.DeviceName != "Living room" || got.ViewerState != "stopped" ||
		got.Watched != 15*time.Second || got.PlayedTo != time.Minute || got.Info.Duration != time.Minute {
		t.Fatalf("reported playback = %+v", got)
	}
}
