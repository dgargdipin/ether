package cluster

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// Solo is the standalone runtime: the only member, always the leader, with
// an in-process bus. It starts no goroutines.
type Solo struct {
	mu          sync.Mutex
	name        string // guarded by mu
	local       Local  // immutable after construction
	started     time.Time
	incarnation string
	bus         *localBus
	lead        *leadership
}

var _ Cluster = (*Solo)(nil)

// NewSolo returns the standalone runtime for local.
func NewSolo(local Local, log *slog.Logger) *Solo {
	if log == nil {
		log = slog.Default()
	}
	l := newLeadership()
	local.Roles = slices.Clone(local.Roles)
	l.set(local.serverEligible(), 1)
	return &Solo{name: local.Identity.Name, local: local, incarnation: newID(), started: time.Now(), bus: newLocalBus(log), lead: l}
}

func (s *Solo) Mode() string { return ModeSolo }

// SetName updates this node's display name in memory.
func (s *Solo) SetName(name string) {
	s.mu.Lock()
	s.name = name
	s.mu.Unlock()
}

// Self describes this node; Addrs is read with a short timeout.
func (s *Solo) Self() Node {
	s.mu.Lock()
	name := s.name
	s.mu.Unlock()
	n := Node{
		ID: s.local.Identity.NodeID, Name: name, Version: s.local.Version,
		Caps: s.local.caps(), Load: s.local.load(), StartedAt: s.started, LastSeen: time.Now(),
		InternalAddress: s.local.internalAddress(), ProtocolVersion: s.local.protocol(), Incarnation: s.incarnation,
		Leader: s.IsLeader(), Live: true, Draining: s.local.draining(), Migrations: s.local.Migrations,
	}
	if s.local.Addrs != nil && s.local.serverEligible() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		n.Addrs = s.local.Addrs(ctx)
		cancel()
	}
	return n
}

func (s *Solo) IsLeader() bool { return s.lead.isLeader() }
func (s *Solo) Epoch() int64   { return s.lead.currentEpoch() }

// OnLeaderChange never fires: a standalone server is always the leader.
func (s *Solo) OnLeaderChange(fn func(bool)) func() { return s.lead.subscribe(fn) }

// RunAsLeader runs fn(ctx) directly.
func (s *Solo) RunAsLeader(ctx context.Context, _ string, fn func(context.Context)) {
	if s.IsLeader() {
		fn(ctx)
	} else {
		<-ctx.Done()
	}
}

// Publish delivers to local subscribers after the same validation the
// clustered bus applies, so oversized events fail in standalone tests too.
func (s *Solo) Publish(_ context.Context, topic string, payload []byte) error {
	if _, err := encodeEnvelope(topic, s.local.Identity.NodeID, "", payload); err != nil {
		return err
	}
	s.bus.deliver(topic, payload)
	return nil
}

func (s *Solo) Subscribe(topic string, fn func([]byte)) func() { return s.bus.subscribe(topic, fn) }

func (s *Solo) Nodes(context.Context) ([]Node, error)    { return []Node{s.Self()}, nil }
func (s *Solo) AllNodes(context.Context) ([]Node, error) { return []Node{s.Self()}, nil }
func (s *Solo) Start(context.Context) error {
	return (config.Server{NodeRoles: s.local.Roles, InternalAddress: s.local.internalAddress()}).ValidateNodeSettings(config.Database{})
}

// StepDown is a no-op: a standalone server always leads.
func (s *Solo) StepDown(context.Context) {}
func (s *Solo) Close() error             { return nil }
