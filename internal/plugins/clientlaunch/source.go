package clientlaunch

import (
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"regexp"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
)

var launchMemberExtension = regexp.MustCompile(`^[a-z0-9]{1,10}$`)
var launchInfoHash = regexp.MustCompile(`^(?:[a-fA-F0-9]{40}|[a-fA-F0-9]{64})$`)

// ReleaseSpec identifies one exact payload file or archive member. Indexer
// references are opaque, and the client never receives this declaration.
// ReleaseQueue bounds an uncached acquisition using indexer size metadata.
// A zero limit permits only a ready release.
type ReleaseQueue struct {
	Size  int64 `json:"size,omitempty"`
	Limit int64 `json:"limit,omitempty"`
}

type ReleaseSpec struct {
	NZBRef                  string                    `json:"nzbRef,omitempty"`
	TorrentRef              string                    `json:"torrentRef,omitempty"`
	InfoHash                string                    `json:"infoHash,omitempty"`
	File                    string                    `json:"file"`
	Member                  string                    `json:"member,omitempty"`
	FileCount               int                       `json:"fileCount,omitempty"`
	MaxBytes                int64                     `json:"maxBytes"`
	ZIPMemberExtension      string                    `json:"zipMemberExtension,omitempty"`
	ArchiveMemberExtensions []string                  `json:"archiveMemberExtensions,omitempty"`
	ArchiveMemberName       string                    `json:"archiveMemberName,omitempty"`
	FileSelector            *core.ReleaseFileSelector `json:"fileSelector,omitempty"`
	CandidateRef            string                    `json:"candidateRef,omitempty"`
	Queue                   *ReleaseQueue             `json:"queue,omitempty"`
}

func (s ReleaseSpec) Valid() bool {
	if q := s.Queue; q != nil && (q.Size < 0 || q.Limit < 0 || q.Limit > s.MaxBytes ||
		q.Limit > 0 && (q.Size == 0 || q.Size > q.Limit || s.FileSelector == nil)) {
		return false
	}
	if s.CandidateRef != "" && !validReleaseRef(s.CandidateRef) {
		return false
	}
	if s.MaxBytes <= 0 || s.FileCount < 0 || s.FileCount > 65535 ||
		s.Member != "" && !validReleasePath(s.Member) {
		return false
	}
	if s.FileSelector != nil {
		if !s.FileSelector.Valid() || s.NZBRef != "" || s.File != "" || s.Member != "" ||
			s.ZIPMemberExtension != "" || len(s.ArchiveMemberExtensions) > 0 || s.ArchiveMemberName != "" {
			return false
		}
	} else if !validReleasePath(s.File) {
		return false
	}
	if s.ZIPMemberExtension != "" && (s.Member != "" || s.NZBRef != "" ||
		!strings.HasSuffix(strings.ToLower(s.File), ".zip") || !launchMemberExtension.MatchString(s.ZIPMemberExtension)) {
		return false
	}
	if len(s.ArchiveMemberExtensions) > 0 || s.ArchiveMemberName != "" {
		switch strings.ToLower(path.Ext(s.File)) {
		case ".zip", ".7z", ".rar":
		default:
			return false
		}
		if s.Member != "" || s.ZIPMemberExtension != "" || len(s.ArchiveMemberExtensions) > 16 ||
			s.ArchiveMemberName != "" && !validReleasePath(s.ArchiveMemberName) {
			return false
		}
		for _, extension := range s.ArchiveMemberExtensions {
			if !launchMemberExtension.MatchString(extension) {
				return false
			}
		}
	}
	if s.NZBRef != "" {
		return s.TorrentRef == "" && s.InfoHash == "" && validReleaseRef(s.NZBRef)
	}
	if s.InfoHash != "" && !launchInfoHash.MatchString(s.InfoHash) {
		return false
	}
	return s.TorrentRef != "" && validReleaseRef(s.TorrentRef) || s.TorrentRef == "" && s.InfoHash != ""
}

func validReleaseRef(value string) bool {
	return len(value) <= 384 && !strings.Contains(value, "://") &&
		strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }) < 0
}

func validReleasePath(value string) bool {
	if value == "" || len(value) > 1024 || strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return false
	}
	for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return false
		}
	}
	return true
}

type ResourceProblem struct {
	Status  int
	Code    string
	Message string
}

func (p *ResourceProblem) Error() string { return p.Code }

func writeResourceProblem(w http.ResponseWriter, r *http.Request, err error) {
	var p *ResourceProblem
	if !errors.As(err, &p) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if p.Status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "3")
	}
	w.WriteHeader(p.Status)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": p.Code, "message": p.Message}})
	}
}
