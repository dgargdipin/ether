package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/problems"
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
			Notify:      a.notifyProblem,
			Changed:     a.problemsChanged,
			Actions:     a.problemActions(),
			RunMarker:   filepath.Join(a.opts.DataDir, "problems.running"),
			ActivePlays: a.problemActivePlays,
			Logger:      logger.With("component", "problems"),
		})
	})
	return a.problemsRT.svc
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
	a.background.Start(func(ctx context.Context) { a.checkDatabaseFolder(ctx, svc) })
	a.closers = append(a.closers, svc.Close)
	if a.playback != nil {
		a.closers = append(a.closers, a.playback.Subscribe(a.observeProblemStart))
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
	picturedAt := p.Experience.PicturedAt
	a.background.Start(func(ctx context.Context) {
		svc := a.problemsService()
		svc.ObserveSuccessfulPlay(ctx, device, viewer, title, picturedAt)
		svc.ObserveStart(ctx, device, viewer, title, took, at)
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
			if _, err := a.livetv.RefreshSource(ctx, sourceID); err != nil {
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
	return svc.RecordOwner(ctx, rec)
}
