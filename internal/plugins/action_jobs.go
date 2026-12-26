package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/textclip"
)

const (
	ActionJobTotal               = 12 * time.Hour
	ActionJobAttempts            = 1000000
	ActionJobConcurrency         = 2
	interactiveExpandConcurrency = 2
	maxQueuedViewerExpansions    = 64
	ResolverJobConcurrency       = 4
	actionJobMinDelay            = 100 * time.Millisecond
	viewJobStepLimit             = time.Minute
	jobErrorBodyLimit            = 300
	jobHistoryLimit              = 16
	jobLabelLimit                = 1024
)

const pluginUpdateJobCode = "stopped_for_plugin_update"

// ActionJobStatus is a bounded, in-memory snapshot. Checkpoints belong in plugin
// KV when they must survive a server restart; tokens are only passed between calls.
type ActionJobStatus struct {
	Path               string        `json:"path"`
	Label              string        `json:"label,omitempty"`
	Kind               string        `json:"kind,omitempty"`
	Code               string        `json:"code,omitempty"`
	State              string        `json:"state"` // queued, running, done, canceled, error
	Progress           string        `json:"progress,omitempty"`
	Outcome            string        `json:"outcome,omitempty"`
	Error              string        `json:"error,omitempty"`
	Failure            *RouteFailure `json:"failure,omitempty"`
	Attempts           int           `json:"attempts"`
	Started            time.Time     `json:"started"`
	Finished           time.Time     `json:"finished,omitzero"`
	TotalLimitMS       int64         `json:"totalLimitMs"`
	AttemptLimit       int           `json:"attemptLimit"`
	ResumesAfterUpdate bool          `json:"resumesAfterUpdate,omitempty"`
	scheduleCall       string
}

type actionJob struct {
	mu              sync.Mutex
	status          ActionJobStatus
	cancel          context.CancelFunc
	done            chan struct{}
	viewerExpansion bool // admitted using the viewer expansion pool
	interactive     atomic.Bool
	viewDemand      atomic.Bool
	promoted        chan struct{} // closed on the first foreground promotion
}

func (j *actionJob) snapshot() ActionJobStatus { j.mu.Lock(); defer j.mu.Unlock(); return j.status }
func (j *actionJob) finish(state, reason string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status.Code == pluginUpdateJobCode {
		state, reason = "canceled", ""
	}
	j.status.State, j.status.Error = state, reason
	j.status.Finished = time.Now().UTC()
}

// HostJobHandle tracks a host-driven background job (such as a plugin library
// sync) in the plugin's job list so Activity and Overview show live progress
// and final outcome alongside plugin-started jobs.
type HostJobHandle struct {
	m        *Manager
	pluginID string
	job      *actionJob
}

// SetProgress updates the human-readable progress line on a host-tracked job.
func (h *HostJobHandle) SetProgress(progress string) {
	if h == nil || h.job == nil {
		return
	}
	if len(progress) > 1024 {
		progress = textclip.Bytes(progress, 1024)
	}
	h.job.mu.Lock()
	h.job.status.Progress = progress
	h.job.status.Attempts++
	h.job.mu.Unlock()
}

// Finish marks a host-tracked job terminal with optional code, outcome and error.
func (h *HostJobHandle) Finish(state, code, outcome, errMsg string, failure *RouteFailure) {
	if h == nil || h.job == nil {
		return
	}
	now := time.Now().UTC()
	if h.m != nil && h.m.now != nil {
		now = h.m.now()
	}
	if len(outcome) > 1024 {
		outcome = textclip.Bytes(outcome, 1024)
	}
	if len(errMsg) > 1024 {
		errMsg = textclip.Bytes(errMsg, 1024)
	}
	h.job.mu.Lock()
	if h.job.status.Code == pluginUpdateJobCode {
		state, code, outcome, errMsg, failure = "canceled", pluginUpdateJobCode, "", "", nil
	}
	h.job.status.State = state
	h.job.status.Code = code
	h.job.status.Outcome = outcome
	h.job.status.Error = errMsg
	h.job.status.Failure = failure
	h.job.status.Finished = now
	if state == "done" {
		h.job.status.Progress = ""
	}
	h.job.mu.Unlock()
}

// BeginHostJob records a host-managed background job for pluginID in m.jobs
// without consuming the plugin's ActionJobConcurrency slots. Cancelling the job
// from the Activity API calls cancel.
func (m *Manager) BeginHostJob(pluginID, dedupKey, routePath, label, kind string, cancel context.CancelFunc) *HostJobHandle {
	if m == nil || pluginID == "" || dedupKey == "" {
		return nil
	}
	if cancel == nil {
		cancel = func() {}
	}
	key := pluginID + "|host|" + dedupKey
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	m.pruneJobHistory(pluginID, key, routePath)
	started := time.Now().UTC()
	if m.now != nil {
		started = m.now()
	}
	done := make(chan struct{})
	close(done)
	j := &actionJob{
		cancel: cancel,
		done:   done,
		status: ActionJobStatus{
			Path:    routePath,
			Label:   label,
			Kind:    kind,
			State:   "running",
			Started: started,
		},
	}
	m.jobs.Store(key, j)
	return &HostJobHandle{m: m, pluginID: pluginID, job: j}
}

// pruneJobHistory makes room for a new snapshot under jobsMu. Prefer evicting
// a finished run whose route has another finished run or is about to run again.
func (m *Manager) pruneJobHistory(pluginID, key, path string) {
	if _, exists := m.jobs.Load(key); exists {
		return
	}
	type candidate struct {
		key     string
		started time.Time
	}
	older := func(a, b candidate) bool {
		return b.key == "" || a.started.Before(b.started) || (a.started.Equal(b.started) && a.key < b.key)
	}
	latest := make(map[string]candidate)
	count := 0
	var oldest, repeated candidate
	prefix := pluginID + "|"
	m.jobs.Range(func(k, v any) bool {
		ks := k.(string)
		if !strings.HasPrefix(ks, prefix) {
			return true
		}
		s := v.(*actionJob).snapshot()
		if s.Code == frontendPreparationWaitCode {
			return true
		}
		count++
		if s.State == "running" || s.State == "queued" {
			return true
		}
		current := candidate{key: ks, started: s.Started}
		if older(current, oldest) {
			oldest = current
		}
		if s.Path != path {
			previous, ok := latest[s.Path]
			if !ok || older(previous, current) {
				latest[s.Path] = current
				current = previous
			}
		}
		if current.key != "" && older(current, repeated) {
			repeated = current
		}
		return true
	})
	if repeated.key != "" {
		oldest = repeated
	}
	if count >= jobHistoryLimit && oldest.key != "" {
		m.jobs.Delete(oldest.key)
	}
}

const frontendPreparationWaitCode = "frontend_preparation_wait"

var frontendPreparationWaitID atomic.Uint64

// TrackFrontendPreparationWait adds a transient Activity row for a held
// download. Its cancellation stops the request wait, independently of the
// resolver job. The caller removes the row before delivering the stream.
func (m *Manager) TrackFrontendPreparationWait(pluginID string, budget time.Duration, cancel context.CancelFunc) func() {
	if m == nil {
		return func() {}
	}
	path := fmt.Sprintf("/ether/v1/kind-media/wait-%d", frontendPreparationWaitID.Add(1))
	key := pluginID + "|host|" + path
	done := make(chan struct{})
	close(done)
	m.jobs.Store(key, &actionJob{
		cancel: cancel,
		done:   done,
		status: ActionJobStatus{
			Path:         path,
			Code:         frontendPreparationWaitCode,
			State:        "running",
			Started:      time.Now().UTC(),
			TotalLimitMS: budget.Milliseconds(),
		},
	})
	return func() { m.jobs.Delete(key) }
}

// UpdateHostJob updates an existing non-running host-managed job (for example
// when the owner acknowledges a paused delete guard and chooses to keep items).
func (m *Manager) UpdateHostJob(pluginID, dedupKey, state, code, outcome, errMsg string) {
	if m == nil || pluginID == "" || dedupKey == "" {
		return
	}
	key := pluginID + "|host|" + dedupKey
	v, ok := m.jobs.Load(key)
	if !ok {
		return
	}
	j := v.(*actionJob)
	now := time.Now().UTC()
	if m.now != nil {
		now = m.now()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status.State == "running" || j.status.Code == pluginUpdateJobCode {
		return
	}
	j.status.State = state
	j.status.Code = code
	j.status.Outcome = outcome
	j.status.Error = errMsg
	j.status.Failure = nil
	j.status.Progress = ""
	j.status.Finished = now
}

// ExpandJobRunner executes plugin calls and optional /ether/job/... continuations
// inside one admitted expansion.
type ExpandJobRunner struct {
	m        *Manager
	pluginID string
	job      *actionJob
}

// Call invokes a plugin route and increments the job's attempt counter.
func (r *ExpandJobRunner) Call(ctx context.Context, req Request) (Response, error) {
	r.job.mu.Lock()
	r.job.status.Attempts++
	r.job.mu.Unlock()
	return r.call(ctx, req)
}

func (r *ExpandJobRunner) call(ctx context.Context, req Request) (Response, error) {
	req.Foreground = r.job.interactive.Load()
	if req.Foreground {
		return r.m.Call(wasm.WithViewerExpansion(ctx), r.pluginID, req)
	}
	type result struct {
		response Response
		err      error
	}
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		hoststat.LowerWorkerPriority()
		response, err := r.m.Call(WithBackgroundCall(ctx), r.pluginID, req)
		done <- result{response, err}
	}()
	out := <-done
	return out.response, out.err
}

// SetProgress updates the job's human-readable progress string.
func (r *ExpandJobRunner) SetProgress(progress string) {
	if len(progress) > 1024 {
		progress = textclip.Bytes(progress, 1024)
	}
	r.job.mu.Lock()
	r.job.status.Progress = progress
	r.job.mu.Unlock()
}

// RunContinuation drives a /ether/job/... continuation inside the same background
// job slot so long-running expansions never consume a second ActionJobConcurrency slot.
func (r *ExpandJobRunner) RunContinuation(ctx context.Context, jobPath string, initial json.RawMessage, onStep func(body json.RawMessage) error) error {
	path := strings.TrimSpace(jobPath)
	if !strings.HasPrefix(path, "/ether/job/") {
		path = "/ether/job/" + strings.TrimPrefix(path, "/")
	}
	if len(path) > 256 || strings.Contains(path, "..") || strings.ContainsAny(path, "?#\\") {
		return fmt.Errorf("invalid job path %q", jobPath)
	}
	redact := func(s string) string {
		if r.m == nil || r.m.store == nil {
			return logredact.String(s)
		}
		return r.m.store.redactKnown(context.Background(), r.pluginID, s)
	}
	return runActionJobWithHook(ctx, r.job, ActionJobAttempts, func(ctx context.Context, token json.RawMessage) (Response, error) {
		payload := map[string]json.RawMessage{}
		_ = json.Unmarshal(initial, &payload)
		if payload == nil {
			payload = map[string]json.RawMessage{}
		}
		if len(token) > 0 {
			payload["continuation"] = token
		}
		encoded, _ := json.Marshal(payload)
		return r.call(ctx, Request{Method: "POST", Path: path, Body: encoded})
	}, onStep, redact)
}

// IsExpandJobRunning reports whether a background expansion job with dedupKey
// is currently running for pluginID.
func (m *Manager) IsExpandJobRunning(pluginID, dedupKey string) bool {
	if m == nil || pluginID == "" || dedupKey == "" {
		return false
	}
	key := pluginID + "|expand|" + dedupKey
	if v, ok := m.jobs.Load(key); ok {
		state := v.(*actionJob).snapshot().State
		return state == "running" || state == "queued"
	}
	return false
}

// WaitForExpandJob waits for the current expansion job, including its
// completion callback. It returns immediately if no job has been registered.
func (m *Manager) WaitForExpandJob(ctx context.Context, pluginID, dedupKey string) error {
	v, ok := m.jobs.Load(pluginID + "|expand|" + dedupKey)
	if !ok {
		return nil
	}
	select {
	case <-v.(*actionJob).done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StartExpandJob starts a lowered-priority background expansion job for
// (pluginID, dedupKey) sharing the plugin's ActionJobConcurrency = 2 background
// pool (never ResolverJobConcurrency). If a job for dedupKey is already running,
// it returns started=false, err=nil. If two background jobs are already running
// for pluginID, it returns ErrJobsBusy.
func (m *Manager) StartExpandJob(pluginID, routePath, dedupKey string, fn func(ctx context.Context, run *ExpandJobRunner) error) (bool, error) {
	return m.StartExpandJobPriority(pluginID, routePath, dedupKey, false, fn, nil)
}

// ExpandJobBusyError reports a full expansion pool. Background callers can
// retry once the plugin's job occupancy changes.
type ExpandJobBusyError struct {
	core.JobsBusyError
	Retry <-chan struct{}
}

// JoinExpandJob reports a running expansion and promotes subsequent plugin
// calls when a viewer opens a container that is already being expanded.
func (m *Manager) JoinExpandJob(pluginID, dedupKey string, interactive bool) bool {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	return m.joinExpandJob(pluginID+"|expand|"+dedupKey, interactive)
}

func (m *Manager) joinExpandJob(key string, interactive bool) bool {
	if old, ok := m.jobs.Load(key); ok {
		job := old.(*actionJob)
		if state := job.snapshot().State; state == "running" || state == "queued" {
			if interactive {
				job.interactive.Store(true)
			}
			return true
		}
	}
	return false
}

type queuedViewerExpansion struct {
	job      *actionJob
	admitted chan struct{}
	ctx      context.Context
}

// dispatchViewerExpansions admits waiting opens in arrival order under jobsMu.
func (m *Manager) dispatchViewerExpansions(pluginID string) {
	queue := m.viewerExpansions[pluginID]
	if len(queue) == 0 {
		return
	}
	active := 0
	prefix := pluginID + "|expand|"
	m.jobs.Range(func(k, v any) bool {
		job := v.(*actionJob)
		if strings.HasPrefix(k.(string), prefix) && job.viewerExpansion && job.snapshot().State == "running" {
			active++
		}
		return true
	})
	remaining := queue[:0]
	for _, entry := range queue {
		if entry.ctx.Err() != nil {
			continue
		}
		if active >= interactiveExpandConcurrency {
			remaining = append(remaining, entry)
			continue
		}
		entry.job.mu.Lock()
		if entry.job.status.State != "queued" || entry.ctx.Err() != nil {
			entry.job.mu.Unlock()
			continue
		}
		entry.job.status.State = "running"
		entry.job.status.Started = time.Now().UTC()
		entry.job.mu.Unlock()
		close(entry.admitted)
		active++
	}
	clear(queue[len(remaining):])
	if len(remaining) == 0 {
		delete(m.viewerExpansions, pluginID)
	} else {
		m.viewerExpansions[pluginID] = remaining
	}
}

func (m *Manager) signalExpandCapacity(pluginID string) {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	m.dispatchViewerExpansions(pluginID)
	if changed := m.expandCapacity[pluginID]; changed != nil {
		delete(m.expandCapacity, pluginID)
		close(changed)
	}
}

// StartExpandJobPriority reserves independent capacity for viewer expansions.
// Background expansions share the action pool and yield admission while a
// viewer expansion is running. Both paths use the same container dedup key.
func (m *Manager) StartExpandJobPriority(pluginID, routePath, dedupKey string, interactive bool, fn func(ctx context.Context, run *ExpandJobRunner) error, afterFinish func()) (bool, error) {
	if m == nil {
		return false, ErrUnavailable
	}
	expandPrefix := pluginID + "|expand|"
	key := expandPrefix + dedupKey
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	if m.joinExpandJob(key, interactive) {
		return false, nil
	}
	resolverPrefix := pluginID + "|resolver|"
	hostPrefix := pluginID + "|host|"
	var activeAction int
	var viewerDemand bool
	m.jobs.Range(func(k, v any) bool {
		ks := k.(string)
		if !strings.HasPrefix(ks, pluginID+"|") || strings.HasPrefix(ks, resolverPrefix) || strings.HasPrefix(ks, hostPrefix) {
			return true
		}
		job := v.(*actionJob)
		if job.snapshot().State != "running" {
			return true
		}
		if strings.HasPrefix(ks, expandPrefix) && job.interactive.Load() {
			viewerDemand = true
		}
		if !job.viewerExpansion {
			activeAction++
		}
		return true
	})
	if interactive && len(m.viewerExpansions[pluginID]) >= maxQueuedViewerExpansions {
		return false, ErrJobsBusy
	}
	if !interactive && (viewerDemand || activeAction >= ActionJobConcurrency) {
		if m.expandCapacity == nil {
			m.expandCapacity = make(map[string]chan struct{})
		}
		changed := m.expandCapacity[pluginID]
		if changed == nil {
			changed = make(chan struct{})
			m.expandCapacity[pluginID] = changed
		}
		return false, &ExpandJobBusyError{
			JobsBusyError: core.JobsBusyError{Message: "Container expansion is waiting for other jobs to finish."},
			Retry:         changed,
		}
	}
	m.pruneJobHistory(pluginID, key, routePath)
	started := time.Now().UTC()
	if m.now != nil {
		started = m.now()
	}
	ceilings := m.runtimeCeilings(pluginID)
	parent, done, admitted := m.deps.Background.Enter(context.Background())
	if !admitted {
		return false, context.Canceled
	}
	waiting, cancel := context.WithCancel(parent)
	j := &actionJob{
		viewerExpansion: interactive,
		cancel:          cancel,
		done:            make(chan struct{}),
		status: ActionJobStatus{
			Path:         routePath,
			State:        "running",
			Started:      started,
			TotalLimitMS: ceilings.deadline.Milliseconds(),
			AttemptLimit: ActionJobAttempts,
		},
	}
	j.interactive.Store(interactive)
	var admittedViewer chan struct{}
	if interactive {
		j.status.State = "queued"
		admittedViewer = make(chan struct{})
		if m.viewerExpansions == nil {
			m.viewerExpansions = make(map[string][]queuedViewerExpansion)
		}
		m.viewerExpansions[pluginID] = append(m.viewerExpansions[pluginID], queuedViewerExpansion{j, admittedViewer, waiting})
	}
	m.jobs.Store(key, j)
	m.dispatchViewerExpansions(pluginID)
	go func() {
		defer done()
		defer m.signalExpandCapacity(pluginID)
		defer cancel()
		defer close(j.done)
		if afterFinish != nil {
			defer afterFinish()
		}
		if admittedViewer != nil {
			select {
			case <-admittedViewer:
			case <-waiting.Done():
			}
			if waiting.Err() != nil {
				j.finish("canceled", "")
				return
			}
		}
		ctx, stop := context.WithTimeout(waiting, ceilings.deadline)
		defer stop()
		err := fn(ctx, &ExpandJobRunner{m: m, pluginID: pluginID, job: j})
		if err != nil {
			state := "error"
			if ctx.Err() == context.Canceled {
				state = "canceled"
			}
			if ctx.Err() == context.DeadlineExceeded {
				err = fmt.Errorf("job reached its total time limit of %s", ceilings.deadline)
			}
			reason := m.store.redactKnown(context.Background(), pluginID, err.Error())
			j.finish(state, reason)
			m.log.Warn("plugins: expand job", "plugin", pluginID, "job", routePath, "err", reason)
			if j.snapshot().State == "error" {
				durMS := max(time.Since(started).Milliseconds(), int64(0))
				m.emitBusEvent(events.EventPluginJobFailed, pluginID, events.PluginJobFailedPayload{
					PluginID:   pluginID,
					Name:       m.pluginDisplayName(context.Background(), pluginID),
					Job:        routePath,
					Kind:       "expand",
					Error:      reason,
					DurationMS: durMS,
				}, false)
			}
		} else {
			j.finish("done", "")
		}
	}()
	return true, nil
}

// QueueViewJob admits a job requested by a successful view of this plugin.
// It shares the action runner's same-plugin deduplication and resource limits.
func (m *Manager) QueueViewJob(pluginID string, body json.RawMessage) {
	if len(body) > 1<<20 {
		return
	}
	var answer struct {
		Job string `json:"job"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return
	}
	name, ok := strings.CutPrefix(answer.Job, "/ether/job/")
	if !ok || !validViewJobName(name) {
		return
	}
	if _, err := m.startPluginJob(pluginID, body, nil, "", true); err != nil {
		m.log.Debug("plugins: view job deferred", "plugin", pluginID, "err", err)
	}
}

// PrepareOpenedKind joins or starts the declared library job. The caller owns
// a background context and uses completion to request a cached pull sync.
func (m *Manager) PrepareOpenedKind(ctx context.Context, pluginID, name string) bool {
	if m == nil || !validViewJobName(name) {
		return false
	}
	body, err := json.Marshal(struct {
		Job string `json:"job"`
	}{Job: "/ether/job/" + name})
	if err != nil {
		return false
	}
	job, err := m.startPluginJob(pluginID, body, nil, "", true)
	if err != nil || job == nil {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-job.done:
		return job.snapshot().State == "done"
	}
}

func validViewJobName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i, ch := range name {
		if ch >= 'a' && ch <= 'z' || i > 0 && (ch >= '0' && ch <= '9' || ch == '-') {
			continue
		}
		return false
	}
	return true
}

// startActionJob runs background work requested by a plugin view.
func (m *Manager) startActionJob(pluginID string, body json.RawMessage) error {
	_, err := m.startResolverJob(pluginID, body, nil, "")
	return err
}

func (m *Manager) startResolverJob(pluginID string, body, initial json.RawMessage, suffix string) (*actionJob, error) {
	return m.startJob(pluginID, body, initial, suffix, false, false)
}

func (m *Manager) startPluginJob(pluginID string, body, initial json.RawMessage, suffix string, viewDemand bool) (*actionJob, error) {
	return m.startJob(pluginID, body, initial, suffix, false, viewDemand)
}

// startJob shares route deduplication and the action job cap between scheduled
// and manual work. Only the owner action handler can promote a background job;
// a viewer opening a view may promote its bounded preparation job.
func (m *Manager) startJob(pluginID string, body, initial json.RawMessage, suffix string, interactive, viewDemand bool) (*actionJob, error) {
	var out struct {
		Job   string          `json:"job"`
		Label json.RawMessage `json:"label"`
	}
	if json.Unmarshal(body, &out) != nil || out.Job == "" {
		return nil, nil
	}
	path := out.Job
	if !strings.HasPrefix(path, "/ether/job/") {
		path = "/ether/job/" + strings.TrimPrefix(path, "/")
	}
	if len(path) > 256 || strings.Contains(path, "..") || strings.ContainsAny(path, "?#\\") {
		return nil, nil
	}
	var label string
	_ = json.Unmarshal(out.Label, &label)
	label = strings.TrimSpace(label)
	if len(label) > jobLabelLimit {
		label = ""
	}
	key := pluginID + "|" + path
	if suffix != "" {
		key = pluginID + "|resolver" + suffix
	}
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	if _, stable := m.RuntimeEpoch(pluginID); !stable {
		return nil, ErrBusy
	}
	if old, ok := m.jobs.Load(key); ok && old.(*actionJob).snapshot().State == "running" {
		job := old.(*actionJob)
		foreground := job.interactive.Load() || job.viewDemand.Load()
		if interactive {
			job.interactive.Store(true)
		}
		if viewDemand {
			job.viewDemand.Store(true)
		}
		if !foreground && (interactive || viewDemand) {
			close(job.promoted)
		}
		return job, nil
	}
	isResolver := suffix != ""
	resolverPrefix := pluginID + "|resolver|"
	hostPrefix := pluginID + "|host|"
	activeAction, activeResolver := 0, 0
	m.jobs.Range(func(k, v any) bool {
		ks := k.(string)
		if !strings.HasPrefix(ks, pluginID+"|") {
			return true
		}
		s := v.(*actionJob).snapshot()
		if s.Code == frontendPreparationWaitCode {
			return true
		}
		if s.State == "running" {
			if strings.HasPrefix(ks, resolverPrefix) {
				activeResolver++
			} else if !strings.HasPrefix(ks, hostPrefix) && !v.(*actionJob).viewerExpansion {
				activeAction++
			}
		}
		return true
	})
	if !isResolver && activeAction >= ActionJobConcurrency {
		return nil, fmt.Errorf("two background jobs are already running; wait for one to finish")
	}
	if isResolver && activeResolver >= ResolverJobConcurrency {
		msg := "Four playback preparation jobs are already running; wait for one to finish."
		refusedKey := pluginID + "|resolver:refused|" + path
		m.pruneJobHistory(pluginID, refusedKey, path)
		done := make(chan struct{})
		close(done)
		started := time.Now().UTC()
		if m.now != nil {
			started = m.now()
		}
		m.jobs.Store(refusedKey, &actionJob{
			cancel: func() {},
			done:   done,
			status: ActionJobStatus{
				Path:         path,
				Label:        label,
				State:        "error",
				Error:        msg,
				Started:      started,
				TotalLimitMS: m.runtimeCeilings(pluginID).deadline.Milliseconds(),
				AttemptLimit: ActionJobAttempts,
			},
		})
		m.log.Warn("plugins: resolver job refused", "plugin", pluginID, "job", path, "err", msg)
		return nil, &core.JobsBusyError{Message: msg}
	}
	if old, ok := m.jobs.Load(key); ok {
		status := old.(*actionJob).snapshot()
		if status.Code == pluginUpdateJobCode {
			// Preserve the stopped run when the replacement reuses its dedup key.
			m.jobs.Store(fmt.Sprintf("%s|history|%d", key, status.Started.UnixNano()), old)
			m.jobs.Delete(key)
		}
	}
	m.pruneJobHistory(pluginID, key, path)
	parent, done, admitted := m.deps.Background.Enter(context.Background())
	if !admitted {
		return nil, context.Canceled
	}
	ctx, cancel := context.WithTimeout(parent, m.runtimeCeilings(pluginID).deadline)
	j := &actionJob{cancel: cancel, done: make(chan struct{}), promoted: make(chan struct{}), status: ActionJobStatus{Path: path, Label: label, State: "running", Started: time.Now().UTC(), TotalLimitMS: m.runtimeCeilings(pluginID).deadline.Milliseconds(), AttemptLimit: ActionJobAttempts}}
	j.interactive.Store(interactive || isResolver)
	j.viewDemand.Store(viewDemand)
	m.jobs.Store(key, j)
	go func() {
		defer done()
		if !isResolver {
			defer m.signalExpandCapacity(pluginID)
		}
		defer cancel()
		defer close(j.done)
		redact := func(s string) string {
			if m == nil || m.store == nil {
				return logredact.String(s)
			}
			return m.store.redactKnown(context.Background(), pluginID, s)
		}
		// A manual action may promote an already queued run of the same route.
		// Check its priority again while waiting and before dispatching each step.
		busy := func() bool {
			return !j.interactive.Load() && !j.viewDemand.Load() && m.deps.Busy != nil && m.deps.Busy()
		}
		err := runActionJobWithHook(ctx, j, ActionJobAttempts, func(ctx context.Context, token json.RawMessage) (Response, error) {
			for busy() {
				timer := time.NewTimer(time.Second)
				select {
				case <-timer.C:
				case <-j.promoted:
				case <-ctx.Done():
				}
				timer.Stop()
				if err := ctx.Err(); err != nil {
					return Response{}, err
				}
			}
			if err := ctx.Err(); err != nil {
				return Response{}, err
			}
			payload := map[string]json.RawMessage{}
			_ = json.Unmarshal(initial, &payload)
			if payload == nil {
				payload = map[string]json.RawMessage{}
			}
			if len(token) > 0 {
				payload["continuation"] = token
			}
			encoded, _ := json.Marshal(payload)
			callCtx := ctx
			viewing := j.viewDemand.Load()
			foreground := j.interactive.Load() || viewing
			if viewing {
				var cancelStep context.CancelFunc
				callCtx, cancelStep = context.WithTimeout(callCtx, viewJobStepLimit)
				defer cancelStep()
			} else if !foreground {
				callCtx = WithBackgroundCall(callCtx)
			}
			req := Request{Method: "POST", Path: path, Body: encoded, Foreground: foreground}
			if foreground {
				return m.Call(callCtx, pluginID, req)
			}
			// Give the background step a disposable, lowered-priority OS
			// thread. The coordinator and any promoted steps run normally.
			type result struct {
				response Response
				err      error
			}
			finished := make(chan result)
			go func() {
				runtime.LockOSThread()
				hoststat.LowerWorkerPriority()
				response, err := m.Call(callCtx, pluginID, req)
				finished <- result{response, err}
			}()
			r := <-finished
			return r.response, r.err
		}, nil, redact)
		if err != nil {
			state := "error"
			if ctx.Err() == context.Canceled {
				state = "canceled"
			}
			if ctx.Err() == context.DeadlineExceeded {
				err = fmt.Errorf("job reached its total time limit of %s", m.runtimeCeilings(pluginID).deadline)
			}
			reason := m.store.redactKnown(context.Background(), pluginID, err.Error())
			j.finish(state, reason)
			m.log.Warn("plugins: action job", "plugin", pluginID, "job", path, "err", reason)
			if j.snapshot().State == "error" {
				kind := "action"
				if isResolver {
					kind = "resolver"
				}
				durMS := max(time.Since(j.snapshot().Started).Milliseconds(), int64(0))
				m.emitBusEvent(events.EventPluginJobFailed, pluginID, events.PluginJobFailedPayload{
					PluginID:   pluginID,
					Name:       m.pluginDisplayName(context.Background(), pluginID),
					Job:        path,
					Kind:       kind,
					Error:      reason,
					DurationMS: durMS,
				}, false)
			}
		} else {
			j.finish("done", "")
		}
	}()
	return j, nil
}

// runActionJob treats an absent continuation flag as completion for existing
// one-call jobs. Explicit failures and non-success HTTP responses always stop.
func runActionJob(ctx context.Context, j *actionJob, attempts int, call func(context.Context, json.RawMessage) (Response, error)) error {
	return runActionJobWithHook(ctx, j, attempts, call, nil, nil)
}

func runActionJobWithHook(ctx context.Context, j *actionJob, attempts int, call func(context.Context, json.RawMessage) (Response, error), onStep func(json.RawMessage) error, redact func(string) string) error {
	var token json.RawMessage
	for n := 0; n < attempts; n++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("job stopped: %w", err)
		}
		j.mu.Lock()
		j.status.Attempts++
		j.mu.Unlock()
		resp, err := call(ctx, token)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("job stopped: %w", err)
		}
		if resp.Status < 200 || resp.Status >= 300 {
			return formatJobHTTPError(resp.Status, resp.Body, redact)
		}
		var step struct {
			ContinueInMS *int64          `json:"continueInMs"`
			Continuation json.RawMessage `json:"continuation"`
			Progress     string          `json:"progress"`
			Done         bool            `json:"done"`
			Failed       string          `json:"failed"`
		}
		if len(resp.Body) > 0 {
			if err = json.Unmarshal(resp.Body, &step); err != nil {
				return fmt.Errorf("invalid job response: %w", err)
			}
		}
		if len(step.Progress) > 1024 {
			return fmt.Errorf("job progress exceeds 1024 bytes")
		}
		j.mu.Lock()
		if step.Progress != "" {
			j.status.Progress = step.Progress
		}
		j.mu.Unlock()
		if step.Failed != "" {
			return fmt.Errorf("job failed: %.1024s", step.Failed)
		}
		if onStep != nil && len(resp.Body) > 0 {
			if err := onStep(resp.Body); err != nil {
				return err
			}
		}
		if step.Done || step.ContinueInMS == nil {
			return nil
		}
		if *step.ContinueInMS < 0 || *step.ContinueInMS > 300000 {
			return fmt.Errorf("continueInMs must be between 0 and 300000")
		}
		if len(step.Continuation) > 64<<10 {
			return fmt.Errorf("job continuation exceeds 64 KiB")
		}
		token = step.Continuation
		if n+1 == attempts {
			break
		}
		timer := time.NewTimer(max(actionJobMinDelay, time.Duration(*step.ContinueInMS)*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("job stopped: %w", ctx.Err())
		case <-timer.C:
		}
	}
	return fmt.Errorf("job reached its limit of %d calls", attempts)
}

// summarizeJobErrorBody extracts a bounded, single-line, secret-redacted
// summary from a non-2xx plugin job response body (preferring a structured
// message field when present). Redaction runs before truncation so a secret
// straddling the truncation boundary is never partially exposed (#768).
func summarizeJobErrorBody(body json.RawMessage, redact func(string) string) string {
	raw := unwrapJSONStringBody(body)
	if len(raw) == 0 {
		return ""
	}
	const maxInspectBytes = 64 << 10
	if len(raw) > maxInspectBytes {
		raw = textclip.Bytes(raw, maxInspectBytes)
	}
	var text string
	var env struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Failed  string          `json:"failed"`
	}
	if json.Unmarshal(raw, &env) == nil {
		var errStr string
		if len(env.Error) > 0 {
			var errObj struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(env.Error, &errObj) == nil && strings.TrimSpace(errObj.Message) != "" {
				text = errObj.Message
			} else {
				_ = json.Unmarshal(env.Error, &errStr)
			}
		}
		if text == "" && strings.TrimSpace(env.Message) != "" {
			text = env.Message
		}
		if text == "" && strings.TrimSpace(env.Failed) != "" {
			text = env.Failed
		}
		if text == "" && strings.TrimSpace(errStr) != "" {
			text = errStr
		}
	}
	if text == "" {
		if scrubbed := redactJSON(raw); scrubbed != "" {
			text = scrubbed
		} else {
			text = string(raw)
		}
	}
	if redact != nil {
		text = redact(text)
	}
	text = logredact.String(text)
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	return truncate(text, jobErrorBodyLimit)
}

func formatJobHTTPError(status int, body json.RawMessage, redact func(string) string) error {
	if summary := summarizeJobErrorBody(body, redact); summary != "" {
		return fmt.Errorf("job returned HTTP %d: %s", status, summary)
	}
	return fmt.Errorf("job returned HTTP %d", status)
}

func (m *Manager) cancelActionJobs(id string) {
	m.stopActionJobs(id, nil)
}

// stopActionJobs cancels this runtime's work. A committed update supplies the
// replacement record so only schedules still available after the update are retried.
func (m *Manager) stopActionJobs(id string, replacement *Record) []string {
	updating := replacement != nil
	recurring := map[string]bool{}
	if updating {
		if replacement.Enabled && replacement.Manifest.Ether != nil && m.mayRunJobs(*replacement) {
			for _, entry := range replacement.Manifest.Ether.Schedule {
				if entry.Call != "/ether/feeds" {
					recurring[entry.Call] = true
				}
			}
		}
		m.jobsMu.Lock()
		defer m.jobsMu.Unlock()
	}
	var flights []*scheduleFlight
	var retry []string
	restarts := map[*actionJob]bool{}
	m.mu.Lock()
	for k, f := range m.scheduleInFlight {
		if id == "" || strings.HasPrefix(k, id+"|") {
			flights = append(flights, f)
			if updating {
				if recurring[strings.TrimPrefix(k, id+"|")] {
					retry = append(retry, k)
				}
			} else {
				delete(m.scheduleInFlight, k)
			}
		}
	}
	for k, j := range m.scheduleJobs {
		if id == "" || strings.HasPrefix(k, id+"|") {
			if !updating || j.snapshot().State != "running" {
				delete(m.scheduleJobs, k)
			} else if recurring[strings.TrimPrefix(k, id+"|")] {
				retry = append(retry, k)
				restarts[j] = true
			}
		}
	}
	m.mu.Unlock()
	m.jobs.Range(func(k, v any) bool {
		if id == "" || strings.HasPrefix(k.(string), id+"|") {
			j := v.(*actionJob)
			if updating {
				j.mu.Lock()
				var retryPath string
				if j.status.Code != frontendPreparationWaitCode &&
					(j.status.State == "running" || j.status.State == "queued") {
					j.status.Code = pluginUpdateJobCode
					if recurring[j.status.Path] {
						retryPath = j.status.Path
					}
					j.status.ResumesAfterUpdate = restarts[j] || retryPath != ""
				}
				j.mu.Unlock()
				if retryPath != "" {
					retry = append(retry, id+"|"+retryPath)
				}
			}
			j.cancel()
		}
		return true
	})
	for _, f := range flights {
		f.cancel()
	}
	return retry
}

func (m *Manager) requeueScheduledJobs(keys []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range keys {
		m.nextRun[key] = time.Time{}
	}
}

func (m *Manager) handleActionJobs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	record, err := m.Get(r.Context(), id)
	if err != nil {
		m.fail(w, err)
		return
	}
	names := map[string]string{}
	if record.Manifest.Ether != nil {
		for _, entry := range record.Manifest.Ether.Schedule {
			names[entry.Call] = entry.Name
		}
	}
	jobs := []ActionJobStatus{}
	resolveLabel := sync.OnceValue(func() func(string) (string, bool) {
		return m.ResolveTextFunc(r.Context(), id, r.URL.Query().Get("locale"))
	})
	m.jobs.Range(func(k, v any) bool {
		if strings.HasPrefix(k.(string), id+"|") {
			s := v.(*actionJob).snapshot()
			if s.Code == frontendPreparationWaitCode {
				s.Label = frontend.PluginPreparationLabel(r.Header.Get("Accept-Language"))
			} else {
				name := names[s.scheduleCall]
				if name == "" {
					name = names[s.Path]
				}
				if name == "" {
					name = s.Label
				}
				route := strings.TrimPrefix(strings.TrimPrefix(s.Path, "/ether/job/"), "/ether/")
				fallback := strings.Join(strings.FieldsFunc(route, func(r rune) bool {
					return r == '-' || r == '_' || r == '/'
				}), " ")
				if initial, size := utf8.DecodeRuneInString(fallback); size > 0 {
					fallback = string(unicode.ToUpper(initial)) + fallback[size:]
				}
				if strings.HasPrefix(name, "$t:") {
					s.Label = ResolveTextValue(name, fallback, resolveLabel())
				} else {
					s.Label = ResolveTextValue(name, fallback, nil)
				}
				s.Label = truncate(m.store.redactKnown(r.Context(), id, s.Label), jobLabelLimit)
			}
			s.Progress = m.store.redactKnown(r.Context(), id, s.Progress)
			s.Outcome = m.store.redactKnown(r.Context(), id, s.Outcome)
			s.Error = m.store.redactKnown(r.Context(), id, s.Error)
			jobs = append(jobs, s)
		}
		return true
	})
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].Started.After(jobs[j].Started) })
	writeJSON(w, http.StatusOK, jobs)
}
func (m *Manager) handleCancelActionJob(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "invalid", "The request was not understood.", nil)
		return
	}
	m.jobs.Range(func(k, v any) bool {
		if strings.HasPrefix(k.(string), r.PathValue("id")+"|") && v.(*actionJob).snapshot().Path == req.Path {
			v.(*actionJob).cancel()
		}
		return true
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
