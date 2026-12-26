package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/nzb"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Real-Debrid REST API v1 (https://api.real-debrid.com). Bearer token auth.
// Real-Debrid removed its instant-availability endpoint in late 2024, so a
// torrent counts as cached when it reaches "downloaded" within a short poll
// window after its file is selected.
//
// Endpoints used:
//
//	GET    /torrents                    offset=, limit=   -> [{id, hash, status}], X-Total-Count
//	POST   /torrents/addMagnet          form magnet=      -> {id, uri}
//	GET    /torrents/info/{id}                            -> {status, files[{id,path,bytes,selected}], links[]}
//	POST   /torrents/selectFiles/{id}   form files=1,2    -> 204
//	DELETE /torrents/delete/{id}                          -> 204
//	POST   /unrestrict/link             form link=        -> {download, filesize, filename}
//	GET    /user                                          -> {username, type, expiration}
const (
	realDebridBase    = "https://api.real-debrid.com/rest/1.0"
	realDebridLinkTTL = 12 * time.Hour
)

type realDebrid struct {
	pace *accountPacer
	key  string
	opts ProviderOptions
	list rdLists
}

func newRealDebrid(key string, opts ProviderOptions) *realDebrid {
	return &realDebrid{pace: opts.paces.forAccount("realdebrid", key, opts.Now), key: key, opts: opts.withDefaults(realDebridBase)}
}

func (p *realDebrid) accountPace() *accountPacer { return p.pace }

func (p *realDebrid) Kind() string { return "realdebrid" }

type rdError struct {
	Error     string `json:"error"`
	ErrorCode int    `json:"error_code"`
}

type rdFile struct {
	ID       int    `json:"id"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Selected int    `json:"selected"`
}

type rdInfo struct {
	ID     string   `json:"id"`
	Hash   string   `json:"hash"`
	Status string   `json:"status"`
	Files  []rdFile `json:"files"`
	Links  []string `json:"links"`
}

func (p *realDebrid) do(ctx context.Context, r apiRequest, out any) error {
	err := p.send(ctx, r, out)
	if rest, ok := strings.CutPrefix(r.path, "/torrents/"); ok && errors.Is(err, ErrGone) {
		// A torrent reported gone is dropped from the lists held: they
		// may still name it, and it may hide another copy.
		if _, id, ok := strings.Cut(rest, "/"); ok {
			if id, uerr := url.PathUnescape(id); uerr == nil && id != "" {
				p.list.forget(id)
			}
		}
	}
	return err
}

// send is do without its forget of a torrent reported gone.
func (p *realDebrid) send(ctx context.Context, r apiRequest, out any) (retErr error) {
	defer scrubProviderError(ctx, &retErr, p.key)
	_, err := pacedCall(ctx, p.pace, r, endpointClass(r) == "add", func(ctx context.Context, r apiRequest) (struct{}, error) {
		return struct{}{}, p.request(ctx, r, out)
	})
	return err
}

func (p *realDebrid) request(ctx context.Context, r apiRequest, out any) error {
	if r.method == http.MethodGet && r.path == "/torrents" && r.maxResponseBytes == 0 {
		r.maxResponseBytes = rdListPageBytes
	}
	status, body, err := call(ctx, p.opts.HTTPClient, p.opts.BaseURL, r, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+p.key)
	})
	if errors.Is(err, errAPIResponseTooLarge) {
		return fmt.Errorf("%w: %w", ErrListIncomplete, errRDListBudget)
	}
	if err != nil {
		if status != 0 {
			logProviderHTTPError(ctx, p.key, status, body)
		}
		return err
	}
	if status >= 200 && status < 300 {
		if endpointClass(r) == "add" && !keepSent(ctx) {
			if err := p.pace.noteRDAddSuccess(ctx, r.slot.waitUntil); err != nil {
				if d, ok := ctx.Value(diagnosticKey{}).(providerDiagnostic); ok {
					d.log.Warn("reset Real-Debrid add decline history", "provider", cleanDiagnostic(d.provider, p.key), "err", err)
				}
			}
		}
		if out != nil && len(body) > 0 {
			if err := decodeJSON("real-debrid", body, out); err != nil {
				return fmt.Errorf("%w: %w", ErrTransport, err)
			}
		}
		return nil
	}
	var e rdError
	_ = decodeJSON("real-debrid", body, &e)
	if endpointClass(r) == "add" && (status == http.StatusUnavailableForLegalReasons || e.ErrorCode == 35) {
		if keepSent(ctx) {
			// Keep's own wait and mark; Play's add pacing row is untouched.
			return errKeepRDDeclined
		}
		marked, started, until, err := p.pace.noteRDAddDecline(ctx, p.pace.rdClock(), r.hash, r.slot)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrTransient, err)
		}
		if started && p.pace.onAddPause != nil {
			p.pace.onAddPause()
		}
		if marked {
			return errRDAddBlockedRecorded
		}
		return p.pace.rdAddWaiting(until)
	}
	code := ""
	if e.ErrorCode != 0 {
		code = strconv.Itoa(e.ErrorCode)
	}
	logProviderResponse(ctx, p.key, status, code, e.Error)
	e.Error = cleanProviderDiagnostic(ctx, e.Error, p.key)
	err = p.classify(status, e)
	if status == http.StatusUnavailableForLegalReasons || errors.Is(err, ErrBlocked) {
		if strings.HasPrefix(r.path, "/unrestrict/") || strings.HasPrefix(r.path, "/torrents/selectFiles/") {
			return ErrBlockedFile
		}
		return ErrBlockedHash
	}
	return err
}

// classify maps Real-Debrid error codes (documented on the API page).
func (p *realDebrid) classify(status int, e rdError) error {
	msg := cleanDiagnostic(e.Error, p.key)
	if msg == "" {
		msg = http.StatusText(status)
	}
	switch e.ErrorCode {
	// Codes from the Real-Debrid API documentation.
	case 8, 9, 10, 11, 12, 13, 14, 15, 20, 22, 23, 36:
		// Bad token, permission denied, two-factor, invalid login, account
		// locked or not activated, premium only, IP not allowed, traffic
		// exhausted, fair-usage limit: the account, not the release.
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrAuth)
	case 21: // too many active downloads: no new torrent until one finishes
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrDownloadLimit)
	case 5, 18, 34: // slow down, hoster limit, too many requests
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrRateLimited)
	case 7, 24: // resource not found, file unavailable
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrGone)
	case 28, 35: // file not allowed or infringing
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrBlocked)
	case 26, 29: // upload or torrent too big
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrTooLarge)
	case 30: // torrent file invalid
		return fmt.Errorf("real-debrid: %s: %w", msg, core.ErrReleaseRejected)
	case 33:
		return errDuplicateTorrent
	case 1, 2, 3, 4, 16, 31, 32, 37:
		return fmt.Errorf("real-debrid: API refused the request (code %d): %w", e.ErrorCode, ErrTransport)
	case -1, 6, 17, 19, 25, 27:
		return fmt.Errorf("real-debrid: API temporarily unavailable (code %d): %w", e.ErrorCode, ErrTransport)
	}
	return statusError("real-debrid", status, msg)
}

// info is Play's detail read: readInfo, then the forget of a torrent
// reported gone that do applies to every torrent path.
func (p *realDebrid) info(ctx context.Context, id string) (*rdInfo, error) {
	info, err := p.readInfo(ctx, id, nil)
	if errors.Is(err, ErrGone) && id != "" {
		p.list.forget(id)
	}
	return info, err
}

// readInfo is the detail request and decode Play's info and Keep share. It
// forgets nothing, so Keep's reads leave Play's list cache as it was.
// reply, when set, receives the answer.
func (p *realDebrid) readInfo(ctx context.Context, id string, reply *apiReply) (*rdInfo, error) {
	var info rdInfo
	if err := p.send(ctx, apiRequest{method: http.MethodGet, path: "/torrents/info/" + url.PathEscape(id), reply: reply}, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (p *realDebrid) CheckCached(context.Context, []string) (map[string]bool, error) {
	return nil, ErrUnsupported
}

type rdListItem struct {
	ID     string `json:"id"`
	Hash   string `json:"hash"`
	Status string `json:"status"`
}

// ErrListIncomplete reports that an account's torrent list could not be
// read in full. It never means the list is empty: a caller must not treat a
// torrent as absent from an account it could not read.
var ErrListIncomplete = errors.New("debrid: torrent list could not be read in full")

// errListUnsettled is a read whose pages did not add up to one list.
var errListUnsettled = errors.New("real-debrid: torrent list changed or could not be counted while it was read")

// rdListPage is the largest page Real-Debrid documents for GET /torrents.
const rdListPage = 5000

// A full read can spend four data pages plus one head verification. Bound
// decoded row count and decompressed response bytes independently.
const (
	rdListMaxPages  = 4
	rdListMaxRows   = 16000
	rdListPageBytes = 4 << 20
	rdListMaxBytes  = 8 << 20
)

var errRDListBudget = errors.New("real-debrid: torrent list exceeded its read budget")

var errRDListCountMissing = fmt.Errorf("%w: missing X-Total-Count", errListUnsettled)

// IsListLookupDeferred reports that a bounded list read could not establish
// whether a torrent is held, so playback must defer any add on this account.
func IsListLookupDeferred(err error) bool {
	return errors.Is(err, errRDListBudget) || errors.Is(err, errListUnsettled)
}

// IsListBudgetStop reports that a Real-Debrid list read stopped at its read
// budget after validated pages: the rows read are the newest part of the
// list, and nothing older was read.
func IsListBudgetStop(err error) bool {
	return errors.Is(err, errRDListBudget)
}

// listAll reads the account's whole torrent list (newest first), one page
// at a time, each page through the account's pacer like any other call.
// Every page must report the same total in X-Total-Count. Each page after
// the first starts on the last row already read and must begin with it,
// and after the last page the first row is read again and must be the
// same with the same total, so the pages belong to one list. The ids read
// must be distinct and not blank, and as many as the total. A read that
// does not add up is not tried again in the same run, and nor is any other
// failure (transport, authentication, a rate limit, a pacer refusal); the
// error wraps ErrListIncomplete.
func (p *realDebrid) listAll(ctx context.Context) ([]rdListItem, error) {
	items, _, err := p.listPages(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrListIncomplete, err)
	}
	return items, nil
}

// listPages returns a validated prefix with errRDListBudget if playback
// runs out of room. Full-list callers stop as soon as the count is over budget.
func (p *realDebrid) listPages(ctx context.Context, boundedLookup bool) ([]rdListItem, int, error) {
	remaining := int64(rdListMaxBytes)
	limit := rdListPage
	page, total, err := p.listPage(ctx, 0, limit, &remaining)
	if boundedLookup && errors.Is(err, errRDListBudget) {
		// A page with unusually large rows can exceed the byte limit on
		// its own. Spend the remaining budget on a smaller first page.
		limit = 100
		page, total, err = p.listPage(ctx, 0, limit, &remaining)
		if err == nil && len(page) == limit && len(page) < total {
			if !validRDListIDs(page, make(map[string]bool, len(page))) {
				return nil, total, errListUnsettled
			}
			return page, total, errRDListBudget
		}
	}
	if errors.Is(err, errRDListCountMissing) && len(page) == limit {
		// A response can supply clean rows without a count. Confirm an
		// oversized account with the small request before treating it as
		// a budget stop. Match the head so both reads refer to the same list.
		head, n, probeErr := p.listPage(ctx, 0, 1, &remaining)
		if probeErr != nil {
			return nil, total, probeErr
		}
		if n > rdListMaxRows && len(head) == 1 && sameListRow(head[0], page[0]) && validRDListIDs(page, make(map[string]bool, len(page))) {
			return page, n, errRDListBudget
		}
	}
	if err != nil {
		return nil, total, err
	}
	if total > rdListMaxRows && !boundedLookup {
		return nil, total, errRDListBudget
	}
	seen := make(map[string]bool, min(total, rdListMaxRows))
	if !validRDListIDs(page, seen) {
		return nil, total, errListUnsettled
	}
	out, pages := page, 1
	for len(page) == limit && len(out) < total {
		if pages == rdListMaxPages || (total > rdListMaxRows && len(out)+limit-1 > rdListMaxRows) {
			return out, total, errRDListBudget
		}
		var n int
		if page, n, err = p.listPage(ctx, len(out)-1, limit, &remaining); err != nil {
			return out, total, err
		}
		if n != total || len(page) == 0 || len(out)+len(page)-1 > total || !sameListRow(page[0], out[len(out)-1]) || !validRDListIDs(page[1:], seen) {
			return nil, total, errListUnsettled
		}
		out = append(out, page[1:]...)
		pages++
	}
	if len(out) != total {
		return nil, total, errListUnsettled
	}
	if pages > 1 {
		head, n, err := p.listPage(ctx, 0, 1, &remaining)
		if err != nil {
			return out, total, err
		}
		if n != total || len(head) != 1 || !sameListRow(head[0], out[0]) {
			return nil, total, errListUnsettled
		}
	}
	return out, total, nil
}

// The page overlap is checked separately. Any other repeated or blank id
// means the rows do not make up one list.
func validRDListIDs(items []rdListItem, seen map[string]bool) bool {
	for _, it := range items {
		if strings.TrimSpace(it.ID) == "" || seen[it.ID] {
			return false
		}
		seen[it.ID] = true
	}
	return true
}

// sameListRow reports whether a row read twice is the same torrent: the
// same id, hash and status. A status change can invalidate the badge.
func sameListRow(a, b rdListItem) bool {
	hash := func(h string) string {
		if n := normalizeBareHash(h); n != "" {
			return n
		}
		return strings.ToLower(strings.TrimSpace(h))
	}
	return a.ID == b.ID && a.Status == b.Status && hash(a.Hash) == hash(b.Hash)
}

// listPage reads rows and their reported account total. A 204 can only
// establish an empty account when the provider also reports a zero count.
func (p *realDebrid) listPage(ctx context.Context, offset, limit int, remaining *int64) ([]rdListItem, int, error) {
	if *remaining <= 0 {
		return nil, 0, errRDListBudget
	}
	var page []rdListItem
	var reply apiReply
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if offset != 0 {
		query.Set("offset", strconv.Itoa(offset))
	}
	budget := min(*remaining, rdListPageBytes)
	err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents", query: query, reply: &reply, maxResponseBytes: budget}, &page)
	total, counted := rdTotalCount(reply.header)
	if err != nil {
		if errors.Is(err, errRDListBudget) {
			// The HTTP reader consumes one extra byte to detect overflow.
			*remaining -= budget + 1
			if reply.status != http.StatusOK {
				return nil, 0, statusError("real-debrid", reply.status, http.StatusText(reply.status))
			}
		}
		return nil, total, err
	}
	*remaining -= reply.size
	if p.listHasCredentialEcho(page) {
		return nil, 0, errProviderCredentialEcho
	}
	if len(page) > limit || (page == nil && reply.status != http.StatusNoContent) {
		return nil, total, fmt.Errorf("%w: response rows do not match the request (HTTP %d)", errListUnsettled, reply.status)
	}
	if !counted {
		if len(reply.header.Values("X-Total-Count")) == 0 {
			return page, 0, errRDListCountMissing
		}
		return nil, 0, fmt.Errorf("%w: invalid or conflicting X-Total-Count", errListUnsettled)
	}
	if len(page) > total || (reply.status == http.StatusNoContent && total != 0) {
		return nil, total, fmt.Errorf("%w: response rows do not match the request or count (HTTP %d)", errListUnsettled, reply.status)
	}
	return page, total, nil
}

// Repeated counts can arrive as separate fields or a comma-joined field.
// Accept them only when all values agree.
func rdTotalCount(header http.Header) (int, bool) {
	total := -1
	for _, field := range header.Values("X-Total-Count") {
		for value := range strings.SplitSeq(field, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 0 || (total >= 0 && n != total) {
				return 0, false
			}
			total = n
		}
	}
	return max(total, 0), total >= 0
}

// Find checks the account for a held torrent. When a full read exceeds the
// budget, playback can use a miss from a bounded scan. Low-priority work
// that cannot add only uses positively known matches or complete lists.
func (p *realDebrid) Find(ctx context.Context, hash string) (string, error) {
	if yieldsToPlay(ctx) {
		id, err := p.list.known(p.opts.Now(), hash)
		if err == nil || !listReadAllowed(ctx, lane.SiteRDFind) {
			return id, err
		}
		if id, err = p.list.find(ctx, p.opts.Now, hash, p.loadRecent, p.loadAll); err != nil {
			return "", fmt.Errorf("%w: %w", errRDListUnknown, err)
		}
		return id, nil
	}
	lane.Shadow(lane.SiteRDFind, laneOf(ctx), lane.ListRead, lane.AddOnly, lane.Yes)
	return p.list.find(ctx, p.opts.Now, hash, p.loadRecent, p.loadAll)
}

// errRDGoneListed is a torrent reported gone that lists read since still
// name, with no other row of its hash: it may still be there, so nothing
// is added.
var errRDGoneListed = fmt.Errorf("real-debrid: torrent reported gone is still listed: %w", ErrGone)

// errRDHashChanged is an account torrent that now holds another hash.
var errRDHashChanged = errors.New("real-debrid: account torrent hash changed")

// findOther looks the hash up again after torrent stale turned out gone
// (cause), for another row of it, in lists read since. Low-priority work
// that may not add is undecided without reading. For low-priority work, a
// read the budget refused, a whole list that moved while read, or a wait
// the caller gave up is undecided; any other failure counts against the
// account, as the add it stands in for would. A torrent that now holds
// another hash does not count as listed.
func (p *realDebrid) findOther(ctx context.Context, hash, stale string, cause error) (string, error) {
	if !addAllowed(ctx, lane.SiteRDFindOther, lane.AddOnly) {
		return "", errRDListUnknown
	}
	id, listed, err := p.list.findOther(ctx, p.opts.Now, hash, stale, p.loadRecent, p.loadAll)
	switch {
	case err != nil && yieldsToPlay(ctx) && (errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, errListUnsettled) || errors.Is(err, errRDListBudget) || ctx.Err() != nil):
		return "", fmt.Errorf("%w: %w", errRDListUnknown, err)
	case err != nil:
		return "", err
	case id == "" && listed && !errors.Is(cause, errRDHashChanged):
		return "", errRDGoneListed
	}
	return id, nil
}

// loadAll checks as much of the account as fits within the list budget.
func (p *realDebrid) loadAll(ctx context.Context) (rdList, error) {
	items, total, err := p.listPages(ctx, true)
	if errors.Is(err, errRDListBudget) && len(items) > 0 {
		if core.KeepWork(ctx) {
			return rdList{}, errRDListUnknown
		}
		// Recent additions are the most likely duplicates. A match outside
		// this prefix may be added again, but a large account can still play.
		log := slog.Default()
		if d, ok := ctx.Value(diagnosticKey{}).(providerDiagnostic); ok {
			log = d.log
		}
		log.Info(message.NewPrinter(language.English).Sprintf(
			"Real-Debrid account has %d torrents. Checked the newest %d for existing downloads", total, len(items)))
		l := rdListOf(items)
		l.more = true
		return l, nil
	}
	if err != nil {
		return rdList{}, fmt.Errorf("%w: %w", ErrListIncomplete, err)
	}
	return rdListOf(items), nil
}

// loadRecent reads the account's 100 most recent torrents and notes whether
// the account holds more: by the reply's total, or when it has none, by a
// full page (rdMore).
func (p *realDebrid) loadRecent(ctx context.Context) (rdList, error) {
	var items []rdListItem
	var reply apiReply
	if err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents", query: url.Values{"limit": {"100"}}, reply: &reply}, &items); err != nil {
		return rdList{}, err
	}
	if p.listHasCredentialEcho(items) {
		return rdList{}, errProviderCredentialEcho
	}
	l := rdListOf(items)
	l.more = rdMore(items, reply)
	return l, nil
}

func (p *realDebrid) listHasCredentialEcho(items []rdListItem) bool {
	return slices.ContainsFunc(items, func(item rdListItem) bool { return providerCredentialEcho(p.key, item.ID) })
}

// rdMore reports whether an account holds more than the rows a recent page
// returned. A reported count different from the rows returned, a 200
// whose body is not an array, or a blank or repeated id means the page does
// not show the whole account.
func rdMore(items []rdListItem, reply apiReply) bool {
	more := len(items) >= 100
	if counts := reply.header.Values("X-Total-Count"); len(counts) > 0 {
		total, ok := rdTotalCount(reply.header)
		more = !ok || total != len(items)
	}
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.ID) == "" || seen[it.ID] {
			more = true
		}
		seen[it.ID] = true
	}
	if items == nil && reply.status != http.StatusNoContent {
		more = true
	}
	return more
}

// rdIndex maps each hash to a downloaded torrent, or else to one still on
// its way. Rows with a blank id are left out.
func rdIndex(items []rdListItem) map[string]string {
	m := map[string]string{}
	for _, it := range items {
		if it.Status == "downloaded" && strings.TrimSpace(it.ID) != "" && m[strings.ToLower(it.Hash)] == "" {
			m[strings.ToLower(it.Hash)] = it.ID
		}
	}
	for _, it := range items {
		switch it.Status {
		case "magnet_conversion", "waiting_files_selection", "queued", "downloading", "compressing", "uploading":
			if hash := strings.ToLower(it.Hash); strings.TrimSpace(it.ID) != "" && m[hash] == "" {
				m[hash] = it.ID
			}
		}
	}
	return m
}

// rdListOf indexes rows: the row to use for each hash, the one to use
// next, and the hash of every other row by id (failed rows and further
// copies), which says a torrent is still listed.
func rdListOf(items []rdListItem) rdList {
	l := rdList{byHash: rdIndex(items), downloaded: map[string]bool{}}
	var rest []rdListItem
	for _, it := range items {
		if it.Status == "downloaded" && strings.TrimSpace(it.ID) != "" {
			l.downloaded[it.ID] = true
		}
		if it.ID != l.byHash[strings.ToLower(it.Hash)] {
			rest = append(rest, it)
		}
	}
	l.second = rdIndex(rest)
	for _, it := range rest {
		if hash := strings.ToLower(it.Hash); strings.TrimSpace(it.ID) != "" && it.ID != l.second[hash] {
			if l.rest == nil {
				l.rest = map[string]string{}
			}
			l.rest[it.ID] = hash
		}
	}
	return l
}

var errRDAddBlockedRecorded = fmt.Errorf("real-debrid: recorded add decline: %w", ErrBlockedHash)

var errRDAddUnconfirmed = fmt.Errorf("real-debrid: torrent add could not be confirmed: %w", core.ErrSourceUnavailable)
var errRDAddPaused = fmt.Errorf("real-debrid: adds may be temporarily paused for this account: %w", ErrTransient)

// reconcileAdd bypasses the list snapshot and considers pending torrents as
// well as downloaded ones; both can be the result of a committed POST. A
// later pass (since set, the time the add was left unconfirmed) also looks
// in a whole list read after since when the account holds more than the
// recent page; a whole list that cannot be read is an error.
func (p *realDebrid) reconcileAdd(ctx context.Context, hash string, since time.Time) (string, error) {
	var items []rdListItem
	var reply apiReply
	if err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents", query: url.Values{"limit": {"100"}}, reply: &reply}, &items); err != nil {
		return "", err
	}
	if p.listHasCredentialEcho(items) {
		return "", errProviderCredentialEcho
	}
	id := ""
	for _, it := range items {
		if strings.TrimSpace(it.ID) != "" && strings.EqualFold(it.Hash, hash) {
			id = it.ID
			break
		}
	}
	if id == "" && !since.IsZero() && rdMore(items, reply) && fullListRead(ctx, lane.SiteRDFindSince) {
		var err error
		if id, err = p.list.findSince(ctx, p.opts.Now, hash, since, p.loadAll); err != nil {
			return "", err
		}
	}
	if providerCredentialEcho(p.key, id) {
		return "", errProviderCredentialEcho
	}
	if id == "" {
		return "", errRDAddUnconfirmed
	}
	p.pace.mu.Lock()
	p.pace.api.ListHits++
	p.pace.mu.Unlock()
	p.pace.writeAnswer(ctx, answerKey{hash: hash}, learnedAnswer{verdict: answerPending, torrentID: id}, p.opts.Now())
	return id, nil
}

func rdFiles(info *rdInfo) []File {
	out := make([]File, 0, len(info.Files))
	for _, f := range info.Files {
		out = append(out, File{ID: strconv.Itoa(f.ID), Path: f.Path, Size: f.Bytes, selected: f.Selected == 1})
	}
	return out
}

// rdMediaClass returns the pack media class of p ("video", "audio", "book",
// or "comic"), or "" for sidecars, artwork, metadata, and generic archives.
func rdMediaClass(p string) string {
	if isVideo(p) {
		return "video"
	}
	switch fam := nzb.FileFamily(p); fam {
	case "audio", "book", "comic":
		return fam
	default:
		return ""
	}
}

// rdSelection lists the files to select: the chosen one and every other
// sibling file of the same media class in the torrent. Real-Debrid serves a
// torrent instantly only for a file set it already holds, and Torrentio, DMM
// and other debrid apps select every file of a pack, so a cached season pack
// (#262), album, ebook pack, or comic pack is held as the whole pack and
// asking for one file of it starts a new download.
func rdSelection(files []File, chosen File) string {
	ids := []string{chosen.ID}
	class := rdMediaClass(chosen.Path)
	if class == "" {
		return chosen.ID
	}
	for _, f := range files {
		if f.ID == chosen.ID || f.Size <= 0 {
			continue
		}
		if class == "video" {
			if isVideo(f.Path) && !isExtra(f.Path) {
				ids = append(ids, f.ID)
			}
		} else if rdMediaClass(f.Path) == class {
			ids = append(ids, f.ID)
		}
	}
	return strings.Join(ids, ",")
}

// linkFor maps a selected file to its hoster link: links[] holds one entry
// per selected file, in file order.
func rdLinkFor(info *rdInfo, fileID string) string {
	i := 0
	for _, f := range info.Files {
		if f.Selected != 1 {
			continue
		}
		if strconv.Itoa(f.ID) == fileID {
			if i < len(info.Links) {
				return info.Links[i]
			}
			return ""
		}
		i++
	}
	return ""
}

// rdUnconfirmedAnswer names why an add's id came from the account list.
func rdUnconfirmedAnswer(err error) string {
	switch {
	case err == nil:
		return "no id"
	case errors.Is(err, errDuplicateTorrent):
		return "duplicate"
	}
	return "transport"
}

func (p *realDebrid) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	req.provider = p
	ctx = context.WithValue(ctx, providerResponseCredentialKey{}, p.key)
	return p.pace.acquireRemembered(ctx, req, p.opts.Now, p.acquire)
}

func (p *realDebrid) acquire(ctx context.Context, req AcquireRequest) (_ *Acquired, err error) {
	ctx = withTrackerRedaction(ctx, req.Magnet)
	if req.Private && !req.privateChecked {
		var perr error
		req, perr = prepareAcquire(ctx, p, req, false)
		if perr != nil {
			return nil, perr
		}
	}
	id, added := req.TorrentID, false
	key := answerKey{hash: req.InfoHash}
	if id == "" {
		now := p.opts.Now()
		if previous := p.pace.answer(ctx, key, now); previous.needsReconciliation() {
			p.pace.noteRemembered()
			if previous.verdict == answerReconcileWait {
				retryAfter := previous.retryAfter
				if retryAfter == 0 { // entries written before retry time was stored separately
					retryAfter = previous.expires.Add(-answerHoldTTL + listTTL).Unix()
				}
				if now.Unix() < retryAfter {
					return nil, errRDAddUnconfirmed
				}
			}
			previous.verdict = answerReconcileWait
			previous.retryAfter = now.Add(listTTL).Unix()
			p.pace.writeAnswer(ctx, key, previous, now)
			id, err = p.reconcileAdd(ctx, req.InfoHash, previous.expires.Add(-answerHoldTTL))
			if err != nil {
				return nil, err
			}
		} else if req.skipAdd {
			return nil, errAddNameSkipped
		} else {
			var out struct {
				ID string `json:"id"`
			}
			add := apiRequest{method: http.MethodPost, path: "/torrents/addMagnet", form: url.Values{"magnet": {req.Magnet}}}
			if len(req.torrentData) > 0 {
				add = apiRequest{method: http.MethodPut, path: "/torrents/addTorrent", body: bytes.NewReader(req.torrentData), ctype: "application/x-bittorrent"}
			}
			add.hash = req.InfoHash
			att := req.claims.begin()
			err := p.do(att.bind(ctx), add, &out)
			switch {
			case err == nil && providerCredentialEcho(p.key, out.ID):
				// The add may have committed but its receipt names no safe
				// item. Keep only the reconciliation marker.
				att.ack(claimAnswer{})
				at := p.opts.Now()
				p.pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerReconcile}, at)
				return nil, errProviderCredentialEcho
			case err == nil && out.ID != "":
				id, added = out.ID, true
				// A Real-Debrid add answered 201 made a new item: the id is
				// this add's own. Another success status proves nothing.
				ans := claimAnswer{itemID: id, itemKind: itemTorrent, origin: originCreated, proof: proofStrong}
				if status := att.answerStatus(); status != http.StatusCreated {
					ans.origin, ans.proof = originUnknown, proofNone
					ans.evidence = map[string]string{"status": strconv.Itoa(status)}
				}
				att.ack(ans)
			case err == nil, errors.Is(err, ErrTransport), errors.Is(err, errDuplicateTorrent):
				answer := rdUnconfirmedAnswer(err)
				unconfirmedAt := p.opts.Now()
				unconfirmed := learnedAnswer{verdict: answerReconcile, expires: unconfirmedAt.Add(answerHoldTTL)}
				p.pace.writeAnswer(ctx, key, unconfirmed, unconfirmedAt)
				if ctx.Err() != nil {
					return nil, errRDAddUnconfirmed
				}
				id, err = p.reconcileAdd(ctx, req.InfoHash, time.Time{})
				if err != nil {
					retry := p.opts.Now()
					unconfirmed.verdict = answerReconcileWait
					unconfirmed.retryAfter = retry.Add(listTTL).Unix()
					p.pace.writeAnswer(ctx, key, unconfirmed, retry)
					return nil, err
				}
				if id != "" {
					att.ack(claimAnswer{itemID: id, itemKind: itemTorrent, origin: originReconciled, proof: proofWeak,
						evidence: map[string]string{"answer": answer}})
				}
			default:
				keepAddRejected(ctx, err)
				att.fail(err)
				return nil, err
			}
		}
	}
	if providerCredentialEcho(p.key, id) {
		return nil, errProviderCredentialEcho
	}
	defer func() {
		if err == nil {
			p.list.remember(req.InfoHash, id)
		}
	}()
	removed := false
	cleanup := func(reason claimReason) bool {
		removed = req.cleanupAdded(ctx, reason, added, id, p.Remove)
		return removed
	}
	ready := false
	defer func() {
		if added && !ready && acquireCancelled(ctx, err) {
			err = req.finishCancelledTrial(ctx, err, id, true, cleanup)
			return
		}
		if err != nil && added && !removed && pendingTorrent(err) == "" && !errors.Is(err, ErrBlockedHash) {
			p.pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerPending, torrentID: id}, p.opts.Now())
		}
	}()
	info, err := p.info(ctx, id)
	for polls := 0; err == nil && info.Status == "magnet_conversion" && polls < p.opts.ReadyPolls*2; polls++ {
		if err = sleep(ctx, p.opts.PollInterval); err == nil {
			info, err = p.info(ctx, id)
		}
	}
	if err != nil {
		if added && !errors.Is(err, context.Canceled) && !acquireCancelled(ctx, err) {
			cleanup(reasonFailedTrial)
		}
		return nil, err
	}
	if info.Hash != "" && req.InfoHash != "" && !strings.EqualFold(info.Hash, req.InfoHash) {
		return nil, fmt.Errorf("%w: %w", errRDHashChanged, ErrGone)
	}
	if req.Private && !core.HasTorrentTrackers(req.Magnet) && info.Status != "downloaded" {
		return nil, core.ErrPrivateUncached
	}
	var chosen File
	switch info.Status {
	case "waiting_files_selection":
		if chosen, err = req.Choose(rdFiles(info)); err != nil {
			if !acquireCancelled(ctx, err) {
				cleanup(reasonFailedTrial)
			}
			return nil, err
		}
		selection := rdSelection(rdFiles(info), chosen)
		selectFiles := func(ids string) error {
			return p.do(ctx, apiRequest{method: http.MethodPost, path: "/torrents/selectFiles/" + url.PathEscape(id), form: url.Values{"files": {ids}}}, nil)
		}
		err = selectFiles(selection)
		if errors.Is(err, ErrBlockedFile) && selection != chosen.ID {
			// A denied pack selection cannot identify which sibling was
			// denied. Try only the requested file on the same account item.
			err = selectFiles(chosen.ID)
		}
		if err != nil {
			if !errors.Is(err, ErrBlockedFile) && !acquireCancelled(ctx, err) {
				cleanup(reasonFailedTrial)
			}
			return nil, err
		}
		for polls := 0; polls < p.opts.ReadyPolls; polls++ {
			if info, err = p.info(ctx, id); err != nil {
				if !acquireCancelled(ctx, err) {
					cleanup(reasonFailedTrial)
				}
				return nil, err
			}
			if info.Status != "magnet_conversion" && info.Status != "waiting_files_selection" && info.Status != "queued" {
				break
			}
			if err = sleep(ctx, p.opts.PollInterval); err != nil {
				return nil, err
			}
		}
	}
	switch info.Status {
	case "downloaded":
		ready = true
	case "magnet_error", "error", "virus", "dead":
		logProviderResponse(ctx, p.key, http.StatusOK, info.Status, "torrent ended in "+info.Status)
		cleanup(reasonFailedTrial)
		return nil, fmt.Errorf("real-debrid: torrent %s: %w", info.Status, core.ErrNotCached)
	default: // queued, downloading, compressing, uploading: not cached
		err := fmt.Errorf("real-debrid: torrent is %s: %w", info.Status, core.ErrNotCached)
		if req.CachedOnly && cleanup(reasonUncachedTrial) {
			return nil, err
		}
		return nil, pending(id, err)
	}
	if info.Hash != "" && req.InfoHash != "" && !strings.EqualFold(info.Hash, req.InfoHash) {
		return nil, fmt.Errorf("%w after selection: %w", errRDHashChanged, ErrGone)
	}
	files := rdFiles(info)
	selectedCount := 0
	for _, f := range files {
		if f.selected {
			selectedCount++
		}
	}
	if selectedCount == 0 || selectedCount != len(info.Links) {
		if !added {
			p.pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerPending, torrentID: id}, p.opts.Now())
		}
		return nil, fmt.Errorf("real-debrid: invalid selected-file links: %w", ErrTransport)
	}
	current := answerFiles(files)
	if len(req.rememberedFiles) != 0 && !slices.Equal(req.rememberedFiles, current) {
		p.pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerCached, torrentID: id, files: current}, p.opts.Now())
	}
	if chosen.ID == "" {
		if chosen, err = req.Choose(files); err != nil {
			return nil, err
		}
	}
	if req.selectedFiles != nil {
		req.selectedFiles(files)
	}
	// Check the file identity again after selection. A changed ID or size
	// must never send a link belonging to a different file.
	if !slices.ContainsFunc(files, func(f File) bool {
		return f.selected && f.ID == chosen.ID && f.Path == chosen.Path && f.Size == chosen.Size
	}) {
		return nil, errSelectionMismatch
	}
	chosen.Link = rdLinkFor(info, chosen.ID)
	if chosen.Link == "" {
		return nil, fmt.Errorf("real-debrid: missing selected-file link: %w", ErrTransport)
	}
	return &Acquired{TorrentID: id, File: chosen, Added: added}, nil
}

func (p *realDebrid) Link(ctx context.Context, h Handle) (DirectLink, error) {
	return p.pace.linkRemembered(ctx, h, p.opts.Now, p.link)
}

func (p *realDebrid) link(ctx context.Context, h Handle) (DirectLink, error) {
	link := h.Link
	if link == "" {
		if h.TorrentID == "" {
			return DirectLink{}, ErrGone
		}
		info, err := p.info(ctx, h.TorrentID)
		if err != nil {
			return DirectLink{}, err
		}
		if info.Status != "downloaded" {
			return DirectLink{}, fmt.Errorf("real-debrid: torrent is %s: %w", info.Status, ErrGone)
		}
		if link = rdLinkFor(info, h.FileID); link == "" {
			return DirectLink{}, ErrGone
		}
	}
	var out struct {
		Download string `json:"download"`
		Filesize int64  `json:"filesize"`
	}
	if err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/unrestrict/link", form: url.Values{"link": {link}}}, &out); err != nil {
		return DirectLink{}, err
	}
	if out.Download == "" {
		return DirectLink{}, fmt.Errorf("real-debrid: unrestrict returned no link: %w", ErrGone)
	}
	return DirectLink{URL: out.Download, Size: out.Filesize, Expires: p.opts.Now().Add(realDebridLinkTTL)}, nil
}

func (p *realDebrid) Remove(ctx context.Context, torrentID string) error {
	if torrentID == "" {
		return nil
	}
	var reply apiReply
	err := p.do(ctx, apiRequest{method: http.MethodDelete, path: "/torrents/delete/" + url.PathEscape(torrentID), reply: &reply}, nil)
	if err == nil && reply.status != http.StatusNoContent {
		return fmt.Errorf("real-debrid: removal not confirmed (HTTP %d): %w", reply.status, ErrTransport)
	}
	if err == nil || errors.Is(err, ErrGone) {
		p.list.forget(torrentID)
	}
	return err
}

func (p *realDebrid) Account(ctx context.Context) (Account, error) {
	if !core.KeepWork(ctx) {
		ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeTest)
	}
	var out struct {
		Username   string `json:"username"`
		Type       string `json:"type"`
		Expiration string `json:"expiration"`
	}
	if err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/user"}, &out); err != nil {
		return Account{}, err
	}
	a := Account{User: out.Username, Premium: out.Type == "premium"}
	a.Expires, _ = time.Parse(time.RFC3339, out.Expiration)
	return a, nil
}
