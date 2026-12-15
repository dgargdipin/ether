package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	hardwareQueueWait = 2 * time.Second
	hardwareCooldown  = 15 * time.Second
	// Units are half a 1080p 8-bit encode. A UHD 8-bit encode occupies
	// the integrated budget and Main10 uses twice the units per pixel.
	integratedEncodeBudget = 8
	discreteEncodeBudget   = 16
)

// Keep the existing playback capacity classification across protocol adapters.
var errHardwareCapacity = fmt.Errorf("graphics processor busy: %w", ErrTooManyTranscodes)
var errVAAPIUHDDecodeBusy = fmt.Errorf("UHD VA-API decoder busy: %w", errHardwareCapacity)
var errHardwareCoolingDown = fmt.Errorf("graphics processor recovering after a failure: %w", errHardwareCapacity)

type hardwareLoad struct {
	width, height int
	tenBit        bool
	amdUHDDecode  bool
	// Speed is an isolated, measured real-time multiple for this route. It
	// can tighten the ceiling but cannot prove higher concurrent throughput.
	speed float64
}

func (s runSpec) hardwareLoad() hardwareLoad {
	v := s.Info.Video()
	if v == nil {
		return hardwareLoad{}
	}
	pic := planPicture(s, v, s.Decision.VideoCodec)
	w, h := pic.w, pic.h
	if s.Target != nil {
		w, h = s.Target.width, s.Target.height
	}
	load := hardwareLoad{width: w, height: h, tenBit: pic.tenBit}
	load.amdUHDDecode = !s.SoftwareDecode && s.Decision.EncodesVideo(s.Info) && amdVAAPIUHDHEVC(s.Accel, v)
	if tone := s.vaapiToneDecision; tone != nil {
		if tone.Route == "gpu" {
			load.speed = tone.GPU
		} else if tone.Route == "cpu" {
			load.speed = tone.CPU
		}
	}
	return load
}

func (l hardwareLoad) weight(budget int) int {
	if l.width <= 0 || l.height <= 0 {
		return budget
	}
	pixels := float64(l.width) * float64(l.height)
	units := 2 * pixels / (1920 * 1080)
	if l.tenBit {
		units *= 2
	}
	if l.speed > 0 {
		units = max(units, float64(budget)/max(1, math.Floor(l.speed)))
	}
	return int(min(float64(budget), max(1, math.Ceil(units))))
}

// hardwareCommand recognizes the final encoder arguments, including probes.
// Pure copies and decode-only workers have no video encoder to charge.
// A managed UHD VA-API decoder can still reserve the device decode slot.
func hardwareCommand(c Command) (device string, budget, weight int) {
	var backend, renderNode, adapter string
	streams := 0
	if c.hardwareBackend != "" {
		backend, streams = c.hardwareBackend, 1
	}
	for i := 0; i+1 < len(c.Args); i++ {
		value := c.Args[i+1]
		switch arg := c.Args[i]; {
		case arg == "-c:v" || strings.HasPrefix(arg, "-c:v:"):
			for _, name := range []string{AccelVAAPI, AccelQSV, AccelAMF, AccelNVENC, AccelVideoToolbox} {
				if strings.HasSuffix(value, "_"+name) {
					backend = name
					streams++
					break
				}
			}
		case arg == "-vaapi_device" || arg == "-qsv_device":
			if absDevicePath(value) {
				renderNode = value
			}
		case arg == "-init_hw_device":
			if _, path, ok := strings.Cut(value, ":"); ok && absDevicePath(path) {
				renderNode, _, _ = strings.Cut(path, ",")
			}
		case arg == "-gpu":
			adapter = value
		}
	}
	if streams == 0 && c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args) {
		backend = AccelVAAPI
	}

	switch backend {
	case AccelVAAPI, AccelQSV, AccelAMF:
		budget = integratedEncodeBudget
		if renderNode == "" && (backend == AccelVAAPI || backend == AccelQSV && c.hardwareDevice != "") {
			renderNode = c.hardwareDevice
			if renderNode == "" {
				renderNode = DefaultVAAPIDevice
			}
		}
		device = backend + ":default"
	case AccelNVENC:
		budget = discreteEncodeBudget
		if adapter == "" {
			adapter = nvencDevice(core.HWAccel{Name: backend, Device: c.hardwareDevice})
		}
		if adapter == "" || adapter == "any" || adapter == "-1" {
			adapter = "0"
		}
		device = backend + ":" + adapter
	case AccelVideoToolbox:
		budget, device = discreteEncodeBudget, backend+":default"
	default:
		return "", 0, 0
	}
	if renderNode != "" {
		device = filepath.Clean(renderNode)
		if path, err := filepath.EvalSymlinks(device); err == nil {
			device = path
		}
		// cardN and renderDN aliases can name the same physical device.
		if path, err := filepath.EvalSymlinks(filepath.Join("/sys/class/drm", filepath.Base(device), "device")); err == nil {
			device = path
		}
	}
	if c.hardwareDecodeOnly {
		return device, budget, 0
	}
	return device, budget, streams * c.hardwareLoad.weight(budget)
}

type hardwareDeviceState struct {
	used      int
	uhdDecode bool
	until     time.Time
}

type hardwareCapacity struct {
	mu      sync.Mutex
	devices map[string]*hardwareDeviceState
	changed chan struct{}
}

var hostHardwareCapacity hardwareCapacity

type hardwareReservation struct {
	gate      *hardwareCapacity
	state     *hardwareDeviceState
	device    string
	weight    int
	uhdDecode bool
	log       *slog.Logger
	borrowed  bool // a session's current process is using the charge
	released  bool // the session gave up its claim
	route     hardwareRoute
}

func (g *hardwareCapacity) otherLoad(device string, held *hardwareReservation) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	state := g.devices[device]
	if state == nil {
		return 0
	}
	if held != nil && held.gate == g && held.state == state && (!held.released || held.borrowed) {
		return state.used - held.weight
	}
	return state.used
}

func (g *hardwareCapacity) available(c Command) bool {
	available, _ := g.availability(c)
	return available
}

// A device cooling down after a failure is unavailable even when idle.
// Only healthy devices with no room contribute to a capacity refusal.
func (g *hardwareCapacity) availability(c Command) (available, contended bool) {
	device, budget, weight := hardwareCommand(c)
	if budget == 0 {
		return true, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.devices[device]
	if held := c.hardwareReservation; held != nil && held.gate == g && held.fitsLocked(c, device, budget, weight) {
		return true, false
	}
	if st != nil && time.Now().Before(st.until) {
		return false, false
	}
	fits := weight <= budget && (st == nil || (st.used+weight <= budget &&
		!(st.uhdDecode && c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args))))
	return fits, !fits
}

func (g *hardwareCapacity) acquire(ctx context.Context, c Command, log *slog.Logger) (*hardwareReservation, error) {
	device, budget, weight := hardwareCommand(c)
	if budget == 0 {
		return nil, nil
	}
	uhdDecode := c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args)
	queueLimit := hardwareQueueWait
	if c.hardwareProbe {
		// A busy device must not be mistaken for a missing encoder when
		// another Manager initializes or checks a supported profile.
		queueLimit = 20 * time.Second
	}
	wait, cancel := context.WithTimeout(ctx, queueLimit)
	defer cancel()
	queued := false
	for {
		g.mu.Lock()
		if err := wait.Err(); err != nil {
			g.mu.Unlock()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			log.Info("Graphics processor stayed busy", "device", device, "requested", weight, "limit", budget)
			return nil, errHardwareCapacity
		}
		if g.devices == nil {
			g.devices = make(map[string]*hardwareDeviceState)
		}
		state := g.devices[device]
		if state == nil {
			state = &hardwareDeviceState{}
			g.devices[device] = state
		}
		cooling := time.Until(state.until)
		used := state.used
		if c.hardwareTry && cooling > 0 {
			g.mu.Unlock()
			return nil, errHardwareCoolingDown
		}
		// The Radeon VCN hung with concurrent UHD Main10 input even when
		// downscaled outputs fit the encode budget. Count input separately.
		if uhdDecode && state.uhdDecode {
			g.mu.Unlock()
			return nil, errVAAPIUHDDecodeBusy
		}
		if cooling <= 0 && used+weight <= budget {
			state.used += weight
			state.uhdDecode = state.uhdDecode || uhdDecode
			g.mu.Unlock()
			return &hardwareReservation{gate: g, state: state, device: device, weight: weight, uhdDecode: uhdDecode, log: log}, nil
		}
		if c.hardwareTry {
			g.mu.Unlock()
			return nil, errHardwareCapacity
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		if !queued {
			log.Info("Waiting for the graphics processor", "device", device, "requested", weight, "running", used, "limit", budget, "coolingDown", cooling > 0)
			queued = true
		}
		if weight > budget || cooling >= queueLimit {
			return nil, errHardwareCapacity
		}
		waitForHardware(wait, changed, cooling)
	}
}

func waitForHardware(ctx context.Context, changed <-chan struct{}, cooling time.Duration) {
	var ready <-chan time.Time
	if cooling > 0 {
		timer := time.NewTimer(cooling)
		defer timer.Stop()
		ready = timer.C
	}
	select {
	case <-ctx.Done():
	case <-changed:
	case <-ready:
	}
}

func (r *hardwareReservation) coolDown() {
	r.gate.mu.Lock()
	r.state.until = time.Now().Add(hardwareCooldown)
	r.gate.mu.Unlock()
	r.log.Warn("Graphics processor paused after a conversion failed", "device", r.device, "retryAfter", hardwareCooldown)
}

func (r *hardwareReservation) release() {
	if r == nil {
		return
	}
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.released {
		return
	}
	r.released = true
	if !r.borrowed {
		r.unchargeLocked()
	}
}

func (r *hardwareReservation) fitsLocked(c Command, device string, budget, weight int) bool {
	return r.device == device && !r.released && !r.borrowed && !time.Now().Before(r.state.until) &&
		r.state.used+max(0, weight-r.weight) <= budget &&
		(!r.state.uhdDecode || r.uhdDecode || !c.hardwareLoad.amdUHDDecode || !hasHardwareDecode(c.Args))
}

func (r *hardwareReservation) borrow(c Command) error {
	device, budget, weight := hardwareCommand(c)
	r.gate.mu.Lock()
	defer r.gate.mu.Unlock()
	if time.Now().Before(r.state.until) {
		return errHardwareCoolingDown
	}
	if !r.fitsLocked(c, device, budget, weight) {
		return errHardwareCapacity
	}
	r.extendLocked(c, weight)
	r.borrowed = true
	return nil
}

// Keep the stronger claim when a shorter opening or a smaller rung borrows it.
func (r *hardwareReservation) extendLocked(c Command, weight int) {
	r.state.used += max(0, weight-r.weight)
	r.weight = max(r.weight, weight)
	if c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args) {
		r.uhdDecode, r.state.uhdDecode = true, true
	}
}

func (r *hardwareReservation) returnBorrowed() {
	r.gate.mu.Lock()
	defer r.gate.mu.Unlock()
	r.borrowed = false
	if r.released {
		r.unchargeLocked()
	}
}

func (r *hardwareReservation) unchargeLocked() {
	g := r.gate
	r.state.used -= r.weight
	if r.uhdDecode {
		r.state.uhdDecode = false
	}
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

type hardwareRunner struct {
	Runner
	gate *hardwareCapacity
	log  *slog.Logger
}

func (r hardwareRunner) Start(c Command) (Process, error) {
	return r.start(context.Background(), c)
}

func (r hardwareRunner) start(ctx context.Context, c Command) (Process, error) {
	return r.startUsing(ctx, c, r.Runner.Start)
}

func (r hardwareRunner) StartRTX(c Command) (Process, error) {
	start := r.Runner.Start
	if owner, ok := r.Runner.(RTXRunner); ok {
		start = owner.StartRTX
	}
	return r.startUsing(context.Background(), c, start)
}

func (r hardwareRunner) startUsing(ctx context.Context, c Command, start func(Command) (Process, error)) (Process, error) {
	started := time.Now()
	var res *hardwareReservation
	var release func()
	var err error
	if held := c.hardwareReservation; held != nil {
		switch {
		case ctx.Err() != nil:
			err = ctx.Err()
		case held.gate != r.gate:
			err = errHardwareCapacity
		default:
			err = held.borrow(c)
			if err == nil {
				res, release = held, held.returnBorrowed
			}
		}
	} else {
		res, err = r.gate.acquire(ctx, c, r.log)
		if res != nil {
			release = res.release
		}
	}
	if c.hardwareWait != nil {
		*c.hardwareWait = time.Since(started)
	}
	if err != nil {
		return nil, err
	}
	p, err := start(c)
	if res == nil {
		return p, err
	}
	if err != nil || p == nil {
		res.coolDown()
	}
	if p == nil {
		release()
		return nil, err
	}
	wrapped := &hardwareProcess{Process: p, reservation: res, done: make(chan struct{})}
	go func() {
		<-p.Done()
		if !wrapped.stopping.Load() && p.Err() != nil && (c.hardwareRejectedParameters == nil || !c.hardwareRejectedParameters()) {
			res.coolDown()
		}
		release()
		close(wrapped.done)
	}()
	return wrapped, err
}

func (r hardwareRunner) Run(ctx context.Context, c Command) error {
	res, err := r.gate.acquire(ctx, c, r.log)
	if err != nil {
		return err
	}
	defer res.release()
	return r.runReserved(ctx, c, res)
}

func (r hardwareRunner) runReserved(ctx context.Context, c Command, res *hardwareReservation) error {
	err := r.Runner.Run(ctx, c)
	if res != nil && err != nil && (errors.Is(context.Cause(ctx), errDownloadStalled) || ctx.Err() == context.DeadlineExceeded || (!c.hardwareProbe && ctx.Err() == nil)) {
		res.coolDown()
	}
	return err
}

type hardwareProcess struct {
	Process
	reservation *hardwareReservation
	done        chan struct{}
	stopping    atomic.Bool
}

func (p *hardwareProcess) Done() <-chan struct{} { return p.done }

func (p *hardwareProcess) Stop() {
	select {
	case <-p.Process.Done():
	default:
		p.stopping.Store(true)
		p.Process.Stop()
	}
	<-p.done
}

func (p *hardwareProcess) PID() int {
	if x, ok := p.Process.(interface{ PID() int }); ok {
		return x.PID()
	}
	return 0
}

func (p *hardwareProcess) CPUTime() (time.Duration, time.Duration) {
	if x, ok := p.Process.(interface {
		CPUTime() (time.Duration, time.Duration)
	}); ok {
		return x.CPUTime()
	}
	return 0, 0
}

// Mark a watchdog stop before stopping so another session cannot immediately
// start work on the affected device.
func coolDownHardwareProcess(p Process) {
	if p, ok := p.(interface{ hardwareTimedOut() }); ok {
		p.hardwareTimedOut()
	}
}

func startHardwareCommand(ctx context.Context, r Runner, c Command) (Process, error) {
	if guarded, ok := r.(hardwareRunner); ok {
		return guarded.start(ctx, c)
	}
	return r.Start(c)
}

func (p *hardwareProcess) hardwareTimedOut() { p.reservation.coolDown() }

func (m *Manager) hasHardwareFallbackCPU() bool {
	return m.opts.cpuLoad != nil && m.opts.cpuLoad() < vaapiHighCPU
}

// The existing bounded QSV rate-control and software-decode retries handle
// unsupported parameters, before a hardware encoder has produced frames.
func safeHardwareParameterRetry(s runSpec, stderr string) bool {
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "-110") || strings.Contains(lower, "timed out") {
		return false
	}
	if decodeInitFailure(stderr, s) {
		return true
	}
	return s.Accel.Name == AccelQSV && (strings.Contains(lower, "invalid video parameters") ||
		strings.Contains(lower, "unsupported rate control") || strings.Contains(lower, "ratecontrol mode is unsupported") ||
		strings.Contains(lower, "ratecontrol mode is not supported"))
}

// Render nodes are Linux paths. Accept them on any host so the device key
// does not depend on where the code runs.
func absDevicePath(p string) bool {
	return strings.HasPrefix(p, "/") || filepath.IsAbs(p)
}
