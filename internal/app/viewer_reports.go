package app

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/resolver"
)

type viewerReports struct{ a *App }

type frontendViewerReports struct{ viewerReports }

func (v frontendViewerReports) ReportPlay(ctx context.Context, viewer *frontend.Viewer, playID, reason, note string) error {
	err := v.viewerReports.ReportPlay(ctx, viewer, playID, reason, note)
	switch {
	case errors.Is(err, problems.ErrInvalidReport):
		return frontend.ErrInvalidViewerReport
	case errors.Is(err, problems.ErrDuplicateReport):
		return frontend.ErrDuplicateViewerReport
	case errors.Is(err, problems.ErrReportLimit):
		return frontend.ErrViewerReportLimit
	default:
		return err
	}
}

func (v viewerReports) ReportablePlays(ctx context.Context, viewerID int64) ([]core.ReportablePlay, error) {
	svc := v.a.problemsService()
	if svc == nil || v.a.stats == nil {
		return nil, errors.New("reports unavailable")
	}
	plays, err := v.a.stats.ReportablePlays(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	visible := plays[:0]
	for _, play := range plays {
		reported, muted, err := svc.ViewerReleaseReportState(ctx, viewerID, play.ReleaseID)
		if err != nil {
			return nil, err
		}
		if !muted {
			play.Reported = reported
			play.ReleaseName = frontend.ReleaseDisplayName(core.Release{Name: play.ReleaseName})
			visible = append(visible, play)
		}
	}
	return visible, nil
}

func (v viewerReports) ReportPlay(ctx context.Context, viewer *core.Viewer, playID, reason, note string) error {
	if playID == "" || len(playID) > 200 || problems.ViewerReportReasons[reason] == "" || utf8.RuneCountInString(note) > 280 {
		return problems.ErrInvalidReport
	}
	svc := v.a.problemsService()
	if svc == nil || v.a.stats == nil {
		return errors.New("reports unavailable")
	}
	note = strings.TrimSpace(note)
	play, err := v.a.stats.ReportablePlay(ctx, viewer.ID, playID)
	if err != nil {
		return err
	}
	play.ReleaseName = frontend.ReleaseDisplayName(core.Release{Name: play.ReleaseName})
	name := cmp.Or(viewer.Title, viewer.Username)
	title := problems.TitleRef{Key: play.Key.String(), Title: play.Title}
	id, err := svc.ReportRelease(ctx, viewer.ID, problems.Ref{ID: strconv.FormatInt(viewer.ID, 10), Name: name},
		title, play.ReleaseID, play.ReleaseName, reason, note)
	if errors.Is(err, problems.ErrReportMuted) {
		return core.ErrNotFound
	}
	if err != nil {
		return err
	}
	link := ""
	if base := strings.TrimRight(config.EnvPublicURL(), "/"); base != "" {
		link = base + "/ether/problems/open?problem=" + id
	}
	v.a.publishEvent(events.EventViewerReleaseReported, events.ViewerReleaseReportedPayload{
		ViewerID: viewer.ID, Username: name, TitleKey: title.Key, TitleName: title.Title,
		ReleaseID: play.ReleaseID, ReleaseName: play.ReleaseName, Reason: reason, Note: problems.Scrub(note), LinkURL: link,
	}, events.WithSource("viewer"))
	return nil
}

func (a *App) blockReportedRelease(ctx context.Context, problemID string) error {
	id, name, title, err := a.problemsService().ReportedRelease(ctx, problemID)
	if err != nil {
		return err
	}
	key, _ := core.ParseRatingKey(title.Key)
	_, err = a.blockBadRelease(ctx, resolver.BlockRequest{ReleaseID: id, Name: name, TitleKey: key, TitleName: title.Title},
		"Blocked after a viewer report")
	return err
}
