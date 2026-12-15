// Package watchparty is the shared room both Silo Watch Party and Jellyfin
// SyncPlay speak. One title, one timeline. Each member still opens their own
// playback session, so the broker keeps their transcode and stream limit.
package watchparty

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"math"
	randv2 "math/rand/v2"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/textclip"
	"github.com/google/uuid"
)

const (
	defaultLead = 500 * time.Millisecond
	maxMembers  = 16
	ticketTTL   = 30 * time.Second
	socketMax   = 300
	driftSeek   = 5 * time.Second
	roomIdleTTL = time.Hour
	reapEvery   = time.Minute
)

// Options configures access checks and the clock. Tests pass a fake clock.
type Options struct {
	Now     func() time.Time
	Lead    time.Duration
	UseLead bool
	// Allow reports whether this viewer may know the title exists.
	// Any error denies the party operation and the title is not returned.
	Allow func(context.Context, frontend.Protocol, *core.Viewer, core.RatingKey) error
	// Streams reports whether this member may open another play of the title.
	// core.ErrStreamLimit blocks that member without stopping the others,
	// unless the member who asked for playback is the one over the limit.
	// Callers receive frontend.ErrPartyForbidden for that refusal.
	Streams func(context.Context, frontend.Protocol, *core.Viewer, core.Device, core.RatingKey) error
	// ItemID renders a content identity. Nil uses a decimal form.
	ItemID func(core.RatingKey) string
}

// Engine is safe for concurrent clients.
type Engine struct {
	mu      sync.Mutex
	opts    Options
	rooms   map[string]*room
	codes   map[string]string
	invites map[string]string
	tickets map[string]*ticket
	subs    map[string]*sub
	nextSub int64
	reaper  *time.Timer
}

type room struct {
	id, code, invite, name string
	mode, policy           string
	syncPlay               bool
	activity               time.Time
	phase, play            string
	revision, generation   int64
	item                   core.RatingKey
	fileID, libraryID      string
	queue, sortedQueue     []qitem
	index                  int
	anchor                 time.Duration
	anchorAt               time.Time
	paused                 bool
	rate                   float64
	repeat, shuffle        string
	updated                time.Time
	members                []*member
	last                   *frontend.PartyCommand
	lastIssued             time.Time
}

type qitem struct {
	item core.RatingKey
	id   string
}

type member struct {
	viewer                             *core.Viewer
	device                             core.Device
	protocol                           frontend.Protocol
	caps                               frontend.PartyCapabilities
	token                              string
	host                               bool
	connected, ready, buffering, lobby bool
	ignore, blocked                    bool
	session                            string
}

type sub struct {
	id int64
	ch chan frontend.PartyEvent
}

type ticket struct {
	room string
	key  string
	exp  time.Time
}

// New returns an empty engine.
func New(opts Options) *Engine {
	return &Engine{
		opts:    opts,
		rooms:   map[string]*room{},
		codes:   map[string]string{},
		invites: map[string]string{},
		tickets: map[string]*ticket{},
		subs:    map[string]*sub{},
	}
}

func (e *Engine) now() time.Time {
	if e.opts.Now != nil {
		return e.opts.Now()
	}
	return time.Now()
}

func (e *Engine) lead() time.Duration {
	if e.opts.UseLead {
		if e.opts.Lead < 0 {
			return 0
		}
		return e.opts.Lead
	}
	return defaultLead
}

func (e *Engine) itemID(k core.RatingKey) string {
	if k == 0 {
		return ""
	}
	if e.opts.ItemID != nil {
		return e.opts.ItemID(k)
	}
	return strconv.FormatInt(int64(k), 10)
}

func actorKey(a frontend.PartyActor) string {
	if a.Viewer == nil {
		return ""
	}
	id := a.Device.ID
	if id == "" {
		id = "device"
	}
	return string(a.Protocol) + "\x00" + strconv.FormatInt(a.Viewer.ID, 10) + "\x00" + id
}

func (e *Engine) reapIdle() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reaper = nil
	now := e.now()
	for value, ticket := range e.tickets {
		if !ticket.exp.After(now) || e.rooms[ticket.room] == nil {
			delete(e.tickets, value)
		}
	}
	for _, r := range e.rooms {
		if now.Sub(r.activity) < roomIdleTTL || now.Sub(r.updated) < roomIdleTTL {
			continue
		}
		active := false
		for _, m := range r.members {
			key := actorKey(frontend.PartyActor{Viewer: m.viewer, Protocol: m.protocol, Device: m.device})
			if e.subs[key] != nil {
				active = true
				break
			}
		}
		if !active {
			e.closeLocked(r, "idle")
		}
	}
	e.scheduleReapLocked()
}

func (e *Engine) scheduleReapLocked() {
	if e.reaper == nil && (len(e.rooms) > 0 || len(e.tickets) > 0) {
		e.reaper = time.AfterFunc(reapEvery, e.reapIdle)
	}
}

func isSyncPlay(protocol frontend.Protocol) bool {
	return protocol == "jellyfin" || protocol == "emby"
}

func (e *Engine) Create(ctx context.Context, actor frontend.PartyActor, req frontend.PartyCreate) (frontend.PartyView, error) {
	if actor.Viewer == nil {
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	mode := req.Mode
	if mode == "" {
		mode = "host_pick"
	}
	if mode != "host_pick" {
		return frontend.PartyView{}, frontend.ErrPartyConflict
	}
	id := req.RoomID
	if id == "" {
		id = uuid.NewString()
	}
	canon, err := canonicalID(id)
	if err != nil {
		return frontend.PartyView{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "Watch Party"
	}
	if len(name) > 80 {
		name = textclip.Bytes(name, 80)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.rooms[canon]; ok {
		return frontend.PartyView{}, frontend.ErrPartyConflict
	}
	if e.membershipLocked(actor) != nil {
		return frontend.PartyView{}, frontend.ErrPartyConflict
	}
	code := e.freshCodeLocked()
	invite := secret()
	now := e.now()
	r := &room{
		id: canon, code: code, invite: invite, name: name,
		mode: mode, policy: "guest_play_pause",
		phase: "lobby", play: "idle", paused: true, rate: 1, index: -1,
		repeat: "RepeatNone", shuffle: "Sorted", updated: now, activity: now,
		syncPlay: isSyncPlay(actor.Protocol),
	}
	m := e.newMember(actor, true)
	r.members = []*member{m}
	m.connected = e.subs[actorKey(actor)] != nil
	e.rooms[canon] = r
	e.codes[code] = canon
	e.invites[invite] = canon
	e.scheduleReapLocked()
	e.announceLocked(r, m, true)
	return e.viewLocked(r, m), nil
}

func (e *Engine) Join(ctx context.Context, actor frontend.PartyActor, req frontend.PartyJoin) (frontend.PartyView, error) {
	if actor.Viewer == nil {
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	e.mu.Lock()
	var r *room
	switch {
	case req.Code != "":
		r = e.rooms[e.codes[strings.ToUpper(strings.TrimSpace(req.Code))]]
	case req.Token != "":
		r = e.rooms[e.invites[req.Token]]
	case req.GroupID != "":
		id, err := canonicalID(req.GroupID)
		if err != nil {
			e.mu.Unlock()
			return frontend.PartyView{}, frontend.ErrPartyNotFound
		}
		r = e.rooms[id]
		if r != nil && memberOf(r, actor) == nil && !(r.syncPlay && isSyncPlay(actor.Protocol)) {
			r = nil
		}
	default:
		e.mu.Unlock()
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	if r == nil || r.phase == "ended" {
		e.mu.Unlock()
		e.deny(actor, "GroupDoesNotExist")
		return frontend.PartyView{}, frontend.ErrPartyNotFound
	}
	if existing := memberOf(r, actor); existing != nil {
		r.activity = e.now()
		existing.connected = e.subs[actorKey(actor)] != nil || existing.connected
		e.resumeIfReadyLocked(r)
		view := e.viewLocked(r, existing)
		e.mu.Unlock()
		return view, nil
	}
	item := r.item
	e.mu.Unlock()
	if item != 0 && e.opts.Allow != nil {
		if err := e.opts.Allow(ctx, actor.Protocol, actor.Viewer, item); err != nil {
			e.deny(actor, "LibraryAccessDenied")
			return frontend.PartyView{}, frontend.ErrPartyDenied
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rooms[r.id] != r || r.item != item {
		return frontend.PartyView{}, frontend.ErrPartyConflict
	}
	if memberOf(r, actor) != nil {
		return e.viewLocked(r, memberOf(r, actor)), nil
	}
	if len(r.members) >= maxMembers {
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	if e.membershipLocked(actor) != nil {
		return frontend.PartyView{}, frontend.ErrPartyConflict
	}
	m := e.newMember(actor, false)
	m.connected = e.subs[actorKey(actor)] != nil
	r.members = append(r.members, m)
	r.generation++
	r.updated = e.now()
	r.activity = r.updated
	e.announceLocked(r, m, true)
	e.resumeIfReadyLocked(r)
	return e.viewLocked(r, m), nil
}

func (e *Engine) Get(_ context.Context, actor frontend.PartyActor, roomID, token string) (frontend.PartyView, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m, err := e.authLocked(actor, roomID, token)
	if err != nil {
		return frontend.PartyView{}, err
	}
	return e.viewLocked(r, m), nil
}

func (e *Engine) Select(ctx context.Context, actor frontend.PartyActor, roomID, token string, pick frontend.PartyPick) (frontend.PartyView, error) {
	if pick.Item == 0 {
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	if err := e.visible(ctx, roomID, pick.Item); err != nil {
		return frontend.PartyView{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m, err := e.authLocked(actor, roomID, token)
	if err != nil {
		return frontend.PartyView{}, err
	}
	if !r.canQueue(m) {
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	// Re-check under the lock in case membership changed after visible().
	if err := e.visibleLocked(ctx, r, pick.Item); err != nil {
		return frontend.PartyView{}, err
	}
	active := r.phase == "playing"
	if active {
		if err := e.streamsForLocked(ctx, m, pick.Item); err != nil {
			return frontend.PartyView{}, err
		}
	}
	queue := []qitem{{item: pick.Item, id: uuid.NewString()}}
	r.sortedQueue = nil
	if r.shuffle == "Shuffle" {
		r.sortedQueue = slices.Clone(queue)
	}
	e.selectEntryLocked(ctx, r, m, queue, 0, pick, 0, active)
	return e.viewLocked(r, m), nil
}

func (e *Engine) Start(ctx context.Context, actor frontend.PartyActor, roomID, token string) (frontend.PartyView, error) {
	e.mu.Lock()
	r, m, err := e.authLocked(actor, roomID, token)
	if err != nil {
		e.mu.Unlock()
		return frontend.PartyView{}, err
	}
	if !m.host {
		e.mu.Unlock()
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	if r.item == 0 {
		e.mu.Unlock()
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	item, revision := r.item, r.revision
	e.mu.Unlock()
	if err := e.streamsFor(ctx, actor, item); err != nil {
		return frontend.PartyView{}, err
	}
	if err := e.visible(ctx, roomID, item); err != nil {
		return frontend.PartyView{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m, err = e.authLocked(actor, roomID, token)
	if err != nil {
		return frontend.PartyView{}, err
	}
	if r.revision != revision {
		return frontend.PartyView{}, frontend.ErrPartyConflict
	}
	if err := e.visibleLocked(ctx, r, item); err != nil {
		return frontend.PartyView{}, err
	}
	e.markBlockedLocked(ctx, r, m, item)
	e.beginWaitLocked(r, 0)
	return e.viewLocked(r, m), nil
}

func (e *Engine) Stop(_ context.Context, actor frontend.PartyActor, roomID, token string) (frontend.PartyView, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m, err := e.authLocked(actor, roomID, token)
	if err != nil {
		return frontend.PartyView{}, err
	}
	if !r.canQueue(m) && !m.host {
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	e.issueLocked(r, "stop", 0)
	return e.viewLocked(r, m), nil
}

func (e *Engine) Policy(_ context.Context, actor frontend.PartyActor, roomID, token, policy string) (frontend.PartyView, error) {
	if policy != "host_only" && policy != "guest_play_pause" {
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m, err := e.authLocked(actor, roomID, token)
	if err != nil {
		return frontend.PartyView{}, err
	}
	if !m.host {
		return frontend.PartyView{}, frontend.ErrPartyForbidden
	}
	r.policy = policy
	r.generation++
	r.updated = e.now()
	e.snapshotsLocked(r)
	return e.viewLocked(r, m), nil
}

func (e *Engine) End(_ context.Context, actor frontend.PartyActor, roomID, token string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m, err := e.authLocked(actor, roomID, token)
	if err != nil {
		return err
	}
	if !m.host {
		return frontend.ErrPartyForbidden
	}
	e.closeLocked(r, "ended")
	return nil
}

func (e *Engine) Leave(_ context.Context, actor frontend.PartyActor) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m := e.roomOfLocked(actor)
	if r == nil || m == nil {
		e.sendSubLocked(actor, frontend.PartyEvent{Type: "group", GroupKind: "NotInGroup"})
		return frontend.ErrPartyNotFound
	}
	e.removeLocked(r, m, "left")
	return nil
}

func (e *Engine) List(_ context.Context, actor frontend.PartyActor) []frontend.PartyView {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []frontend.PartyView{}
	for _, r := range e.rooms {
		if r.phase == "ended" {
			continue
		}
		m := memberOf(r, actor)
		if m == nil && (actor.Viewer == nil || !r.syncPlay || !isSyncPlay(actor.Protocol)) {
			continue
		}
		out = append(out, e.viewLocked(r, m))
	}
	return out
}

func (e *Engine) Transport(ctx context.Context, actor frontend.PartyActor, roomID, token string, in frontend.PartyInput) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m, err := e.authLocked(actor, roomID, token)
	if err != nil {
		return err
	}
	if !r.canTransport(m) {
		return frontend.ErrPartyForbidden
	}
	switch in.Action {
	case "play":
		if r.item == 0 {
			return frontend.ErrPartyForbidden
		}
	case "pause":
	case "seek":
		if in.Position < 0 {
			return frontend.ErrPartyForbidden
		}
	default:
		return frontend.ErrPartyForbidden
	}
	if in.Rate < 0 || math.IsNaN(in.Rate) || math.IsInf(in.Rate, 0) {
		return frontend.ErrPartyForbidden
	}
	rateChanged := in.Rate > 0 && in.Rate != r.rate
	if rateChanged && !r.allowRate(in.Rate) {
		return frontend.ErrPartyRateUnsupported
	}

	m.connected = true
	now := e.now()
	pos := in.Position
	switch in.Action {
	case "play":
		if !r.paused && !rateChanged {
			return nil
		}
		pos = r.positionAt(now.Add(e.lead()))
	case "pause":
		if r.paused && r.play != "waiting" && !rateChanged {
			return nil
		}
		pos = r.positionAt(now.Add(e.lead()))
		// An explicit pause ends the wait. A buffering pause leaves it
		// active so a later Ready can resume playback.
		if r.play != "idle" {
			r.play = "paused"
		}
	}
	if rateChanged {
		r.rate = in.Rate
	}
	e.issueAtLocked(r, in.Action, pos, now)
	return nil
}

func (e *Engine) Report(ctx context.Context, actor frontend.PartyActor, msg frontend.PartyReport) error {
	if msg.Kind == "buffering" && msg.Position < 0 {
		return frontend.ErrPartyForbidden
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m := e.roomOfLocked(actor)
	if r == nil || m == nil {
		return frontend.ErrPartyNotFound
	}
	if msg.Playlist != "" && !strings.EqualFold(msg.Playlist, r.selectedID()) {
		return nil
	}
	r.activity = e.now()
	if msg.Kind != "ping" {
		m.connected = true
	}
	switch msg.Kind {
	case "ping":
		received := e.now()
		sent := e.now()
		e.emit(m, frontend.PartyEvent{Type: "pong", ClientSent: msg.ClientSent, Received: received, Sent: sent})
		return nil
	case "attach":
		if r.item != 0 && e.opts.Streams != nil {
			if err := e.opts.Streams(ctx, m.protocol, m.viewer, m.device, r.item); err != nil {
				if errors.Is(err, core.ErrStreamLimit) {
					m.blocked = true
					e.emit(m, frontend.PartyEvent{Type: "error", ErrorCode: "stream_limit", ErrorMessage: "This profile is already using its available streams."})
					if !e.resumeIfReadyLocked(r) {
						e.snapshotsLocked(r)
					}
					return frontend.ErrPartyForbidden
				}
				return err
			}
		}
		m.session = msg.SessionID
		m.blocked = false
	case "buffering":
		m.buffering = true
		m.ready = false
		if r.play == "playing" && m.participatesInWait() {
			r.play = "waiting"
			e.issueLocked(r, "pause", msg.Position)
			e.stateLocked(r, "Buffer")
			return nil
		}
	case "ready":
		m.buffering = false
		m.ready = true
		m.session = cmp.Or(msg.SessionID, m.session)
	case "state":
		if msg.SessionID != "" {
			m.session = msg.SessionID
		}
		if msg.Ready != nil {
			m.ready = *msg.Ready
			if m.ready {
				m.buffering = false
			}
		}
		now := e.now()
		if msg.HasPosition && msg.Position >= 0 && m.host && r.play == "playing" && now.Sub(r.lastIssued) > 2*time.Second {
			drift := msg.Position - r.positionAt(now)
			if drift < 0 {
				drift = -drift
			}
			if drift > driftSeek {
				e.issueAtLocked(r, "seek", msg.Position, now)
				return nil
			}
		}
	case "lobby":
		if msg.Lobby != nil {
			m.lobby = *msg.Lobby
		}
	case "ignore":
		if msg.Ignore != nil {
			m.ignore = *msg.Ignore
			r.generation++
		}
	default:
		return frontend.ErrPartyForbidden
	}
	if !e.resumeIfReadyLocked(r) {
		e.snapshotsLocked(r)
	}
	return nil
}

func (e *Engine) Queue(ctx context.Context, actor frontend.PartyActor, op frontend.PartyQueue) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, m := e.roomOfLocked(actor)
	if r == nil || m == nil {
		return frontend.ErrPartyNotFound
	}
	if !r.canQueue(m) {
		e.sendSubLocked(actor, frontend.PartyEvent{Type: "group", GroupKind: "LibraryAccessDenied"})
		return frontend.ErrPartyForbidden
	}
	return e.queueLocked(ctx, r, m, op)
}

func (e *Engine) IssueTicket(_ context.Context, actor frontend.PartyActor, roomID, token string) (frontend.PartyTicket, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, _, err := e.authLocked(actor, roomID, token)
	if err != nil {
		return frontend.PartyTicket{}, err
	}
	value := secret()
	e.tickets[value] = &ticket{room: r.id, key: actorKey(actor), exp: e.now().Add(ticketTTL)}
	return frontend.PartyTicket{Ticket: value, ExpiresIn: int(ticketTTL / time.Second), MaxSeconds: socketMax, Protocol: "silo.room.v2"}, nil
}

func (e *Engine) OpenSocket(_ context.Context, roomID, raw string) (frontend.PartySocket, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	tk := e.tickets[raw]
	delete(e.tickets, raw)
	id, err := canonicalID(roomID)
	if err != nil || tk == nil || tk.room != id || e.now().After(tk.exp) {
		return frontend.PartySocket{}, frontend.ErrPartyForbidden
	}
	r := e.rooms[id]
	if r == nil {
		return frontend.PartySocket{}, frontend.ErrPartyNotFound
	}
	var m *member
	for _, candidate := range r.members {
		if actorKey(frontend.PartyActor{Viewer: candidate.viewer, Device: candidate.device, Protocol: candidate.protocol}) == tk.key {
			m = candidate
			break
		}
	}
	if m == nil {
		return frontend.PartySocket{}, frontend.ErrPartyForbidden
	}
	ch := e.bindLocked(tk.key, m.caps.SocketSnapshots)
	m.connected = true
	r.activity = e.now()
	e.catchupLocked(r, m)
	e.resumeIfReadyLocked(r)
	subID := e.subs[tk.key].id
	key := tk.key
	return frontend.PartySocket{Actor: frontend.PartyActor{Viewer: m.viewer, Device: m.device, Protocol: m.protocol, Capabilities: m.caps}, Events: ch, Close: func() { e.unbind(key, subID) }}, nil
}

func (e *Engine) Subscribe(actor frontend.PartyActor) (<-chan frontend.PartyEvent, func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := actorKey(actor)
	if key == "" {
		ch := make(chan frontend.PartyEvent)
		close(ch)
		return ch, func() {}
	}
	ch := e.bindLocked(key, false)
	if r, m := e.roomOfLocked(actor); r != nil && m != nil {
		m.connected = true
		e.catchupLocked(r, m)
		e.resumeIfReadyLocked(r)
	}
	subID := e.subs[key].id
	return ch, func() { e.unbind(key, subID) }
}

func (e *Engine) bindLocked(key string, replaced bool) chan frontend.PartyEvent {
	if old := e.subs[key]; old != nil && replaced {
		send(old.ch, frontend.PartyEvent{Type: "replaced", Reason: "replaced"})
	}
	e.nextSub++
	ch := make(chan frontend.PartyEvent, 32)
	e.subs[key] = &sub{id: e.nextSub, ch: ch}
	return ch
}

func (e *Engine) unbind(key string, id int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.subs[key]
	if s == nil || s.id != id {
		return
	}
	delete(e.subs, key)
	for _, r := range e.rooms {
		for _, m := range r.members {
			if actorKey(frontend.PartyActor{Viewer: m.viewer, Device: m.device, Protocol: m.protocol, Capabilities: m.caps}) == key {
				m.connected = false
				r.activity = e.now()
				m.ready = false
				m.buffering = false
				if !e.resumeIfReadyLocked(r) {
					e.snapshotsLocked(r)
				}
			}
		}
	}
}

func (e *Engine) newMember(actor frontend.PartyActor, host bool) *member {
	return &member{viewer: actor.Viewer, device: actor.Device, protocol: actor.Protocol, caps: actor.Capabilities, token: secret(), host: host}
}

func (e *Engine) membershipLocked(actor frontend.PartyActor) *room {
	r, _ := e.roomOfLocked(actor)
	return r
}

func (e *Engine) roomOfLocked(actor frontend.PartyActor) (*room, *member) {
	for _, r := range e.rooms {
		if m := memberOf(r, actor); m != nil {
			return r, m
		}
	}
	return nil, nil
}

func memberOf(r *room, actor frontend.PartyActor) *member {
	if actor.Viewer == nil {
		return nil
	}
	for _, m := range r.members {
		if m.viewer != nil && m.viewer.ID == actor.Viewer.ID && m.protocol == actor.Protocol && deviceID(m.device) == deviceID(actor.Device) {
			return m
		}
	}
	return nil
}

func deviceID(d core.Device) string {
	if d.ID == "" {
		return "device"
	}
	return d.ID
}

func (e *Engine) authLocked(actor frontend.PartyActor, roomID, token string) (*room, *member, error) {
	id, err := canonicalID(roomID)
	if roomID != "" && err != nil {
		return nil, nil, frontend.ErrPartyNotFound
	}
	r, m := e.roomOfLocked(actor)
	if roomID != "" {
		r = e.rooms[id]
		m = nil
		if r != nil {
			m = memberOf(r, actor)
		}
	}
	if r == nil || m == nil {
		return nil, nil, frontend.ErrPartyNotFound
	}
	if token != "" && token != m.token {
		return nil, nil, frontend.ErrPartyForbidden
	}
	r.activity = e.now()
	return r, m, nil
}

func (e *Engine) visible(ctx context.Context, roomID string, item core.RatingKey) error {
	e.mu.Lock()
	id, err := canonicalID(roomID)
	r := e.rooms[id]
	if err != nil || r == nil {
		e.mu.Unlock()
		return frontend.ErrPartyNotFound
	}
	members := append([]*member(nil), r.members...)
	e.mu.Unlock()
	if e.opts.Allow == nil {
		return nil
	}
	for _, m := range members {
		if m.viewer == nil {
			continue
		}
		if err := e.opts.Allow(ctx, m.protocol, m.viewer, item); err != nil {
			return frontend.ErrPartyDenied
		}
	}
	return nil
}

func (e *Engine) visibleLocked(ctx context.Context, r *room, item core.RatingKey) error {
	if e.opts.Allow == nil {
		return nil
	}
	for _, m := range r.members {
		if m.viewer == nil {
			continue
		}
		if err := e.opts.Allow(ctx, m.protocol, m.viewer, item); err != nil {
			return frontend.ErrPartyDenied
		}
	}
	return nil
}

func (e *Engine) streamsFor(ctx context.Context, actor frontend.PartyActor, item core.RatingKey) error {
	if e.opts.Streams == nil {
		return nil
	}
	err := e.opts.Streams(ctx, actor.Protocol, actor.Viewer, actor.Device, item)
	if errors.Is(err, core.ErrStreamLimit) {
		return frontend.ErrPartyForbidden
	}
	return err
}

func (e *Engine) streamsForLocked(ctx context.Context, m *member, item core.RatingKey) error {
	if e.opts.Streams == nil || m == nil {
		return nil
	}
	err := e.opts.Streams(ctx, m.protocol, m.viewer, m.device, item)
	if errors.Is(err, core.ErrStreamLimit) {
		return frontend.ErrPartyForbidden
	}
	return err
}

func (e *Engine) markBlockedLocked(ctx context.Context, r *room, actor *member, item core.RatingKey) {
	if e.opts.Streams == nil {
		return
	}
	for _, m := range r.members {
		if m == actor {
			m.blocked = false
			continue
		}
		err := e.opts.Streams(ctx, m.protocol, m.viewer, m.device, item)
		m.blocked = errors.Is(err, core.ErrStreamLimit)
		if m.blocked {
			e.emit(m, frontend.PartyEvent{Type: "error", ErrorCode: "stream_limit", ErrorMessage: "This profile is already using its available streams."})
		}
	}
}

func (e *Engine) beginWaitLocked(r *room, pos time.Duration) {
	r.last, r.lastIssued = nil, time.Time{}
	r.phase = "playing"
	r.play = "waiting"
	r.paused = true
	r.anchor = pos
	r.anchorAt = e.now()
	r.generation++
	r.updated = e.now()
	for _, m := range r.members {
		m.ready = false
		m.buffering = false
	}
	e.publishQueueLocked(r, "NewPlaylist")
	e.stateLocked(r, "Play")
}

func (e *Engine) issueLocked(r *room, action string, pos time.Duration) {
	e.issueAtLocked(r, action, pos, e.now())
}

func (e *Engine) issueAtLocked(r *room, action string, pos time.Duration, now time.Time) {
	exec := now.Add(e.lead())
	switch action {
	case "pause":
		r.anchor = pos
		r.anchorAt = exec
		r.paused = true
	case "play":
		r.anchor = pos
		r.anchorAt = exec
		r.paused = false
		r.play = "playing"
		r.phase = "playing"
	case "seek":
		r.anchor = pos
		r.anchorAt = exec
		if r.paused {
			if r.play != "waiting" {
				r.play = "paused"
			}
		} else {
			r.play = "playing"
		}
	case "stop":
		r.phase = "lobby"
		r.play = "idle"
		r.paused = true
		r.anchor = 0
		r.anchorAt = exec
		pos = 0
		for _, m := range r.members {
			m.ready = false
			m.buffering = false
		}
	}
	r.generation++
	r.updated = now
	r.lastIssued = now
	cmd := frontend.PartyCommand{
		ID: uuid.NewString(), Action: action, Position: pos,
		ExecuteAt: exec, IssuedAt: now, Playback: r.play, SelectionRevision: r.revision,
		Rate: r.rate,
	}
	cmd.PlaylistItemID = r.selectedID()
	stored := cmd
	r.last = &stored
	for _, m := range r.members {
		outgoing := cmd
		outgoing.SessionID = m.session
		view := e.viewLocked(r, m)
		if m.caps.GroupEvents {
			e.emit(m, frontend.PartyEvent{Type: "command", View: view, Command: outgoing})
			e.emit(m, frontend.PartyEvent{Type: "group", View: view, GroupKind: "StateUpdate", Reason: action})
		} else {
			e.emit(m, frontend.PartyEvent{Type: "transport", View: view, Command: outgoing})
			e.emit(m, frontend.PartyEvent{Type: "snapshot", View: view})
		}
	}
}

func (r *room) positionAt(now time.Time) time.Duration {
	pos := max(0, r.anchor)
	if r.paused || r.rate <= 0 || !now.After(r.anchorAt) {
		return pos
	}
	delta := float64(now.Sub(r.anchorAt)) * r.rate
	if delta >= float64(math.MaxInt64-pos) {
		return math.MaxInt64
	}
	return pos + time.Duration(delta)
}

func (m *member) participatesInWait() bool {
	return m.connected && !m.ignore && !m.blocked
}

func (e *Engine) resumeIfReadyLocked(r *room) bool {
	if r.play != "waiting" || !r.allReady() {
		return false
	}
	e.issueLocked(r, "play", r.anchor)
	return true
}

func (r *room) allReady() bool {
	saw := false
	for _, m := range r.members {
		if !m.participatesInWait() {
			continue
		}
		saw = true
		if !m.ready {
			return false
		}
	}
	return saw
}

func (r *room) canQueue(m *member) bool {
	return m != nil && (m.host || r.sharedControlsOnly())
}

func (r *room) canTransport(m *member) bool {
	if m == nil || m.blocked {
		return false
	}
	return m.host || r.policy == "guest_play_pause" || r.sharedControlsOnly()
}

func (r *room) allowRate(rate float64) bool {
	if rate == 1 {
		return true
	}
	for _, m := range r.members {
		if !m.caps.VariableRate {
			return false
		}
	}
	return true
}

func (r *room) sharedControlsOnly() bool {
	if len(r.members) == 0 {
		return false
	}
	for _, m := range r.members {
		if !m.caps.SharedControls {
			return false
		}
	}
	return true
}

func (r *room) selectedID() string {
	if r.index >= 0 && r.index < len(r.queue) {
		return r.queue[r.index].id
	}
	return ""
}

func queueIndex(queue []qitem, id string) int {
	return slices.IndexFunc(queue, func(q qitem) bool { return q.id == id })
}

// selectEntryLocked commits an already validated selection and resets playback
// state tied to the old entry. RepeatOne can reload the same entry.
func (e *Engine) selectEntryLocked(ctx context.Context, r *room, actor *member, queue []qitem, index int, pick frontend.PartyPick, pos time.Duration, wait bool) {
	oldID := r.selectedID()
	if index < 0 && oldID != "" {
		e.issueLocked(r, "stop", 0)
	}
	r.queue, r.index = queue, index
	r.last, r.lastIssued = nil, time.Time{}
	if r.selectedID() != oldID {
		r.item, r.fileID, r.libraryID = pick.Item, pick.FileID, pick.LibraryID
		r.revision++
		for _, m := range r.members {
			m.session = ""
			m.blocked = false
			m.ready = false
			m.buffering = false
		}
	}
	switch {
	case index < 0:
		if oldID == "" {
			e.issueLocked(r, "stop", 0)
		}
		e.publishQueueLocked(r, "RemoveItems")
	case wait:
		e.markBlockedLocked(ctx, r, actor, r.item)
		e.beginWaitLocked(r, pos)
	default:
		r.generation++
		r.updated = e.now()
		e.publishQueueLocked(r, "NewPlaylist")
	}
}

func (e *Engine) queueEntriesLocked(ctx context.Context, r *room, items []core.RatingKey) ([]qitem, error) {
	queue := make([]qitem, 0, len(items))
	for _, item := range items {
		if item == 0 {
			return nil, frontend.ErrPartyForbidden
		}
		if err := e.visibleLocked(ctx, r, item); err != nil {
			return nil, err
		}
		queue = append(queue, qitem{item: item, id: uuid.NewString()})
	}
	return queue, nil
}

func (e *Engine) queueLocked(ctx context.Context, r *room, actor *member, op frontend.PartyQueue) error {
	reason := "Queue"
	selected := r.selectedID()
	pick := func(queue, sorted []qitem, index int) error {
		item := queue[index].item
		if err := e.visibleLocked(ctx, r, item); err != nil {
			return err
		}
		if err := e.streamsForLocked(ctx, actor, item); err != nil {
			return err
		}
		r.sortedQueue = sorted
		e.selectEntryLocked(ctx, r, actor, queue, index, frontend.PartyPick{Item: item}, 0, true)
		return nil
	}
	switch op.Kind {
	case "replace":
		if op.Index < 0 || op.Index >= len(op.Items) || op.Position < 0 {
			return frontend.ErrPartyForbidden
		}
		queue, err := e.queueEntriesLocked(ctx, r, op.Items)
		if err != nil {
			return err
		}
		item := queue[op.Index].item
		if err := e.streamsForLocked(ctx, actor, item); err != nil {
			return err
		}
		r.sortedQueue = nil
		if r.shuffle == "Shuffle" {
			r.sortedQueue = slices.Clone(queue)
		}
		e.selectEntryLocked(ctx, r, actor, queue, op.Index, frontend.PartyPick{Item: item}, op.Position, true)
		return nil
	case "append":
		entries, err := e.queueEntriesLocked(ctx, r, op.Items)
		if err != nil {
			return err
		}
		r.queue = append(r.queue, entries...)
		if r.shuffle == "Shuffle" {
			r.sortedQueue = append(r.sortedQueue, entries...)
		}
	case "item":
		index := queueIndex(r.queue, op.PlaylistItemID)
		if index < 0 {
			return frontend.ErrPartyNotFound
		}
		return pick(r.queue, r.sortedQueue, index)
	case "clear":
		r.sortedQueue = nil
		e.selectEntryLocked(ctx, r, actor, nil, -1, frontend.PartyPick{}, 0, false)
		return nil
	case "remove":
		remove := make(map[string]bool, len(op.PlaylistItemIDs)+1)
		for _, id := range op.PlaylistItemIDs {
			remove[id] = true
		}
		if op.PlaylistItemID != "" {
			remove[op.PlaylistItemID] = true
		}
		next := make([]qitem, 0, len(r.queue))
		successor := -1
		for index, entry := range r.queue {
			if remove[entry.id] {
				continue
			}
			if successor < 0 && index > r.index {
				successor = len(next)
			}
			next = append(next, entry)
		}
		if len(next) == len(r.queue) {
			return nil
		}
		sorted := slices.DeleteFunc(slices.Clone(r.sortedQueue), func(q qitem) bool { return remove[q.id] })
		if len(next) == 0 || (selected != "" && remove[selected] && successor < 0) {
			r.sortedQueue = sorted
			e.selectEntryLocked(ctx, r, actor, next, -1, frontend.PartyPick{}, 0, false)
			return nil
		}
		if selected != "" && remove[selected] {
			return pick(next, sorted, successor)
		}
		r.queue, r.sortedQueue = next, sorted
		reason = "RemoveItems"
	case "move":
		from := queueIndex(r.queue, op.PlaylistItemID)
		if from < 0 || op.Index < 0 || op.Index >= len(r.queue) {
			return frontend.ErrPartyForbidden
		}
		item := r.queue[from]
		r.queue = slices.Delete(r.queue, from, from+1)
		r.queue = slices.Insert(r.queue, op.Index, item)
		reason = "MoveItem"
	case "next", "prev":
		if len(r.queue) == 0 {
			return nil
		}
		next := r.index + 1
		if op.Kind == "prev" {
			next = r.index - 1
		}
		if r.repeat == "RepeatOne" && r.index >= 0 {
			next = r.index
		} else if next < 0 || next >= len(r.queue) {
			if r.repeat == "RepeatAll" {
				next = (next%len(r.queue) + len(r.queue)) % len(r.queue)
			} else {
				e.issueLocked(r, "stop", 0)
				return nil
			}
		}
		return pick(r.queue, r.sortedQueue, next)
	case "repeat":
		if op.Repeat != "RepeatNone" && op.Repeat != "RepeatOne" && op.Repeat != "RepeatAll" {
			return frontend.ErrPartyForbidden
		}
		r.repeat = op.Repeat
		reason = "RepeatMode"
	case "shuffle":
		switch op.Shuffle {
		case "Shuffle":
			if r.shuffle == "Sorted" {
				r.sortedQueue = slices.Clone(r.queue)
			}
			randv2.Shuffle(len(r.queue), func(i, j int) { r.queue[i], r.queue[j] = r.queue[j], r.queue[i] })
		case "Sorted":
			if r.shuffle == "Shuffle" {
				r.queue, r.sortedQueue = r.sortedQueue, nil
			}
		default:
			return frontend.ErrPartyForbidden
		}
		r.shuffle = op.Shuffle
		reason = "ShuffleMode"
	default:
		return frontend.ErrPartyForbidden
	}
	r.index = queueIndex(r.queue, selected)
	r.generation++
	r.updated = e.now()
	e.publishQueueLocked(r, reason)
	return nil
}

func (e *Engine) publishQueueLocked(r *room, reason string) {
	for _, m := range r.members {
		if m.caps.GroupEvents {
			e.emit(m, frontend.PartyEvent{Type: "group", View: e.viewLocked(r, m), GroupKind: "PlayQueue", Reason: reason})
		} else {
			e.emit(m, frontend.PartyEvent{Type: "snapshot", View: e.viewLocked(r, m)})
		}
	}
}

func (e *Engine) closeLocked(r *room, reason string) {
	for _, m := range r.members {
		if m.caps.GroupEvents {
			e.emit(m, frontend.PartyEvent{Type: "group", GroupKind: "GroupLeft", View: e.viewLocked(r, m)})
		} else {
			e.emit(m, frontend.PartyEvent{Type: "closed", Reason: reason, View: e.viewLocked(r, m)})
		}
	}
	delete(e.rooms, r.id)
	delete(e.codes, r.code)
	delete(e.invites, r.invite)
}

func (e *Engine) removeLocked(r *room, m *member, reason string) {
	if m.caps.GroupEvents {
		e.emit(m, frontend.PartyEvent{Type: "group", GroupKind: "GroupLeft"})
	} else {
		e.emit(m, frontend.PartyEvent{Type: "closed", Reason: reason})
	}
	next := r.members[:0]
	for _, o := range r.members {
		if o != m {
			next = append(next, o)
		}
	}
	r.members = next
	if len(r.members) == 0 {
		e.closeLocked(r, reason)
		return
	}
	if m.host {
		r.members[0].host = true
	}
	r.generation++
	r.updated = e.now()
	for _, o := range r.members {
		if o.caps.GroupEvents {
			e.emit(o, frontend.PartyEvent{Type: "group", View: e.viewLocked(r, o), GroupKind: "UserLeft", SubjectViewerID: m.viewer.ID})
		} else {
			e.emit(o, frontend.PartyEvent{Type: "snapshot", View: e.viewLocked(r, o)})
		}
	}
	e.resumeIfReadyLocked(r)
}

func (e *Engine) announceLocked(r *room, m *member, joined bool) {
	for _, o := range r.members {
		if o.caps.GroupEvents {
			if o == m && joined {
				e.emit(o, frontend.PartyEvent{Type: "group", View: e.viewLocked(r, o), GroupKind: "GroupJoined"})
				if len(r.queue) > 0 {
					e.emit(o, frontend.PartyEvent{Type: "group", View: e.viewLocked(r, o), GroupKind: "PlayQueue", Reason: "NewPlaylist"})
				}
			} else if joined {
				e.emit(o, frontend.PartyEvent{Type: "group", View: e.viewLocked(r, o), GroupKind: "UserJoined", SubjectViewerID: m.viewer.ID})
			}
		} else {
			e.emit(o, frontend.PartyEvent{Type: "snapshot", View: e.viewLocked(r, o)})
		}
	}
}

func (e *Engine) catchupLocked(r *room, m *member) {
	current := r.last != nil && r.last.SelectionRevision == r.revision && r.last.PlaylistItemID == r.selectedID()
	if m.caps.GroupEvents {
		e.emit(m, frontend.PartyEvent{Type: "group", View: e.viewLocked(r, m), GroupKind: "GroupJoined"})
		if len(r.queue) > 0 || r.revision > 0 {
			e.emit(m, frontend.PartyEvent{Type: "group", View: e.viewLocked(r, m), GroupKind: "PlayQueue", Reason: "NewPlaylist"})
		}
		if current && r.last.ExecuteAt.After(e.now()) {
			cmd := *r.last
			cmd.SessionID = m.session
			e.emit(m, frontend.PartyEvent{Type: "command", View: e.viewLocked(r, m), Command: cmd})
		}
		return
	}
	e.emit(m, frontend.PartyEvent{Type: "snapshot", View: e.viewLocked(r, m)})
	if current && (r.phase == "playing" || r.last.ExecuteAt.After(e.now())) {
		cmd := *r.last
		cmd.SessionID = m.session
		e.emit(m, frontend.PartyEvent{Type: "transport", View: e.viewLocked(r, m), Command: cmd})
	}
}

func (e *Engine) snapshotsLocked(r *room) {
	for _, m := range r.members {
		if m.caps.SocketSnapshots {
			e.emit(m, frontend.PartyEvent{Type: "snapshot", View: e.viewLocked(r, m)})
		}
	}
}

func (e *Engine) stateLocked(r *room, reason string) {
	for _, m := range r.members {
		if m.caps.GroupEvents {
			e.emit(m, frontend.PartyEvent{Type: "group", View: e.viewLocked(r, m), GroupKind: "StateUpdate", Reason: reason})
		}
	}
}

func (e *Engine) emit(m *member, ev frontend.PartyEvent) {
	if m == nil || m.viewer == nil {
		return
	}
	e.sendSubLocked(frontend.PartyActor{Viewer: m.viewer, Device: m.device, Protocol: m.protocol, Capabilities: m.caps}, ev)
}

func (e *Engine) sendSubLocked(actor frontend.PartyActor, ev frontend.PartyEvent) {
	s := e.subs[actorKey(actor)]
	if s == nil {
		return
	}
	send(s.ch, ev)
}

func (e *Engine) deny(actor frontend.PartyActor, kind string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sendSubLocked(actor, frontend.PartyEvent{Type: "group", GroupKind: kind})
}

func send(ch chan frontend.PartyEvent, ev frontend.PartyEvent) {
	if ch == nil {
		return
	}
	select {
	case ch <- ev:
	default:
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- ev:
		default:
		}
	}
}

func (e *Engine) viewLocked(r *room, self *member) frontend.PartyView {
	at := e.now()
	// Before a scheduled start, the playhead is the start position at the
	// command's execution time. Clients begin extrapolating from there.
	if !r.paused && at.Before(r.anchorAt) {
		at = r.anchorAt
	}
	hostUp := false
	members := make([]frontend.PartyMember, 0, len(r.members))
	for _, m := range r.members {
		if m.host && m.connected {
			hostUp = true
		}
		name := ""
		var id int64
		if m.viewer != nil {
			id = m.viewer.ID
			name = m.viewer.Title
			if name == "" {
				name = m.viewer.Username
			}
		}
		members = append(members, frontend.PartyMember{
			ViewerID: id, Name: name, Protocol: m.protocol, DeviceID: deviceID(m.device),
			Host: m.host, Self: m == self, Connected: m.connected, Ready: m.ready,
			Buffering: m.buffering, Lobby: m.lobby, IgnoreWait: m.ignore, Blocked: m.blocked,
		})
	}
	queue := make([]frontend.PartyQueueItem, 0, len(r.queue))
	for _, q := range r.queue {
		queue = append(queue, frontend.PartyQueueItem{Item: q.item, ContentID: e.itemID(q.item), PlaylistItemID: q.id})
	}
	role := "guest"
	canT, canM, ignore := false, false, false
	session := ""
	var token, code, invite, invitePath string
	if self != nil {
		if self.host {
			role = "host"
		}
		canT = r.canTransport(self)
		canM = self.host
		ignore = self.ignore
		session = self.session
		token = self.token
		code, invite = r.code, r.invite
		invitePath = "/rooms/join?token=" + url.QueryEscape(invite)
	}
	return frontend.PartyView{
		RoomID: r.id, Code: code, JoinToken: invite, RoomToken: token,
		InvitePath: invitePath, Name: r.name,
		Phase: r.phase, Playback: r.play, SelectionMode: r.mode, GuestPolicy: r.policy, Role: role,
		SelectionRevision: r.revision, Generation: r.generation, Item: r.item, ContentID: e.itemID(r.item),
		FileID: r.fileID, LibraryID: r.libraryID, Paused: r.paused, Position: r.positionAt(at), PositionAt: at,
		Rate: r.rate, HostConnected: hostUp, CanTransport: canT, CanManage: canM,
		IgnoreWait: ignore, AttachedSessionID: session, Members: members, Repeat: r.repeat, Shuffle: r.shuffle,
		Queue: queue, QueueIndex: r.index, UpdatedAt: r.updated,
	}
}

func (e *Engine) freshCodeLocked() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	for {
		var raw [8]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "ETHER" + strconv.FormatInt(e.now().Unix()%1000, 10)
		}
		buf := make([]byte, 8)
		for i, b := range raw {
			buf[i] = alphabet[int(b)%len(alphabet)]
		}
		code := string(buf)
		if _, used := e.codes[code]; !used {
			return code
		}
	}
}

func secret() string {
	var b [24]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func canonicalID(id string) (string, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(id))
	if err != nil {
		return "", frontend.ErrPartyNotFound
	}
	return parsed.String(), nil
}

var _ frontend.WatchParty = (*Engine)(nil)
