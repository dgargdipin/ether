package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Overlap consecutive pages so a moving list cannot silently skip a
// torrent. Start over when the overlap does not confirm; after three tries
// the rows the last try confirmed are kept and the listing is incomplete.
// The pages stop where the earlier cut of the rows at the bound stopped them
// (17 pages, 16,200 rows), so no account costs more list requests than it
// did; the caller applies the bound to distinct ids after resolving repeats.
func (p *torBox) keepTorrents(ctx context.Context) ([]tbTorrent, error) {
	const size, overlap = 1000, 50
	const pages = rdListMaxRows/(size-overlap) + 1
	q := url.Values{"bypass_cache": {"true"}, "files": {"false"}, "limit": {strconv.Itoa(size)}}
	var rows []tbTorrent
	for range 3 {
		rows = nil
		for offset, page := 0, 0; ; offset, page = offset+size-overlap, page+1 {
			if page == pages {
				return rows, ErrListIncomplete
			}
			q.Set("offset", strconv.Itoa(offset))
			data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/mylist", query: q})
			if err != nil {
				return rows, err
			}
			read, err := decodeTorBoxTorrents(data)
			if err != nil {
				return rows, err
			}
			if read == nil || len(read) > size {
				return rows, ErrListIncomplete
			}
			if offset != 0 {
				if len(read) < overlap || !sameKeepPage(rows[offset:], read[:overlap]) {
					break
				}
				read = read[overlap:]
			}
			rows = append(rows, read...)
			if len(rows) < offset+size {
				return rows, nil
			}
		}
	}
	return rows, ErrListIncomplete
}

func sameKeepPage(a, b []tbTorrent) bool {
	for i, r := range a {
		if r.ID == "" || r.ID != b[i].ID || !strings.EqualFold(r.Hash, b[i].Hash) {
			return false
		}
	}
	return true
}

func keepTorBoxState(r tbTorrent) ObservedState {
	state := strings.ToLower(strings.TrimSpace(r.DownloadState))
	// The state string decides: an expired row also reads finished and not
	// present, as a healthy download does for a moment at its end.
	switch state {
	case "error", "failed", "missingfiles", "expired", "reported missing", "cancelled", "canceled":
		return ObservedFailed
	}
	// A stall can recover: it is moving, unless both flags say the files
	// are there (Play reads such a row as ready).
	if strings.HasPrefix(state, "stalled") {
		if r.DownloadPresent && r.DownloadFinished {
			return ObservedFinished
		}
		return ObservedTransfer
	}
	done := state == "completed" || state == "cached" || state == "seeding" || state == "downloaded"
	if r.DownloadPresent && (r.DownloadFinished || strings.HasSuffix(state, "up") || done) {
		return ObservedFinished
	}
	// Finished but not (yet) present is still moving.
	if r.DownloadFinished && done {
		return ObservedTransfer
	}
	if strings.HasPrefix(state, "queued") || strings.HasPrefix(state, "checking") || strings.HasPrefix(state, "paused") {
		return ObservedTransfer
	}
	switch state {
	case "allocating", "metadl", "downloading", "processing", "forceddl", "moving", "incomplete", "uploading":
		return ObservedTransfer
	}
	return ObservedUnknown
}

// keepQueueLimit is the explicit size of Keep's queue read, the page size
// of its list read. Whether getqueued honours a limit is not measured, so an
// answer of that many rows or more is never taken as the whole queue.
const keepQueueLimit = 1000

// keepQueue is Keep's one read of the TorBox queue: get (its method and
// reply) with the queue's path and query, decoded by keepTorBoxQueue.
func (p *torBox) keepQueue(ctx context.Context, get apiRequest) ([]tbQueued, error) {
	get.path = "/queued/getqueued"
	get.query = url.Values{"type": {"torrent"}, "bypass_cache": {"true"}, "limit": {strconv.Itoa(keepQueueLimit)}}
	data, err := p.do(ctx, get)
	if err != nil {
		return nil, err
	}
	return keepTorBoxQueue(data)
}

// keepTorBoxQueue decodes a queue answer. A full page (the limit or more)
// keeps its rows and is incomplete.
func keepTorBoxQueue(data []byte) ([]tbQueued, error) {
	if data == nil {
		return nil, ErrListIncomplete // an answer without its data field
	}
	rows, err := decodeTorBoxQueued(data)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 && bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return nil, ErrListIncomplete
	}
	if len(rows) >= keepQueueLimit {
		return rows, ErrListIncomplete
	}
	return rows, nil
}

// keepTBID is Keep's exact TorBox id: the AllDebrid rule, as text. Play's
// tbID (which rounds and truncates) is not used here.
func keepTBID(n json.Number) string {
	if s := n.String(); reKeepNumericID.MatchString(s) {
		return s
	}
	return ""
}
