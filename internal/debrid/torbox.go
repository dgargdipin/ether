package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// TorBox API v1 (https://api.torbox.app/v1/api). Bearer token auth;
// requestdl additionally takes the key as the token query parameter.
//
// Endpoints used:
//
//	GET  /torrents/checkcached?hash=a,b&format=object&list_files=true -> data{hash: {name,size,files}}
//	POST /torrents/createtorrent  multipart magnet=, allow_zip=false, add_only_if_cached= -> data{torrent_id} or data{queued_id, hash, current_active_downloads}
//	GET  /torrents/mylist?id=&bypass_cache=true -> data{id,hash,active,download_present,download_finished,files[{id,name,size,zipped}]}
//	GET  /torrents/mylist?bypass_cache=true&files=false -> data[...] (reuse and queued follow-up by hash)
//	GET  /queued/getqueued?type=torrent&bypass_cache=true -> data[{id,hash,name,type}]
//	POST /queued/controlqueued {queued_id, operation:"delete"}
//	GET  /torrents/requestdl?token=&torrent_id=&file_id= -> data "https://..."
//	POST /torrents/controltorrent {torrent_id, operation:"delete"}
//	GET  /user/me -> data{email, plan, premium_expires_at}
const (
	torBoxBase             = "https://api.torbox.app/v1/api"
	torBoxLinkTTL          = 3 * time.Hour
	torBoxAutoZipThreshold = 100
	// torBoxCreateWindow is how long before its create answer, on TorBox's
	// own clock, an item may have been created and still count as made by
	// that add: created_at and the answer's Date header both have whole
	// seconds. Anything older, or later than the answer, is treated as
	// already on the account.
	torBoxCreateWindow = time.Second
)

type torBox struct {
	api                *accountPacer
	key                string
	opts               ProviderOptions
	mediaOrigin        string
	defaultMediaClient bool
	mediaBudget        torBoxMediaBudget
	// edgeApproval, when set (tests), aliases fixture hosts as CDN edges of
	// each other; production approval runs without it.
	edgeApproval func(raw, candidate string) bool
	list         listCache
	recent       recentLinks
	knownMu      sync.Mutex
	known        map[string]string // validated owned ids; no network lock on Play
	zipMu        sync.Mutex
	zipCDs       map[string]torBoxZipCD // bounded Central Directory cache for server-side zips
}

func newTorBox(key string, opts ProviderOptions) *torBox {
	defaultMediaClient := opts.MediaHTTPClient == nil
	if defaultMediaClient {
		base := newDebridClient(20 * time.Second)
		opts.MediaHTTPClient = (&safefetch.Guard{RequireProxyDNSOrigin: true}).Client(base)
	}
	return &torBox{api: opts.paces.forAccount("torbox", key, opts.Now), key: key, opts: opts.withDefaults(torBoxBase), mediaOrigin: opts.BaseURL, defaultMediaClient: defaultMediaClient, known: make(map[string]string)}
}

func (p *torBox) apiAccount() *accountPacer { return p.api }

func (p *torBox) Kind() string { return "torbox" }

// zipOnlyCheckThreshold: TorBox caches torrents of 100+ files only as a single
// server-side zip, which /torrents/checkcached reports as uncached even though
// cached-only /torrents/createtorrent returns the cached zip (#667, #709).
func (p *torBox) zipOnlyCheckThreshold() int { return torBoxAutoZipThreshold }

// edgePortableLinks: TorBox download links stand on the nexus CDN as a
// whole. During the 2026-11-09 maintenance window a link minted on the
// dying nexus-096 returned byte-for-byte 206 answers from nexus-132, -366
// and -370: same path, same token, no re-mint. A file whose pinned node
// died may therefore replay its link on a live edge.
func (p *torBox) edgePortableLinks() bool { return true }

// approvesCDNEdge keeps a link's token inside the issued host's
// registrable domain. IP literals have no registrable domain.
func (p *torBox) approvesCDNEdge(raw, candidate string) bool {
	if p.edgeApproval != nil && p.edgeApproval(raw, candidate) {
		return true // test fixtures alias loopback hosts to one CDN
	}
	issuedURL, err := url.Parse(raw)
	if err != nil {
		return false
	}
	cand, _, err := net.SplitHostPort(candidate)
	if err != nil {
		cand = candidate
	}
	cand = strings.Trim(strings.ToLower(cand), "[]") // [::1]:443 is an address, not a zone
	issued := strings.ToLower(issuedURL.Hostname())
	if cand == "" || issued == "" {
		return false
	}
	if net.ParseIP(issued) != nil || net.ParseIP(cand) != nil {
		return false
	}
	candDomain, cerr := publicsuffix.EffectiveTLDPlusOne(cand)
	issuedDomain, ierr := publicsuffix.EffectiveTLDPlusOne(issued)
	if cerr != nil || ierr != nil {
		return false
	}
	// The shared registrable domain, publicsuffix's judgement rather than a
	// stripped label: two tenants of a public suffix share the suffix, not
	// the domain under it.
	return candDomain == issuedDomain
}

type tbEnvelope struct {
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Detail  string          `json:"detail"`
	Data    json.RawMessage `json:"data"`
}

// TorBox uses false as well as null for an absent error. Decode diagnostic
// fields independently so a successful payload is never rejected for its copy.
func (e *tbEnvelope) UnmarshalJSON(body []byte) error {
	var wire struct {
		Success bool            `json:"success"`
		Error   json.RawMessage `json:"error"`
		Detail  json.RawMessage `json:"detail"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return err
	}
	e.Success, e.Data = wire.Success, wire.Data
	_ = json.Unmarshal(wire.Error, &e.Error)
	_ = json.Unmarshal(wire.Detail, &e.Detail)
	return nil
}

type tbFile struct {
	ID       json.Number `json:"id"`
	Name     string      `json:"name"`
	Size     int64       `json:"size"`
	MIMEType string      `json:"mimetype"`
	Zipped   bool        `json:"zipped"`
}

type tbTorrent struct {
	ID               json.Number `json:"id"`
	Hash             string      `json:"hash"`
	Name             string      `json:"name"`
	Active           bool        `json:"active"`
	DownloadPresent  bool        `json:"download_present"`
	DownloadFinished bool        `json:"download_finished"`
	DownloadState    string      `json:"download_state"`
	CreatedAt        string      `json:"created_at"`
	Files            []tbFile    `json:"files"`
}

type tbQueued struct {
	ID   json.Number `json:"id"`
	Hash string      `json:"hash"`
	Name string      `json:"name"`
	Type string      `json:"type"`
}

func tbID(n json.Number) string {
	s := strings.TrimSpace(n.String())
	if s == "" {
		return ""
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		if i <= 0 {
			return ""
		}
		return strconv.FormatInt(i, 10)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if f <= 0 {
			return ""
		}
		return strconv.FormatInt(int64(f), 10)
	}
	if s == "0" {
		return ""
	}
	return s
}

func tbCount(n json.Number) *int {
	s := strings.TrimSpace(n.String())
	if i, err := strconv.Atoi(s); err == nil && i >= 0 {
		return &i
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f >= 0 {
		i := int(f)
		if i >= 0 {
			return &i
		}
	}
	return nil
}

func matchesQueuedHash(candidate string, hashes ...string) bool {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	for _, h := range hashes {
		if h != "" && strings.EqualFold(candidate, h) {
			return true
		}
	}
	return false
}

func (p *torBox) do(ctx context.Context, r apiRequest) (_ json.RawMessage, retErr error) {
	defer scrubProviderError(ctx, &retErr, p.key)
	var retryDelay time.Duration
	r.pace, r.retryDelay = p.api, &retryDelay
	status, body, err := call(ctx, p.opts.HTTPClient, p.opts.BaseURL, r, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+p.key)
	})
	if err != nil {
		if status != 0 {
			logProviderHTTPError(ctx, p.key, status, body)
		}
		return nil, err
	}
	if core.KeepWork(ctx) && r.path == "/queued/getqueued" && status/100 == 2 {
		if raw := bytes.TrimSpace(body); len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte("[]")) {
			// An explicit empty queue; nil is kept for an envelope that
			// carries no data field.
			return json.RawMessage("[]"), nil
		}
	}
	var env tbEnvelope
	derr := decodeJSON("torbox", body, &env)
	if status >= 200 && status < 300 && derr == nil && env.Success {
		return env.Data, nil
	}
	if derr != nil {
		if status < 200 || status >= 300 {
			return nil, statusError("torbox", status, "")
		}
		return nil, fmt.Errorf("%w: %w", ErrTransport, derr)
	}
	logProviderResponse(ctx, p.key, status, env.Error, env.Detail)
	err = p.classify(status, env)
	if errors.Is(err, ErrRateLimited) {
		p.api.pauseRead(ctx, retryDelay)
	}
	return nil, err
}

func (p *torBox) classify(status int, env tbEnvelope) error {
	msg := strings.TrimSpace(env.Detail)
	if msg == "" {
		msg = env.Error
	}
	code := strings.ToUpper(env.Error)
	switch {
	case code == "DUPLICATE_ITEM" || strings.Contains(strings.ToLower(msg), "already queued"):
		return errDuplicateTorrent
	case strings.Contains(code, "AUTH") || strings.Contains(code, "TOKEN") || strings.Contains(code, "PLAN") || code == "NO_AUTH":
		return fmt.Errorf("torbox: %s: %w", msg, ErrAuth)
	case strings.Contains(code, "NOT_CACHED") || strings.Contains(strings.ToLower(msg), "not cached"):
		return fmt.Errorf("torbox: %s: %w", msg, core.ErrNotCached)
	case code == "ITEM_NOT_FOUND" || strings.Contains(code, "NOT_FOUND"):
		return fmt.Errorf("torbox: %s: %w", msg, ErrGone)
	case code == "ACTIVE_LIMIT":
		// The plan's active-download slots are full: nothing new is added.
		return fmt.Errorf("torbox: %s: %w", msg, ErrDownloadLimit)
	case code == "DOWNLOAD_TOO_LARGE":
		// Torrent exceeds this TorBox plan's size limit; another provider
		// may still serve it, and this is not a provider outage (#667).
		return fmt.Errorf("torbox: %s: %w", msg, ErrTooLarge)
	case code == "BOZO_TORRENT":
		return fmt.Errorf("torbox: %s: %w", msg, core.ErrReleaseRejected)
	case code == "COOLDOWN_LIMIT" || strings.Contains(code, "RATE"):
		return fmt.Errorf("torbox: %s: %w", msg, ErrRateLimited)
	}
	if status >= 200 && status < 300 {
		status = http.StatusBadGateway
	}
	return statusError("torbox", status, msg)
}

func (p *torBox) CheckCached(ctx context.Context, hashes []string) (map[string]bool, error) {
	verdicts, err := p.cacheVerdicts(ctx, hashes, false)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(verdicts))
	for hash, verdict := range verdicts {
		out[hash] = verdict.State == CacheCached
	}
	return out, nil
}

func (p *torBox) checkCachedFiles(ctx context.Context, hashes []string) (map[string]CacheVerdict, error) {
	return p.cacheVerdicts(ctx, hashes, true)
}

func (p *torBox) cacheVerdicts(ctx context.Context, hashes []string, listFiles bool) (map[string]CacheVerdict, error) {
	out := make(map[string]CacheVerdict, len(hashes))
	// TorBox documents approximately 100 hashes per GET (URL-size bound).
	// V1 hashes are fixed 40-byte strings: this stays below a 4.2 KiB URL
	// and avoids serial availability round trips for ordinary search sets.
	for start := 0; start < len(hashes); start += 100 {
		batch := hashes[start:min(start+100, len(hashes))]
		q := url.Values{"hash": {strings.Join(batch, ",")}, "format": {"object"}, "list_files": {strconv.FormatBool(listFiles)}}
		data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/checkcached", query: q})
		if err != nil {
			return nil, err
		}
		var found map[string]json.RawMessage
		if err := json.Unmarshal(data, &found); err != nil || found == nil {
			return nil, fmt.Errorf("torbox: unexpected cache response: %w", ErrTransport)
		}
		values := make(map[string]json.RawMessage, len(found))
		for h, value := range found {
			values[strings.ToLower(h)] = value
		}
		for _, h := range batch {
			h = strings.ToLower(h)
			value := bytes.TrimSpace(values[h])
			switch {
			case len(value) == 0, bytes.Equal(value, []byte("false")):
				out[h] = CacheVerdict{State: CacheNotCached, TTL: -1}
			case value[0] == '{', bytes.Equal(value, []byte("true")):
				verdict := CacheVerdict{State: CacheCached, TTL: -1}
				if listFiles && value[0] == '{' {
					var item struct {
						Files []tbFile `json:"files"`
					}
					if json.Unmarshal(value, &item) == nil && item.Files != nil {
						verdict.Files = make([]File, 0, len(item.Files))
						for _, file := range item.Files {
							verdict.Files = append(verdict.Files, File{Path: file.Name, Size: file.Size, MIMEType: file.MIMEType})
						}
					}
				}
				out[h] = verdict
			}
		}
	}
	return out, nil
}

func (p *torBox) Find(ctx context.Context, hash string) (string, error) {
	if id := p.findKnown(hash); id != "" {
		return id, nil
	}
	return p.list.find(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *torBox) findBackground(ctx context.Context, hash string) string {
	return p.list.background(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *torBox) loadList(ctx context.Context) (map[string]string, error) {
	at := p.opts.Now()
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/mylist", query: url.Values{"bypass_cache": {"true"}, "files": {"false"}}})
	if err != nil {
		return nil, err
	}
	items, err := decodeTorBoxTorrents(data)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string)
	held := make([]string, 0, len(items))
	for _, it := range items {
		held = append(held, it.Hash)
		if id := tbID(it.ID); id != "" && it.Hash != "" && (it.DownloadPresent || it.DownloadFinished) {
			m[strings.ToLower(it.Hash)] = id
		}
	}
	p.list.noteListing(at, held)
	return m, nil
}

func decodeTorBoxTorrents(data json.RawMessage) ([]tbTorrent, error) {
	t := bytes.TrimSpace(data)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	var items []tbTorrent
	if err := json.Unmarshal(t, &items); err != nil {
		return nil, errors.New("torbox: unexpected torrent list")
	}
	return items, nil
}

func decodeTorBoxQueued(data json.RawMessage) ([]tbQueued, error) {
	t := bytes.TrimSpace(data)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	if t[0] == '[' {
		var items []tbQueued
		if err := json.Unmarshal(t, &items); err != nil {
			return nil, errors.New("torbox: unexpected queued list")
		}
		return items, nil
	}
	if t[0] == '{' {
		var item tbQueued
		if err := json.Unmarshal(t, &item); err != nil {
			return nil, errors.New("torbox: unexpected queued item")
		}
		if tbID(item.ID) == "" && strings.TrimSpace(item.Hash) == "" {
			return nil, nil
		}
		return []tbQueued{item}, nil
	}
	return nil, errors.New("torbox: unexpected queued list")
}

func (p *torBox) findQueued(ctx context.Context, queuedID string, hashes ...string) (string, bool, error) {
	data, err := p.do(ctx, apiRequest{
		method: http.MethodGet,
		path:   "/queued/getqueued",
		query:  url.Values{"type": {"torrent"}, "bypass_cache": {"true"}},
	})
	if err != nil {
		if errors.Is(err, ErrGone) {
			return "", false, nil
		}
		return "", false, err
	}
	items, err := decodeTorBoxQueued(data)
	if err != nil {
		return "", false, err
	}
	for _, it := range items {
		id := tbID(it.ID)
		if (queuedID != "" && id == queuedID) || matchesQueuedHash(it.Hash, hashes...) {
			if id == "" {
				id = queuedID
			}
			return id, true, nil
		}
	}
	return "", false, nil
}

func (p *torBox) removeQueued(ctx context.Context, queuedID string) error {
	if queuedID == "" {
		return nil
	}
	var idv any = queuedID
	if n, err := strconv.ParseInt(queuedID, 10, 64); err == nil {
		idv = n
	}
	body, _ := json.Marshal(map[string]any{"queued_id": idv, "operation": "delete"})
	_, err := p.do(ctx, apiRequest{
		method: http.MethodPost,
		path:   "/queued/controlqueued",
		body:   bytes.NewReader(body),
		ctype:  "application/json",
	})
	return err
}

// followQueuedTorrent checks whether a queued TorBox add has moved into
// /torrents/mylist yet or is still waiting in /queued/getqueued.
func (p *torBox) followQueuedTorrent(ctx context.Context, hash, queuedHash, queuedID string) (queuedTorrentStatus, error) {
	id, active, err := p.findInMyList(ctx, hash, queuedHash)
	if err != nil {
		return queuedTorrentStatus{}, err
	}
	if id != "" {
		return queuedTorrentStatus{TorrentID: id}, nil
	}
	qid, ok, err := p.findQueued(ctx, queuedID, hash, queuedHash)
	if err != nil {
		return queuedTorrentStatus{}, err
	}
	if ok {
		return queuedTorrentStatus{
			StillQueued:     true,
			QueuedID:        qid,
			ActiveDownloads: &active,
		}, nil
	}
	return queuedTorrentStatus{}, nil
}

func (p *torBox) torrent(ctx context.Context, id string) (*tbTorrent, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/mylist", query: url.Values{"id": {id}, "bypass_cache": {"true"}}})
	if err != nil {
		return nil, err
	}
	var t tbTorrent
	if err := json.Unmarshal(data, &t); err != nil || tbID(t.ID) == "" {
		return nil, fmt.Errorf("torbox: torrent %s not listed: %w", id, ErrGone)
	}
	return &t, nil
}

// torBoxCreateAnswered is TorBox's own clock at a create answer (its Date
// header), so no local clock is compared; zero when the header is missing.
func torBoxCreateAnswered(h http.Header) time.Time {
	t, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return time.Time{}
	}
	return t
}

// createdSince reports whether TorBox created t within torBoxCreateWindow
// before answered, both on TorBox's clock. A second add of a held hash
// returns the item with its first created_at (measured for a cached and
// an uncached add), so an older item was already on the account. A missing or
// unreadable time, or one after the answer, proves nothing.
func (t *tbTorrent) createdSince(answered time.Time) bool {
	if answered.IsZero() {
		return false
	}
	c, err := time.Parse(time.RFC3339, t.CreatedAt)
	return err == nil && !c.Before(answered.Add(-torBoxCreateWindow)) && !c.After(answered)
}

// createdProof is what an added item's created_at proves about who made
// it, by the same rule as removal: the add made it only when createdSince
// holds and the last account listing did not show the hash (held). That
// is partial proof: another add of the same hash inside the window cannot
// be told apart. A listing that showed the hash, or a created_at older
// than the window, means the item was already on the account. A created_at
// after the answer, a missing Date or an unreadable time proves nothing.
func (t *tbTorrent) createdProof(answered time.Time, held bool) (origin, proof string, evidence map[string]string) {
	created, err := time.Parse(time.RFC3339, t.CreatedAt)
	if err != nil {
		return originUnknown, proofNone, nil
	}
	evidence = map[string]string{"created_at": t.CreatedAt}
	if held {
		evidence["listed"] = "true"
	}
	switch {
	case answered.IsZero():
		return originUnknown, proofNone, evidence
	case held:
		return originReused, proofPartial, evidence
	case t.createdSince(answered):
		return originCreated, proofPartial, evidence
	case created.Before(answered.Add(-torBoxCreateWindow)):
		return originReused, proofStrong, evidence
	}
	return originUnknown, proofNone, evidence
}

func (p *torBox) Acquire(ctx context.Context, req AcquireRequest) (_ *Acquired, err error) {
	ctx = withTrackerRedaction(ctx, req.Magnet)
	if req.Private && !req.privateChecked {
		var perr error
		req, perr = prepareAcquire(ctx, p, req, false)
		if perr != nil {
			return nil, perr
		}
	}
	id, added := req.TorrentID, false
	// The add's answer and creation time can suggest a new item, but
	// neither can exclude an add by another app.
	created := false
	var createdBy time.Time // TorBox's clock at the create answer
	vetoed := p.list.showedHeld(req.InfoHash)
	var att *claimAttempt
	if id == "" {
		// createtorrent enforces add_only_if_cached atomically. An extra
		// checkcached here repeats the shortlist's bulk query, adds a network
		// round trip and still cannot protect against cache expiry between
		// that check and creation. Keep the server-side guard authoritative.
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if len(req.torrentData) > 0 {
			writeTorrentFile(mw, "file", req.torrentData)
		} else {
			_ = mw.WriteField("magnet", req.Magnet)
		}
		// TorBox defaults allow_zip=true and collapses torrents with 100+
		// files into one .zip unless explicitly disabled; Ether selects
		// individual files itself (#667).
		_ = mw.WriteField("allow_zip", "false")
		if req.CachedOnly {
			// as_queued overrides this guard. Explicit downloads leave the
			// guard off and can follow a queue entry if TorBox returns one.
			_ = mw.WriteField("add_only_if_cached", "true")
		}
		_ = mw.Close()
		att = req.claims.begin()
		var reply apiReply
		data, err := p.do(att.bind(ctx), apiRequest{method: http.MethodPost, path: "/torrents/createtorrent", body: &body, ctype: mw.FormDataContentType(), reply: &reply})
		createdBy = torBoxCreateAnswered(reply.header)
		if errors.Is(err, errDuplicateTorrent) {
			// The account may contain an item added by another app/node.
			// Only this collision needs a fresh account-wide hash lookup;
			// never identify it by a similar title or delete the existing item.
			var active int
			id, active, err = p.findDuplicate(ctx, req.InfoHash)
			if id != "" && err == nil {
				att.ack(claimAnswer{itemID: id, itemKind: itemTorrent, origin: originReconciled, proof: proofWeak,
					evidence: map[string]string{"answer": "duplicate"}})
			} else {
				att.fail(errDuplicateTorrent)
			}
			if err != nil {
				return nil, err
			}
			if id == "" {
				qid, ok, qerr := p.findQueued(ctx, "", req.InfoHash)
				if qerr != nil {
					return nil, qerr
				}
				if ok {
					err := fmt.Errorf("torbox: torrent queued: %w", core.ErrNotCached)
					if req.CachedOnly {
						return nil, err
					}
					return nil, queued(qid, req.InfoHash, &active, err)
				}
				return nil, fmt.Errorf("torbox: duplicate torrent not listed: %w", core.ErrSourceUnavailable)
			}
		} else {
			if err != nil {
				keepAddRejected(ctx, err)
				att.fail(err)
				return nil, err
			}
			var out struct {
				TorrentID              json.Number `json:"torrent_id"`
				QueuedID               json.Number `json:"queued_id"`
				Hash                   string      `json:"hash"`
				CurrentActiveDownloads json.Number `json:"current_active_downloads"`
				ActiveLimit            json.Number `json:"active_limit"`
			}
			if err := json.Unmarshal(data, &out); err != nil {
				att.ack(claimAnswer{})
				return nil, fmt.Errorf("torbox: unreadable create answer: %w", ErrTransport)
			}
			tid, qid := tbID(out.TorrentID), tbID(out.QueuedID)
			switch {
			case (tid == "") == (qid == ""):
				att.ack(claimAnswer{})
				return nil, fmt.Errorf("torbox: create answer did not identify one item: %w", ErrTransport)
			case tid != "":
				id, added = tid, true
				// The add of a held hash can answer with its existing id.
				att.ack(claimAnswer{itemID: id, itemKind: itemTorrent})
			default:
				// A queued id in this add's own answer is taken as this add's
				// entry, provisionally: that is not measured.
				att.ack(claimAnswer{itemKind: itemQueued, altID: qid, origin: originUnknown, proof: proofPartial,
					evidence: map[string]string{"answer": "queued"}})
				qhash := strings.ToLower(strings.TrimSpace(out.Hash))
				if qhash == "" {
					qhash = strings.ToLower(strings.TrimSpace(req.InfoHash))
				}
				active := tbCount(out.CurrentActiveDownloads)
				qerr := fmt.Errorf("torbox: torrent queued: %w", core.ErrNotCached)
				if req.CachedOnly {
					rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removalTimeout)
					defer cancel()
					req.removeTrial(rctx, att, reasonQueuedTrial, qid, req.mayRemove, p.removeQueued)
					return nil, qerr
				}
				return nil, queued(qid, qhash, active, qerr)
			}
		}
	}
	cleanup := func(reason claimReason) bool { return req.cleanupAdded(ctx, reason, created, id, p.Remove) }
	var t *tbTorrent
	defer func() {
		ready := t != nil && (t.DownloadPresent || t.DownloadFinished)
		err = req.finishCancelledTrial(ctx, err, id, added && !ready, cleanup)
	}()
	proved := !added
	for polls := 0; polls < p.opts.ReadyPolls; polls++ {
		if t, err = p.torrent(ctx, id); err != nil {
			if errors.Is(err, ErrGone) {
				p.forgetKnown(id)
			}
			if !added || !errors.Is(err, ErrGone) {
				return nil, err
			}
		} else {
			created = created || added && !vetoed && t.createdSince(createdBy)
			// Only the item the add answered with proves anything about this
			// add: a listing of another id records no proof.
			if !proved && tbID(t.ID) == id {
				proved = true
				att.prove(t.createdProof(createdBy, vetoed))
			}
			if t.DownloadPresent || t.DownloadFinished {
				break
			}
		}
		if err = sleep(ctx, p.opts.PollInterval); err != nil {
			return nil, err
		}
	}
	if t == nil || !(t.DownloadPresent || t.DownloadFinished) {
		err := fmt.Errorf("torbox: torrent is not ready: %w", core.ErrNotCached)
		if req.CachedOnly && cleanup(reasonUncachedTrial) {
			return nil, err
		}
		return nil, pending(id, err)
	}
	files := make([]File, 0, len(t.Files))
	for _, f := range t.Files {
		files = append(files, File{ID: f.ID.String(), Path: f.Name, Size: f.Size, MIMEType: f.MIMEType})
	}
	// If TorBox already cached this 100+-file torrent as a single server-side
	// zip archive despite allow_zip=false, inspect the zip over HTTP range
	// requests (Central Directory + chosen member's Local File Header) so the
	// named member can be streamed directly; fall back to errProviderZipped
	// only when the zip or chosen member cannot be streamed (#667, #709).
	if len(t.Files) == 1 && t.Files[0].Zipped {
		acq, err := p.acquireFromZip(ctx, req, id, t.Name, t.Files[0], files, added, cleanup)
		if acq != nil {
			acq.maybeHeld = added && !created
		}
		return acq, err
	}
	chosen, err := req.Choose(files)
	if err != nil {
		cleanup(reasonFailedTrial)
		return nil, err
	}
	p.rememberKnown(req.InfoHash, id)
	return &Acquired{TorrentID: id, File: chosen, Added: added, maybeHeld: added && !created}, nil
}

func (p *torBox) Link(ctx context.Context, h Handle) (DirectLink, error) {
	if h.TorrentID == "" || h.FileID == "" {
		return DirectLink{}, ErrGone
	}
	if dl := p.recent.takeLink(h.TorrentID, h.FileID, p.opts.Now()); dl.URL != "" {
		dl.Size = h.Size
		return dl, nil
	}
	return p.requestDL(ctx, h.TorrentID, h.FileID, h.Size)
}

func (p *torBox) requestDL(ctx context.Context, torrentID, fileID string, size int64) (DirectLink, error) {
	q := url.Values{"token": {p.key}, "torrent_id": {torrentID}, "file_id": {fileID}, "zip_link": {"false"}}
	// user_ip makes TorBox mint the link on the CDN edge nearest the viewer
	// rather than nearest this host. Without it a viewer on the other side of
	// an ocean is served from here, which is the whole path we are avoiding.
	if ip := strings.TrimSpace(p.opts.UserIP); ip != "" {
		q.Set("user_ip", ip)
	}
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/requestdl", query: q})
	if err != nil {
		if errors.Is(err, ErrGone) {
			p.forgetKnown(torrentID)
		}
		return DirectLink{}, err
	}
	var link string
	if err := json.Unmarshal(data, &link); err != nil || link == "" {
		p.forgetKnown(torrentID)
		return DirectLink{}, fmt.Errorf("torbox: requestdl returned no link: %w", ErrGone)
	}
	dl := DirectLink{URL: link, Size: size, Expires: p.opts.Now().Add(torBoxLinkTTL)}
	if providerCredentialEcho(p.key, link) && fixedAPIHost(p.opts.BaseURL) == fixedAPIHost(torBoxBase) {
		if stripped, ok := torBoxTokenSlot(link, p.key, ""); ok && guardProviderURL(p.key, stripped, true) == nil {
			u, _ := url.Parse(stripped)
			dl.URL, dl.torBoxTokenHost = stripped, u.Hostname()
		}
	}
	if err := guardProviderURL(p.key, dl.URL, true); err != nil {
		return DirectLink{}, err
	}
	return dl, nil
}

func (p *torBox) Remove(ctx context.Context, torrentID string) error {
	if torrentID == "" {
		return nil
	}
	p.forgetKnown(torrentID)
	p.recent.forget(torrentID)
	p.forgetZipCD(torrentID)
	n, err := strconv.ParseInt(torrentID, 10, 64)
	var idv any = torrentID
	if err == nil {
		idv = n
	}
	body, _ := json.Marshal(map[string]any{"torrent_id": idv, "operation": "delete"})
	_, err = p.do(ctx, apiRequest{method: http.MethodPost, path: "/torrents/controltorrent", body: bytes.NewReader(body), ctype: "application/json"})
	return err
}

func (p *torBox) Account(ctx context.Context) (Account, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/user/me"})
	if err != nil {
		return Account{}, err
	}
	var out struct {
		Email   string `json:"email"`
		Plan    int    `json:"plan"`
		Expires string `json:"premium_expires_at"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return Account{}, errors.New("torbox: unexpected account response")
	}
	a := Account{User: out.Email, Premium: out.Plan > 0}
	a.Expires, _ = time.Parse(time.RFC3339, out.Expires)
	return a, nil
}
