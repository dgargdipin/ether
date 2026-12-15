// Package stats records owner analytics from observed playback and provider data.
// It never reconstructs device or bandwidth information from watch counts.
package stats

import (
	"container/list"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/braedonsaunders/ether/internal/catalog" // summary joins the catalogue
	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/usenet"
)

func init() {
	store.Register("stats", 29, `ALTER TABLE stats_plays ADD COLUMN attempt_outcome TEXT NOT NULL DEFAULT '';`)
	store.Register("stats", 1, `
CREATE TABLE stats_plays (id TEXT PRIMARY KEY,user_id INTEGER NOT NULL,rating_key INTEGER NOT NULL,username TEXT NOT NULL,title TEXT NOT NULL,platform TEXT NOT NULL,device TEXT NOT NULL,decision TEXT NOT NULL,started INTEGER NOT NULL,updated INTEGER NOT NULL,ended INTEGER NOT NULL DEFAULT 0,bytes INTEGER NOT NULL DEFAULT 0,watched_ms INTEGER NOT NULL DEFAULT 0,duration_ms INTEGER NOT NULL DEFAULT 0,completed INTEGER NOT NULL DEFAULT 0,failovers INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '',timeline INTEGER NOT NULL DEFAULT 0,timeline_state TEXT NOT NULL DEFAULT '');
CREATE INDEX stats_plays_started ON stats_plays(started DESC);
CREATE INDEX stats_plays_user ON stats_plays(user_id,started DESC);
CREATE TABLE stats_provider_days (provider TEXT NOT NULL,day TEXT NOT NULL,bytes INTEGER NOT NULL,articles INTEGER NOT NULL,misses INTEGER NOT NULL,errors INTEGER NOT NULL,PRIMARY KEY(provider,day));
CREATE TABLE stats_snapshots (kind TEXT PRIMARY KEY,payload TEXT NOT NULL,at INTEGER NOT NULL);
CREATE TABLE stats_costs (kind TEXT NOT NULL,id TEXT NOT NULL,monthly REAL NOT NULL,currency TEXT NOT NULL,PRIMARY KEY(kind,id));
`)
	// node_id records which node observed a play so a starting node closes
	// only its own interrupted sessions, never another live node's.
	store.Register("stats", 6, `ALTER TABLE stats_plays ADD COLUMN node_id TEXT NOT NULL DEFAULT '';
CREATE INDEX stats_plays_open ON stats_plays(node_id) WHERE ended=0;`)
	// Viewer experience (Activity › Experience). measured marks plays
	// recorded with this accounting; older rows keep 0 and show no start
	// time or buffering rather than invented numbers.
	store.Register("stats", 8, `ALTER TABLE stats_plays ADD COLUMN measured INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN played INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN pictured INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN ttff_ms INTEGER NOT NULL DEFAULT -1;
ALTER TABLE stats_plays ADD COLUMN start_failed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN buffer_events INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN buffer_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN down_failovers INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN source_kbps INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN uhd INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN hdr INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN remote INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN origin TEXT NOT NULL DEFAULT '';
ALTER TABLE stats_plays ADD COLUMN release_name TEXT NOT NULL DEFAULT '';
ALTER TABLE stats_plays ADD COLUMN reason_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE stats_plays ADD COLUMN reason_detail TEXT NOT NULL DEFAULT '';`)
	store.Register("stats", 9, `ALTER TABLE stats_plays ADD COLUMN quality_fallback TEXT NOT NULL DEFAULT '';`)
	store.Register("stats", 10, `ALTER TABLE stats_plays ADD COLUMN client_ip TEXT;
ALTER TABLE stats_plays ADD COLUMN audio_copy INTEGER;`)
	store.Register("stats", 15, `ALTER TABLE stats_plays ADD COLUMN channel_id TEXT NOT NULL DEFAULT '';
ALTER TABLE stats_plays ADD COLUMN channel_name TEXT NOT NULL DEFAULT '';
ALTER TABLE stats_plays ADD COLUMN channel_number TEXT NOT NULL DEFAULT '';`)
	store.Register("stats", 16, `ALTER TABLE stats_plays ADD COLUMN live_source_name TEXT NOT NULL DEFAULT '';
ALTER TABLE stats_plays ADD COLUMN live_login_label TEXT NOT NULL DEFAULT '';
ALTER TABLE stats_plays ADD COLUMN live_login_number INTEGER NOT NULL DEFAULT 0;`)
	store.Register("stats", 17, `ALTER TABLE stats_plays ADD COLUMN chapter_count INTEGER;`)
	// ObserveState correlates every progress event by (user_id, rating_key)
	// among open plays; keep that lookup off the full per-viewer history index.
	store.Register("stats", 18, `CREATE INDEX stats_plays_live ON stats_plays(user_id,rating_key) WHERE ended=0;`)
	store.Register("stats", 19, `ALTER TABLE stats_plays ADD COLUMN source_indexer TEXT NOT NULL DEFAULT '';`)
	store.Register("stats", 20, `ALTER TABLE stats_plays ADD COLUMN attempt_ms INTEGER;`)
	store.Register("stats", 21, `
CREATE INDEX stats_plays_history_started ON stats_plays(started DESC) WHERE attempt_ms IS NULL;
CREATE INDEX stats_plays_history_user ON stats_plays(user_id,started DESC) WHERE attempt_ms IS NULL;
CREATE INDEX stats_plays_attempt_started ON stats_plays(started DESC) WHERE attempt_ms IS NOT NULL;
CREATE INDEX stats_plays_attempt_user ON stats_plays(user_id,started DESC) WHERE attempt_ms IS NOT NULL;`)
	// Keep watch-state time separate from session time so watched_ms can use the larger.
	store.Register("stats", 22, `ALTER TABLE stats_plays ADD COLUMN timeline_ms INTEGER NOT NULL DEFAULT 0;`)
	store.Register("stats", 23, `ALTER TABLE stats_plays ADD COLUMN client_protocol TEXT NOT NULL DEFAULT '';`)
	store.Register("stats", 24, `ALTER TABLE stats_plays ADD COLUMN release_id TEXT NOT NULL DEFAULT '';`)
	// Older reports could accrue wall-clock time during a failed VOD start.
	store.Register("stats", 26, `UPDATE stats_plays SET watched_ms=0 WHERE channel_id='' AND start_failed=1 AND pictured=0 AND watched_ms>0;`)
	store.Register("stats", 27, `ALTER TABLE stats_plays ADD COLUMN timeline_position BIGINT NOT NULL DEFAULT -1;
UPDATE stats_plays SET timeline=0 WHERE ended=0;`)
	store.Register("stats", 28, `ALTER TABLE stats_plays ADD COLUMN screen_width INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_plays ADD COLUMN screen_height INTEGER NOT NULL DEFAULT 0;`)
	store.RegisterAfter("stats_seen_devices", "stats")
	store.Register("stats_seen_devices", 1, `ALTER TABLE stats_plays ADD COLUMN product TEXT NOT NULL DEFAULT '';
ALTER TABLE stats_plays ADD COLUMN device_match TEXT NOT NULL DEFAULT '';
CREATE INDEX stats_plays_device_latest ON stats_plays(platform,device,updated DESC,id DESC);`)
	// Backfill device_match for older plays where it can be derived:
	// 1. Copy device_match from the latest play of the same (platform, device)
	//    that recorded it (recovers pre-v1 plays and headerless plays).
	// 2. Post-v1 plays (product <> '') that still have empty device_match came
	//    from protocols without a separate Device field (Jellyfin/Emby, Silo,
	//    Vela) or headerless Plex, where device IS the runtime match field.
	// 3. Propagate those derived values back to pre-v1 plays of the same
	//    (platform, device). Pre-v1 plays with no post-v1 play stay empty.
	store.Register("stats_seen_devices", 2, `UPDATE stats_plays SET device_match=COALESCE((SELECT p2.device_match FROM stats_plays p2 WHERE p2.platform=stats_plays.platform AND p2.device=stats_plays.device AND p2.device_match<>'' ORDER BY p2.updated DESC,p2.id DESC LIMIT 1),'') WHERE device_match='' AND device<>'';
UPDATE stats_plays SET device_match=device WHERE device_match='' AND product<>'' AND device<>'';
UPDATE stats_plays SET device_match=COALESCE((SELECT p2.device_match FROM stats_plays p2 WHERE p2.platform=stats_plays.platform AND p2.device=stats_plays.device AND p2.device_match<>'' ORDER BY p2.updated DESC,p2.id DESC LIMIT 1),'') WHERE device_match='' AND product='' AND device<>'';`)
	// The hardware model the client reported (X-Plex-Model). Seen devices
	// shows it so two clients with the same device name (every Apple TV
	// says "Apple TV") can be told apart. Older plays stay empty.
	store.Register("stats_seen_devices", 3, `ALTER TABLE stats_plays ADD COLUMN model TEXT NOT NULL DEFAULT '';`)
}

type Options struct {
	// DeliveredVOD observes the first proven media delivery from apps that
	// do not send a timeline. The callback must return without blocking and
	// use the viewing ID as its idempotency key.
	DeliveredVOD func(id string, viewerID int64, key core.RatingKey, app core.Protocol, started time.Time)

	Newsletter  func(context.Context, NewsletterReport) error
	StopSession func(string) error
	// MessageSession shows an owner message on a stream's player, and with
	// stop ends the stream with it as the reason. The result is sent back
	// as the response body; ok is false when the stream is gone.
	MessageSession func(ctx context.Context, id, message string, stop bool) (result any, ok bool, err error)
	SessionExists  func(string) bool
	Session        func(string) (*core.PlaySession, bool)
	LiveSessions   func() []*core.PlaySession
	LocalityReason func(ip string, remote bool) string
	Playback       core.Playback
	Providers      func() []usenet.ProviderStats
	Indexers       func(context.Context) ([]newznab.Remaining, error)
	Logger         *slog.Logger
	Now            func() time.Time
	// NodeID identifies this node in a cluster. Plays are tagged with it and
	// New closes only this node's unfinished plays. Empty for a standalone
	// server, which therefore closes every unfinished play as before.
	NodeID string
	// Availability, when set (clustered nodes), holds play records the
	// database cannot take through an outage (the latest per play) and
	// skips periodic provider snapshots while the database is down; their
	// counters are cumulative, so nothing is lost. Nil writes synchronously.
	Availability      *store.Availability
	AsyncObservations bool
	// MetadataType maps a rating key to a Plex metadata type number for
	// Dashboard media rows. Zero or nil skips the play.
	MetadataType func(core.RatingKey) int
	// AccountName labels a user on Dashboard media rows.
	AccountName func(int64) string
	// Debrid and Stream report this node's cumulative debrid account and
	// streaming-engine counters; the sampler keeps their daily growth.
	Debrid func() []DebridSample
	Stream func() (StreamSample, bool)
}
type Service struct {
	db       *sql.DB
	opts     Options
	mu       sync.Mutex
	previous map[string]usenet.ProviderStats
	// Fold cache for labels first observed after the history dictionary migration.
	historyLabelFolds atomic.Pointer[map[string]string]
	// prevDebrid and prevStream are the last debrid samples (under mu).
	prevDebrid map[string]DebridSample
	prevStream StreamSample
	// vmu serializes play records: viewings maps playback sessions onto
	// history rows, and a row's writes must land in observation order.
	vmu        sync.Mutex
	viewings   *viewings
	playWrites map[string]*list.List
	// plays holds play records through a database outage (clustered).
	plays            *store.Outbox[string, playSnapshot]
	playObservations *store.Outbox[string, queuedPlay]
	observations     *store.Outbox[uint64, func(context.Context) error]
	observationID    atomic.Uint64
	dash             *Dashboard

	timelineMu      sync.Mutex
	timelineCh      chan timelineCmd
	timelineCancel  context.CancelFunc
	timelineClosed  bool
	timelineDropped uint64
	timelineDone    chan struct{}
	logSink         *SessionLogSink
}

func (s *Service) liveSession(id string) (*core.PlaySession, bool) {
	if s.opts.Session != nil {
		return s.opts.Session(id)
	}
	if s.opts.Playback != nil {
		return s.opts.Playback.Session(id)
	}
	return nil, false
}

// playSnapshot freezes the row's cumulative state at one observation.
type playSnapshot struct {
	p                                     core.PlaySession
	at                                    time.Time
	version                               uint64
	live                                  bool
	ended                                 bool
	problem                               string
	releaseID                             string
	watchedMS                             int64
	completed                             bool
	measure                               playMeasure
	chapters                              *int
	channelID, channelName, channelNumber string
	liveSourceName, liveLoginLabel        string
	liveLoginNumber                       int
	delivery                              *viewingDelivery
}

type queuedPlay struct {
	snapshot playSnapshot
	viewing  *viewing
}

// Snapshots already contain cumulative counters and carry pending effects.
// Diagnostic slots instead hold one coherent sample, ordered by its time.
func newerPlay(old, next playSnapshot) playSnapshot {
	if keepOldPlay(old, next) {
		return old
	}
	return next
}

func keepOldPlay(old, next playSnapshot) bool {
	if next.p.Experience != nil && next.p.Experience.AttemptMS != nil {
		return old.at.After(next.at)
	}
	return old.version > next.version
}

// viewingDelivery is shared by snapshots of the same viewing. Its parameters
// come from first delivery and its acknowledgement survives outbox replay.
type viewingDelivery struct {
	once     sync.Once
	id       string
	viewer   int64
	key      core.RatingKey
	protocol core.Protocol
	started  time.Time
}

func New(db *sql.DB, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	svc := &Service{db: db, opts: opts, previous: map[string]usenet.ProviderStats{}, viewings: newViewings(), dash: NewDashboard(DashboardOptions{Now: opts.Now})}
	svc.dash.registry = newDeviceRegistry(db, opts.Logger)
	if devices, err := svc.dash.registry.load(); err != nil {
		opts.Logger.Warn("load device registry", "err", err)
	} else {
		if opts.AsyncObservations && store.DialectOf(db) == store.SQLite {
			next, err := svc.dash.registry.reserveLocalIDs()
			if err != nil {
				opts.Logger.Warn("reserve local playback device IDs", "err", err)
			} else {
				svc.dash.nextDev = next
			}
		}
		for i := range devices {
			device := devices[i]
			if device.CreatedAt == 0 {
				device.CreatedAt = opts.Now().Unix()
				svc.dash.registry.update(device)
			}
			svc.dash.byClient[device.ClientIdentifier] = &device
			svc.dash.byID[device.ID] = &device
		}
	}
	if opts.AsyncObservations {
		svc.playObservations = store.NewOutbox(store.OutboxOptions[string, queuedPlay]{
			Name: "playback observations", Logger: opts.Logger, Cap: 2048, Timeout: time.Second,
			MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
			Merge: func(old, next queuedPlay) queuedPlay {
				if keepOldPlay(old.snapshot, next.snapshot) {
					return old
				}
				if next.snapshot.p.Client.Model == "" {
					next.snapshot.p.Client.Model = old.snapshot.p.Client.Model
				}
				return next
			},
			Apply: func(ctx context.Context, rowID string, q queuedPlay) error {
				svc.vmu.Lock()
				turn := svc.enqueuePlayWrite(rowID)
				svc.vmu.Unlock()
				return svc.persistViewing(ctx, q.snapshot, rowID, q.viewing, turn)
			},
		})
		svc.observations = store.NewOutbox(store.OutboxOptions[uint64, func(context.Context) error]{
			Name: "playback and indexer stats", Logger: opts.Logger, Cap: 2048, Timeout: time.Second,
			MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
			Apply: func(ctx context.Context, _ uint64, write func(context.Context) error) error { return write(ctx) },
		})
	}
	if opts.Availability != nil {
		svc.plays = store.NewOutbox(store.OutboxOptions[string, playSnapshot]{
			Name: "playback stats", Availability: opts.Availability, Logger: opts.Logger, Merge: newerPlay,
			Apply: func(ctx context.Context, _ string, r playSnapshot) error { return svc.record(ctx, r) },
		})
	}
	if _, err := db.Exec(`UPDATE stats_plays SET ended=updated WHERE ended=0 AND node_id=?`, opts.NodeID); err != nil {
		opts.Logger.Warn("close prior playback stats", "err", err)
	}
	// The first start with experience accounting dates "measured from".
	if _, err := db.Exec(`INSERT INTO stats_snapshots(kind,payload,at) VALUES(?,'{}',?) ON CONFLICT(kind) DO NOTHING`, measuredSinceKind, opts.Now().Unix()); err != nil {
		opts.Logger.Warn("record experience start", "err", err)
	}
	return svc
}

// ObservePlayback is suitable for playback.Manager.Subscribe.
func (s *Service) ObservePlayback(ev playback.Event) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, queuePlayObservation{}, true)
	if ev.Session == nil {
		return
	}
	ended := ev.Kind == "stop" || ev.Kind == "attempt"
	if !ended && ev.Kind == "error" && (s.opts.Session != nil || s.opts.Playback != nil) {
		if _, live := s.liveSession(ev.Session.ID); !live {
			ended = true
		}
	}
	var err error
	if ev.Kind == "refusal" {
		err = s.recordRefusal(ctx, *ev.Session, ev.At, ev.Error)
	} else {
		err = s.Record(ctx, ev.Session, ended, ev.Error)
	}
	if err != nil {
		s.opts.Logger.Warn("record playback stats", "err", err)
	}
}

type queuePlayObservation struct{}
type samplePlayObservation struct{}

// QueueRecord captures a playback event without waiting for the database writer.
func (s *Service) QueueRecord(ctx context.Context, p *core.PlaySession, ended bool, problem string) error {
	return s.Record(context.WithValue(ctx, queuePlayObservation{}, true), p, ended, problem)
}

// Record observes a playback session and upserts the history row of the
// viewing it belongs to (viewing.go): sessions of one viewer, client and
// title within the play-session window share a row, and a row is written
// only once media was delivered or the attempt failed. On a clustered node
// a record the database cannot take is held and written when it is back.
func (s *Service) Record(ctx context.Context, p *core.PlaySession, ended bool, problem string) error {
	if p == nil || p.ID == "" || (problem == "" && unreportedInfuseRead(p)) {
		return nil
	}
	// Internal virtual-channel programme feeders belong to the channel's live
	// viewing session, never as separate VOD plays.
	if strings.HasPrefix(p.ClientID, "channel-input/") || strings.HasPrefix(p.Client.ClientID, "channel-input/") {
		return nil
	}
	problem = clampTimelineText(problem)
	if p.Experience != nil && p.Experience.AttemptMS != nil {
		return s.writeAttempt(ctx, p, problem)
	}
	return s.recordViewing(ctx, p, s.opts.Now().UTC(), ended, problem, false)
}

func (s *Service) recordViewing(ctx context.Context, p *core.PlaySession, at time.Time, ended bool, problem string, refusal bool) error {
	s.vmu.Lock()
	r, rowID, v, ok := s.viewings.observe(*p, at, ended, problem, refusal)
	if rowID != "" && rowID != p.ID {
		s.aliasTimelineSession(p.ID, rowID)
	}
	if !ok {
		s.vmu.Unlock()
		return nil
	}
	if s.playObservations != nil && ctx.Value(queuePlayObservation{}) != nil {
		err := s.enqueuePlayObservation(rowID, r, v)
		s.vmu.Unlock()
		return err
	}
	turn := s.enqueuePlayWrite(rowID)
	s.vmu.Unlock()
	err := s.persistViewing(ctx, r, rowID, v, turn)
	if s.playObservations != nil && ctx.Value(samplePlayObservation{}) != nil && store.IsRetryableWrite(err) {
		return s.enqueuePlayObservation(rowID, r, v)
	}
	return err
}

func (s *Service) persistViewing(ctx context.Context, r playSnapshot, rowID string, v *viewing, turn *list.Element) error {
	defer s.finishPlayWrite(rowID, turn)
	select {
	case <-turn.Value.(chan struct{}):
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if v != nil {
		s.vmu.Lock()
		superseded := v.persistedVersion >= r.version
		s.vmu.Unlock()
		if superseded {
			return nil
		}
	}
	if err := s.writePlayRecord(ctx, r); err != nil {
		return err
	}
	if v != nil {
		s.vmu.Lock()
		v.persistedVersion = r.version
		s.viewings.acknowledge(v, r.version)
		s.vmu.Unlock()
	}
	return nil
}

// enqueuePlayWrite reserves a turn in observation order. The caller holds vmu.
func (s *Service) enqueuePlayWrite(rowID string) *list.Element {
	if s.playWrites == nil {
		s.playWrites = make(map[string]*list.List)
	}
	queue := s.playWrites[rowID]
	if queue == nil {
		queue = list.New()
		s.playWrites[rowID] = queue
	}
	ready := make(chan struct{})
	turn := queue.PushBack(ready)
	if queue.Front() == turn {
		close(ready)
	}
	return turn
}

func (s *Service) finishPlayWrite(rowID string, turn *list.Element) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	queue := s.playWrites[rowID]
	first := queue.Front() == turn
	queue.Remove(turn)
	if queue.Len() == 0 {
		delete(s.playWrites, rowID)
	} else if first {
		// Removing a canceled waiter in the middle must leave the active
		// writer in charge of handing off to the next surviving waiter.
		close(queue.Front().Value.(chan struct{}))
	}
}

// Infuse can read a Jellyfin file before posting /Sessions/Playing. The
// captured client starts with byte ranges and omits PlaySessionId on those
// reads. Activity requires a client timeline or a file GET on an explicitly
// requested PlaybackInfo binding.
func unreportedInfuseRead(p *core.PlaySession) bool {
	// An archive has its own delivery evidence. Explicit failures also
	// belong in History even if the client never sent a timeline.
	if p.Origin == "Catch-up" || (p.Experience != nil && p.Experience.StartFailure != "") {
		return false
	}
	return p.Client.Protocol == "jellyfin" && p.LiveChannel == nil && p.ViewOffset == nil &&
		!p.PlaybackInfoRead && clientreg.InfuseJellyfin(p.Client.Product)
}

func (s *Service) queueObservation(write func(context.Context) error) error {
	if !s.observations.Enqueue(s.observationID.Add(1), write) {
		return errors.New("stats: observation queue closed")
	}
	return nil
}

func (s *Service) writePlayRecord(ctx context.Context, r playSnapshot) error {
	if s.playObservations != nil && ctx.Value(queuePlayObservation{}) != nil {
		return s.enqueuePlayObservation(r.p.ID, r, nil)
	}
	if s.plays != nil {
		_, err := s.plays.Write(ctx, r.p.ID, r)
		return err
	}
	return s.record(ctx, r)
}

func (s *Service) enqueuePlayObservation(rowID string, r playSnapshot, v *viewing) error {
	if !s.playObservations.Enqueue(rowID, queuedPlay{snapshot: r, viewing: v}) {
		return errors.New("stats: play observation queue closed")
	}
	return nil
}

// Close flushes device metadata, timeline writes, and play records held through a database outage.
// The caller controls the shutdown budget with ctx.
func (s *Service) Close(ctx context.Context) error {
	var err error
	if s.observations != nil {
		err = s.observations.Close(ctx)
	}
	if s.playObservations != nil {
		err = errors.Join(err, s.playObservations.Close(ctx))
	}
	if s.dash.registry != nil {
		err = errors.Join(err, s.dash.registry.close(ctx))
	}
	if s.plays != nil {
		err = errors.Join(err, s.plays.Close(ctx))
	}
	err = errors.Join(err, s.closeTimeline(ctx))
	return err
}

// WaitForShutdown joins the database writers signalled by Close, even when
// its flush deadline expired. The store must stay open until they exit.
func (s *Service) WaitForShutdown() {
	if s.dash.registry != nil {
		<-s.dash.registry.done
		<-s.dash.registry.observerDone
	}
	if s.timelineDone != nil {
		<-s.timelineDone
	}
}

// OutboxStatus reports play records held through a database outage; ok is
// false on a standalone server.
func (s *Service) OutboxStatus() (st store.OutboxStatus, ok bool) {
	if s.plays == nil {
		return st, false
	}
	return s.plays.Status(), true
}

func (s *Service) record(ctx context.Context, r playSnapshot) error {
	p, now, ended, problem := &r.p, r.at, r.ended, clampTimelineText(r.problem)
	start := p.StartedAt
	if start.IsZero() {
		start = now
	}
	end := int64(0)
	if ended {
		end = now.Unix()
	}
	device := p.Client.DeviceName
	if device == "" {
		device = p.Client.Device
	}
	if p.Experience != nil && p.Experience.AttemptMS != nil {
		return s.recordAttempt(ctx, r, start, device, problem)
	}
	deviceMatch := p.Client.Device
	if deviceMatch == "" {
		deviceMatch = p.Client.DeviceName
	}
	clientID := p.Client.ClientID
	if clientID == "" {
		clientID = p.ClientID
	}
	var registered Device
	if clientID != "" {
		registered = s.dash.SeeDevice(clientID, device, p.Client.Platform)
	}
	q := r.measure
	watchedMS := r.watchedMS
	if !r.live && q.pictured == 0 {
		watchedMS = 0
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,bytes,watched_ms,completed,duration_ms,failovers,error,node_id,`+
		`measured,played,pictured,ttff_ms,start_failed,buffer_events,buffer_ms,down_failovers,source_kbps,uhd,hdr,remote,origin,release_name,reason_kind,reason_detail,quality_fallback,client_ip,audio_copy,product,device_match,channel_id,channel_name,channel_number,live_source_name,live_login_label,live_login_number,chapter_count,model,source_indexer,client_protocol,release_id,screen_width,screen_height,attempt_outcome) `+
		`VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET username=excluded.username,title=excluded.title,platform=excluded.platform,device=excluded.device,decision=COALESCE(NULLIF(excluded.decision,''),stats_plays.decision),updated=excluded.updated,`+
		`ended=excluded.ended,started=CASE WHEN stats_plays.attempt_ms IS NULL THEN stats_plays.started ELSE excluded.started END,attempt_ms=NULL,product=CASE WHEN excluded.product='' THEN stats_plays.product ELSE excluded.product END,device_match=CASE WHEN excluded.device_match='' THEN stats_plays.device_match ELSE excluded.device_match END,`+
		`model=CASE WHEN excluded.model='' THEN stats_plays.model ELSE excluded.model END,`+
		`client_protocol=COALESCE(NULLIF(excluded.client_protocol,''),stats_plays.client_protocol),`+
		`bytes=CASE WHEN excluded.bytes>stats_plays.bytes THEN excluded.bytes ELSE stats_plays.bytes END,`+
		`watched_ms=CASE WHEN excluded.channel_id='' AND excluded.pictured=0 THEN 0 WHEN excluded.watched_ms>stats_plays.watched_ms THEN excluded.watched_ms ELSE stats_plays.watched_ms END,`+
		`timeline_ms=CASE WHEN excluded.channel_id='' AND excluded.pictured=0 THEN 0 ELSE stats_plays.timeline_ms END,`+
		`timeline=CASE WHEN excluded.ended<>0 OR excluded.pictured=0 THEN 0 ELSE stats_plays.timeline END,`+
		`completed=CASE WHEN excluded.completed>stats_plays.completed THEN excluded.completed ELSE stats_plays.completed END,`+
		`duration_ms=CASE WHEN excluded.duration_ms>stats_plays.duration_ms THEN excluded.duration_ms ELSE stats_plays.duration_ms END,`+
		`failovers=excluded.failovers,error=CASE WHEN excluded.error<>'' OR (stats_plays.start_failed=1 AND excluded.pictured=1 AND excluded.start_failed=0) THEN excluded.error ELSE stats_plays.error END,node_id=excluded.node_id,`+
		// The viewing (viewing.go) holds the row's experience totals.
		`measured=excluded.measured,played=excluded.played,pictured=excluded.pictured,ttff_ms=excluded.ttff_ms,start_failed=excluded.start_failed,`+
		`buffer_events=excluded.buffer_events,buffer_ms=excluded.buffer_ms,down_failovers=excluded.down_failovers,`+
		// Media facts are replaced only by a record that knows them.
		`source_kbps=CASE WHEN excluded.source_kbps>0 THEN excluded.source_kbps ELSE stats_plays.source_kbps END,`+
		`uhd=CASE WHEN excluded.source_kbps>0 THEN excluded.uhd ELSE stats_plays.uhd END,`+
		`hdr=CASE WHEN excluded.source_kbps>0 THEN excluded.hdr ELSE stats_plays.hdr END,`+
		`remote=excluded.remote,client_ip=COALESCE(excluded.client_ip,stats_plays.client_ip),audio_copy=CASE WHEN excluded.decision='' THEN stats_plays.audio_copy ELSE excluded.audio_copy END,`+
		`origin=CASE WHEN excluded.origin='' THEN stats_plays.origin ELSE excluded.origin END,`+
		`source_indexer=CASE WHEN excluded.source_indexer='' THEN stats_plays.source_indexer ELSE excluded.source_indexer END,`+
		`release_name=CASE WHEN excluded.release_name='' THEN stats_plays.release_name ELSE excluded.release_name END,`+
		`release_id=CASE WHEN excluded.release_id='' THEN stats_plays.release_id ELSE excluded.release_id END,`+
		`reason_kind=CASE WHEN excluded.decision='' THEN stats_plays.reason_kind ELSE excluded.reason_kind END,`+
		`reason_detail=CASE WHEN excluded.decision='' THEN stats_plays.reason_detail ELSE excluded.reason_detail END,`+
		`quality_fallback=CASE WHEN excluded.quality_fallback='' THEN stats_plays.quality_fallback ELSE excluded.quality_fallback END,`+
		`channel_id=CASE WHEN excluded.channel_id='' THEN stats_plays.channel_id ELSE excluded.channel_id END,`+
		`channel_name=CASE WHEN excluded.channel_name='' THEN stats_plays.channel_name ELSE excluded.channel_name END,`+
		`channel_number=CASE WHEN excluded.channel_number='' THEN stats_plays.channel_number ELSE excluded.channel_number END,`+
		`live_source_name=CASE WHEN excluded.live_source_name='' THEN stats_plays.live_source_name ELSE excluded.live_source_name END,`+
		`live_login_label=CASE WHEN excluded.live_source_name='' THEN stats_plays.live_login_label ELSE excluded.live_login_label END,`+
		`live_login_number=CASE WHEN excluded.live_source_name='' THEN stats_plays.live_login_number ELSE excluded.live_login_number END,`+
		`attempt_outcome=CASE WHEN excluded.error='' AND stats_plays.error<>'' AND NOT (stats_plays.start_failed=1 AND excluded.pictured=1 AND excluded.start_failed=0) THEN stats_plays.attempt_outcome WHEN excluded.error=stats_plays.error AND excluded.error<>'' AND ?=1 THEN stats_plays.attempt_outcome ELSE excluded.attempt_outcome END,`+
		`screen_width=excluded.screen_width,screen_height=excluded.screen_height,chapter_count=excluded.chapter_count`,
		p.ID, p.UserID, int64(p.Key), p.Username, p.TitleName, p.Client.Platform, device, string(p.Decision), start.Unix(), now.Unix(), end, p.BytesServed, watchedMS, store.BoolInt(r.completed), p.Info.Duration.Milliseconds(), p.Failovers, problem, s.opts.NodeID,
		1, q.played, q.pictured, q.ttffMS, q.startFailed, q.bufferEvents, q.bufferMS, p.DownFailovers, q.sourceKbps, q.uhd, q.hdr, q.remote, p.Origin, q.release, q.reasonKind, q.reasonDetail, p.QualityFallback, nullIP(p.Client.ClientIP), audioCopy(p), p.Client.Product, deviceMatch, r.channelID, r.channelName, r.channelNumber, r.liveSourceName, r.liveLoginLabel, r.liveLoginNumber, r.chapters, p.Client.Model, p.SourceIndexer, p.Client.Protocol, r.releaseID, p.Screen.Width, p.Screen.Height, encodeAttemptOutcome(p.AttemptOutcome, problem, q.pictured != 0 || p.BytesServed > 0, ended), store.BoolInt(p.AttemptOutcome.IsZero()))
	if err == nil && r.delivery != nil && s.opts.DeliveredVOD != nil {
		d := r.delivery
		d.once.Do(func() { s.opts.DeliveredVOD(d.id, d.viewer, d.key, d.protocol, d.started) })
	}
	if err == nil && clientID != "" {
		if s.dash.registry.localWrites != nil {
			if registered.ID > 1 {
				err = s.dash.registry.noteLocalPlay(ctx, registered, now.Unix(), p.ID)
			}
		} else {
			_, err = s.db.ExecContext(ctx, `UPDATE stats_device_registry SET last_seen=?,latest_play_id=? WHERE client_identifier=? AND last_seen<=?`, now.Unix(), p.ID, clientID, now.Unix())
		}
	}
	return err
}

// timelineDelta credits consecutive playing reports after the first picture.
// When the current report has a position, both positions must establish motion.
const timelineDelta = `CASE WHEN pictured=1 AND timeline_state='playing' AND report.state='playing'
	AND timeline>0 AND report.at>timeline AND report.at-timeline<=60000 THEN
	CASE WHEN report.position<0 THEN report.at-timeline
		WHEN timeline_position<0 OR report.position<=timeline_position THEN 0
		WHEN report.position-timeline_position>report.at-timeline+2000 THEN 0
		WHEN report.position-timeline_position<report.at-timeline THEN report.position-timeline_position
		ELSE report.at-timeline END
	ELSE 0 END`

// ObserveState correlates timeline data only when exactly one active session
// matches the user/title. Plex state events do not identify the client.
func (s *Service) ObserveState(ev state.Event) {
	// Imported history updates watch state, not the currently playing session.
	if ev.Imported {
		return
	}
	if !ev.Offline {
		capture := func(ctx context.Context) error { return s.observeOnlineState(ctx, ev) }
		var err error
		if s.observations != nil {
			err = s.queueObservation(capture)
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err = capture(ctx)
			cancel()
		}
		if err != nil {
			s.opts.Logger.Warn("record timeline stats", "err", err)
		}
	}
	if ev.Kind == state.EventCompleted && s.dash != nil && s.opts.MetadataType != nil {
		if typ := s.opts.MetadataType(ev.Key); typ > 0 {
			name := ""
			if s.opts.AccountName != nil {
				name = s.opts.AccountName(ev.UserID)
			}
			s.dash.RecordPlay(ev.UserID, name, ev.Origin.ClientID, typ, int64(ev.Duration/time.Second))
		}
	}
}

func (s *Service) observeOnlineState(ctx context.Context, ev state.Event) error {
	isTimeline := ev.Kind == state.EventProgress || ev.Kind == state.EventPlayback
	if !isTimeline && ev.Kind != state.EventProgress && ev.Kind != state.EventCompleted && ev.Kind != state.EventScrobble {
		return nil
	}
	now := ev.At
	if now.IsZero() {
		now = s.opts.Now()
	}
	// These reports can be replayed after a writer hold. A play created
	// after the event or on another known surface cannot be its target.
	const eligible = `user_id=? AND rating_key=? AND ended=0 AND channel_id='' AND started<=?
AND (?='' OR client_protocol='' OR client_protocol=?)`
	scope := []any{ev.UserID, int64(ev.Key), now.Unix(), string(ev.Origin.Surface), string(ev.Origin.Surface)}
	completed := 0
	var newlyCompletedID string
	if ev.Completed && ev.Kind != state.EventPlayback {
		completed = 1
		var id string
		var prevCompleted, count int
		if err := s.db.QueryRowContext(ctx,
			`SELECT id,completed,(SELECT COUNT(*) FROM stats_plays WHERE `+eligible+`) FROM stats_plays WHERE `+eligible+` LIMIT 1`,
			append(slices.Clone(scope), scope...)...,
		).Scan(&id, &prevCompleted, &count); err == nil && count == 1 && prevCompleted == 0 {
			newlyCompletedID = id
		}
	}
	position := int64(-1)
	if !ev.Origin.TimelinePositionOmitted && (ev.HasOffset || ev.Offset > 0) {
		position = ev.Offset.Milliseconds()
	}
	var timelineAt int64
	if isTimeline && ev.State != "" {
		timelineAt = now.UnixMilli()
	}
	_, err := s.db.ExecContext(ctx, `WITH report(at,state,position) AS (VALUES (CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS BIGINT)))
		UPDATE stats_plays SET timeline_ms=timeline_ms+`+timelineDelta+`,
		watched_ms=CASE WHEN timeline_ms+`+timelineDelta+`>watched_ms THEN timeline_ms+`+timelineDelta+` ELSE watched_ms END,
		timeline=CASE WHEN pictured=1 AND report.at>0 AND report.at>=timeline THEN report.at ELSE timeline END,
		timeline_state=CASE WHEN pictured=1 AND report.at>0 AND report.at>=timeline THEN report.state ELSE timeline_state END,
		timeline_position=CASE WHEN pictured=1 AND report.at>0 AND report.at>=timeline THEN report.position ELSE timeline_position END,
		duration_ms=CASE WHEN CAST(? AS BIGINT)>duration_ms THEN CAST(? AS BIGINT) ELSE duration_ms END,
		completed=CASE WHEN CAST(? AS BIGINT)>completed THEN CAST(? AS BIGINT) ELSE completed END
		FROM report
		WHERE id=(SELECT id FROM stats_plays WHERE `+eligible+`)
		AND (SELECT COUNT(*) FROM stats_plays WHERE `+eligible+`)=1`,
		append(append([]any{timelineAt, ev.State, position, ev.Duration.Milliseconds(), ev.Duration.Milliseconds(), completed, completed}, scope...), scope...)...)
	if err != nil {
		return err
	}
	if newlyCompletedID != "" {
		s.ObserveTimeline(playback.TimelineEvent{
			SessionID: newlyCompletedID,
			At:        now,
			Kind:      "completed",
			Level:     "info",
			Message:   "Playback completed",
		})
	}
	return nil
}

// Dashboard is the in-memory Plex Dashboard store for this node.
func (s *Service) Dashboard() *Dashboard { return s.dash }

// Run samples active bandwidth and provider counters until cancellation.
func (s *Service) Run(ctx context.Context) {
	s.Sample(ctx)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Sample(ctx)
		}
	}
}
func (s *Service) Sample(ctx context.Context) {
	s.vmu.Lock()
	s.viewings.prune(s.opts.Now().UTC())
	s.vmu.Unlock()
	if s.playObservations != nil && s.dash.registry.localWrites != nil {
		// Take the cheap write when available so explicit samples remain
		// visible immediately. A held writer must not discard the sampled
		// bytes or delay sampling every device in turn.
		bounded, cancel := context.WithTimeout(store.WithoutSQLiteWriterWait(ctx), 250*time.Millisecond)
		defer cancel()
		ctx = context.WithValue(bounded, samplePlayObservation{}, true)
	}
	if s.opts.Availability.Down() {
		// Plays are held by Record; cumulative provider counters and
		// snapshots simply wait for the next sample after the outage.
		if s.opts.Playback != nil {
			for _, p := range s.opts.Playback.Sessions() {
				_ = s.Record(ctx, p, false, "")
			}
		}
		if s.opts.LiveSessions != nil {
			for _, p := range s.opts.LiveSessions() {
				if p.ViewerState == "playing" && core.SessionActiveStream(p) {
					_ = s.Record(ctx, p, false, "")
				}
			}
		}
		return
	}
	if s.opts.Playback != nil {
		for _, p := range s.opts.Playback.Sessions() {
			if err := s.Record(ctx, p, false, ""); err != nil {
				s.opts.Logger.Warn("sample play stats", "err", err)
			}
		}
	}
	if s.opts.LiveSessions != nil {
		for _, p := range s.opts.LiveSessions() {
			if p.ViewerState != "playing" || !core.SessionActiveStream(p) {
				continue
			}
			if err := s.Record(ctx, p, false, ""); err != nil {
				s.opts.Logger.Warn("sample live play stats", "err", err)
			}
		}
	}
	if err := s.MaybeNewsletter(ctx); err != nil {
		s.opts.Logger.Warn("weekly newsletter queue failed")
	}
	if s.opts.Providers != nil {
		if err := s.SnapshotProviders(ctx, s.opts.Providers()); err != nil {
			s.opts.Logger.Warn("sample provider stats", "err", err)
		}
	}
	if s.opts.Indexers != nil {
		if v, err := s.opts.Indexers(ctx); err == nil {
			s.snapshot(ctx, "indexers", v)
		}
	}
	if s.opts.Debrid != nil {
		if err := s.SnapshotDebrid(ctx, s.opts.Debrid()); err != nil {
			s.opts.Logger.Warn("sample debrid stats", "err", err)
		}
	}
	if s.opts.Stream != nil {
		if v, ok := s.opts.Stream(); ok {
			if err := s.SnapshotStream(ctx, v); err != nil {
				s.opts.Logger.Warn("sample stream stats", "err", err)
			}
		}
	}
}
func (s *Service) snapshot(ctx context.Context, kind string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO stats_snapshots(kind,payload,at) VALUES(?,?,?) ON CONFLICT(kind) DO UPDATE SET payload=excluded.payload,at=excluded.at`, kind, string(b), s.opts.Now().Unix())
	return err
}
func (s *Service) SnapshotProviders(ctx context.Context, ps []usenet.ProviderStats) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	day := s.opts.Now().UTC().Format("2006-01-02")
	delta := func(n, o int64) int64 {
		if n < o {
			return n
		}
		return n - o
	}
	for _, p := range ps {
		id := p.ID
		if id == "" {
			id = p.Host
		}
		old := s.previous[id]
		_, err := s.db.ExecContext(ctx, `INSERT INTO stats_provider_days(provider,day,bytes,articles,misses,errors,backfill_saves,body_misses,body_takedowns,spillovers) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(provider,day) DO UPDATE SET bytes=stats_provider_days.bytes+excluded.bytes,articles=stats_provider_days.articles+excluded.articles,misses=stats_provider_days.misses+excluded.misses,errors=stats_provider_days.errors+excluded.errors,backfill_saves=stats_provider_days.backfill_saves+excluded.backfill_saves,body_misses=stats_provider_days.body_misses+excluded.body_misses,body_takedowns=stats_provider_days.body_takedowns+excluded.body_takedowns,spillovers=stats_provider_days.spillovers+excluded.spillovers`, id, day, delta(p.Bytes, old.Bytes), delta(p.Articles, old.Articles), delta(p.Misses, old.Misses), delta(p.Errors, old.Errors), delta(p.BackfillSaves, old.BackfillSaves), delta(p.BodyMisses, old.BodyMisses), delta(p.BodyTakedowns, old.BodyTakedowns), delta(p.Spillovers, old.Spillovers))
		if err != nil {
			return err
		}
		s.previous[id] = p
	}
	return s.snapshot(ctx, "providers", ps)
}

func nullIP(ip string) any {
	if ip == "" {
		return nil
	}
	return ip
}

func audioCopy(p *core.PlaySession) any {
	if p.Decision != core.DecisionRemux {
		return nil
	}
	if p.DecisionAudioCopy {
		return 1
	}
	return 0
}

type Play struct {
	AttemptOutcome  core.AttemptOutcome `json:"attemptOutcome,omitzero"`
	Screen          core.ScreenSize     `json:"screen,omitzero"`
	IP              *string             `json:"ip"`
	ID              string              `json:"id"`
	UserID          int64               `json:"userId"`
	Key             int64               `json:"ratingKey"`
	Username        string              `json:"username"`
	Title           string              `json:"title"`
	ChannelID       string              `json:"channelId,omitempty"`
	ChannelName     string              `json:"channelName,omitempty"`
	ChannelNumber   string              `json:"channelNumber,omitempty"`
	LiveSourceName  string              `json:"liveSourceName,omitempty"`
	LiveLoginLabel  string              `json:"liveLoginLabel,omitempty"`
	LiveLoginNumber int                 `json:"liveLoginNumber,omitempty"`
	Platform        string              `json:"platform"`
	Device          string              `json:"device"`
	Decision        string              `json:"decision"`
	ClientProtocol  core.Protocol       `json:"clientProtocol,omitempty"`
	DeliveryKind    string              `json:"deliveryKind"`
	Started         int64               `json:"started"`
	Updated         int64               `json:"updated"`
	Ended           int64               `json:"ended"`
	Bytes           int64               `json:"bytes"`
	WatchedMS       int64               `json:"watchedMs"`
	StartMS         *int64              `json:"startMs"`
	DurationMS      int64               `json:"durationMs"`
	Completed       bool                `json:"completed"`
	FailedStart     bool                `json:"failedStart,omitempty"`
	Failovers       int                 `json:"failovers"`
	Error           string              `json:"error"`
	ReleaseID       string              `json:"releaseId,omitempty"`
	ReleaseName     string              `json:"releaseName,omitempty"`
	QualityFallback string              `json:"qualityFallback,omitempty"`
}

func (s *Service) History(ctx context.Context, since, until time.Time, user int64, limit int) ([]Play, error) {
	where, args := historyWindow(since, until, user)
	pending := s.pendingPlays()
	rows, err := historyRows(ctx, s.db, where, args, limit)
	if err != nil || len(pending) == 0 {
		return rows, err
	}
	return mergeHistory(rows, pendingHistoryRows(pending, since, until, user, ""), limit), nil
}

// History includes delivered plays, failed starts, and terminal refusals.
const historyRecorded = `(attempt_ms IS NULL AND (` + confirmedDelivery + ` OR ` + advancedPlayback + ` OR ` + historyFailedStart + ` OR error<>''))`
const historyRefused = `(attempt_ms IS NOT NULL AND id LIKE '` + refusalRowPrefix + `%')`
const firstHistoryYear = 2000

type historyYearRange struct {
	CurrentYear int `json:"currentYear"`
	OldestYear  int `json:"oldestYear,omitempty"`
}

func (s *Service) historyRange(ctx context.Context) (historyYearRange, error) {
	span := historyYearRange{CurrentYear: s.opts.Now().UTC().Year()}
	since := time.Date(firstHistoryYear, 1, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(span.CurrentYear+1, 1, 1, 0, 0, 0, 0, time.UTC)
	where, args := historyWindow(since, until, 0)
	recordedTable, refusedTable := "stats_plays", "stats_plays"
	if store.DialectOf(s.db) == store.SQLite {
		recordedTable += " INDEXED BY stats_history_totals_by_start"
		refusedTable += " INDEXED BY stats_history_refused_by_start"
	}
	// Seek to the first entry in each partial index. This is independent of the
	// selected period, search and viewer, and never aggregates the play history.
	const ordered = ` ORDER BY started ASC LIMIT 1`
	var oldest sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MIN(started) FROM (
		SELECT started FROM (SELECT started FROM `+recordedTable+` WHERE `+historyRecorded+` AND `+where+ordered+`) AS recorded
		UNION ALL
		SELECT started FROM (SELECT started FROM `+refusedTable+` WHERE `+historyRefused+` AND `+where+ordered+`) AS refused
	) AS first_plays`, append(args, args...)...).Scan(&oldest)
	if oldest.Valid {
		span.OldestYear = time.Unix(oldest.Int64, 0).UTC().Year()
	}
	return span, err
}

func historyWindow(since, until time.Time, user int64) (string, []any) {
	where := `started>=? AND started<?`
	args := []any{since.Unix(), until.Unix()}
	if user != 0 {
		where += ` AND user_id=?`
		args = append(args, user)
	}
	return where, args
}

type historyReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func historyRows(ctx context.Context, db historyReader, where string, args []any, limit int) ([]Play, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	const keys = `SELECT id,started FROM stats_plays WHERE `
	const bound = ` ORDER BY started DESC LIMIT ?`
	pageArgs := append(slices.Clone(args), limit)
	pageArgs = append(pageArgs, args...)
	pageArgs = append(pageArgs, limit, limit)
	// Limit both populations before merging. The outer lookup only decodes
	// the final page, and neither branch needs to sort an unfiltered window.
	rows, err := db.QueryContext(ctx, `WITH page AS MATERIALIZED (
		SELECT id,started FROM (`+keys+historyRecorded+` AND `+where+bound+`) recorded
		UNION ALL
		SELECT id,started FROM (`+keys+historyRefused+` AND `+where+bound+`) refused`+bound+`
	) SELECT p.id,user_id,rating_key,username,title,channel_id,channel_name,channel_number,live_source_name,live_login_label,live_login_number,platform,device,decision,client_protocol,p.started,updated,ended,bytes,watched_ms,duration_ms,completed,failovers,error,client_ip,
		`+historyFailedStart+`,`+measuredStartMS+`,`+deliveryKind+`,
		release_id,release_name,screen_width,screen_height,quality_fallback,attempt_outcome
	FROM page CROSS JOIN stats_plays p WHERE p.id=page.id ORDER BY page.started DESC`, pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Play{}
	for rows.Next() {
		var p Play
		var outcome string
		if err := rows.Scan(&p.ID, &p.UserID, &p.Key, &p.Username, &p.Title, &p.ChannelID, &p.ChannelName, &p.ChannelNumber, &p.LiveSourceName, &p.LiveLoginLabel, &p.LiveLoginNumber, &p.Platform, &p.Device, &p.Decision, &p.ClientProtocol, &p.Started, &p.Updated, &p.Ended, &p.Bytes, &p.WatchedMS, &p.DurationMS, &p.Completed, &p.Failovers, &p.Error, &p.IP, &p.FailedStart, &p.StartMS, &p.DeliveryKind, &p.ReleaseID, &p.ReleaseName, &p.Screen.Width, &p.Screen.Height, &p.QualityFallback, &outcome); err != nil {
			return nil, err
		}
		p.Error = clampTimelineText(p.Error)
		p.AttemptOutcome = decodeAttemptOutcome(outcome)
		out = append(out, p)
	}
	return out, rows.Err()
}

type historyTotals struct {
	Plays         int64 `json:"plays"`
	UniqueViewers int64 `json:"uniqueViewers"`
	WatchedMS     int64 `json:"watchedMs"`
	Completed     int64 `json:"completed"`
}

type historyPage struct {
	Rows   []Play        `json:"rows"`
	Totals historyTotals `json:"totals"`
}

func (s *Service) readHistory(ctx context.Context, since, until time.Time, user int64, query string, withTotals bool) (historyPage, error) {
	const limit = 500
	where, args := historyWindow(since, until, user)
	query = strings.TrimSpace(query)
	var page historyPage
	if query == "" && !withTotals {
		rows, err := s.History(ctx, since, until, user, limit)
		return historyPage{Rows: rows}, err
	}
	pending := s.pendingPlays()
	// Resolving labels, reading rows, and counting totals must see the same
	// plays, including concurrent writes and viewer renames.
	d := store.DialectOf(s.db)
	opts := &sql.TxOptions{ReadOnly: true}
	if d == store.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	var filter historyFilter
	var needle string
	if query != "" {
		needle = namematch.Fold(query)
		if needle == "" || strings.ContainsRune(needle, 0) {
			return historyPage{Rows: []Play{}}, nil
		}
		filter, err = s.historySearch(ctx, tx, d, needle)
		if err != nil {
			return page, err
		}
	}
	listWhere, listArgs := where, args
	if filter.clause != "" {
		listWhere += ` AND ` + filter.listClause()
		listArgs = append(slices.Clone(args), filter.args...)
	}
	page.Rows, err = historyRows(ctx, tx, listWhere, listArgs, limit)
	if err != nil {
		return page, err
	}
	visible := pendingHistoryRows(pending, since, until, user, needle)
	if len(visible) > 0 {
		page.Rows = mergeHistory(page.Rows, visible, limit)
	}
	if withTotals {
		page.Totals, err = readHistoryTotals(ctx, tx, d, where, args, filter)
		if err == nil && len(visible) > 0 {
			err = addPendingHistoryTotals(ctx, tx, &page.Totals, listWhere, listArgs, visible)
		}
	}
	return page, err
}

func readHistoryTotals(ctx context.Context, tx *sql.Tx, d store.Dialect, where string, args []any, filter historyFilter) (historyTotals, error) {
	var totals historyTotals
	filteredWhere, filteredArgs := where, args
	if filter.clause != "" {
		filteredWhere += ` AND ` + filter.clause
		filteredArgs = append(slices.Clone(args), filter.args...)
	}
	var groups string
	var groupArgs []any
	if filter.complementDimension != "" {
		// A viewer with no remaining matches must also leave the viewer count.
		// Subtract counts before rolling per-viewer groups up into the totals.
		groups = historyViewerGroups(d, where, "", true) + ` UNION ALL ` + historyViewerGroups(d, filteredWhere, filter.complementDimension, false)
		groupArgs = append(slices.Clone(args), args...)
		groupArgs = append(groupArgs, filteredArgs...)
		groupArgs = append(groupArgs, filteredArgs...)
	} else {
		groups = historyViewerGroups(d, filteredWhere, "", filter.clause == "")
		groupArgs = append(slices.Clone(filteredArgs), filteredArgs...)
	}
	prefix := ""
	if d == store.SQLite && (filter.clause == "" || filter.complementDimension != "") {
		prefix = store.SQLiteOnly
	}
	err := tx.QueryRowContext(ctx, prefix+`WITH grouped AS (`+groups+`
	), viewers AS (
		SELECT SUM(plays) AS plays, SUM(watched) AS watched, SUM(completed) AS completed
		FROM grouped GROUP BY user_id HAVING SUM(plays)>0
	) SELECT CAST(COALESCE(SUM(plays),0) AS BIGINT), COUNT(*), CAST(COALESCE(SUM(watched),0) AS BIGINT),
		CAST(COALESCE(SUM(completed),0) AS BIGINT) FROM viewers`, groupArgs...).Scan(
		&totals.Plays, &totals.UniqueViewers, &totals.WatchedMS, &totals.Completed)
	return totals, err
}

func historyViewerGroups(d store.Dialect, where, complementDimension string, unfiltered bool) string {
	const counts = `SELECT user_id, COUNT(*) AS plays, SUM(watched_ms) AS watched, SUM(completed) AS completed FROM stats_plays`
	const subtract = `SELECT user_id, -COUNT(*) AS plays, -SUM(watched_ms) AS watched, -SUM(completed) AS completed FROM stats_plays`
	selectGroup, recordedIndex, refusedIndex := counts, "", ""
	if complementDimension != "" {
		selectGroup = subtract
		if d == store.SQLite {
			// Drive the complement from the selective dimension before grouping.
			recordedIndex = ` INDEXED BY stats_history_search_` + complementDimension
			refusedIndex = recordedIndex + `_refused`
		}
	} else if d == store.SQLite && unfiltered {
		// Stream each GROUP BY in index order instead of sorting all plays.
		recordedIndex = ` INDEXED BY stats_history_totals_by_viewer`
		refusedIndex = ` INDEXED BY stats_history_refused_by_viewer`
	}
	return selectGroup + recordedIndex + ` WHERE ` + historyRecorded + ` AND ` + where + ` GROUP BY user_id UNION ALL ` +
		selectGroup + refusedIndex + ` WHERE ` + historyRefused + ` AND ` + where + ` GROUP BY user_id`
}

type Bucket struct {
	Label string `json:"label"`
	// Key identifies the bucket's subject when it has one: a title's or
	// show's rating key, or a viewer's user id (for artwork and avatars).
	Key string `json:"key,omitempty"`
	// ChannelID identifies a Live TV channel bucket so the console shows the
	// channel logo rather than looking up a catalogue poster.
	ChannelID string `json:"channelId,omitempty"`
	Plays     int64  `json:"plays"`
	WatchedMS int64  `json:"watchedMs"`
	Bytes     int64  `json:"bytes"`
}
type Summary struct {
	ViewingReport
	Heatmap        []HeatCell      `json:"heatmap"`
	DailyKinds     []DailyKind     `json:"dailyKinds"`
	DailyDelivery  []DailyDelivery `json:"dailyDelivery"`
	PeakStreams    int             `json:"peakStreams"`
	AvgBitrateKbps float64         `json:"avgBitrateKbps"`
	Decisions      []Bucket        `json:"decisions"`
	Origins        []Bucket        `json:"origins"`
	Qualities      []Bucket        `json:"qualities"`
	Places         []Bucket        `json:"places"`
	Shows          []Bucket        `json:"shows"`
	Genres         []Bucket        `json:"genres"`
	Kinds          []Bucket        `json:"kinds"`
	Daily          []Bucket        `json:"daily"`
	Hourly         []Bucket        `json:"hourly"`
	Platforms      []Bucket        `json:"platforms"`
	Users          []Bucket        `json:"users"`
}

// friendlyPlatform normalises raw client platform slugs case-insensitively to
// owner-facing names before Delivery aggregates play counts and transfer bytes.
// mapped reports whether raw matched a known canonical platform table entry.
func friendlyPlatform(raw string) (label string, mapped bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", true
	}
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	switch b.String() {
	case "", "unknown", "generic":
		return "", true
	case "web", "plexweb", "browser", "html5":
		return "Web", true
	case "tvos", "appletv", "appletvos":
		return "Apple TV", true
	case "ios", "iphone", "ipod":
		return "iOS", true
	case "ipados", "ipad":
		return "iPadOS", true
	case "visionos", "applevision":
		return "visionOS", true
	case "macos", "macosx", "osx", "darwin", "mac":
		return "macOS", true
	case "androidtv":
		return "Android TV", true
	case "googletv":
		return "Google TV", true
	case "firetv", "fireos", "amazonfiretv":
		return "Fire TV", true
	case "android":
		return "Android", true
	case "linux":
		return "Linux", true
	case "windows", "win32", "win64", "uwp":
		return "Windows", true
	case "tizen", "samsung", "samsungtizen":
		return "Tizen", true
	case "webos", "lgwebos", "netcast":
		return "webOS", true
	case "roku":
		return "Roku", true
	case "chromecast":
		return "Chromecast", true
	case "xbox":
		return "Xbox", true
	case "playstation", "ps4", "ps5":
		return "PlayStation", true
	case "vidaa", "hisense":
		return "VIDAA", true
	case "vizio", "smartcast":
		return "Vizio", true
	case "kodi":
		return "Kodi", true
	case "chrome":
		return "Chrome", true
	case "safari":
		return "Safari", true
	case "firefox":
		return "Firefox", true
	case "edge":
		return "Edge", true
	}
	if s == strings.ToLower(s) && s[0] >= 'a' && s[0] <= 'z' {
		return strings.ToUpper(s[:1]) + s[1:], false
	}
	return s, false
}

func mergePlatformBuckets(raw []Bucket) []Bucket {
	if len(raw) == 0 {
		return []Bucket{}
	}
	byKey := make(map[string]int, len(raw))
	out := make([]Bucket, 0, len(raw))
	for _, b := range raw {
		trimmed := strings.TrimSpace(b.Label)
		label, mapped := friendlyPlatform(trimmed)
		key := strings.ToLower(label)
		if idx, ok := byKey[key]; ok {
			out[idx].Plays += b.Plays
			out[idx].WatchedMS += b.WatchedMS
			out[idx].Bytes += b.Bytes
			if !mapped && trimmed != strings.ToLower(trimmed) {
				out[idx].Label = trimmed
			}
			continue
		}
		byKey[key] = len(out)
		out = append(out, Bucket{
			Label:     label,
			Plays:     b.Plays,
			WatchedMS: b.WatchedMS,
			Bytes:     b.Bytes,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Plays != out[j].Plays {
			return out[i].Plays > out[j].Plays
		}
		if out[i].Bytes != out[j].Bytes {
			return out[i].Bytes > out[j].Bytes
		}
		return out[i].Label < out[j].Label
	})
	return out
}

func (s *Service) daysWindow(days int) (since, until time.Time) {
	if days <= 0 {
		days = 30
	}
	now := s.opts.Now().UTC()
	return now.AddDate(0, 0, -days), now.Add(time.Second)
}

func tzShift(tzMinutes ...int) int {
	if len(tzMinutes) > 0 && tzMinutes[0] >= -1440 && tzMinutes[0] <= 1440 {
		return tzMinutes[0] * 60
	}
	return 0
}

// Activity returns daily observed playback totals over the same rolling window,
// timezone bucketing, and play filter as Summary (GET /stats/summary?days=<days>),
// oldest first, including empty days so overview charts keep a continuous axis.
func (s *Service) Activity(ctx context.Context, days int, tzMinutes ...int) ([]core.ActivityDay, error) {
	if days <= 0 {
		days = 30
	}
	if days > 3660 {
		days = 3660
	}
	since, until := s.daysWindow(days)
	shift := tzShift(tzMinutes...)
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT (started+%d)/86400,COUNT(*),CAST(COALESCE(SUM(watched_ms),0) AS BIGINT),COUNT(DISTINCT user_id) FROM stats_plays WHERE started>=? AND started<? AND `+summaryPlayFilter+` GROUP BY 1 ORDER BY 1`,
		shift,
	), since.Unix(), until.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type agg struct {
		plays     int
		watchedMS int64
		viewers   int
	}
	byDay := map[int64]agg{}
	for rows.Next() {
		var dayIdx int64
		var a agg
		if err := rows.Scan(&dayIdx, &a.plays, &a.watchedMS, &a.viewers); err != nil {
			return nil, err
		}
		byDay[dayIdx] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Cover every local calendar day overlapping [since, until), matching
	// Summary's rolling window so summing daily entries equals Summary totals.
	firstDay := (since.Unix() + int64(shift)) / 86400
	lastDay := (until.Unix() - 1 + int64(shift)) / 86400
	out := make([]core.ActivityDay, 0, lastDay-firstDay+1)
	for d := firstDay; d <= lastDay; d++ {
		ad := core.ActivityDay{Date: time.Unix(d*86400, 0).UTC().Format("2006-01-02")}
		if a, ok := byDay[d]; ok {
			ad.Plays = a.plays
			ad.WatchedMS = a.watchedMS
			ad.Hours = math.Round(float64(a.watchedMS)/360000) / 10
			ad.UniqueViewers = a.viewers
		}
		out = append(out, ad)
	}
	return out, nil
}

func (s *Service) Summary(ctx context.Context, since, until time.Time, user int64, tzMinutes ...int) (Summary, error) {
	report, err := s.Report(ctx, since, until, user)
	out := Summary{ViewingReport: report}
	if err != nil {
		return out, err
	}
	predicate, args := reportPredicate(since, until, user, "")
	where := ` FROM stats_plays WHERE ` + predicate
	var bitrateBytes, bitrateTime int64
	err = s.db.QueryRowContext(ctx, `SELECT CAST(COALESCE(SUM(CASE WHEN watched_ms>0 THEN bytes ELSE 0 END),0) AS BIGINT),CAST(COALESCE(SUM(CASE WHEN watched_ms>0 THEN watched_ms ELSE 0 END),0) AS BIGINT)`+where, args...).Scan(&bitrateBytes, &bitrateTime)
	if err != nil {
		return out, err
	}
	if bitrateTime > 0 {
		out.AvgBitrateKbps = float64(bitrateBytes) * 8 / float64(bitrateTime)
	}
	shift := tzShift(tzMinutes...)
	// Day and hour buckets group on integer arithmetic (portable across
	// SQLite and PostgreSQL) and are labelled here, in UTC.
	day := func(n int64) string { return time.Unix(n*86400, 0).UTC().Format("2006-01-02") }
	hour := func(n int64) string { return fmt.Sprintf("%02d", n) }
	groups := []struct {
		expr  string
		dst   *[]Bucket
		order string
		label func(int64) string // set when expr is numeric
	}{{fmt.Sprintf(`(started+%d)/86400`, shift), &out.Daily, "1", day}, {fmt.Sprintf(`((started+%d)/3600)%%24`, shift), &out.Hourly, "1", hour}, {deliveryKind, &out.Decisions, "2 DESC, 1", nil}, {`CASE WHEN origin='' THEN 'Other' ELSE origin END`, &out.Origins, "2 DESC, 1", nil}, {`CASE WHEN uhd<>0 AND hdr<>0 THEN '4K HDR' WHEN uhd<>0 THEN '4K' WHEN hdr<>0 THEN 'HDR' ELSE 'HD/SD' END`, &out.Qualities, "2 DESC, 1", nil}, {`CASE WHEN remote<>0 THEN 'away' ELSE 'home' END`, &out.Places, "2 DESC, 1", nil}, {`CASE WHEN channel_id<>'' OR origin='Catch-up' THEN 'live' WHEN rating_key/1000000000000000=1 THEN 'movie' WHEN rating_key/1000000000000000=4 THEN 'episode' ELSE 'unknown' END`, &out.Kinds, "2 DESC, 1", nil}, {`platform`, &out.Platforms, "2 DESC, 1", nil}}
	for _, g := range groups {
		*g.dst = []Bucket{}
		limit := " LIMIT 366"
		if g.dst == &out.Daily {
			limit = ""
		}
		rows, err := s.db.QueryContext(ctx, `SELECT `+g.expr+`,COUNT(*),CAST(COALESCE(SUM(watched_ms),0) AS BIGINT),CAST(COALESCE(SUM(bytes),0) AS BIGINT)`+where+` GROUP BY 1 ORDER BY `+g.order+limit, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var b Bucket
			var n int64
			var dst any = &b.Label
			if g.label != nil {
				dst = &n
			}
			if err := rows.Scan(dst, &b.Plays, &b.WatchedMS, &b.Bytes); err != nil {
				rows.Close()
				return out, err
			}
			if g.label != nil {
				b.Label = g.label(n)
			}
			if (g.dst == &out.Decisions || g.dst == &out.Kinds) && b.Label == "unknown" {
				continue
			}
			*g.dst = append(*g.dst, b)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, err
		}
	}
	out.Platforms = mergePlatformBuckets(out.Platforms)
	out.Users, err = s.viewerBuckets(ctx, where, args)
	if err != nil {
		return out, err
	}
	if err := s.dailyKinds(ctx, &out, where, args, shift, day); err != nil {
		return out, err
	}
	if err := s.catalogSummary(ctx, &out, user); err != nil {
		return out, err
	}
	if err := s.activitySummary(ctx, &out, where, args, shift); err != nil {
		return out, err
	}
	return out, s.peakStreams(ctx, &out, user)
}

type Cost struct {
	Kind     string  `json:"kind"`
	ID       string  `json:"id"`
	Monthly  float64 `json:"monthly"`
	Currency string  `json:"currency"`
}

// costKinds are the sources a plan price can belong to: Usenet providers,
// indexers, debrid accounts and IPTV sources.
var costKinds = map[string]bool{"provider": true, "indexer": true, "debrid": true, "iptv": true}

func (s *Service) SetCost(ctx context.Context, c Cost) error {
	c.Currency = strings.ToUpper(c.Currency)
	validCurrency := len(c.Currency) == 3
	for _, r := range c.Currency {
		if r < 'A' || r > 'Z' {
			validCurrency = false
		}
	}
	if !costKinds[c.Kind] || c.ID == "" || c.Monthly < 0 || c.Monthly > 1000000 || math.IsNaN(c.Monthly) || math.IsInf(c.Monthly, 0) || !validCurrency {
		return fmt.Errorf("kind, ID, nonnegative price and three-letter currency required")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO stats_costs(kind,id,monthly,currency) VALUES(?,?,?,?) ON CONFLICT(kind,id) DO UPDATE SET monthly=excluded.monthly,currency=excluded.currency`, c.Kind, c.ID, c.Monthly, c.Currency)
	return err
}

// DailyKind is one day's watch time split into movies, TV episodes and Live TV.
type DailyKind struct {
	Label     string `json:"label"`
	MovieMS   int64  `json:"movieMs"`
	EpisodeMS int64  `json:"episodeMs"`
	LiveMS    int64  `json:"liveMs"`
}

// dailyKinds splits each day's watch time into movies, episodes and Live TV, on
// the same local-day buckets as Daily.
func (s *Service) dailyKinds(ctx context.Context, out *Summary, where string, args []any, shift int, day func(int64) string) error {
	out.DailyKinds = []DailyKind{}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT (started+%d)/86400,`+
		`CAST(COALESCE(SUM(CASE WHEN channel_id='' AND rating_key/1000000000000000=1 THEN watched_ms ELSE 0 END),0) AS BIGINT),`+
		`CAST(COALESCE(SUM(CASE WHEN channel_id='' AND rating_key/1000000000000000=4 THEN watched_ms ELSE 0 END),0) AS BIGINT),`+
		`CAST(COALESCE(SUM(CASE WHEN channel_id<>'' OR origin='Catch-up' THEN watched_ms ELSE 0 END),0) AS BIGINT)`, shift)+
		where+` GROUP BY 1 ORDER BY 1`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		var d DailyKind
		if err := rows.Scan(&n, &d.MovieMS, &d.EpisodeMS, &d.LiveMS); err != nil {
			return err
		}
		d.Label = day(n)
		out.DailyKinds = append(out.DailyKinds, d)
	}
	return rows.Err()
}
