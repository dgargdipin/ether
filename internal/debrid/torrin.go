package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Native API, authenticated with Authorization: Bearer <key>.
// https://docs.torrin.app/api-reference/openapi.yaml
const (
	torrinBase             = "https://api.torrin.app"
	torrinJobsPath         = "/api/jobs"
	torrinAvailabilityPath = "/api/availability"
	torrinUploadPath       = "/api/torrents/upload"
	torrinLinkTTL          = 24 * time.Hour
)

type torrin struct {
	api  *accountPacer
	key  string
	opts ProviderOptions
	list listCache
}

func newTorrin(key string, opts ProviderOptions) *torrin {
	opts = opts.withDefaults(torrinBase)
	return &torrin{api: opts.paces.forAccount(config.DebridTorrin, key, opts.Now), key: key, opts: opts}
}

func (p *torrin) Kind() string               { return config.DebridTorrin }
func (p *torrin) accountPace() *accountPacer { return p.api }

func (p *torrin) do(ctx context.Context, r apiRequest, out any) (_ int, retErr error) {
	defer scrubProviderError(ctx, &retErr, p.key)
	r.classify429 = torrinQuotaError
	return pacedCall(ctx, p.api, r, endpointClass(r) == "add", func(ctx context.Context, r apiRequest) (int, error) {
		status, body, err := call(ctx, p.opts.HTTPClient, p.opts.BaseURL, r, func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+p.key)
		})
		if err != nil {
			return status, err
		}
		if status < 200 || status >= 300 {
			message := torrinErrorMessage(body)
			logProviderResponse(ctx, p.key, status, "", message)
			if status == http.StatusConflict && message == "job not complete" && endpointClass(r) == "add" {
				// Reads as a job for the torrent already existing: for Play
				// still "not cached", but not proof for Keep that nothing was
				// added.
				keepAddMayHoldItem(ctx)
			}
			return status, torrinStatusError(status, message)
		}
		if out != nil {
			if err := decodeJSON("debrid", body, out); err != nil {
				return status, fmt.Errorf("%w: %w", ErrTransport, err)
			}
		}
		return status, nil
	})
}

func torrinErrorMessage(body []byte) string {
	var reply struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &reply)
	return strings.ToLower(strings.TrimSpace(reply.Error))
}

func torrinQuotaError(body []byte) error {
	switch msg := torrinErrorMessage(body); {
	case strings.HasPrefix(msg, "monthly download limit reached"), strings.HasPrefix(msg, "download queue full"),
		strings.HasPrefix(msg, "seed limit reached"), strings.HasPrefix(msg, "active download limit"),
		strings.HasPrefix(msg, "slot limit"):
		return ErrDownloadLimit
	}
	return nil // Includes the API rate limiter's "rate limit exceeded" response.
}

func torrinStatusError(status int, message string) error {
	switch {
	case status == http.StatusForbidden && message == "content blocked by safety policy":
		return ErrBlockedHash
	case status == http.StatusRequestEntityTooLarge:
		return ErrTooLarge
	case status == http.StatusBadRequest && (message == "invalid torrent file" || message == "cannot extract infohash"):
		return core.ErrReleaseRejected
	case status == http.StatusBadRequest && message == "private torrents aren't supported yet":
		return core.ErrPrivateUncached
	case status == http.StatusForbidden && message == "seeding private trackers requires a paid plan":
		return core.ErrPrivateUncached
	case status == http.StatusConflict && (message == "job not complete" || message == "not cached"):
		return core.ErrNotCached
	}
	return statusError("debrid", status, "")
}

func torrinJSON(path string, payload any) apiRequest {
	// The request bodies contain only JSON strings and slices of strings.
	body, _ := json.Marshal(payload)
	return apiRequest{method: http.MethodPost, path: path, body: bytes.NewReader(body), ctype: "application/json"}
}

func (p *torrin) CheckCached(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := make(map[string]bool, len(hashes))
	const batchSize = 100
	for start := 0; start < len(hashes); start += batchSize {
		batch := make([]string, 0, batchSize)
		for _, hash := range hashes[start:min(start+batchSize, len(hashes))] {
			batch = append(batch, strings.ToLower(strings.TrimSpace(hash)))
		}
		var reply map[string]struct {
			Available *bool `json:"available"`
		}
		r := torrinJSON(torrinAvailabilityPath, map[string][]string{"hashes": batch})
		if _, err := p.do(ctx, r, &reply); err != nil {
			return out, err
		}
		for _, hash := range batch {
			if available := reply[hash].Available; available != nil {
				out[hash] = *available
			}
		}
	}
	return out, nil
}

type torrinJob struct {
	ID        string         `json:"id"`
	InfoHash  string         `json:"info_hash"`
	Status    string         `json:"status"`
	Error     string         `json:"error"`
	CreatedAt time.Time      `json:"created_at"`
	Streams   []torrinStream `json:"stream_urls"`
}

type torrinStream struct {
	Name string `json:"file_name"`
	Size int64  `json:"size"`
	URL  string `json:"signed_url"`
}

func (j torrinJob) ready() bool {
	return j.Status == "complete" || j.Status == "seeding"
}

func (j torrinJob) stateError() error {
	switch j.Status {
	case "pending", "queued", "downloading", "processing", "publishing":
		return pending(j.ID, core.ErrNotCached)
	case "failed":
		if msg := strings.ToLower(j.Error); strings.Contains(msg, "plan limit") || strings.Contains(msg, "plan size limit") {
			return ErrTooLarge
		}
		return ErrGone
	case "evicted":
		return ErrGone
	default:
		return ErrTransient
	}
}

func (p *torrin) Find(ctx context.Context, hash string) (string, error) {
	return p.list.find(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *torrin) findKnown(hash string) string {
	return p.list.known(p.opts.Now(), hash)
}

func (p *torrin) findBackground(ctx context.Context, hash string) string {
	return p.list.background(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *torrin) loadList(ctx context.Context) (map[string]string, error) {
	const pageSize = 50
	q := url.Values{"limit": {strconv.Itoa(pageSize)}}
	ids := make(map[string]string)
	for {
		var jobs []torrinJob
		if _, err := p.do(ctx, apiRequest{method: http.MethodGet, path: torrinJobsPath, query: q}, &jobs); err != nil {
			return nil, err
		}
		for _, job := range jobs {
			hash := strings.ToLower(job.InfoHash)
			if job.ID != "" && hash != "" && job.Status != "failed" && job.Status != "evicted" && ids[hash] == "" {
				ids[hash] = job.ID
			}
		}
		if len(jobs) < pageSize {
			return ids, nil
		}
		last := jobs[len(jobs)-1]
		before := last.CreatedAt.Format(time.RFC3339Nano)
		if last.CreatedAt.IsZero() || last.ID == "" || (q.Get("before") == before && q.Get("before_id") == last.ID) {
			return nil, ErrTransient
		}
		q.Set("before", before)
		q.Set("before_id", last.ID)
	}
}

func torrinJobPath(id string) string {
	if id == "" || id == "." || id == ".." {
		return ""
	}
	return torrinJobsPath + "/" + url.PathEscape(id)
}

// job is Play's job read: readJob, then the forget of a job reported gone.
func (p *torrin) job(ctx context.Context, id string) (torrinJob, error) {
	job, err := p.readJob(ctx, id, nil)
	if errors.Is(err, ErrGone) && torrinJobPath(id) != "" {
		p.list.forget(id)
	}
	return job, err
}

// readJob is the job request and decode Play's job and Keep share; it
// refuses an answer for another id and forgets nothing. reply, when set,
// receives the answer.
func (p *torrin) readJob(ctx context.Context, id string, reply *apiReply) (torrinJob, error) {
	var job torrinJob
	path := torrinJobPath(id)
	if path == "" {
		return job, ErrGone
	}
	_, err := p.do(ctx, apiRequest{method: http.MethodGet, path: path, reply: reply}, &job)
	if err == nil && job.ID != id {
		return job, ErrTransient
	}
	return job, err
}

func (p *torrin) submit(ctx context.Context, req AcquireRequest) (torrinJob, bool, error) {
	var job torrinJob
	magnet := req.Magnet
	if magnet == "" {
		magnet = bareMagnet(req.InfoHash)
	}
	if req.CachedOnly {
		// There is no atomic cached-only add. Never upload metainfo or send
		// trackers for a cache probe. A cache eviction can still race the add.
		magnet = bareMagnet(req.InfoHash)
		if magnet == "" {
			return job, false, core.ErrReleaseRejected
		}
		hash := normalizeBareHash(req.InfoHash)
		cached, err := p.CheckCached(ctx, []string{hash})
		if err != nil {
			return job, false, err
		}
		switch VerdictOf(cached, hash) {
		case CacheUnknown:
			return job, false, ErrTransient
		case CacheNotCached:
			return job, false, core.ErrNotCached
		}
	}
	r := torrinJSON(torrinJobsPath, map[string]string{"magnet": magnet})
	if !req.CachedOnly && len(req.torrentData) > 0 {
		r = torrentUpload(torrinUploadPath, "torrent", req.torrentData)
	}
	att := req.claims.beginExtra()
	status, err := p.do(att.bind(ctx), r, &job)
	if err == nil && torrinJobPath(job.ID) == "" {
		att.ack(claimAnswer{}) // names no job: unclear
		return job, false, ErrTransient
	}
	// Magnet submission uses 202 only for a new job. A 200 can reuse an
	// existing job, as can a 202 from the separate private-seed upload path.
	created := r.path == torrinJobsPath && status == http.StatusAccepted
	switch {
	case err != nil:
		att.fail(err)
	case created:
		att.ack(claimAnswer{itemID: job.ID, itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
	default:
		att.ack(claimAnswer{itemID: job.ID, itemKind: itemTorrent, origin: originUnknown, proof: proofNone})
	}
	return job, created, err
}

func (p *torrin) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	ctx = withTrackerRedaction(ctx, req.Magnet)
	if req.Private && !req.privateChecked {
		var err error
		req, err = prepareAcquire(ctx, p, req, false)
		if err != nil {
			return nil, err
		}
	}
	var job torrinJob
	var added bool
	var err error
	if req.TorrentID == "" {
		job, added, err = p.submit(ctx, req)
		keepAddRejected(ctx, err)
		if err == nil && job.ready() && len(job.Streams) == 0 {
			// An upload can return a completed existing job without signing it.
			job, err = p.job(ctx, job.ID)
		}
	} else {
		job, err = p.job(ctx, req.TorrentID)
	}
	if err != nil {
		return nil, err
	}
	cleanup := func(reason claimReason) bool { return req.cleanupAdded(ctx, reason, added, job.ID, p.Remove) }
	if !job.ready() {
		err := job.stateError()
		if pendingTorrent(err) != "" {
			if req.CachedOnly && cleanup(reasonUncachedTrial) {
				return nil, core.ErrNotCached
			}
			p.list.remember(req.InfoHash, job.ID)
		} else if errors.Is(err, ErrGone) {
			p.list.forget(job.ID)
		}
		return nil, err
	}
	files := make([]File, 0, len(job.Streams))
	for _, stream := range job.Streams {
		if stream.Name != "" && stream.URL != "" {
			// The native API already lists every signed file in the pack.
			// Retain the entire list for Ether's movie/episode selection.
			files = append(files, File{ID: stream.Name, Path: stream.Name, Size: stream.Size, selected: true})
		}
	}
	if len(files) == 0 {
		return nil, ErrTransient
	}
	chosen, err := req.Choose(files)
	if err != nil {
		cleanup(reasonFailedTrial)
		return nil, err
	}
	dl, err := p.streamLink(job, chosen.ID, chosen.Size)
	if err != nil {
		return nil, err
	}
	p.list.remember(req.InfoHash, job.ID)
	return &Acquired{TorrentID: job.ID, File: chosen, Added: added, direct: &dl}, nil
}

func (p *torrin) streamLink(job torrinJob, name string, size int64) (DirectLink, error) {
	for _, stream := range job.Streams {
		if stream.Name != name || (size > 0 && stream.Size > 0 && stream.Size != size) {
			continue
		}
		u, err := url.Parse(stream.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			return DirectLink{}, ErrTransient
		}
		expires := p.opts.Now().Add(torrinLinkTTL)
		if seconds, err := strconv.ParseInt(u.Query().Get("expires"), 10, 64); err == nil {
			expires = time.Unix(seconds, 0)
		}
		return DirectLink{URL: stream.URL, Size: max(stream.Size, size), Expires: expires}, nil
	}
	return DirectLink{}, errFileMissing
}

func (p *torrin) Link(ctx context.Context, h Handle) (DirectLink, error) {
	job, err := p.job(ctx, h.TorrentID)
	if err != nil {
		return DirectLink{}, err
	}
	if !job.ready() {
		return DirectLink{}, job.stateError()
	}
	name := h.FileID
	if name == "" {
		name = h.Path
	}
	return p.streamLink(job, name, h.Size)
}

func (p *torrin) Remove(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	path := torrinJobPath(id)
	if path == "" {
		return ErrGone
	}
	var reply apiReply
	status, err := p.do(ctx, apiRequest{method: http.MethodDelete, path: path, reply: &reply}, nil)
	if err == nil && status != http.StatusNoContent {
		var receipt struct {
			Status string `json:"status"`
		}
		if status != http.StatusOK || json.Unmarshal(reply.body, &receipt) != nil || receipt.Status != "deleted" {
			return fmt.Errorf("torrin: removal not confirmed (HTTP %d): %w", status, ErrTransport)
		}
	}
	if err == nil || errors.Is(err, ErrGone) {
		p.list.forget(id)
	}
	return err
}

func (p *torrin) Account(ctx context.Context) (Account, error) {
	var reply struct {
		Email   string    `json:"email"`
		Expires time.Time `json:"expires_at"`
		Paused  bool      `json:"paused"`
	}
	if _, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/api/me"}, &reply); err != nil {
		return Account{}, err
	}
	// Torrin's trial can use the API too. Like the compatibility endpoint,
	// readiness depends on account expiry, independent of the plan name.
	return Account{User: reply.Email, Expires: reply.Expires,
		Premium: !reply.Paused && reply.Expires.After(p.opts.Now())}, nil
}
