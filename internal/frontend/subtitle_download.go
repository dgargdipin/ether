package frontend

import "context"

// CommitSubtitleDownload records a successful download only while its choice
// is still current.
type CommitSubtitleDownload func(context.Context) error

// SubtitleDownloadIntent is used after the adapter authorizes a manual pick.
type SubtitleDownloadIntent interface {
	BeginAuthorizedSubtitleDownload(context.Context, int64, RatingKey) (CommitSubtitleDownload, error)
}
