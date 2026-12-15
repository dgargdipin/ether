package problems

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("problems", 5, `
CREATE TABLE problem_viewer_reports (
	problem_id TEXT NOT NULL,
	round INTEGER NOT NULL,
	user_id BIGINT NOT NULL,
	PRIMARY KEY (problem_id, round, user_id)
);
CREATE TABLE problem_viewer_report_quota (
	user_id BIGINT PRIMARY KEY,
	report_day BIGINT NOT NULL,
	total INTEGER NOT NULL
);
CREATE UNIQUE INDEX problems_open_viewer_release ON problems(subject_id)
	WHERE type='viewer.release_report' AND status='open';
`)
	store.RegisterViewerTable("problems", "problem_viewer_reports", "user_id", store.ViewerMergeMove, "problem_id", "round")
	store.RegisterViewerTable("problems", "problem_viewer_report_quota", "user_id", store.ViewerMergeMove)
}

var (
	ErrReportMuted     = errors.New("reports for this release are muted")
	ErrInvalidReport   = errors.New("Choose a recent play and a reason.")
	ErrDuplicateReport = errors.New("You already reported this copy.")
	ErrReportLimit     = errors.New("You've sent ten reports today. Try again tomorrow.")
)

var ViewerReportReasons = map[string]string{
	"fake": "Wrong video", "wrong_audio": "Wrong audio", "out_of_sync": "Sound out of sync",
	"broken": "Won't play", "other": "Other",
}

// ReportRelease adds a viewer's report to the release's existing problem.
func (s *Service) ReportRelease(ctx context.Context, userID int64, viewer Ref, title TitleRef, releaseID, releaseName, reason, note string) (string, error) {
	o := Occurrence{
		Type: TypeViewerRelease, Subject: Subject{Kind: "release", ID: releaseID, Name: clip(title.Title, 200)},
		At: s.now(), Viewer: &viewer, Title: &title, Play: true,
		Text:   ViewerReportReasons[reason],
		Detail: map[string]string{"viewer": clip(Scrub(viewer.Name), 200), "note": clip(Scrub(note), 1120), "releaseId": releaseID, "reportReason": reason},
		Facts:  map[string]string{"releaseName": clip(Scrub(releaseName), 300), "titleKey": title.Key},
	}
	s.recordMu.Lock()
	opened, r, err := s.recordViewerReport(ctx, userID, o)
	for attempt := 0; attempt < 3 && (uniqueViolation(err) || errors.Is(err, ErrNotFound)) && ctx.Err() == nil; attempt++ {
		opened, r, err = s.recordViewerReport(ctx, userID, o)
	}
	s.recordMu.Unlock()
	if err != nil {
		return "", err
	}
	s.refreshBadge(ctx)
	s.changed()
	if opened {
		s.publish(events.EventSystemProblemOpened, r)
	}
	return r.ID, nil
}

func (s *Service) recordViewerReport(ctx context.Context, userID int64, o Occurrence) (bool, *record, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()
	// One atomic update serializes a viewer's submissions across nodes.
	day := o.At.Unix() / int64((24*time.Hour)/time.Second)
	quota, err := tx.ExecContext(ctx, `INSERT INTO problem_viewer_report_quota(user_id,report_day,total) VALUES(?,?,1)
	ON CONFLICT(user_id) DO UPDATE SET report_day=excluded.report_day,
	total=CASE WHEN problem_viewer_report_quota.report_day<excluded.report_day THEN 1 ELSE problem_viewer_report_quota.total+1 END
	WHERE problem_viewer_report_quota.report_day<excluded.report_day OR problem_viewer_report_quota.total<10`, userID, day)
	if err != nil {
		return false, nil, err
	}
	if n, err := quota.RowsAffected(); err != nil {
		return false, nil, err
	} else if n == 0 {
		return false, nil, ErrReportLimit
	}
	var muted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM problem_mutes WHERE type=? AND subject_id=?)`, TypeViewerRelease, o.Subject.ID).Scan(&muted); err != nil {
		return false, nil, err
	}
	if muted {
		return false, nil, ErrReportMuted
	}
	opened, reopened, r, _, err := s.recordInTx(ctx, tx, o, nil)
	if err != nil {
		return false, nil, err
	}
	insert, err := tx.ExecContext(ctx, `INSERT INTO problem_viewer_reports(problem_id,round,user_id) VALUES(?,?,?) ON CONFLICT DO NOTHING`, r.ID, r.CameBack, userID)
	if err != nil {
		return false, nil, err
	}
	if n, err := insert.RowsAffected(); err != nil {
		return false, nil, err
	} else if n == 0 {
		return false, nil, ErrDuplicateReport
	}
	return opened || reopened, r, tx.Commit()
}

// ViewerReleaseReportState checks whether the viewer has an open report
// for this release and whether the owner accepts further reports about it.
func (s *Service) ViewerReleaseReportState(ctx context.Context, userID int64, releaseID string) (reported, muted bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM problems p JOIN problem_viewer_reports r
	ON p.id=r.problem_id AND p.came_back=r.round
	WHERE p.type=? AND p.subject_id=? AND p.status=? AND r.user_id=?),
	EXISTS(SELECT 1 FROM problem_mutes WHERE type=? AND subject_id=?)`,
		TypeViewerRelease, releaseID, StatusOpen, userID, TypeViewerRelease, releaseID).Scan(&reported, &muted)
	return reported, muted, err
}

func (s *Service) ResolveReleaseReport(ctx context.Context, releaseID string) error {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM problems WHERE type=? AND subject_id=? AND status=?`, TypeViewerRelease, releaseID, StatusOpen).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.setStatus(ctx, id, StatusResolved, "owner", "Release blocked")
}

func (s *Service) ReportedRelease(ctx context.Context, problemID string) (string, string, TitleRef, error) {
	r, err := s.get(ctx, s.db, problemID)
	if err != nil {
		return "", "", TitleRef{}, err
	}
	if r.Type != TypeViewerRelease {
		return "", "", TitleRef{}, ErrNotFound
	}
	return r.Subject.ID, r.Facts["releaseName"], TitleRef{Key: r.Facts["titleKey"], Title: r.Subject.Name}, nil
}
