package diagnostics

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"
)

var (
	ErrNotFound     = errors.New("diagnostics: not found")
	ErrStaleDevice  = errors.New("diagnostics: stale device")
	ErrTooMany      = errors.New("diagnostics: too many captures")
	ErrNotRecording = errors.New("diagnostics: not recording")
)

type Recorder struct {
	mu          sync.Mutex
	deps        Deps
	ring        []Event
	head        int
	n           int
	ringWritten uint64
	coalesce    map[string]int
	devices     map[string]*device
	devOrder    []string
	sessions    map[string]string
	sesOrder    []string
	captures    map[string]*capture
	samples     int
	history     requestHistory
	// testArchiveLimit, when set, replaces the archive byte caps. Production
	// leaves it zero. Tests use it to force a budget drop.
	testArchiveLimit int
}

type device struct {
	info                                              DeviceInfo
	viewerID                                          int64
	viewerAt                                          time.Time
	nameAt, modelAt, productAt, versionAt, platformAt time.Time
	failureAt                                         time.Time
}

type capture struct {
	fromClient         bool
	id                 string
	owner              [32]byte
	deviceKey          string
	confirmed          bool
	category           string
	note               string
	titles             bool
	users              bool
	addrs              bool
	started            time.Time
	deadline           time.Time
	finished           time.Time
	retainUntil        time.Time
	state              string
	discover           []DeviceInfo
	discoveryRingStart uint64
	discoveryTruncated bool
	gaps               []Gap
	uncorrelated       int
	zip                []byte
	autoFinished       bool
	building           bool
	deviceSnap         DeviceInfo
	viewerID           int64
	ev                 []Event
	evHead             int
	evN                int
	coal               map[string]int
	dropped            int
	droppedN           int
	boundaryN          int
	frozen             bool
	sealedFiles        []string
	sealedIdentity     *IdentityPreview
	history            []historyEntry
}

// New records observations in memory. A nil clock uses time.Now.
func New(deps Deps) *Recorder {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Recorder{
		deps:     deps,
		ring:     make([]Event, maxEvents),
		coalesce: map[string]int{},
		devices:  map[string]*device{},
		sessions: map[string]string{},
		captures: map[string]*capture{},
	}
}

func (r *Recorder) now() time.Time { return r.deps.Now().UTC() }

// Recording reports whether request capture is needed. No response bodies are
// sampled while there is no owner-initiated recording.
func (r *Recorder) Recording() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recordingLocked(r.now())
}

func (r *Recorder) recordingLocked(at time.Time) bool {
	for _, c := range r.captures {
		if c.state == "recording" && at.Before(c.deadline) {
			return true
		}
	}
	return false
}

// BeginSample bounds concurrent response buffers and restricts them to the
// selected device, or to discovery while no device has been selected.
func (r *Recorder) BeginSample(key string) bool {
	key, _ = boundKey(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	if key == "" || r.samples >= 8 {
		return false
	}
	for _, c := range r.captures {
		if c.state == "recording" && r.now().Before(c.deadline) && (!c.confirmed || c.deviceKey == key) {
			r.samples++
			return true
		}
	}
	return false
}

func (r *Recorder) EndSample() { r.mu.Lock(); r.samples--; r.mu.Unlock() }

func (r *Recorder) secretUses() []secretUse {
	if r.deps.Secrets == nil {
		return nil
	}
	uses, _ := prepareSecrets(r.deps.Secrets())
	return uses
}

// Observe retains one bounded event. Ordinary device sightings update the
// device table and do not take a ring slot.
func (r *Recorder) Observe(e Event) {
	if e.Time.IsZero() {
		e.Time = r.now()
	}
	h, hasHistory := playbackHistory(e)
	e = boundEvent(e, r.secretUses())
	e.hasHistory = hasHistory
	r.mu.Lock()
	defer r.mu.Unlock()
	if hasHistory {
		r.history.append(h)
	}
	now := r.now()
	r.pruneDevicesLocked(now)
	if e.DeviceKey != "" {
		r.touchDeviceLocked(e, now)
	}
	if (e.Kind == KindEncoderStarted || e.Kind == KindEncoderFailed) && e.DeviceKey == "" && e.SessionKey != "" {
		if dev, ok := r.sessions[e.SessionKey]; ok && r.devices[dev] != nil {
			e.DeviceKey = dev
			e.Uncorrelated = false
		}
	}
	if e.SessionKey != "" && e.DeviceKey != "" {
		r.rememberSessionLocked(e.SessionKey, e.DeviceKey, now)
	}
	r.noteDiscoveryLocked(e, now)
	r.fanoutLocked(e)
	if e.Kind == KindDevice {
		return
	}
	if mergeEvent(r.ring, r.coalesce, e) {
		return
	}
	r.appendLocked(e)
}

// ObservePlayback keeps lightweight request evidence for playback that was
// outside a recording when the middleware observed it.
func (r *Recorder) ObservePlayback(e Event) {
	if e.Time.IsZero() {
		e.Time = r.now()
	}
	h, ok := playbackHistory(e)
	if !ok {
		return
	}
	r.mu.Lock()
	r.history.append(h)
	key, _ := boundKey(e.DeviceKey)
	d := r.devices[key]
	needSighting := key != "" && (d == nil || d.viewerID != e.ViewerID ||
		!d.info.LastSeen.Add(deviceRecent).After(h.at))
	// Record may have been pressed since the middleware checked. Deliver
	// the same request facts to any capture that has already started.
	if r.recordingLocked(h.at) {
		fact := h.event()
		fact.hasHistory = true
		fact.DeviceKey = key
		fact.playbackRoute = PlaybackTrafficRoute(fact.Protocol, fact.Route)
		r.fanoutLocked(fact)
		r.appendLocked(fact)
	}
	r.mu.Unlock()
	if needSighting {
		r.Observe(Event{
			Time: e.Time, Kind: KindDevice, DeviceKey: e.DeviceKey, ViewerID: e.ViewerID,
			DeviceName: e.DeviceName, Model: e.Model, Product: e.Product, Platform: e.Platform, AppVersion: e.AppVersion,
		})
	}
}

func (r *Recorder) touchDeviceLocked(e Event, now time.Time) {
	d := r.devices[e.DeviceKey]
	if d == nil {
		if len(r.devices) >= maxDevices {
			for i, key := range r.devOrder {
				if !r.capturingDeviceLocked(key, now) {
					if e.Time.Before(r.devices[key].info.LastSeen) {
						return
					}
					r.devOrder = slices.Delete(r.devOrder, i, i+1)
					r.dropDeviceLocked(key)
					break
				}
			}
		}
		d = &device{info: DeviceInfo{ID: devicePublicID(e.DeviceKey)}}
		r.devices[e.DeviceKey] = d
	}
	if !e.Time.Before(d.info.LastSeen) {
		d.info.LastSeen = e.Time
		r.devOrder = refreshRecency(r.devOrder, e.DeviceKey)
		// Persisted sightings may arrive after more recent in-memory traffic.
		if n := len(r.devOrder); n > 1 && e.Time.Before(r.devices[r.devOrder[n-2]].info.LastSeen) {
			slices.SortStableFunc(r.devOrder, func(a, b string) int {
				return r.devices[a].info.LastSeen.Compare(r.devices[b].info.LastSeen)
			})
		}
	}
	updateDeviceField(&d.viewerID, &d.viewerAt, e.ViewerID, e.Time)
	updateDeviceField(&d.info.Name, &d.nameAt, e.DeviceName, e.Time)
	updateDeviceField(&d.info.Model, &d.modelAt, e.Model, e.Time)
	updateDeviceField(&d.info.Product, &d.productAt, e.Product, e.Time)
	updateDeviceField(&d.info.Version, &d.versionAt, e.AppVersion, e.Time)
	updateDeviceField(&d.info.Platform, &d.platformAt, e.Platform, e.Time)

	if e.Kind == KindEncoderFailed || e.Kind == KindSourceRejected || (e.Kind == KindMediaRequest && e.Status >= 400) {
		updateDeviceField(&d.info.SuggestedKind, &d.failureAt, string(e.Kind), e.Time)
	}
}

func updateDeviceField[T comparable](current *T, seen *time.Time, value T, at time.Time) {
	var zero T
	if value != zero && !at.Before(*seen) {
		*current, *seen = value, at
	}
}

// The number of selected devices is limited by maxCaptures, below maxDevices.
func (r *Recorder) capturingDeviceLocked(key string, now time.Time) bool {
	for _, c := range r.captures {
		if c.confirmed && c.deviceKey == key && c.state == "recording" && inWindow(now, c.started, c.deadline) {
			return true
		}
	}
	return false
}

func refreshRecency(order []string, key string) []string {
	if i := slices.Index(order, key); i >= 0 {
		order = slices.Delete(order, i, i+1)
	}
	return append(order, key)
}

func (r *Recorder) rememberSessionLocked(session, device string, now time.Time) {
	if _, exists := r.sessions[session]; !exists && len(r.sessions) >= maxSessions {
		// Prefer a session outside the active captures. If every session
		// belongs to a selected device, replace the least recently used.
		oldest := 0
		for i, key := range r.sesOrder {
			if !r.capturingDeviceLocked(r.sessions[key], now) {
				oldest = i
				break
			}
		}
		delete(r.sessions, r.sesOrder[oldest])
		r.sesOrder = slices.Delete(r.sesOrder, oldest, oldest+1)
	}
	r.sessions[session] = device
	r.sesOrder = refreshRecency(r.sesOrder, session)
}

func inWindow(at, from, until time.Time) bool {
	return !at.Before(from) && at.Before(until)
}

func (r *Recorder) noteDiscoveryLocked(e Event, now time.Time) {
	if e.DeviceKey == "" {
		return
	}
	d := r.devices[e.DeviceKey]
	if d == nil {
		return
	}
	info := d.info
	for _, c := range r.captures {
		if c.state != "recording" || c.confirmed || !now.Before(c.deadline) || !inWindow(e.Time, c.started, c.deadline) {
			continue
		}
		found := false
		for i := range c.discover {
			if c.discover[i].ID == info.ID {
				c.discover[i] = info
				found = true
				break
			}
		}
		if !found && len(c.discover) < maxDiscovery {
			c.discover = append(c.discover, info)
		}
	}
}

// Measure from the first sample so a series of frequent polls cannot
// keep extending a single bucket. Older arrivals start their own bucket.
func canMergeEvent(cur, e Event) bool {
	delta := e.Time.Sub(cur.Time)
	return delta >= 0 && delta <= coalesceWindow
}

func mergeEvent(events []Event, index map[string]int, e Event) bool {
	key := coalesceKey(e)
	idx, ok := index[key]
	if !ok || !canMergeEvent(events[idx], e) {
		return false
	}
	cur := &events[idx]
	cur.Repeat++
	cur.Bytes += e.Bytes
	if e.Time.After(cur.Until) {
		cur.Until = e.Time
	}
	return true
}

func forgetEvent(index map[string]int, events []Event, idx int) {
	key := coalesceKey(events[idx])
	if current, ok := index[key]; ok && current == idx {
		delete(index, key)
	}
}

func (r *Recorder) appendLocked(e Event) {
	if e.Until.IsZero() {
		e.Until = e.Time
	}
	if r.n == maxEvents {
		forgetEvent(r.coalesce, r.ring, r.head)
	}
	r.ring[r.head] = e
	if key := coalesceKey(e); key != "" {
		r.coalesce[key] = r.head
	}
	r.ringWritten++
	r.head = (r.head + 1) % maxEvents
	if r.n < maxEvents {
		r.n++
	}
}

func (r *Recorder) eachLocked(fn func(Event)) {
	if r.n == 0 {
		return
	}
	start := r.head - r.n
	if start < 0 {
		start += maxEvents
	}
	for i := 0; i < r.n; i++ {
		fn(r.ring[(start+i)%maxEvents])
	}
}

// RefreshDevices restores recent playback sightings without replaying them as
// capture events or refreshing their original timestamps.
func (r *Recorder) RefreshDevices(ctx context.Context) error {
	if r.deps.RecentPlaybackDevices == nil {
		return nil
	}
	events, err := r.deps.RecentPlaybackDevices(ctx, r.now().Add(-deviceRecent), maxDevices)
	if err != nil || len(events) == 0 {
		return err
	}
	uses := r.secretUses()
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.pruneDevicesLocked(now)
	for _, e := range events {
		e = boundEvent(e, uses)
		if e.DeviceKey != "" && e.Time.Add(deviceRecent).After(now) {
			r.touchDeviceLocked(e, now)
		}
	}
	return nil
}

// Devices returns device cards seen within deviceRecent. Ids are opaque.
func (r *Recorder) Devices() []DeviceInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.pruneDevicesLocked(now)
	out := make([]DeviceInfo, 0, len(r.devOrder))
	for _, k := range r.devOrder {
		if d := r.devices[k]; d.info.LastSeen.Add(deviceRecent).After(now) {
			out = append(out, d.info)
		}
	}
	return out
}

func (r *Recorder) Start(token string, in StartIn) (CaptureView, error) {
	if token == "" {
		return CaptureView{}, ErrNotFound
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expireLocked()
	recording := 0
	active := 0
	var oldestFinished *capture
	for _, c := range r.captures {
		switch c.state {
		case "recording":
			recording++
			active++
		case "finished":
			active++
			if !c.building && (oldestFinished == nil || c.started.Before(oldestFinished.started)) {
				oldestFinished = c
			}
		}
	}
	if recording >= maxCaptures {
		return CaptureView{}, ErrTooMany
	}
	if active >= maxCaptures && oldestFinished == nil {
		return CaptureView{}, ErrTooMany
	}
	var deviceKey string
	confirmed := false
	if in.DeviceID != "" {
		key, ok := r.deviceKeyLocked(in.DeviceID)
		if !ok {
			return CaptureView{}, ErrStaleDevice
		}
		deviceKey = key
		confirmed = true
	}
	id, err := newID()
	if err != nil {
		return CaptureView{}, err
	}
	now := r.now()
	c := &capture{
		id: id, owner: ownerHash(token), deviceKey: deviceKey, confirmed: confirmed,
		category: boundCategory(in.Category),
		note:     boundNote(in.Note, r.secretUses()),
		titles:   in.IncludeTitles, users: in.IncludeUsernames, addrs: in.IncludeAddresses,
		started: now, deadline: now.Add(maxDuration), state: "recording",
		history: r.history.snapshot(now),
	}
	if confirmed {
		r.rememberDeviceSnap(c)
		r.seedLocked(c, now)
	} else {
		// Remember the first ring entry that could be used after selection.
		// Entries already outside pre-roll cannot cause a coverage gap.
		c.discoveryRingStart = r.ringWritten - uint64(r.n)
		relevant := false
		r.eachLocked(func(e Event) {
			if !relevant && (e.Until.Before(c.started.Add(-preRoll)) || !e.Time.Before(c.deadline)) {
				c.discoveryRingStart++
			} else {
				relevant = true
			}
		})
	}
	if active >= maxCaptures {
		delete(r.captures, oldestFinished.id)
	}
	r.captures[id] = c
	return r.viewLocked(c), nil
}

// SelectDevice confirms a discovered or recent device. A stale id leaves the
// capture unconfirmed.
func (r *Recorder) SelectDevice(token, id, deviceID string) (CaptureView, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.ownedLocked(token, id)
	if err != nil {
		return CaptureView{}, err
	}
	if c.state != "recording" {
		return CaptureView{}, ErrNotRecording
	}
	if c.confirmed {
		return CaptureView{}, ErrNotRecording
	}
	key, ok := r.deviceKeyLocked(deviceID)
	if !ok {
		return CaptureView{}, ErrStaleDevice
	}
	c.deviceKey = key
	c.confirmed = true
	c.discover = nil
	c.discoveryTruncated = r.ringWritten-uint64(r.n) > c.discoveryRingStart
	// Rebuild using the device and viewer filters. The provisional buffer
	// may contain unrelated playback and never carries device identities.
	c.ev, c.coal = nil, nil
	c.evHead, c.evN, c.dropped, c.droppedN = 0, 0, 0, 0
	r.rememberDeviceSnap(c)
	r.seedLocked(c, r.now())
	return r.viewLocked(c), nil
}

func (r *Recorder) Get(token, id string) (CaptureView, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.ownedLocked(token, id)
	if err != nil {
		return CaptureView{}, err
	}
	if c.autoFinished && len(c.zip) == 0 && !c.building {
		if err := r.sealLocked(c, captureFlags(c)); err != nil {
			return CaptureView{}, err
		}
	}
	return r.viewLocked(c), nil
}

func (r *Recorder) Discard(token, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.ownedLocked(token, id)
	if err != nil {
		return err
	}
	delete(r.captures, c.id)
	return nil
}

// Expire finishes and seals overdue recordings even when the drawer is closed.
func (r *Recorder) Expire() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expireLocked()
	pending := make([]*capture, 0, maxCaptures)
	for _, c := range r.captures {
		if c.autoFinished && len(c.zip) == 0 && !c.building {
			pending = append(pending, c)
		}
	}
	for _, c := range pending {
		// Sealing releases the lock while it collects evidence and builds the ZIP.
		if r.captures[c.id] == c && c.autoFinished && len(c.zip) == 0 && !c.building {
			_ = r.sealLocked(c, captureFlags(c))
		}
	}
}

func (r *Recorder) expireLocked() {
	now := r.now()
	r.history.expire(now)
	for id, c := range r.captures {
		if c.state == "finished" && !c.building && !now.Before(c.retainUntil) {
			delete(r.captures, id)
			continue
		}
		if c.state == "recording" && !now.Before(c.deadline) {
			r.finishLocked(c, now)
			c.autoFinished = true
		}
	}
	r.pruneDevicesLocked(now)
}

func (r *Recorder) finishLocked(c *capture, now time.Time) {
	if c.state != "recording" || c.frozen {
		return
	}
	c.state = "finished"
	c.finished = now
	if now.After(c.deadline) {
		c.finished = c.deadline
	}
	// A delayed finish still gets a full retention window after the state transition.
	c.retainUntil = now.Add(15 * time.Minute)
	c.frozen = true
	c.coal = nil
	r.rememberDeviceSnap(c)
}

func (r *Recorder) ownedLocked(token, id string) (*capture, error) {
	r.expireLocked()
	c := r.captures[id]
	sum := ownerHash(token)
	if c == nil || subtle.ConstantTimeCompare(c.owner[:], sum[:]) != 1 {
		return nil, ErrNotFound
	}
	return c, nil
}

func (r *Recorder) deviceKeyLocked(id string) (string, bool) {
	now := r.now()
	for k, d := range r.devices {
		if d.info.ID == id && d.info.LastSeen.Add(deviceRecent).After(now) {
			return k, true
		}
	}
	return "", false
}

// dropDeviceLocked removes a device and every session still attributed to it.
// An encoder event carries no device of its own and must not follow a stale
// session onto a missing device.
func (r *Recorder) dropDeviceLocked(key string) {
	delete(r.devices, key)
	for i := 0; i < len(r.sesOrder); {
		sid := r.sesOrder[i]
		if r.sessions[sid] != key {
			i++
			continue
		}
		delete(r.sessions, sid)
		r.sesOrder = append(r.sesOrder[:i], r.sesOrder[i+1:]...)
	}
}

func (r *Recorder) pruneDevicesLocked(now time.Time) {
	for i := 0; i < len(r.devOrder); {
		k := r.devOrder[i]
		d := r.devices[k]
		if !d.info.LastSeen.Add(deviceRecent).After(now) && !r.capturingDeviceLocked(k, now) {
			r.dropDeviceLocked(k)
			r.devOrder = append(r.devOrder[:i], r.devOrder[i+1:]...)
			continue
		}
		i++
	}
}

func (r *Recorder) rememberDeviceSnap(c *capture) {
	if c == nil || c.deviceKey == "" {
		return
	}
	if d := r.devices[c.deviceKey]; d != nil && !c.fromClient {
		c.deviceSnap = d.info
		c.viewerID = d.viewerID
	}
}

func (r *Recorder) viewLocked(c *capture) CaptureView {
	end := r.now()
	if c.state == "finished" && !c.finished.IsZero() {
		end = c.finished
	}
	return r.viewWithEventsLocked(c, c.evidenceCopy(c.started.Add(-requestHistoryWindow), end))
}

func (r *Recorder) viewWithEventsLocked(c *capture, events []Event) CaptureView {
	v := CaptureView{
		ID: c.id, State: c.state, AutoFinished: c.autoFinished, DeviceConfirmed: c.confirmed,
		StartedAt: c.started, Deadline: c.deadline, Category: c.category, Note: c.note,
		IncludeTitles: c.titles, IncludeUsernames: c.users, IncludeAddresses: c.addrs,
		Observations: observations(events), Hypotheses: hypotheses(events, c.confirmed),
		Coverage: append(r.coverageLocked(c), c.gaps...),
	}
	if c.state == "finished" {
		fin := c.finished
		v.FinishedAt = &fin
	}
	if c.confirmed {
		if !c.frozen {
			r.rememberDeviceSnap(c)
		}
		if c.deviceSnap.ID != "" {
			info := c.deviceSnap
			v.Device = &info
		}
	} else {
		v.Discovery = append([]DeviceInfo(nil), c.discover...)
	}
	ident := identityPreview(events, c.titles, c.users, c.addrs)
	var files []string
	if c.sealedIdentity != nil {
		ident = *c.sealedIdentity
		files = append([]string(nil), c.sealedFiles...)
	}
	v.Preview = &Preview{
		Files:     files,
		Identity:  ident,
		Note:      c.note,
		Redaction: "Known credential values are removed. Free-text log lines are omitted. This is not a guarantee that every unrecognized secret is gone.",
	}
	return v
}

func (r *Recorder) coverageLocked(c *capture) []Gap {
	gaps := []Gap{
		{Collector: "client", Status: "unavailable", Detail: "External client internals are not visible from this server."},
		{Collector: "compose", Status: "unavailable", Detail: "VPS host Compose mappings are not visible from this process."},
		{Collector: "dns", Status: "unavailable", Detail: "Remote DNS vantage is not observed."},
		{Collector: "cluster", Status: "unavailable", Detail: "Other cluster nodes' events are not included."},
		{Collector: "protocols", Status: "partial", Detail: "Playback details may be limited when Ether cannot identify the device."},
		{Collector: "artwork", Status: "partial", Detail: "Image requests without device headers are included as unattributed traffic only for the selected viewer. Unauthenticated requests without a device identity cannot be associated. Absence of image requests does not prove the client made none."},
		{Collector: "playback", Status: "partial", Detail: "Authenticated playback requests without device headers are retained as unattributed traffic for the selected viewer, not proof of a specific device. Request-start observations do not prove a response completed. Raw credentials and arbitrary profile directives are omitted; derived capabilities and header/query presence are recorded. Legacy resolver traces are title-wide, not proof of this request; request-bound admission capabilities are recorded separately."},
		{Collector: "query", Status: "omitted", Detail: "Unknown query parameter names and values are masked because they may contain credentials or addresses."},
	}
	if !c.confirmed {
		gaps = append(gaps, Gap{Collector: "device", Status: "unconfirmed", Detail: "Device not identified. Device-specific playback evidence was omitted."})
	}
	if c.uncorrelated > 0 {
		gaps = append(gaps, Gap{Collector: "encoder", Status: "omitted", Detail: "Encoder events without a device or a known session were omitted."})
	}
	if c.discoveryTruncated {
		gaps = append(gaps, Gap{Collector: "events", Status: "partial", Detail: "Some earlier activity may be missing because the server received too many events before you chose a device."})
	}
	if c.dropped > 0 {
		gaps = append(gaps, Gap{Collector: "events", Status: "truncated", Detail: fmt.Sprintf("Dropped %d retained events (%d samples) because the capture buffer was full.", c.dropped, c.droppedN)})
	}
	if c.boundaryN > 0 {
		gaps = append(gaps, Gap{Collector: "events", Status: "omitted", Detail: fmt.Sprintf("Left out %d samples because their coalesced span crossed the capture window.", c.boundaryN)})
	}
	return gaps
}

func (r *Recorder) fanoutLocked(e Event) {
	for _, c := range r.captures {
		if c.state != "recording" || c.frozen {
			continue
		}
		if c.confirmed {
			if e.Kind == KindDevice {
				if e.DeviceKey == c.deviceKey {
					r.rememberDeviceSnap(c)
				}
				continue
			}
			r.acceptLocked(c, e)
		} else if inWindow(e.Time, c.started, c.deadline) {
			c.retainUnattributedPlayback(e)
		}
	}
}

// Keep only request facts while the device is unknown. Discard identities,
// path parameters, queries and response details even when export flags are on.
func (c *capture) retainUnattributedPlayback(e Event) {
	if e.Kind != KindRequestStarted && e.Kind != KindRequest {
		return
	}
	if e.playbackRoute == "" {
		return
	}
	c.appendEv(Event{
		Time: e.Time, Kind: e.Kind, Protocol: e.Protocol, Method: e.Method, Route: e.playbackRoute,
		Status: e.Status, Bytes: e.Bytes, Duration: e.Duration, Cancelled: e.Cancelled,
		DBQueries: e.DBQueries, DBTime: e.DBTime, Uncorrelated: true,
	})
}

func (r *Recorder) acceptLocked(c *capture, e Event) {
	from := c.started.Add(-preRoll)
	in := inWindow(e.Time, from, c.deadline)
	if r.subjectLocked(c, e) {
		if e.Time.Before(from) {
			return
		}
		c.markUnattributed(&e)
		if e.Time.Before(c.started) {
			e.beforeRecording = true
		}
		if !e.Time.Before(c.deadline) {
			if c.extendsOpen(e) {
				c.boundaryN++
			}
			return
		}
		if mergeEvent(c.ev, c.coal, e) {
			return
		}
		c.appendEv(e)
		return
	}
	if in && e.DeviceKey == "" && (e.Kind == KindEncoderStarted || e.Kind == KindEncoderFailed) {
		c.uncorrelated++
	}
}

func (r *Recorder) subjectLocked(c *capture, e Event) bool {
	if c.deviceKey == "" {
		return false
	}
	if c.fromClient && e.ViewerID != 0 && e.ViewerID != c.viewerID {
		return false
	}
	if e.DeviceKey == c.deviceKey {
		return true
	}
	if c.fromClient {
		return e.DeviceKey == "" && !e.Uncorrelated && e.SessionKey != "" &&
			(e.Kind == KindEncoderStarted || e.Kind == KindEncoderFailed) &&
			r.sessions[e.SessionKey] == c.deviceKey
	}
	// Image and media loaders may send only the viewer token, without the app's device
	// headers. Keep those requests as explicitly unattributed viewer traffic.
	// Never attach another identified device, viewer, or unauthenticated request.
	if e.DeviceKey == "" && !e.Uncorrelated && c.viewerID != 0 && e.ViewerID == c.viewerID &&
		((e.Kind == KindRequest && ArtworkRequestPath(e.Route)) || viewerPlayback(e)) {
		return true
	}
	// A rejected request from the same viewer on another client is retained
	// too. Companion processes that act for the selected device — the
	// download server built into Plex's desktop and mobile apps is one —
	// authenticate as the viewer under their own client identifier, so the
	// device filter above would silently drop exactly the 4xx a capture is
	// started to find. It is kept unattributed, never as the other device.
	if !e.Uncorrelated && viewerError(c, e) {
		return true
	}
	if e.Kind != KindEncoderStarted && e.Kind != KindEncoderFailed {
		return false
	}
	if e.DeviceKey != "" || e.Uncorrelated || e.SessionKey == "" {
		return false
	}
	return r.sessions[e.SessionKey] == c.deviceKey
}

// viewerError reports a rejected (4xx/5xx) request authenticated as the
// capture's viewer. Successes from other clients stay out: only rejections
// are retained across the viewer's clients, because a failure the capture
// was started for may be issued by a companion process, not the device.
// Plex playback requests are excluded: their completions correlate by attempt
// with a start and admission the capture scopes to the confirmed device
// (or to device-less viewer traffic above), so retaining another device's
// playback completion alone would export a completion with no matching
// start. Companion traffic on those paths keeps the playback rules.
func viewerError(c *capture, e Event) bool {
	return e.Kind == KindRequest && e.Status >= 400 && c.viewerID != 0 && e.ViewerID == c.viewerID &&
		e.AttemptKey == "" && !PlaybackRequestPath(e.Route)
}

// markUnattributed flags viewer-scoped events that are not the confirmed
// device's own traffic and drops the other client's device identity, so a
// retained rejection is never presented as that device or this one.
func (c *capture) markUnattributed(e *Event) {
	if e.DeviceKey == c.deviceKey {
		return
	}
	if viewerError(c, *e) || (e.DeviceKey == "" && ((e.Kind == KindRequest && ArtworkRequestPath(e.Route)) || viewerPlayback(*e))) {
		e.Uncorrelated = true
		e.DeviceKey = ""
	}
}

func (r *Recorder) seedLocked(c *capture, end time.Time) {
	if !c.confirmed || c.deviceKey == "" {
		return
	}
	from := c.started.Add(-preRoll)
	if end.After(c.deadline) {
		end = c.deadline
	}
	r.eachLocked(func(e Event) {
		if e.Time.Before(c.started) && e.hasHistory {
			return
		}
		until := e.Until
		if until.IsZero() {
			until = e.Time
		}
		if until.Before(from) || e.Time.After(end) || !e.Time.Before(c.deadline) {
			return
		}
		if !inWindow(e.Time, from, c.deadline) || until.After(end) || !until.Before(c.deadline) {
			if r.subjectLocked(c, e) || (e.DeviceKey == "" && (e.Kind == KindEncoderStarted || e.Kind == KindEncoderFailed)) {
				c.boundaryN += e.Repeat + 1
			}
			return
		}
		if r.subjectLocked(c, e) {
			c.markUnattributed(&e)
			e.beforeRecording = e.Time.Before(c.started)
			c.appendEv(e)
			return
		}
		if e.DeviceKey == "" && (e.Kind == KindEncoderStarted || e.Kind == KindEncoderFailed) {
			c.uncorrelated++
		}
	})
}

func (c *capture) extendsOpen(e Event) bool {
	idx, ok := c.coal[coalesceKey(e)]
	return ok && canMergeEvent(c.ev[idx], e)
}

func (c *capture) appendEv(e Event) {
	e = cloneEvent(e)
	if e.Until.IsZero() {
		e.Until = e.Time
	}
	if c.ev == nil {
		c.ev = make([]Event, maxCaptureEvents)
		c.coal = map[string]int{}
	}
	if c.evN == maxCaptureEvents {
		old := c.ev[c.evHead]
		c.dropped++
		c.droppedN += old.Repeat + 1
		forgetEvent(c.coal, c.ev, c.evHead)
	}
	c.ev[c.evHead] = e
	if key := coalesceKey(e); key != "" {
		c.coal[key] = c.evHead
	}
	c.evHead = (c.evHead + 1) % maxCaptureEvents
	if c.evN < maxCaptureEvents {
		c.evN++
	}
}

func (c *capture) eachEv(fn func(Event)) {
	if c == nil || c.evN == 0 {
		return
	}
	start := c.evHead - c.evN
	if start < 0 {
		start += len(c.ev)
	}
	for i := 0; i < c.evN; i++ {
		fn(c.ev[(start+i)%len(c.ev)])
	}
}

func (c *capture) evidenceCopy(from, end time.Time) []Event {
	if c == nil {
		return nil
	}
	out := c.historyEvidence(nil, from, end)
	c.eachEv(func(e Event) {
		if e.Kind == KindRequest && e.Status < 400 && e.Time.Before(c.started) {
			return
		}
		if e.beforeRecording {
			e.Username = ""
			e.Peer = ""
			e.Response = nil
		}
		until := e.Until
		if until.IsZero() {
			until = e.Time
		}
		if e.Time.Before(from) || e.Time.After(end) || until.After(end) {
			return
		}
		out = append(out, e)
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}

func cloneEvent(e Event) Event {
	if len(e.Candidates) > 0 {
		e.Candidates = append([]Candidate(nil), e.Candidates...)
	}
	if e.Media != nil {
		m := *e.Media
		e.Media = &m
	}
	e.Playback = clonePlayback(e.Playback)
	e.Client = cloneClient(e.Client)
	return e
}

func devicePublicID(key string) string {
	sum := sha256.Sum256([]byte("ether-device:" + key))
	return hex.EncodeToString(sum[:16])
}

func ownerHash(token string) [32]byte {
	return sha256.Sum256([]byte("ether-support-owner:" + token))
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func observations(events []Event) []Observation {
	out := make([]Observation, 0, len(events))
	for _, e := range events {
		out = append(out, Observation{
			At: e.Time, Kind: e.Kind, Count: e.Repeat + 1, Status: e.Status,
			Route: e.Route, Bytes: e.Bytes, Uncorrelated: e.Uncorrelated,
			BeforeRecording: e.beforeRecording, DurationMS: e.Duration.Milliseconds(),
			Code: e.signal, Phase: e.signalPhase, Outcome: e.signalOutcome,
		})
	}
	return out
}

func identityPreview(events []Event, titles, users, addrs bool) IdentityPreview {
	p := IdentityPreview{
		UsernamesIncluded: users,
		AddressesIncluded: addrs,
		TitlesIncluded:    titles,
	}
	if users {
		p.Usernames = uniqueField(events, func(e Event) string { return e.Username })
	}
	if addrs {
		p.Addresses = uniqueField(events, func(e Event) string { return e.Peer })
	}
	if titles {
		p.Titles = mergeStrings(uniqueField(events, func(e Event) string { return e.Title }), uniqueField(events, func(e Event) string { return e.SourceName }))
	}
	switch {
	case users && addrs:
		p.Explanation = "The ZIP will include the usernames and addresses listed here."
	case users:
		p.Explanation = "The ZIP will include the usernames listed here and will not include addresses."
	case addrs:
		p.Explanation = "The ZIP will include the addresses listed here and will not include usernames."
	default:
		p.Explanation = "Usernames are not in the ZIP. Addresses are not in the ZIP."
	}
	if !titles {
		p.Explanation += " Titles and source names are not in the ZIP. Release names in playback decisions are replaced with resolution, source, group, size, and a per-capture hash."
	} else {
		p.Explanation += " Titles and source names are in the ZIP."
	}
	return p
}

func mergeStrings(parts ...[]string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, part := range parts {
		for _, v := range part {
			if v == "" {
				continue
			}
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

func uniqueField(events []Event, get func(Event) string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, e := range events {
		v := get(e)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
