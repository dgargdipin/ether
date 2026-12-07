package vela

import (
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

func (i *instance) projectClientResume(r *http.Request, viewer *frontend.Viewer, token string, key frontend.RatingKey, item object) {
	fact, ok := item["clientLaunch"].(object)
	if !ok {
		return
	}
	source, ok := i.host.ClientLaunch.(frontend.ClientResumeReader)
	if !ok {
		return
	}
	info, ok := source.ResumeDetails(r.Context(), viewer, key)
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

func (i *instance) resumeRow(r *http.Request, viewer *frontend.Viewer) (frontend.Row, bool) {
	source, ok := i.host.ClientLaunch.(frontend.ClientResumeReader)
	if !ok {
		return frontend.Row{}, false
	}
	items := source.RecentResumeTitles(r.Context(), viewer, requestDevice(r), max(rowItemLimit(r), 30))
	if len(items) == 0 {
		return frontend.Row{}, false
	}
	return frontend.Row{
		ID: clientResumeRow, Key: clientResumeRow, Title: "Continue playing", Purpose: frontend.RowContinue,
		Items: items,
	}, true
}
