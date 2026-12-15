package vela

import (
	"context"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const clientResumeRow = "client-resume"

func (i *instance) resumeRevision() uint64 {
	if source, ok := i.host.ClientLaunch.(frontend.ClientResumeReader); ok {
		return source.ResumeRevision()
	}
	return 0
}

func (i *instance) pageClientResumes(r *http.Request, viewer *frontend.Viewer, titles []frontend.Title) (*http.Request, map[frontend.RatingKey]frontend.ClientResume) {
	source, ok := i.host.ClientLaunch.(frontend.ClientResumeReader)
	if !ok {
		return r, nil
	}
	var keys []frontend.RatingKey
	for _, title := range titles {
		if title.KindLaunchable {
			keys = append(keys, title.Key)
		}
	}
	if len(keys) == 0 {
		return r, nil
	}
	if batch, ok := source.(interface {
		PrepareResumePage(context.Context, *frontend.Viewer, []frontend.RatingKey) (context.Context, map[frontend.RatingKey]frontend.ClientResume)
	}); ok {
		ctx, resumes := batch.PrepareResumePage(r.Context(), viewer, keys)
		return r.WithContext(ctx), resumes
	}
	out := make(map[frontend.RatingKey]frontend.ClientResume)
	for _, key := range keys {
		if info, ok := source.ResumeDetails(r.Context(), viewer, key); ok {
			out[key] = info
		}
	}
	return r, out
}

func (i *instance) projectClientResume(r *http.Request, token string, key frontend.RatingKey, item object, info frontend.ClientResume) {
	fact, ok := item["clientLaunch"].(object)
	if !ok {
		return
	}
	resume := object{"savedAt": info.SavedAt.UTC().Format(time.RFC3339)}
	if info.DeviceName != "" {
		resume["deviceName"] = info.DeviceName
	}
	if image := info.Thumbnail; image.Path != "" && i.host.ImageGrants != nil {
		secret, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{
			Credential: token, Device: requestDevice(r), Item: key, Image: image,
		})
		if err == nil && secret != "" {
			resume["thumbnail"] = object{"id": hash(image.Path), "kind": image.Kind, "tag": image.Tag, "sizes": []object{imageSize(image, secret)}}
		}
	}
	fact["resume"] = resume
}

// Cap the visible candidate window independently of the requested page size.
const resumeSnapshotLimit = 100

type resumeSnapshotKey struct{}

type resumeSnapshot struct {
	items     []frontend.Title
	identity  string
	truncated bool
}

func (i *instance) clientResumePage(r *http.Request, v *frontend.Viewer) (*http.Request, frontend.Row, error) {
	cursor := rowCursor{Row: clientResumeRow}
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		var err error
		cursor, err = i.readRowToken(r, v, raw)
		if err != nil || cursor.Row != clientResumeRow || cursor.Resume == "" {
			return r, frontend.Row{}, frontend.ErrRowViewStale
		}
	}
	source, ok := i.host.ClientLaunch.(frontend.ClientResumeReader)
	if !ok {
		return r, frontend.Row{}, frontend.ErrNotFound
	}
	items := source.RecentResumeTitles(r.Context(), v, requestDevice(r), resumeSnapshotLimit+1)
	truncated := len(items) > resumeSnapshotLimit
	items = items[:min(len(items), resumeSnapshotLimit)]
	keys := make([]frontend.RatingKey, len(items))
	for n := range items {
		keys[n] = items[n].Key
	}
	// A cursor can be used on any handler. Re-read authorized candidates and
	// reject a changed order instead of skipping or repeating a title.
	snapshot := &resumeSnapshot{items: items, identity: hashJSON([]any{keys, truncated}), truncated: truncated}
	if cursor.Resume != "" && cursor.Resume != snapshot.identity {
		return r, frontend.Row{}, frontend.ErrRowViewStale
	}
	if len(items) == 0 {
		return r, frontend.Row{}, frontend.ErrNotFound
	}
	r = r.WithContext(context.WithValue(r.Context(), resumeSnapshotKey{}, snapshot))
	return r, snapshot.page(cursor.Offset, rowItemLimit(r)), nil
}

func (s *resumeSnapshot) page(offset, limit int) frontend.Row {
	start := min(offset, len(s.items))
	end := min(start+limit, len(s.items))
	return frontend.Row{
		ID: clientResumeRow, Key: clientResumeRow, Title: "Continue playing", Purpose: frontend.RowContinue,
		Items: s.items[start:end], More: end < len(s.items), ScanTruncated: s.truncated,
	}
}

func (i *instance) renderResumePage(r *http.Request, v *frontend.Viewer, token string, cursor rowCursor, limit int) (object, error) {
	snapshot, _ := r.Context().Value(resumeSnapshotKey{}).(*resumeSnapshot)
	if snapshot == nil || cursor.Resume != snapshot.identity {
		return nil, frontend.ErrRowViewStale
	}
	return i.rowWire(r, v, token, snapshot.page(cursor.Offset, limit), cursor.Offset, cursor.Exclude, true)
}
