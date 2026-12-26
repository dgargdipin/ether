package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/store"
)

type problemsRuntime struct {
	once    sync.Once
	svc     *problems.Service
	pending atomic.Bool
	// heartbeatFailing avoids touching the database every minute while
	// the uptime heartbeat is healthy.
	heartbeatFailing  atomic.Bool
	heartbeatFailures atomic.Uint32
}

// problemsService returns the Problems service, built on first use. The
// console, the detector and the weekly report share it.
func (a *App) problemsService() *problems.Service {
	if a == nil || a.db == nil {
		return nil
	}
	a.problemsRT.once.Do(func() {
		logger := a.log
		if logger == nil {
			logger = slog.Default()
		}
		var self string
		if a.cluster != nil {
			self = a.cluster.Self().ID
		}
		a.problemsRT.svc = problems.New(problems.Options{
			DB:        a.db,
			Bus:       a.eventBus,
			LocalNode: self,
			Logs:      a.problemLogs,
			Redactor: func() func(string) string {
				if a.cfg == nil {
					return nil
				}
				return diagnostics.TextRedactor(supportSecrets(a.cfg.Read()))
			},
			Notify:  a.notifyProblem,
			Changed: a.problemsChanged,
			Actions: a.problemActions(),
			ResolveLibrarySyncName: func(ctx context.Context, id, label string) string {
				libraryID, _ := strconv.ParseInt(id, 10, 64)
				return a.pluginLibrarySyncName(ctx, core.LibraryID(libraryID), "", label)
			},
			ResolveLibrarySyncNames: a.problemLibrarySyncNames,
			RunMarker:               filepath.Join(a.opts.DataDir, "problems.running"),
			Version:                 a.opts.Version,
			Installation:            service.DetectRestart().Manager,
			ActivePlays:             a.problemActivePlays,
			Logger:                  logger.With("component", "problems"),
		})
	})
	return a.problemsRT.svc
}

func (a *App) problemLibrarySyncNames(ctx context.Context, subjects []problems.Subject) map[string]map[string]string {
	libraries := make(map[string]core.Library)
	if a.libraries != nil {
		list, _ := a.libraries.List(ctx)
		for _, library := range list {
			if library.IsPluginBacked() {
				libraries[strconv.FormatInt(int64(library.ID), 10)] = library
			}
		}
	}
	var pluginIDs []string
	seen := make(map[string]bool)
	for _, subject := range subjects {
		if id := libraries[subject.ID].PluginID; id != "" && !seen[id] {
			seen[id] = true
			pluginIDs = append(pluginIDs, id)
		}
	}
	var text map[string]map[string]string
	if manager := a.pluginManager(); manager != nil {
		text, _ = manager.EnglishTextByPlugin(ctx, pluginIDs)
	}
	out := make(map[string]map[string]string)
	for _, subject := range subjects {
		library := libraries[subject.ID]
		resolve := func(key string) (string, bool) {
			value, ok := text[library.PluginID][key]
			return value, ok
		}
		name := plugins.ResolveTextValue(library.Name, " ", resolve)
		if name == " " {
			name = plugins.ResolveTextValue(subject.Name, "A library", resolve)
		}
		if out[subject.ID] == nil {
			out[subject.ID] = make(map[string]string)
		}
		out[subject.ID][subject.Name] = name
	}
	return out
}

// problemsHandler serves the console's Problems routes.
func (a *App) problemsHandler() http.Handler {
	if svc := a.problemsService(); svc != nil {
		return svc
	}
	return nil
}

// wireProblems starts detection off the event bus.
func (a *App) wireProblems() {
	svc := a.problemsService()
	if svc == nil {
		return
	}
	// A heartbeat problem left open by the last run clears on the first
	// ping that gets through.
	a.problemsRT.heartbeatFailing.Store(true)
	svc.Start()
	// The node ID is fixed by now; read it here so the background report
	// never reads cluster state concurrently with later changes.
	cacheIssueID := "cache-folder-" + a.cacheNodeID()
	a.background.Start(originated("cache folder check", func(ctx context.Context) { a.reportCacheStartupIssue(ctx, svc, cacheIssueID) }))
	a.background.Start(originated("database folder check", func(ctx context.Context) { a.checkDatabaseFolder(ctx, svc) }))
	a.watchDatabaseReaders(svc)
	// The monitor runs until shutdown, so finite background work can drain
	// while it waits for the next scan.
	a.workers.Start(originated("library source watch", func(ctx context.Context) { a.watchLibrarySources(ctx, svc) }))
	a.closers = append(a.closers, svc.Close)
	if a.playback != nil {
		a.closers = append(a.closers, a.playback.Subscribe(a.observeProblemStart))
	}
}

func (a *App) watchLibrarySources(ctx context.Context, svc *problems.Service) {
	if a.libraries == nil || a.cfg == nil {
		return
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for ctx.Err() == nil {
		if a.cluster == nil || a.cluster.IsLeader() {
			a.checkLibrarySources(ctx, svc)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *App) checkLibrarySources(ctx context.Context, svc *problems.Service) {
	connections, version, err := a.currentArrIdentities(ctx)
	if err != nil {
		return
	}
	libs, err := a.libraries.ListCurrent(ctx)
	if err != nil {
		return
	}
	if a.clustered() {
		current, err := clusterconfig.NewShared(a.db).SharedVersion(ctx)
		if err != nil || current != version {
			return // Settings and libraries crossed a concurrent update.
		}
	}
	missing := make(map[string]string)
	for _, lib := range libs {
		for _, source := range lib.Sources {
			if !core.IsArrCatalogueSource(source) {
				continue
			}
			id := strings.TrimPrefix(source, core.ArrCatalogueSourcePrefix)
			if !slices.ContainsFunc(connections, func(row config.ArrIntegration) bool { return row.ID == id }) {
				missing[strconv.FormatInt(int64(lib.ID), 10)] = lib.Name
				break
			}
		}
	}
	query := problems.Query{Type: problems.TypeLibrarySourceMissing, Limit: 200}
	for {
		page, err := svc.List(ctx, query)
		if err != nil {
			return
		}
		for _, item := range page.Items {
			if name, ok := missing[item.Subject.ID]; !ok {
				svc.Recover(ctx, problems.TypeLibrarySourceMissing, item.Subject.ID, "")
			} else if name == item.Subject.Name {
				delete(missing, item.Subject.ID)
			}
		}
		if page.NextCursor == "" {
			break
		}
		query.Cursor = page.NextCursor
	}
	for id, name := range missing {
		svc.Report(ctx, problems.Occurrence{
			Type:    problems.TypeLibrarySourceMissing,
			Subject: problems.Subject{Kind: "library", ID: id, Name: name},
		})
	}
}

func (a *App) reportHomeSourceFailure(issue frontend.HomeSourceIssue) {
	if issue.PluginID == "" {
		return
	}
	if issue.Err != nil {
		a.log.Warn("plugin Home source unavailable", "plugin", issue.PluginID, "error_class", fmt.Sprintf("%T", issue.Err))
	}
	a.problemsService().ObservePluginSource(issue.PluginID, issue.Name, issue.Err)
}

// optionalStartup records a node-local feature failure without changing its settings.
func (a *App) optionalStartup(ctx context.Context, id, name string, err error) {
	if err != nil {
		a.log.Warn("Optional feature unavailable", "feature", name, "err", err)
	}
	// Recording the outcome reads and may write the problem list. During
	// startup that waits until the server listens.
	a.listening.afterListening(func() { a.recordOptionalStartup(context.WithoutCancel(ctx), id, name, err) })
}

func (a *App) recordOptionalStartup(ctx context.Context, id, name string, err error) {
	svc := a.problemsService()
	if svc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	id = a.cacheNodeID() + ":" + id
	if err == nil {
		svc.Recover(ctx, problems.TypeOptionalStartup, id, "")
		return
	}
	reason := logredact.String(err.Error())
	if a.cfg != nil {
		reason = diagnostics.TextRedactor(supportSecrets(a.cfg.Read()))(reason)
	}
	facts := map[string]string{"reason": reason}
	if open, err := svc.OpenWith(ctx, problems.TypeOptionalStartup, id, facts); err != nil || open {
		// Still unavailable for the same reason: the open problem says so
		// already, and a restart is not a new occurrence to write.
		return
	}
	svc.Report(ctx, problems.Occurrence{
		Type:    problems.TypeOptionalStartup,
		Subject: problems.Subject{Kind: "integration", ID: id, Name: name},
		Facts:   facts,
	})
}

// reportCacheStartupIssue keeps one problem open until the configured folder
// opens successfully on a later start.
func (a *App) reportCacheStartupIssue(ctx context.Context, svc *problems.Service, id string) {
	if issue := a.cacheStartupIssue; issue != nil {
		svc.Report(ctx, problems.Occurrence{
			Type:    problems.TypeCacheFolder,
			Subject: problems.Subject{Kind: "cache", ID: id, Name: issue.dir},
			Text:    issue.reason.Error(),
			Facts: map[string]string{
				"reason":      issue.reason.Error(),
				"passThrough": strconv.FormatBool(!a.cache.HasDiskBackend()),
			},
		})
		if a.cache.NASDiskUsage() != nil && a.cache.RecoverNAS(ctx) == nil {
			svc.Recover(ctx, problems.TypeCacheFolder, id, "Ether opened the configured cache folder")
		}
	} else {
		svc.Recover(ctx, problems.TypeCacheFolder, id, "Ether opened the configured cache folder")
	}
}

// checkDatabaseFolder records one warning for the built-in database, and
// clears it on the next start after its storage is moved.
func (a *App) checkDatabaseFolder(ctx context.Context, svc *problems.Service) {
	const subjectID = "sqlite-data-folder"
	if store.DialectOf(a.db) == store.SQLite {
		info, err := datafs.Inspect(a.opts.DataDir)
		if err != nil {
			return
		}
		if datafs.SQLiteNeedsRollbackJournal(info) {
			svc.Report(ctx, problems.Occurrence{
				Type:    problems.TypeDBSharedFolder,
				Subject: problems.Subject{Kind: "database", ID: subjectID, Name: info.Type},
				Text:    "Ether's database is on a shared folder",
				Facts:   map[string]string{"docker": strconv.FormatBool(datafs.HintKind(info.Type) == "docker-desktop")},
			})
			return
		}
	}
	svc.Recover(ctx, problems.TypeDBSharedFolder, subjectID, "The shared folder is no longer used for the database")
}

const uhdChannelsSubject = "channels-4k"

// resolveUHDPaused closes that problem once a 4K channel plays again.
func (a *App) resolveUHDPaused() {
	svc := a.problemsService()
	if svc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	svc.Recover(ctx, problems.TypeLiveUHDPaused, uhdChannelsSubject, "A 4K channel played again")
}

// reportUHDPaused tells the owner that Live TV holds new channels at 1080p.
func (a *App) reportUHDPaused(until time.Time) {
	svc := a.problemsService()
	if svc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	svc.Report(ctx, problems.Occurrence{
		Type:    problems.TypeLiveUHDPaused,
		Subject: problems.Subject{Kind: "encoder", ID: uhdChannelsSubject, Name: "4K channels"},
		Detail:  map[string]string{"until": until.UTC().Format(time.RFC3339)},
	})
}

// watchDatabaseReaders raises a problem while a reader keeps the built-in
// database's write-ahead log from being truncated, so background writers
// wait for it (store.SetWALHoldReporter), and resolves it when they start
// again. One left open by the last run is resolved at start: no hold
// outlives its process.
func (a *App) watchDatabaseReaders(svc *problems.Service) {
	if store.DialectOf(a.db) != store.SQLite {
		return
	}
	const subjectID = "sqlite-database"
	var latest atomic.Pointer[store.WALHoldReport]
	changed := make(chan struct{}, 1)
	remove := store.SetWALHoldReporter(context.Background(), a.db, func(r store.WALHoldReport) {
		latest.Store(&r)
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	a.closers = append(a.closers, remove)
	a.workers.Start(originated("database reader watch", func(ctx context.Context) {
		svc.Recover(ctx, problems.TypeDatabaseReaderHeld, subjectID, "")
		for {
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
			r := latest.Load()
			if r.Ended {
				svc.Recover(ctx, problems.TypeDatabaseReaderHeld, subjectID, "")
				continue
			}
			svc.Report(ctx, problems.Occurrence{
				Type:    problems.TypeDatabaseReaderHeld,
				Subject: problems.Subject{Kind: "database", ID: subjectID, Name: "Ether"},
				Detail: map[string]string{
					"wal":      r.WAL,
					"walBytes": strconv.FormatInt(r.Bytes, 10),
					"since":    r.Since.UTC().Format(time.RFC3339),
				},
			})
		}
	}))
}

// observeProblemStart reports how long a finished Play took to start, and
// Plays the viewer gave up on before the picture came up.
func (a *App) observeProblemStart(ev playback.Event) {
	p := ev.Session
	if p == nil || p.Experience == nil {
		return
	}
	if ev.Kind == "attempt" && ev.Error == playback.AppStoppedWaiting && p.Experience.AttemptMS != nil {
		waited := time.Duration(*p.Experience.AttemptMS) * time.Millisecond
		if waited < problems.GaveUpAfter {
			return
		}
		device, viewer, title := problemPlayRefs(p)
		at, playID := ev.At, p.ID
		if at.IsZero() {
			at = time.Now()
		}
		a.background.Start(func(ctx context.Context) {
			a.problemsService().ObserveGaveUp(ctx, device, viewer, title, waited, at, playID)
		})
		return
	}
	if ev.Kind != "stop" || !p.Experience.Pictured {
		return
	}
	device, viewer, title := problemPlayRefs(p)
	took, at := p.Experience.StartTime, ev.At
	if at.IsZero() {
		at = time.Now()
	}
	// The detector writes to the database; keep that off the playback path.
	requestedAt, picturedAt := p.Experience.RequestedAt, p.Experience.PicturedAt
	a.background.Start(func(ctx context.Context) {
		svc := a.problemsService()
		svc.ObserveSuccessfulPlay(ctx, device, viewer, title, picturedAt)
		svc.ObserveStart(ctx, device, viewer, title, took, requestedAt, picturedAt, at)
	})
}

// problemPlayRefs names a Play's device, viewer and title for Problems.
func problemPlayRefs(p *core.PlaySession) (problems.Ref, *problems.Ref, *problems.TitleRef) {
	device := problems.Ref{ID: cmp.Or(p.Client.ClientID, p.ClientID), Name: cmp.Or(p.Client.Device, p.Client.Product, p.Client.Platform)}
	var viewer *problems.Ref
	if p.UserID != 0 {
		viewer = &problems.Ref{ID: strconv.FormatInt(p.UserID, 10), Name: cmp.Or(p.Username, "Viewer")}
	}
	var title *problems.TitleRef
	if p.Key != 0 {
		title = &problems.TitleRef{Key: p.Key.String(), Title: p.TitleName}
	}
	return device, viewer, title
}

func (a *App) problemActivePlays() []problems.InterruptedPlay {
	var plays []problems.InterruptedPlay
	for _, session := range (ownerPlayback{Playback: a.playback, app: a}).localSessions() {
		if !core.SessionActiveStream(session) || liveProgrammeSource(session) {
			continue
		}
		device, viewer, title := problemPlayRefs(session)
		if title == nil && session.LiveChannel != nil {
			title = &problems.TitleRef{Key: session.LiveChannel.ID, Title: session.LiveChannel.Name}
		}
		plays = append(plays, problems.InterruptedPlay{ID: session.ID, Device: &device, Viewer: viewer, Title: title})
	}
	return plays
}

func (a *App) problemLogs(from, to time.Time, limit int, keep func(problems.LogLine) bool) []problems.LogLine {
	if a.logs == nil {
		return nil
	}
	conv := func(e admin.LogEntry) problems.LogLine {
		return problems.LogLine{At: e.Time, Level: e.Level, Msg: e.Message, Attrs: e.Attrs, Category: e.Category}
	}
	entries := a.logs.Window(from, to, limit, func(e admin.LogEntry) bool { return keep == nil || keep(conv(e)) })
	out := make([]problems.LogLine, 0, len(entries))
	for _, e := range entries {
		attrs := make(map[string]string, len(e.Attrs))
		for k, v := range e.Attrs {
			attrs[k] = v
		}
		line := conv(e)
		line.Attrs = attrs
		out = append(out, line)
	}
	return out
}

func (a *App) notifyProblem(ctx context.Context, kind, title, message, _ string) {
	if a.notifications == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := a.notifications.Emit(ctx, notify.Event{Kind: kind, Title: title, Message: message}); err != nil {
		a.log.Debug("problems: notification not queued", "kind", kind, "err", err)
	}
}

// problemsChanged tells open consoles to refetch, at most once a second.
func (a *App) problemsChanged() {
	if a.streamRT == nil || !a.problemsRT.pending.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(time.Second, func() {
		a.problemsRT.pending.Store(false)
		if a.streamRT != nil {
			_ = a.streamRT.Publish(context.Background(), admin.StreamProblemsChanged, nil)
		}
	})
}

// problemActions are the fixes Ether can start itself. Each starts the
// work in the background; the recovery event resolves the problem.
func (a *App) problemActions() map[string]problems.Action {
	out := map[string]problems.Action{}
	out[problems.ActionBlockRelease] = problems.Action{RunProblem: a.blockReportedRelease}
	out[problems.ActionBackupNow] = problems.Action{Run: func(context.Context, string) error {
		if a.backups == nil {
			return nil
		}
		a.background.Start(func(ctx context.Context) {
			if _, err := a.backups.Create(ctx); err != nil {
				a.log.Warn("problems: backup from Problems failed", "err", err)
			}
		})
		return nil
	}}
	out[problems.ActionRefreshGuide] = problems.Action{Run: func(_ context.Context, sourceID string) error {
		if a.livetv == nil {
			return nil
		}
		a.background.Start(func(ctx context.Context) {
			if _, err := a.refreshLiveTVSource(ctx, sourceID); err != nil {
				a.log.Warn("problems: guide refresh from Problems failed", "err", err)
			}
		})
		return nil
	}}
	return out
}

// observeHeartbeat turns uptime heartbeat failures into a problem and
// resolves it when a ping gets through again.
func (a *App) observeHeartbeat(ctx context.Context, err error) {
	svc := a.problemsService()
	if svc == nil {
		return
	}
	if err != nil {
		if a.problemsRT.heartbeatFailures.Add(1) < 2 {
			return
		}
		a.problemsRT.heartbeatFailing.Store(true)
		svc.Report(ctx, problems.Occurrence{Type: problems.TypeHeartbeat, Subject: problems.Subject{Kind: "server", ID: "heartbeat", Name: "Uptime heartbeat"},
			Text: "A heartbeat ping didn't get through", Detail: map[string]string{"error": err.Error()}})
		return
	}
	a.problemsRT.heartbeatFailures.Store(0)
	if a.problemsRT.heartbeatFailing.CompareAndSwap(true, false) {
		svc.Recover(ctx, problems.TypeHeartbeat, "heartbeat", "A heartbeat ping got through again")
	}
}

// recordedProblem saves a finished Record a problem capture as a problem:
// what the device and Ether did become its timeline, with the server's log
// lines from the recording.
func (a *App) recordedProblem(ctx context.Context, v diagnostics.CaptureView) (string, error) {
	svc := a.problemsService()
	if svc == nil {
		return "", errors.New("problems unavailable")
	}
	return svc.RecordOwner(ctx, recordedProblemInput(v))
}

func recordedProblemInput(v diagnostics.CaptureView) problems.Recorded {
	rec := problems.Recorded{CaptureID: v.ID, Category: v.Category, Note: v.Note, Started: v.StartedAt}
	if v.FinishedAt != nil {
		rec.Finished = *v.FinishedAt
	}
	if d := v.Device; d != nil && v.DeviceConfirmed {
		name := d.Name
		if name == "" {
			name = strings.TrimSpace(strings.Join([]string{d.Product, d.Model}, " "))
		}
		rec.Device = &problems.Ref{ID: d.ID, Name: cmp.Or(name, d.ID)}
	}
	for _, o := range v.Observations {
		detail := map[string]string{}
		if o.Route != "" {
			detail["route"] = o.Route
		}
		if o.Status != 0 {
			detail["status"] = strconv.Itoa(o.Status)
		}
		if o.Bytes > 0 {
			detail["bytes"] = strconv.FormatInt(o.Bytes, 10)
		}
		if o.Code != "" {
			detail["code"] = o.Code
		}
		if o.BeforeRecording {
			detail["beforeRecording"] = "true"
		}
		if o.BeforeRecording && o.DurationMS > 0 {
			detail["durationMs"] = strconv.FormatInt(o.DurationMS, 10)
		}
		if o.Uncorrelated {
			detail["device"] = "Device not identified."
		}
		if o.Kind == diagnostics.KindServerSignal {
			delete(detail, "code")
			if o.Outcome != "" {
				detail["outcome"] = o.Outcome
			}
		}
		text := diagnostics.ObservationText(o)
		if o.Count > 1 {
			text = fmt.Sprintf("%s (%d times)", text, o.Count)
		}
		rec.Steps = append(rec.Steps, problems.TimelineEntry{At: o.At, Kind: problems.KindEvent, Text: text, Detail: detail})
	}
	for _, h := range v.Hypotheses {
		if h.Code == "device_unconfirmed" {
			continue
		}
		at := rec.Finished
		if h.At != nil {
			at = *h.At
		}
		rec.Steps = append(rec.Steps, problems.TimelineEntry{At: at, Kind: problems.KindEvent, Text: h.Text})
	}
	return rec
}
