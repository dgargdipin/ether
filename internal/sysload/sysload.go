// Package sysload samples this machine's load for the owner Overview: CPU,
// memory, network throughput, GPU (when the platform reports it) and
// Ether's own CPU and memory. A background loop keeps a short history so
// the page can draw recent trends the moment it opens.
//
// CPU, memory, network and process figures come from gopsutil, which is
// pure Go on Linux, macOS and Windows. GPU figures are best effort (see
// gpu.go) and are only collected while someone is looking, because some
// platforms need a helper process per reading.
package sysload

import (
	"context"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"time"
)

// Sample is one reading. Rates and percentages cover the interval since
// the previous reading; percentages are of the whole machine (all cores).
type Sample struct {
	At           time.Time  `json:"at"`
	CPU          float64    `json:"cpu"`
	CPUAt        *time.Time `json:"cpuAt,omitempty"`
	MemTotal     uint64     `json:"memTotal,omitempty"`
	MemUsed      uint64     `json:"memUsed"`
	NetRxBps     float64    `json:"netRxBps"`
	NetTxBps     float64    `json:"netTxBps"`
	ProcCPU      float64    `json:"procCpu"`
	ProcRSS      uint64     `json:"procRss"`
	ProcCPUValid bool       `json:"procCpuValid"`
	NetworkValid bool       `json:"networkValid"`
	// GPU is the busiest GPU's utilisation, when known.
	GPU   *float64   `json:"gpu,omitempty"`
	GPUAt *time.Time `json:"gpuAt,omitempty"`
}

// GPU is one graphics adapter's current state. Unknown figures are nil or 0.
type GPU struct {
	Name string `json:"name"`
	// Util is overall utilisation in percent.
	Util *float64 `json:"util,omitempty"`
	// Encoder and Decoder are the video engines' utilisation (NVIDIA).
	Encoder  *float64 `json:"encoder,omitempty"`
	Decoder  *float64 `json:"decoder,omitempty"`
	MemUsed  uint64   `json:"memUsed,omitempty"`
	MemTotal uint64   `json:"memTotal,omitempty"`
}

// Snapshot is what the Overview shows.
type Snapshot struct {
	MemoryTargetBytes int64     `json:"memoryTargetBytes,omitempty"`
	Cores             int       `json:"cores"`
	MemTotal          uint64    `json:"memTotal"`
	SwapUsed          uint64    `json:"swapUsed"`
	SwapTotal         uint64    `json:"swapTotal"`
	Load              []float64 `json:"load,omitempty"` // 1, 5 and 15 minutes; not on Windows
	// IntervalSeconds is the spacing of History.
	IntervalSeconds float64  `json:"intervalSeconds"`
	Current         *Sample  `json:"current,omitempty"`
	History         []Sample `json:"history"`
	GPUs            []GPU    `json:"gpus"`
	Error           string   `json:"error,omitempty"`
}

// Counters are cumulative readings; Sampler turns them into rates.
type Counters struct {
	CPUBusy, CPUTotal float64 // seconds across all cores
	MemUsed, MemTotal uint64
	SwapUsed          uint64
	SwapTotal         uint64
	// Interfaces holds per-interface byte counters. A source reporting only
	// aggregate counters may supply NetRx and NetTx instead.
	Interfaces     map[string]InterfaceCounters
	NetRx, NetTx   uint64
	NetworkMissing bool
	ProcCPU        float64 // this process's CPU seconds
	ProcCPUMissing bool
	ProcRSS        uint64
	Load           []float64
}

type InterfaceCounters struct {
	Rx, Tx uint64
}

// Source reads the machine. The default reads the real one; tests fake it.
type Source interface {
	Counters(ctx context.Context) (Counters, error)
	GPUs(ctx context.Context) ([]GPU, error)
}

// Options configure a Sampler.
type Options struct {
	Source Source
	// Interval between readings (default 2s).
	Interval time.Duration
	// History is how many readings to keep (default 150: five minutes).
	History int
	// DisableGPU skips hardware telemetry on nodes without video encoding.
	DisableGPU bool
	// GPUInterval spaces GPU readings (default 5s).
	GPUInterval time.Duration
	// GPUIdle stops GPU readings this long after the last Snapshot
	// (default 1m).
	GPUIdle time.Duration
	Logger  *slog.Logger
	Now     func() time.Time
}

// Sampler keeps recent readings.
type Sampler struct {
	opts Options

	mu            sync.Mutex
	prev          *Counters
	prevAt        time.Time
	last          Counters
	history       []Sample
	gpus          []GPU
	gpuAttemptAt  time.Time
	gpuObservedAt time.Time
	gpuLoad       Reading
	gpuBusy       bool
	viewedAt      time.Time
	err           error
	loggedErr     bool
}

// New builds a Sampler; call Run to start sampling.
func New(opts Options) *Sampler {
	if opts.Source == nil {
		opts.Source = hostSource{}
	}
	if opts.Interval <= 0 {
		opts.Interval = 2 * time.Second
	}
	if opts.History <= 0 {
		opts.History = 150
	}
	if opts.GPUInterval <= 0 {
		opts.GPUInterval = 5 * time.Second
	}
	if opts.GPUIdle <= 0 {
		opts.GPUIdle = time.Minute
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Sampler{opts: opts}
}

// Run samples until ctx ends.
func (s *Sampler) Run(ctx context.Context) {
	t := time.NewTicker(s.opts.Interval)
	defer t.Stop()
	s.Sample(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sample(ctx)
		}
	}
}

// Sample takes one reading now.
func (s *Sampler) Sample(ctx context.Context) {
	rctx, cancel := context.WithTimeout(ctx, s.opts.Interval)
	defer cancel()
	c, err := s.opts.Source.Counters(rctx)
	now := s.opts.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
	if err != nil {
		if !s.loggedErr {
			s.opts.Logger.Warn("system load unavailable", "err", err)
			s.loggedErr = true
		}
		return
	}
	s.loggedErr = false
	s.last = c
	if s.prev != nil {
		if dt := now.Sub(s.prevAt).Seconds(); dt > 0 {
			s.history = append(s.history, s.derive(*s.prev, c, dt, now))
			if over := len(s.history) - s.opts.History; over > 0 {
				s.history = append(s.history[:0], s.history[over:]...)
			}
		}
	}
	s.prev, s.prevAt = &c, now
	s.maybeGPULocked(ctx, now)
}

func (s *Sampler) derive(a, b Counters, dt float64, now time.Time) Sample {
	smp := Sample{At: now, MemUsed: b.MemUsed, MemTotal: b.MemTotal, ProcRSS: b.ProcRSS}
	smp.setGPU(s.currentGPULocked(now))
	if dt > s.maxCPUAge().Seconds() {
		return smp
	}
	if total := b.CPUTotal - a.CPUTotal; total > 0 && finite(total) {
		if busy := b.CPUBusy - a.CPUBusy; busy >= 0 && finite(busy) {
			smp.CPUAt = &now
			smp.CPU = clampPct(busy / total * 100)
		}
		// After a missing read, wait for two consecutive process counters.
		if proc := b.ProcCPU - a.ProcCPU; !a.ProcCPUMissing && !b.ProcCPUMissing && proc >= 0 && finite(proc) {
			smp.ProcCPU = clampPct(proc / total * 100)
			smp.ProcCPUValid = true
		}
	}
	smp.NetRxBps, smp.NetTxBps, smp.NetworkValid = networkRates(a, b, dt)
	return smp
}

// maybeGPULocked starts a background GPU reading when someone has looked
// recently and the last reading is stale. Readings may spawn a helper
// (nvidia-smi, ioreg), so they never block sampling.
func (s *Sampler) maybeGPULocked(ctx context.Context, now time.Time) {
	if s.opts.DisableGPU || s.gpuBusy || !s.gpuDemandLocked(now) || (!s.gpuAttemptAt.IsZero() && now.Sub(s.gpuAttemptAt) < s.opts.GPUInterval) {
		return
	}
	s.gpuBusy = true
	go func() {
		gctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		gpus, err := s.opts.Source.GPUs(gctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.gpuBusy = false
		s.gpuAttemptAt = s.opts.Now()
		if err == nil && s.gpuDemandLocked(s.gpuAttemptAt) {
			s.gpus = slices.Clone(gpus)
			s.gpuObservedAt = s.gpuAttemptAt
			s.gpuLoad = Reading{}
			for i := range s.gpus {
				g := &s.gpus[i]
				g.Util, g.Encoder, g.Decoder = availablePct(g.Util), availablePct(g.Encoder), availablePct(g.Decoder)
				if g.Util != nil && (s.gpuLoad.At.IsZero() || *g.Util > s.gpuLoad.Percent) {
					s.gpuLoad = Reading{Percent: *g.Util, At: s.gpuObservedAt}
				}
			}
		}
	}()
}

// Reading is a percentage observed at At. A zero timestamp means unavailable.
type Reading struct {
	Percent float64
	At      time.Time
}

// Above reports whether a known reading exceeds threshold.
func (r Reading) Above(threshold float64) bool {
	return !r.At.IsZero() && r.Percent > threshold
}

func (s *Sampler) maxCPUAge() time.Duration { return 3 * s.opts.Interval }

func (s *Sampler) gpuDemandLocked(now time.Time) bool {
	return !s.viewedAt.IsZero() && now.Sub(s.viewedAt) <= s.opts.GPUIdle
}

func (s *Sampler) gpuFreshLocked(now time.Time) bool {
	return s.gpuDemandLocked(now) && !s.gpuObservedAt.IsZero() &&
		now.Sub(s.gpuObservedAt) <= 2*s.opts.GPUInterval
}

func (s *Sampler) currentGPULocked(now time.Time) Reading {
	if s.gpuFreshLocked(now) {
		return s.gpuLoad
	}
	return Reading{}
}

// CurrentLoad reads recent scheduling signals without renewing Overview demand.
func (s *Sampler) CurrentLoad() (cpu, gpu Reading) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	if n := len(s.history); n > 0 {
		last := s.history[n-1]
		if last.CPUAt != nil && now.Sub(*last.CPUAt) <= s.maxCPUAge() {
			cpu = Reading{Percent: last.CPU, At: *last.CPUAt}
		}
	}
	return cpu, s.currentGPULocked(now)
}

func (smp *Sample) setGPU(gpu Reading) {
	smp.GPU, smp.GPUAt = nil, nil
	if !gpu.At.IsZero() {
		smp.GPU, smp.GPUAt = &gpu.Percent, &gpu.At
	}
}

// Snapshot returns the current state and history, and keeps GPU readings
// running for a while.
func (s *Sampler) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	if !s.gpuDemandLocked(now) {
		s.gpuObservedAt = time.Time{}
	}
	s.viewedAt = now
	s.maybeGPULocked(context.Background(), now)
	out := Snapshot{
		Cores:           runtime.NumCPU(),
		MemTotal:        s.last.MemTotal,
		SwapUsed:        s.last.SwapUsed,
		SwapTotal:       s.last.SwapTotal,
		Load:            slices.Clone(s.last.Load),
		IntervalSeconds: s.opts.Interval.Seconds(),
		History:         append([]Sample{}, s.history...),
		GPUs:            []GPU{},
	}
	if s.gpuFreshLocked(now) {
		out.GPUs = cloneGPUs(s.gpus)
	}
	for i := range out.History {
		smp := &out.History[i]
		smp.CPUAt, smp.GPU, smp.GPUAt = clonePtr(smp.CPUAt), clonePtr(smp.GPU), clonePtr(smp.GPUAt)
	}
	if n := len(s.history); n > 0 {
		cur := s.history[n-1]
		cur.CPUAt = clonePtr(cur.CPUAt)
		cur.setGPU(s.currentGPULocked(now))
		out.Current = &cur
	}
	if s.err != nil {
		out.Error = s.err.Error()
	}
	return out
}

func networkRates(a, b Counters, dt float64) (rx, tx float64, valid bool) {
	if a.NetworkMissing || b.NetworkMissing {
		return 0, 0, false
	}
	if a.Interfaces == nil && b.Interfaces == nil {
		return rate(a.NetRx, b.NetRx, dt), rate(a.NetTx, b.NetTx, dt), true
	}
	for name, current := range b.Interfaces {
		if previous, ok := a.Interfaces[name]; ok {
			rx += rate(previous.Rx, current.Rx, dt)
			tx += rate(previous.Tx, current.Tx, dt)
			valid = true
		}
	}
	return rx, tx, valid || (a.Interfaces != nil && b.Interfaces != nil && len(a.Interfaces) == 0 && len(b.Interfaces) == 0)
}

func rate(a, b uint64, dt float64) float64 {
	if b < a { // counter reset (interface went down, wrapped)
		return 0
	}
	return float64(b-a) / dt
}

func clampPct(v float64) float64 {
	return max(0, min(100, v))
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneGPUs(gpus []GPU) []GPU {
	out := append([]GPU{}, gpus...)
	for i := range out {
		g := &out[i]
		g.Util, g.Encoder, g.Decoder = clonePtr(g.Util), clonePtr(g.Encoder), clonePtr(g.Decoder)
	}
	return out
}
