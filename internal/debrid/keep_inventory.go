package debrid

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// KeepInventory is positive evidence only. Even an incomplete list can
// supply a match. An error prevents treating a miss as permission to add.
type KeepInventory struct {
	// Refresh repeats just this listing on the original provider entry.
	Refresh                 func(context.Context) KeepInventory
	Kind                    string
	ProviderID, Fingerprint string
	// CredentialFP is the account's credential fingerprint, as a Keep
	// add's receipt names it (not Keep's user fingerprint).
	CredentialFP string
	Items        map[string][]KeepItem
	Err          error
	Current      func() bool
	Files        func(context.Context, string, string) ([]KeepFile, error)
}

type KeepItem struct {
	ID      string
	Pending bool
}

// KeepFile deliberately omits provider links and transient file IDs.
type KeepFile struct {
	Path     string
	Size     int64
	Selected bool
}

// KeepInventories takes one snapshot per configured account with a library
// listing: the matcher's view of ObserveKeepAccounts. Match hashes before
// requesting details. Hot reload replaces an entry on identity edits.
func (s *Service) KeepInventories(ctx context.Context) []KeepInventory {
	var out []KeepInventory
	for _, o := range s.ObserveKeepAccounts(ctx, nil) {
		// Only adapters with a library listing can prove account holdings.
		if o.Coverage == CoverageUnsupported {
			continue
		}
		out = append(out, o.inventory())
	}
	return out
}

type keepCloudRow struct{ RequestID, Status, OriginalLink string }

// A detail read must still be held by the same rule as the listing.
// Only known activity can keep a match pending.
func classifyKeepRow(row any) ObservedState {
	switch r := row.(type) {
	case rdListItem:
		switch r.Status {
		case "downloaded":
			return ObservedFinished
		case "waiting_files_selection":
			return ObservedAwaitSelection
		case "magnet_conversion", "queued", "downloading", "compressing", "uploading":
			return ObservedTransfer
		case "error", "magnet_error", "virus", "dead":
			return ObservedFailed
		}
	case adListed:
		if r.StatusCode == nil || *r.StatusCode < 0 {
			return ObservedUnknown
		}
		if *r.StatusCode == adStatusReady {
			return ObservedFinished
		}
		if *r.StatusCode < adStatusReady {
			return ObservedTransfer
		}
		// 5-15 are AllDebrid's documented errors; a later code is Unknown.
		if *r.StatusCode <= adStatusLastError {
			return ObservedFailed
		}
	case tbTorrent:
		return keepTorBoxState(r)
	case tbQueued:
		return ObservedTransfer
	case keepDLRow:
		return keepDLState(r.SrvMaint, r.Status, r.DownloadPercent)
	case keepCloudRow:
		switch strings.ToLower(r.Status) {
		case "downloaded":
			return ObservedFinished
		case "created", "queued", "downloading":
			return ObservedTransfer
		case "error", "failed", "canceled", "cancelled", "stalled": // no end is documented for a stall
			return ObservedFailed
		}
	case torrinJob:
		if r.ready() {
			return ObservedFinished
		}
		switch r.Status {
		case "pending", "queued", "downloading", "processing", "publishing":
			return ObservedTransfer
		case "failed", "evicted":
			return ObservedFailed
		}
	}
	return ObservedUnknown
}

type keepRowKey struct {
	kind ItemKind
	id   string
}

// list reads p's library into o.Rows (rules on Observation and below).
func (o *Observation) list(ctx context.Context, p Provider) error {
	err := o.walk(ctx, p)
	o.Rows = slices.DeleteFunc(o.Rows, func(r ObservedItem) bool { return r.Kind == 0 })
	return err
}

func (o *Observation) walk(ctx context.Context, p Provider) error {
	seen := map[keepRowKey]int{} // index+1 in o.Rows
	var partial error
	_, isOffcloud := p.(*offcloud)
	add := func(kind ItemKind, hash, id string, state ObservedState) {
		if len(hash) == 64 {
			if _, err := hex.DecodeString(hash); err == nil {
				return
			}
		}
		limit := 256
		if kind == ObservedQueue {
			limit -= len(keepQueuedPrefix)
		}
		hash = strings.ToLower(hash)
		key := keepRowKey{kind, id}
		if !reInfoHash.MatchString(hash) || id == "" || !keepAddressable(p, id) || len(id) > limit {
			partial = ErrListIncomplete
			return
		}
		usableState := func(s ObservedState) bool { return s != ObservedFailed && s != ObservedUnknown }
		i := seen[key]
		if i == 0 && len(seen) >= rdListMaxRows {
			// The row bound counts distinct ids: an id already read never
			// meets it.
			partial = ErrListIncomplete
			return
		}
		if i > 0 {
			// An id seen twice leaves the reading incomplete. A failed or
			// unknown row never took an id from the matcher before, so a
			// usable row after one replaces it, in its own place.
			partial = ErrListIncomplete
			prev := &o.Rows[i-1]
			if prev.Kind == 0 {
				return // this id already named conflicting hashes
			}
			if (kind == ObservedQueue || isOffcloud) && prev.Hash != hash {
				prev.Kind = 0
				return
			}
			if usableState(prev.State) || !usableState(state) {
				return
			}
			prev.Kind = 0 // dropped by list
		}
		o.Rows = append(o.Rows, ObservedItem{kind, id, hash, state})
		seen[key] = len(o.Rows)
	}
	get := apiRequest{method: http.MethodGet}
	switch p := p.(type) {
	case *realDebrid:
		rows, _, err := p.listPages(ctx, true)
		for _, r := range rows {
			add(ObservedTorrent, r.Hash, r.ID, classifyKeepRow(r))
		}
		if IsListBudgetStop(err) && (partial != nil || len(rows) == 0) {
			// A skipped row, or no validated page: not a clean newest-first prefix.
			return ErrListIncomplete
		}
		if err != nil {
			return err
		}
	case *allDebrid:
		get.path = "/v4.1/magnet/status"
		var reply apiReply
		get.reply = &reply
		raw, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		rows, err := keepADMagnets(raw)
		if err != nil {
			return err
		}
		for _, r := range rows {
			id := r.ID.String()
			if !reKeepNumericID.MatchString(id) {
				id = "" // not an exact id: the row cannot be identified
			}
			add(ObservedTorrent, r.Hash, id, classifyKeepRow(r))
		}
		if reply.status == http.StatusPartialContent {
			return ErrListIncomplete
		}
	case *torBox:
		// The queue is read before the list, so an item promoted from one to
		// the other between the reads is in at least one. Its rows are
		// admitted after the list's, so the order and the row bound are the
		// list's first. A queued transfer exists only in getqueued; its id
		// is a namespace of its own. A real error on either read ends the
		// listing so its retry time survives. A full queue page keeps its
		// rows but is not the whole queue: QueueRead stays false.
		queued, queueErr := p.keepQueue(ctx, get)
		if queueErr != nil && !errors.Is(queueErr, ErrListIncomplete) {
			return queueErr
		}
		rows, err := p.keepTorrents(ctx)
		for _, r := range rows {
			add(ObservedTorrent, r.Hash, keepTBID(r.ID), classifyKeepRow(r))
		}
		listed := partial
		partial = queueErr
		for _, q := range queued {
			if q.Type != "" && q.Type != "torrent" {
				continue
			}
			add(ObservedQueue, q.Hash, keepTBID(q.ID), classifyKeepRow(q))
		}
		o.QueueRead = partial == nil
		if partial == nil {
			partial = listed
		}
		if err != nil {
			if !errors.Is(err, ErrListIncomplete) {
				return err
			}
			partial = err
		}
	case *debridLink:
		get.path = "/seedbox/list"
		get.query = url.Values{"perPage": {"100"}}
		data, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		rows, ok := keepDLRows(data)
		if !ok {
			return ErrListIncomplete
		}
		for _, r := range rows {
			add(ObservedTorrent, r.HashString, r.ID, classifyKeepRow(r))
		}
		if len(rows) >= 100 {
			return ErrListIncomplete
		}
	case *offcloud:
		get.path = "/cloud/history"
		data, err := p.do(ctx, get, nil)
		if err != nil {
			return err
		}
		var rows []keepCloudRow
		if json.Unmarshal(data, &rows) != nil || rows == nil {
			return ErrListIncomplete
		}
		for _, r := range rows {
			hash, skip := keepCloudHash(r.OriginalLink)
			if skip {
				continue
			}
			add(ObservedTorrent, hash, r.RequestID, classifyKeepRow(r))
		}
	case *torrin:
		get.path = torrinJobsPath
		get.query = url.Values{"limit": {"50"}}
		// Newest first, keyset by (created_at, id). The walk ends only on a
		// short page that kept to the cursor: after the first page every row,
		// read or skipped, must have a time not after the cursor's and must
		// not be the cursor's own row (equal times move on by id). A null
		// page, a page that breaks this and the page budget leave the
		// reading incomplete: never the list's end.
		var before time.Time
		for page := 0; page < 16; page++ {
			var rows []torrinJob
			status, err := p.do(ctx, get, &rows)
			if err != nil {
				return err
			}
			if rows == nil {
				return ErrListIncomplete
			}
			kept := true
			for _, r := range rows {
				add(ObservedTorrent, r.InfoHash, r.ID, classifyKeepRow(r))
				if page > 0 && (r.CreatedAt.IsZero() || r.CreatedAt.After(before) || r.ID == get.query.Get("before_id")) {
					kept = false
				}
			}
			if !kept || status == http.StatusPartialContent {
				return ErrListIncomplete
			}
			if len(rows) < 50 {
				return partial
			}
			last := rows[len(rows)-1]
			if last.CreatedAt.IsZero() || last.ID == "" {
				return ErrListIncomplete
			}
			before = last.CreatedAt
			get.query.Set("before", last.CreatedAt.Format(time.RFC3339Nano))
			get.query.Set("before_id", last.ID)
		}
		return ErrListIncomplete
	default:
		return ErrUnsupported
	}
	return partial
}

// keepAddressable reports an id the provider's own detail read can
// address: never blank; not "." or ".." where it is a path segment
// (Real-Debrid, Offcloud, Torrin); no comma in Debrid-Link's ids= list,
// where an id it does not know returns the whole account. AllDebrid and
// TorBox ids are checked as exact integers before they get here.
func keepAddressable(p Provider, id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	switch p.(type) {
	case *torrin:
		return torrinJobPath(id) != ""
	case *realDebrid, *offcloud:
		return strings.TrimSpace(id) != "." && strings.TrimSpace(id) != ".."
	case *debridLink:
		return !strings.Contains(id, ",")
	}
	return true
}

func keepFiles(ctx context.Context, p Provider, hash, id string) ([]KeepFile, error) {
	var files []File
	var err error
	selected := false
	switch p := p.(type) {
	case *realDebrid:
		r, err := p.readInfo(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		// Play's own rule for a usable detail: some files selected, one
		// link per selected file.
		chosen := 0
		for _, f := range r.Files {
			if f.Selected == 1 {
				chosen++
			}
		}
		if r.ID != id || !strings.EqualFold(r.Hash, hash) || classifyKeepRow(rdListItem{Status: r.Status}) != ObservedFinished ||
			chosen == 0 || chosen != len(r.Links) {
			return nil, ErrListIncomplete
		}
		files, selected = rdFiles(r), true
	case *allDebrid:
		r, statusErr := p.status(ctx, id)
		if statusErr != nil {
			return nil, statusErr
		}
		if r.ID.String() != id || !strings.EqualFold(r.Hash, hash) || classifyKeepRow(adListed{StatusCode: &r.StatusCode}) != ObservedFinished {
			return nil, ErrListIncomplete
		}
		files, err = p.magnetFiles(ctx, id, hash)
	case *offcloud:
		status, statusErr := p.keepStatus(ctx, id)
		if statusErr != nil {
			return nil, statusErr
		}
		if classifyKeepRow(keepCloudRow{Status: status}) != ObservedFinished {
			return nil, ErrListIncomplete
		}
		files, err = p.files(ctx, id)
	case *torBox:
		r, err := p.torrent(ctx, id)
		if err != nil {
			return nil, err
		}
		if got := keepTBID(r.ID); got == "" || got != id || !strings.EqualFold(r.Hash, hash) || classifyKeepRow(*r) != ObservedFinished {
			return nil, ErrListIncomplete
		}
		for _, f := range r.Files {
			if f.Zipped {
				return nil, ErrListIncomplete
			}
			files = append(files, File{Path: f.Name, Size: f.Size})
		}
	case *debridLink:
		r, err := p.keepTorrent(ctx, id)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(r.HashString, hash) || r.IsZip || classifyKeepRow(*r) != ObservedFinished {
			return nil, ErrListIncomplete
		}
		for _, f := range r.Files {
			files = append(files, File{ID: f.ID, Path: f.Name, Size: f.Size, Link: f.DownloadURL})
		}
	case *torrin:
		r, err := p.readJob(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		if r.ID != id || !strings.EqualFold(r.InfoHash, hash) || classifyKeepRow(r) != ObservedFinished {
			return nil, ErrListIncomplete
		}
		for _, f := range r.Streams {
			files = append(files, File{Path: f.Name, Size: f.Size})
		}
	default:
		return nil, ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	if len(files) == 0 || len(files) > 4096 {
		return nil, ErrListIncomplete
	}
	out := make([]KeepFile, 0, len(files))
	for _, f := range files {
		path := keepPath(f.Path)
		if path == "" || len(path) > 1024 || strings.Contains(path, "://") {
			return nil, ErrListIncomplete
		}
		out = append(out, KeepFile{path, f.Size, !selected || f.selected})
	}
	return out, nil
}

// keepPath is a file path as Keep's inventory normalizes it.
func keepPath(p string) string {
	return strings.TrimLeft(strings.ReplaceAll(p, "\\", "/"), "/")
}

// ChooseKeepFile follows ChooseFile's numbering rules. Without a playback
// check Keep cannot take the final unnumbered single-video fallback.
func ChooseKeepFile(files []File, target *core.ReleaseTarget) (File, error) {
	return chooseFile(files, target, false)
}
