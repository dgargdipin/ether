package requestlog

import (
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"
)

// UnauthorizedSummary reports each nonempty one-minute window of 401s.
// The first refusal opens the window, so isolated requests are reported even
// if no more traffic arrives, and idle frontends need no timer.
type UnauthorizedSummary struct {
	log *slog.Logger

	mu        sync.Mutex
	timer     *time.Timer
	closed    bool
	requests  int
	addresses map[netip.Addr]struct{}
	device    UnauthorizedDevice
}

// UnauthorizedDevice describes a client using fields already redacted by
// the frontend. A summary retains the first identified device in its window.
type UnauthorizedDevice struct {
	ClientID   string
	Product    string
	Platform   string
	Device     string
	DeviceName string
}

func NewUnauthorizedSummary(log *slog.Logger) *UnauthorizedSummary {
	return &UnauthorizedSummary{log: log}
}

func (s *UnauthorizedSummary) Record(peer netip.Addr) {
	s.RecordDevice(peer, UnauthorizedDevice{})
}

func (s *UnauthorizedSummary) RecordDevice(peer netip.Addr, device UnauthorizedDevice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.requests == 0 {
		s.addresses = make(map[netip.Addr]struct{})
		s.timer = time.AfterFunc(time.Minute, s.report)
	}
	s.requests++
	if s.device == (UnauthorizedDevice{}) {
		s.device = device
	}
	if peer.IsValid() {
		s.addresses[peer.Unmap().WithZone("")] = struct{}{}
	}
}

// Close cancels pending reporting and ignores requests still finishing.
func (s *UnauthorizedSummary) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.requests, s.addresses, s.device = 0, nil, UnauthorizedDevice{}
}

func (s *UnauthorizedSummary) report() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	requests, addresses, device := s.requests, len(s.addresses), s.device
	s.timer, s.requests, s.addresses, s.device = nil, 0, nil, UnauthorizedDevice{}

	requestLabel, addressLabel := "requests", "addresses"
	if requests == 1 {
		requestLabel = "request"
	}
	if addresses == 1 {
		addressLabel = "address"
	}
	message := fmt.Sprintf("%d unauthorized %s from %d %s in the last minute", requests, requestLabel, addresses, addressLabel)
	if device == (UnauthorizedDevice{}) {
		s.log.Warn(message, "requests", requests, "addresses", addresses)
		return
	}
	s.log.Info(message, "requests", requests, "addresses", addresses, "client", device.ClientID,
		"product", device.Product, "platform", device.Platform, "device", device.Device, "deviceName", device.DeviceName)
}
