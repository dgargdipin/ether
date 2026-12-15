package mediabrowser

import (
	"net/http"
	"regexp"
)

// Some players resolve relative HLS URIs against the original video alias
// after following the redirect to the broker's master playlist. Accept those
// rendition requests through the same session lookup as the master.
const hlsRenditionAlias = "/Videos/{id}/{rendition}/{name}"

var hlsRenditionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var hlsResourceName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,96}\.(m3u8|ts|m4s|mkv|mp4|vtt)$`)

func hlsRenditionResource(r *http.Request) string {
	rendition, resource := r.PathValue("rendition"), r.PathValue("name")
	if !hlsRenditionName.MatchString(rendition) || !hlsResourceName.MatchString(resource) {
		return ""
	}
	return rendition + "/" + resource
}
