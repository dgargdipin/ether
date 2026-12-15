package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// AllDebrid API v4 / v4.1 (https://api.alldebrid.com). Bearer API key plus
// the agent parameter. AllDebrid answers HTTP 200 with
// {"status":"error","error":{"code":...}} on failure.
//
// Its torrent API changed in 2024-2025 (the instant-availability endpoint
// was removed; magnet status no longer carries links, which moved to
// /v4/magnet/files). Endpoints used:
//
//	POST /v4/magnet/upload   magnets[]=            -> data.magnets[{id,hash,ready}]
//	GET  /v4.1/magnet/status id=                   -> data.magnets{id,hash,statusCode} (4 = ready)
//	GET  /v4.1/magnet/status                       -> data.magnets[...] (reuse by hash)
//	POST /v4/magnet/files    id[]=                 -> data.magnets[{id,files:[{n,s,l}|{n,e:[...]}]}]
//	POST /v4/link/unlock     link=                 -> data{link,filesize}
//	POST /v4/magnet/delete   id=
//	GET  /v4/user                                  -> data.user{username,isPremium,premiumUntil}
const (
	allDebridBase    = "https://api.alldebrid.com"
	allDebridAgent   = "ether"
	allDebridLinkTTL = 6 * time.Hour
	adStatusReady    = 4
)

type allDebrid struct {
	pace *accountPacer
	key  string
	opts ProviderOptions
	list listCache
}

func newAllDebrid(key string, opts ProviderOptions) *allDebrid {
	return &allDebrid{pace: opts.paces.forAccount("alldebrid", key, opts.Now), key: key, opts: opts.withDefaults(allDebridBase)}
}

func (p *allDebrid) accountPace() *accountPacer { return p.pace }

func (p *allDebrid) Kind() string { return "alldebrid" }

type adEnvelope struct {
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
	Error  struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type adMagnet struct {
	ID         json.Number `json:"id"`
	Hash       string      `json:"hash"`
	Ready      bool        `json:"ready"`
	StatusCode int         `json:"statusCode"`
	Error      *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (p *allDebrid) do(ctx context.Context, r apiRequest) (_ json.RawMessage, retErr error) {
	defer scrubProviderError(ctx, &retErr, p.key)
	return pacedCall(ctx, p.pace, r, endpointClass(r) == "add", func(ctx context.Context, r apiRequest) (json.RawMessage, error) {
		return p.request(ctx, r)
	})
}

func (p *allDebrid) request(ctx context.Context, r apiRequest) (json.RawMessage, error) {
	if r.query == nil {
		r.query = url.Values{}
	}
	r.query.Set("agent", allDebridAgent)
	status, body, err := call(ctx, p.opts.HTTPClient, p.opts.BaseURL, r, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+p.key)
	})
	if err != nil {
		if status != 0 {
			logProviderHTTPError(ctx, p.key, status, body)
		}
		return nil, err
	}
	var env adEnvelope
	derr := decodeJSON("alldebrid", body, &env)
	if status >= 200 && status < 300 && derr == nil && env.Status == "success" {
		if endpointClass(r) == "add" {
			if ms := adMagnets(env.Data); len(ms) > 0 && ms[0].Error != nil {
				e := ms[0].Error
				logProviderResponse(ctx, p.key, status, e.Code, e.Message)
				return nil, adRequestError(r.path, status, e.Code, cleanProviderDiagnostic(ctx, e.Message, p.key))
			}
		}
		return env.Data, nil
	}
	if derr != nil && status >= 200 && status < 300 {
		return nil, derr
	}
	logProviderResponse(ctx, p.key, status, env.Error.Code, env.Error.Message)
	return nil, adRequestError(r.path, status, env.Error.Code, cleanProviderDiagnostic(ctx, env.Error.Message, p.key))
}

func adRequestError(path string, status int, code, msg string) error {
	err := adError(status, code, msg)
	if errors.Is(err, ErrBlocked) {
		if path == "/v4/link/unlock" {
			return ErrBlockedFile
		}
		return ErrBlockedHash
	}
	return err
}

func adError(status int, code, msg string) error {
	if msg == "" {
		msg = code
	}
	switch {
	case status == http.StatusUnavailableForLegalReasons || code == "LINK_INFRINGING_FILE" || code == "MAGNET_INFRINGING_FILE":
		return ErrBlocked
	case code == "MAGNET_PROCESSING":
		return fmt.Errorf("alldebrid: %s: %w", msg, errDuplicateTorrent)
	case strings.HasPrefix(code, "AUTH_") || strings.HasSuffix(code, "MUST_BE_PREMIUM") || code == "MUST_BE_PREMIUM" || code == "FREE_TRIAL_LIMIT_REACHED" || code == "ACCOUNT_INVALID":
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrAuth)
	case code == "MAGNET_INVALID_ID" || code == "LINK_DOWN" || code == "LINK_NOT_FOUND" || code == "MAGNET_NOT_FOUND" || code == "LINK_NOT_SUPPORTED" || code == "LINK_HOST_NOT_SUPPORTED" || code == "MAGNET_LINKS_REMOVED":
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrGone)
	case code == "MAGNET_TOO_MANY_ACTIVE":
		// The account's active-magnet slots are full: nothing new is added.
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrDownloadLimit)
	case code == "MAGNET_TOO_MANY":
		// AllDebrid's account-full error: the account holds as many magnets
		// as it may. Nothing new is added, but the account still answers.
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrStoredLimit)
	case strings.Contains(code, "TOO_MANY") || strings.Contains(code, "RATE") || code == "LINK_HOST_LIMIT_REACHED":
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrRateLimited)
	case code == "MAGNET_TOO_LARGE" || code == "MAGNET_MAGNET_TOO_BIG":
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrTooLarge)
	case code == "MAGNET_INVALID_URI" || code == "MAGNET_NO_URI" || code == "MAGNET_INVALID_FILE":
		return fmt.Errorf("alldebrid: %s: %w", msg, core.ErrReleaseRejected)
	case code == "MAGNET_PROCESSING_FAILED" || code == "MAGNET_CANT_BOOTSTRAP" || code == "MAGNET_TOOK_TOO_LONG":
		return fmt.Errorf("alldebrid: %s: %w", msg, core.ErrNotCached)
	}
	if status < 300 {
		status = http.StatusBadGateway
	}
	return statusError("alldebrid", status, msg)
}

func (p *allDebrid) CheckCached(context.Context, []string) (map[string]bool, error) {
	return nil, ErrUnsupported
}

// magnets decodes data.magnets as an object (single id) or an array.
func adMagnets(data json.RawMessage) []adMagnet {
	var wrap struct {
		Magnets json.RawMessage `json:"magnets"`
		Files   json.RawMessage `json:"files"` // torrent upload returns the same fields
	}
	if json.Unmarshal(data, &wrap) != nil {
		return nil
	}
	t := bytes.TrimSpace(wrap.Magnets)
	if len(t) == 0 {
		t = bytes.TrimSpace(wrap.Files)
	}
	if len(t) == 0 {
		return nil
	}
	if t[0] == '{' {
		var m adMagnet
		if json.Unmarshal(t, &m) == nil {
			return []adMagnet{m}
		}
		return nil
	}
	var ms []adMagnet
	_ = json.Unmarshal(t, &ms)
	return ms
}

// adListed is one magnet of the account listing, with an absent status
// told apart from 0.
type adListed struct {
	ID         json.Number `json:"id"`
	Hash       string      `json:"hash"`
	StatusCode *int        `json:"statusCode"`
}

var errADList = errors.New("alldebrid: unexpected magnet list")

// adMagnetList decodes the account listing for the ownership lookup, where
// a listing it cannot fully read is an error, never a miss: data that is
// not an object, a magnets field that is not an array or object, a null
// or hashless entry, or a non-empty object that is not one magnet. A
// missing, null, [] or {} magnets field is an empty account.
func adMagnetList(data json.RawMessage) ([]adListed, error) {
	if t := bytes.TrimSpace(data); len(t) == 0 || t[0] != '{' {
		return nil, errADList
	}
	var wrap struct {
		Magnets json.RawMessage `json:"magnets"`
	}
	if json.Unmarshal(data, &wrap) != nil {
		return nil, errADList
	}
	t := bytes.TrimSpace(wrap.Magnets)
	var rows []json.RawMessage
	switch {
	case len(t) == 0 || bytes.Equal(t, []byte("null")):
		return nil, nil
	case t[0] == '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(t, &obj) != nil {
			return nil, errADList
		}
		if len(obj) == 0 {
			return nil, nil
		}
		rows = []json.RawMessage{t}
	default:
		if json.Unmarshal(t, &rows) != nil {
			return nil, errADList
		}
	}
	ms := make([]adListed, 0, len(rows))
	for _, row := range rows {
		var m adListed
		if bytes.Equal(bytes.TrimSpace(row), []byte("null")) || json.Unmarshal(row, &m) != nil || m.Hash == "" {
			return nil, errADList
		}
		ms = append(ms, m)
	}
	return ms, nil
}

func (p *allDebrid) Find(ctx context.Context, hash string) (string, error) {
	if !shadowed(ctx, lane.SiteADFind, lane.ListRead, lane.AddOnly, !lowPriority(ctx)) {
		return p.list.known(p.opts.Now(), hash), nil
	}
	return p.list.find(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *allDebrid) findBackground(ctx context.Context, hash string) string {
	return p.list.background(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *allDebrid) loadList(ctx context.Context) (map[string]string, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status"})
	if err != nil {
		return nil, err
	}
	magnets, err := adMagnetList(data)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string)
	for _, mg := range magnets {
		if mg.ID == "" || mg.StatusCode == nil || *mg.StatusCode > adStatusReady {
			continue
		}
		hash := strings.ToLower(mg.Hash)
		if m[hash] == "" || *mg.StatusCode == adStatusReady {
			m[hash] = mg.ID.String()
		}
	}
	return m, nil
}

// findHeld looks the hash up on the account in any state, bypassing the
// list cache. It returns a live match (downloading or ready, a ready one
// first, and whether it is ready) and the ids of failed ones; none of
// them was added by this upload, so none is Ether's to remove. A listing
// it cannot fully read is an error, never a miss.
func (p *allDebrid) findHeld(ctx context.Context, hash string) (live string, ready bool, failed []string, err error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status"})
	if err != nil {
		return "", false, nil, err
	}
	ms, err := adMagnetList(data)
	if err != nil {
		return "", false, nil, err
	}
	for _, magnet := range ms {
		if !strings.EqualFold(magnet.Hash, hash) {
			continue
		}
		if magnet.ID == "" {
			return "", false, nil, errors.New("alldebrid: listed magnet has no id")
		}
		if magnet.StatusCode == nil {
			return "", false, nil, errors.New("alldebrid: listed magnet has no status")
		}
		switch id := magnet.ID.String(); {
		case *magnet.StatusCode > adStatusReady:
			failed = append(failed, id)
		case *magnet.StatusCode == adStatusReady:
			if !ready {
				live, ready = id, true
			}
		case live == "":
			live = id
		}
	}
	return live, ready, failed, nil
}

func (p *allDebrid) status(ctx context.Context, id string) (*adMagnet, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status", query: url.Values{"id": {id}}})
	if err != nil {
		return nil, err
	}
	ms := adMagnets(data)
	if len(ms) == 0 {
		return nil, fmt.Errorf("alldebrid: magnet %s not listed: %w", id, ErrGone)
	}
	return &ms[0], nil
}

// files lists a ready magnet's files, flattening folders.
func (p *allDebrid) files(ctx context.Context, id string) ([]File, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/v4/magnet/files", form: url.Values{"id[]": {id}}})
	if err != nil {
		return nil, err
	}
	type node struct {
		N string            `json:"n"`
		S int64             `json:"s"`
		L string            `json:"l"`
		E []json.RawMessage `json:"e"`
	}
	var wrap struct {
		Magnets []struct {
			ID    json.Number       `json:"id"`
			Files []json.RawMessage `json:"files"`
		} `json:"magnets"`
	}
	if err := json.Unmarshal(data, &wrap); err != nil || len(wrap.Magnets) == 0 {
		return nil, fmt.Errorf("alldebrid: no files for magnet %s: %w", id, ErrGone)
	}
	var out []File
	var walk func(prefix string, raws []json.RawMessage, depth int)
	walk = func(prefix string, raws []json.RawMessage, depth int) {
		if depth > 16 {
			return
		}
		for _, raw := range raws {
			var n node
			if json.Unmarshal(raw, &n) != nil {
				continue
			}
			p := path.Join(prefix, n.N)
			if len(n.E) > 0 {
				walk(p, n.E, depth+1)
				continue
			}
			if n.L != "" {
				out = append(out, File{ID: n.L, Path: p, Size: n.S, Link: n.L})
			}
		}
	}
	walk("", wrap.Magnets[0].Files, 0)
	return out, nil
}

func (p *allDebrid) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	return p.pace.acquireRemembered(ctx, req, p.opts.Now, p.acquire)
}

func (p *allDebrid) acquire(ctx context.Context, req AcquireRequest) (_ *Acquired, err error) {
	ctx = withTrackerRedaction(ctx, req.Magnet)
	if req.Private && !req.privateChecked {
		var perr error
		req, perr = prepareAcquire(ctx, p, req, false)
		if perr != nil {
			return nil, perr
		}
	}
	id, added := req.TorrentID, false
	ready := false
	var failed []string
	if id == "" {
		// An upload of a hash the account already holds can answer with the
		// existing magnet's id, indistinguishable from a fresh add. Look the
		// hash up first so another app's live magnet is reused, not removed.
		if !addAllowed(ctx, lane.SiteADAcquire, lane.AddOnly) {
			return nil, errBackgroundUndecided
		}
		if id, ready, failed, err = p.findHeld(ctx, req.InfoHash); err != nil {
			return nil, err
		}
	}
	if id == "" {
		add := apiRequest{method: http.MethodPost, path: "/v4/magnet/upload", form: url.Values{"magnets[]": {req.Magnet}}}
		if len(req.torrentData) > 0 {
			add = torrentUpload("/v4/magnet/upload/file", "files[]", req.torrentData)
		}
		data, err := p.do(ctx, add)
		if errors.Is(err, errDuplicateTorrent) {
			id, ready, _, err = p.findHeld(ctx, req.InfoHash)
			if err == nil && id == "" {
				err = fmt.Errorf("alldebrid: torrent processing: %w", ErrPending)
			}
		}
		if err != nil {
			return nil, err
		}
		if id == "" {
			ms := adMagnets(data)
			if len(ms) == 0 {
				return nil, errors.New("alldebrid: upload returned no magnet")
			}
			// A failed magnet held before the upload stays not ours, even
			// when the upload answers with its id.
			id, ready = ms[0].ID.String(), ms[0].Ready
			added = !slices.Contains(failed, id)
		}
	}
	cleanup := func() bool { return req.cleanupAdded(ctx, added, id, p.Remove) }
	for polls := 0; !ready && polls < p.opts.ReadyPolls; polls++ {
		st, err := p.status(ctx, id)
		if err != nil {
			if errors.Is(err, ErrGone) {
				p.list.forget(id)
			}
			return nil, err
		}
		if st.StatusCode == adStatusReady {
			ready = true
			break
		}
		if st.StatusCode > adStatusReady { // 5+ are errors
			logProviderResponse(ctx, p.key, http.StatusOK, strconv.Itoa(st.StatusCode), "magnet failed")
			p.list.forget(id)
			cleanup()
			var verdict error
			switch st.StatusCode {
			case 7, 10, 15: // no download or peers within the provider's window
				verdict = core.ErrNotCached
			case 8:
				verdict = ErrTooLarge
			case 11:
				verdict = ErrGone
			default: // upload, unpack, tracker, internal or processing error
				verdict = ErrTransport
			}
			return nil, fmt.Errorf("alldebrid: magnet failed (status %d): %w", st.StatusCode, verdict)
		}
		if err := sleep(ctx, p.opts.PollInterval); err != nil {
			return nil, err
		}
	}
	if !ready {
		err := fmt.Errorf("alldebrid: magnet is not ready: %w", core.ErrNotCached)
		if req.CachedOnly && cleanup() {
			return nil, err
		}
		return nil, pending(id, err)
	}
	files, err := p.files(ctx, id)
	if err != nil {
		if errors.Is(err, ErrGone) {
			p.list.forget(id)
		}
		return nil, err
	}
	chosen, err := req.Choose(files)
	if err != nil {
		cleanup()
		return nil, err
	}
	p.list.remember(req.InfoHash, id)
	return &Acquired{TorrentID: id, File: chosen, Added: added}, nil
}

func (p *allDebrid) Link(ctx context.Context, h Handle) (DirectLink, error) {
	return p.pace.linkRemembered(ctx, h, p.opts.Now, p.link)
}

func (p *allDebrid) link(ctx context.Context, h Handle) (DirectLink, error) {
	link := h.Link
	if link == "" {
		if h.TorrentID == "" {
			return DirectLink{}, ErrGone
		}
		files, err := p.files(ctx, h.TorrentID)
		if err != nil {
			if errors.Is(err, ErrGone) {
				p.list.forget(h.TorrentID)
			}
			return DirectLink{}, err
		}
		f, err := sameFile(Payload{Path: h.Path, Size: h.Size})(files)
		if err != nil {
			return DirectLink{}, err
		}
		link = f.Link
	}
	data, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/v4/link/unlock", form: url.Values{"link": {link}}})
	if err != nil {
		return DirectLink{}, err
	}
	var out struct {
		Link     string          `json:"link"`
		Filesize int64           `json:"filesize"`
		Delayed  json.RawMessage `json:"delayed"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return DirectLink{}, errors.New("alldebrid: unexpected unlock response")
	}
	if out.Link == "" {
		// Delayed links need a second polling API; treat as temporarily unavailable.
		return DirectLink{}, fmt.Errorf("alldebrid: link generation delayed: %w", ErrPending)
	}
	return DirectLink{URL: out.Link, Size: out.Filesize, Expires: p.opts.Now().Add(allDebridLinkTTL)}, nil
}

func (p *allDebrid) Remove(ctx context.Context, torrentID string) error {
	if torrentID == "" {
		return nil
	}
	p.list.forget(torrentID)
	_, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/v4/magnet/delete", form: url.Values{"id": {torrentID}}})
	return err
}

func (p *allDebrid) Account(ctx context.Context) (Account, error) {
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeTest)
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4/user"})
	if err != nil {
		return Account{}, err
	}
	var out struct {
		User struct {
			Username     string `json:"username"`
			IsPremium    bool   `json:"isPremium"`
			PremiumUntil int64  `json:"premiumUntil"`
		} `json:"user"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return Account{}, errors.New("alldebrid: unexpected account response")
	}
	a := Account{User: out.User.Username, Premium: out.User.IsPremium}
	if out.User.PremiumUntil > 0 {
		a.Expires = time.Unix(out.User.PremiumUntil, 0)
	}
	return a, nil
}
