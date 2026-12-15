package vela

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
)

const preparedTicketPrefix = "pd-"
const preparedTicketDomain = "vela-prepared-download-v1"

type preparedTicket struct {
	Job, Scope string
	Viewer     int64
	Device     frontend.Device
	Expires    int64
}

func (i *instance) sealPreparedTicket(j frontend.PreparedDownloadInfo, access ticketAccess, expires time.Time) (string, error) {
	if i.seal == nil {
		return "", frontend.ErrNotAvailable
	}
	data, err := json.Marshal(preparedTicket{Job: j.ID, Scope: access.scope, Viewer: j.Viewer,
		Device: access.device, Expires: expires.UnixMilli()})
	if err != nil {
		return "", err
	}
	nonce := make([]byte, i.seal.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := i.seal.Seal(nonce, nonce, data, []byte(preparedTicketDomain))
	return preparedTicketPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (i *instance) unsealPreparedTicket(r *http.Request) (preparedTicket, bool) {
	var ticket preparedTicket
	token := r.PathValue("ticket")
	if i.prepared == nil || i.seal == nil || len(token) > 4096 {
		return ticket, false
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, preparedTicketPrefix))
	if err != nil || len(data) < i.seal.NonceSize() {
		return ticket, false
	}
	nonce := data[:i.seal.NonceSize()]
	plain, err := i.seal.Open(nil, nonce, data[len(nonce):], []byte(preparedTicketDomain))
	if err != nil || json.Unmarshal(plain, &ticket) != nil || i.serverNow().UnixMilli() >= ticket.Expires {
		return ticket, false
	}
	return ticket, true
}

func (i *instance) servePrepared(w http.ResponseWriter, r *http.Request) {
	ticket, ok := i.unsealPreparedTicket(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	job, err := i.prepared.ByID(ctx, ticket.Job, ticket.Viewer, ticket.Device.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	j := job.Info()
	if j.State != "ready" || j.Expires <= i.serverNow().UnixMilli() {
		http.NotFound(w, r)
		return
	}
	access := ticketAccess{viewerID: j.Viewer, device: ticket.Device, key: j.Title, scope: ticket.Scope}
	if _, err := i.preparedViewer(ctx, access, j); err != nil {
		http.NotFound(w, r)
		return
	}
	if job.NeedsForwarding() {
		if job.Forward(w, r) {
			return
		}
		w.Header().Set("Retry-After", "5")
		http.Error(w, "The server is busy. Try again shortly.", http.StatusServiceUnavailable)
		return
	}
	if !i.downloads.reserve(j.Viewer) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer i.downloads.closeSource(j.Viewer, nil)
	f, err := job.Open()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	if track := r.PathValue("track"); track != "" {
		sidecar := j.Sidecars[track]
		if sidecar == "" || i.host.Subtitles == nil {
			http.NotFound(w, r)
			return
		}
		i.serveDownloadSidecar(w, r, track, sidecar, j.Release)
		return
	}
	name := downloadFilename("", j.Name) + ".mp4"
	mediasafety.SetHeaders(w)
	w.Header().Set("ETag", j.ETag)
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	check := func() bool {
		job, err := i.prepared.ByID(ctx, j.ID, j.Viewer, j.Device)
		if err != nil {
			return false
		}
		current := job.Info()
		if current.State != "ready" || current.Expires <= i.serverNow().UnixMilli() {
			return false
		}
		_, err = i.preparedViewer(ctx, access, current)
		return err == nil
	}
	reader := &preparedReader{ReaderAt: f, recheck: check, next: time.Now().Add(time.Second)}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(ticket.Expires))
	defer cancel()
	rangefile.ServeChecked(w, r.WithContext(frontend.WithDownloadRange(ctx)), name, "",
		j.Size, time.Time{}, reader, func(_ int64, _ error) {
			if check() {
				job.RecordReadFailure()
			}
		})
}

type preparedReader struct {
	io.ReaderAt
	next    time.Time
	recheck func() bool
}

// ServeChecked serializes calls, including multipart ranges.
func (p *preparedReader) ReadAt(b []byte, offset int64) (int, error) {
	if !time.Now().Before(p.next) {
		if !p.recheck() {
			return 0, context.Canceled
		}
		p.next = time.Now().Add(time.Second)
	}
	return p.ReaderAt.ReadAt(b, offset)
}
