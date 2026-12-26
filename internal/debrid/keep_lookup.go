package debrid

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// KeepAnswer is what a by-id lookup learned about one item. The zero value
// is Unknown.
type KeepAnswer uint8

const (
	// KeepUnknown: no answer (a refusal, a failure, a throttle, or an
	// answer that does not name exactly the item asked for).
	KeepUnknown KeepAnswer = iota
	// KeepPresent: the provider named the item, with its hash and state.
	KeepPresent
	// KeepGone: the provider's own answer that it holds no such item.
	KeepGone
	// KeepUnsupported: the kind, or the namespace asked, has no lookup.
	KeepUnsupported
)

// KeepLookup is one by-id lookup's result.
type KeepLookup struct {
	Answer KeepAnswer
	Hash   string        // KeepPresent: the lowercase v1 info hash
	State  ObservedState // KeepPresent
	Err    error         // KeepUnknown, KeepUnsupported: why (a retry time intact)
}

var (
	errKeepLookupAccount = errors.New("debrid: the account is not configured with these credentials")
	errKeepLookupID      = errors.New("debrid: the provider cannot address this id")
	errKeepLookupAnswer  = errors.New("debrid: the answer does not name the item")
	// errKeepNotQueued: the queue was read whole and does not hold the entry.
	errKeepNotQueued = fmt.Errorf("debrid: the queue does not hold the entry: %w", errKeepLookupAnswer)
)

// IsKeepNotQueued reports that a queue lookup read the whole queue and the
// entry was not in it (it may have become a torrent), as opposed to a
// lookup that failed.
func IsKeepNotQueued(err error) bool {
	return errors.Is(err, errKeepNotQueued)
}

// KeepAccountConfigured checks the dispatch against configuration alone.
// Unlike entryByID it includes enabled providers that failed to start.
func (s *Service) KeepAccountConfigured(providerID, kind, credentialFP string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.entries {
		cfg := e.config()
		if cfg.ID == providerID && cfg.Enabled && cfg.Kind == kind && e.accountFP() == credentialFP {
			return true
		}
	}
	return false
}

// LookupKeepItem asks providerID, configured with credentialFP, about item
// id in namespace kind (a TorBox queue id only in the queue): one request
// (on Offcloud, whose status names no hash, a status request and then a
// read of the whole cloud history), on the kept background
// lane under a Keep reading's refusals and pacing. It writes nothing Play
// reads. Gone only on the provider's own answer that the item does not
// exist; any other answer that does not name the item is Unknown.
func (s *Service) LookupKeepItem(ctx context.Context, providerID, credentialFP string, kind ItemKind, id string) KeepLookup {
	e := s.entryByID(providerID)
	if e == nil || credentialFP == "" || e.accountFP() != credentialFP {
		return KeepLookup{Err: errKeepLookupAccount}
	}
	_, ad := e.p.(*allDebrid)
	_, tb := e.p.(*torBox)
	// Debrid-Link has no by-id lookup until its answer to an unknown id is
	// measured: its ids= list can answer with the whole account, so an empty
	// answer proves nothing. Its listing and detail reads are unchanged.
	_, dl := e.p.(*debridLink)
	if dl || !keepPolicies[e.config().Kind].lists || !keepLists(e.p) || kind != ObservedTorrent && (kind != ObservedQueue || !tb) {
		return KeepLookup{Answer: KeepUnsupported, Err: ErrUnsupported}
	}
	if !keepAddressable(e.p, id) || len(id) > 256 || (ad || tb) && !reKeepNumericID.MatchString(id) {
		return KeepLookup{Err: errKeepLookupID}
	}
	var out KeepLookup
	current := func() bool { return s.entryByID(providerID) == e }
	if err := s.readForKeep(ctx, e, current, func(ctx context.Context) error {
		out = keepLookup(ctx, e.p, kind, id)
		return out.Err
	}); err != nil {
		return KeepLookup{Err: err}
	}
	return out
}

// keepLookup reads item id once (see LookupKeepItem). Gone is keepGone's
// rule, with each provider's no-such-item answer: Real-Debrid 404
// {"error":"unknown_ressource","error_code":7} and TorBox 404
// ITEM_NOT_FOUND, measured after a delete; as documented and not measured,
// AllDebrid's HTTP 200 MAGNET_INVALID_ID error (it answers errors with
// 200), and Torrin 404 "job not found". Offcloud has no confirmed
// item-specific absence response. A queue entry missing from TorBox's
// queue may have become a torrent: Unknown.
func keepLookup(ctx context.Context, p Provider, kind ItemKind, id string) KeepLookup {
	var reply apiReply
	get := apiRequest{method: http.MethodGet, reply: &reply}
	var hash string
	var state ObservedState
	gone, err := false, errKeepLookupAnswer // until an answer names the item
	switch p := p.(type) {
	case *realDebrid:
		info, rerr := p.readInfo(ctx, id, &reply)
		if rerr != nil {
			gone, err = keepGone(&reply, rerr, http.StatusNotFound, func(b []byte) bool {
				var e rdError
				return json.Unmarshal(b, &e) == nil && e.ErrorCode == 7 && e.Error == "unknown_ressource"
			}), rerr
		} else if info.ID == id {
			hash, state, err = info.Hash, classifyKeepRow(rdListItem{Status: info.Status}), nil
		}
	case *torBox:
		if kind == ObservedQueue {
			// The account reading's queue read; a full page, or a torrent
			// row whose id cannot be read (it may be the entry), stays
			// incomplete without the id, never "not queued".
			rows, qerr := p.keepQueue(ctx, get)
			err = cmp.Or(qerr, errKeepNotQueued) // until a row names it
			for _, q := range rows {
				if q.Type != "" && q.Type != "torrent" {
					continue
				}
				switch keepTBID(q.ID) {
				case id:
					if !reInfoHash.MatchString(strings.ToLower(q.Hash)) || hash != "" && !strings.EqualFold(hash, q.Hash) {
						return KeepLookup{Err: errKeepLookupAnswer}
					}
					hash, state, err = q.Hash, ObservedTransfer, nil
				case "":
					if errors.Is(err, errKeepNotQueued) {
						err = ErrListIncomplete
					}
				}
			}
			break
		}
		get.path, get.query = "/torrents/mylist", url.Values{"id": {id}, "bypass_cache": {"true"}}
		data, derr := p.do(ctx, get)
		var t tbTorrent
		if derr != nil {
			gone, err = keepGone(&reply, derr, http.StatusNotFound, func(b []byte) bool {
				var env tbEnvelope
				return json.Unmarshal(b, &env) == nil && env.Error == "ITEM_NOT_FOUND"
			}), derr
		} else if json.Unmarshal(data, &t) == nil && keepTBID(t.ID) == id {
			hash, state, err = t.Hash, classifyKeepRow(t), nil
		}
	case *allDebrid:
		get.path, get.query = "/v4.1/magnet/status", url.Values{"id": {id}}
		data, derr := p.do(ctx, get)
		if derr != nil {
			gone, err = keepGone(&reply, derr, http.StatusOK, func(b []byte) bool {
				var env adEnvelope
				return json.Unmarshal(b, &env) == nil && env.Status == "error" && env.Error.Code == "MAGNET_INVALID_ID"
			}), derr
		} else if rows, _ := decodeADMagnetList(data, true); len(rows) == 1 && rows[0].ID.String() == id {
			hash, state, err = rows[0].Hash, classifyKeepRow(rows[0]), nil
		}
	case *offcloud:
		status, statusErr := p.keepStatus(ctx, id)
		if statusErr != nil {
			err = statusErr
			break
		}
		// The hash is in the history only.
		history, herr := p.do(ctx, apiRequest{method: http.MethodGet, path: "/cloud/history"}, nil)
		var rows []keepCloudRow
		if herr != nil || json.Unmarshal(history, &rows) != nil {
			err = cmp.Or(herr, errKeepLookupAnswer)
			break
		}
		for _, r := range rows {
			if r.RequestID != id {
				continue
			}
			h, skip := keepCloudHash(r.OriginalLink)
			if skip || !reInfoHash.MatchString(h) || hash != "" && hash != h {
				return KeepLookup{Err: errKeepLookupAnswer}
			}
			hash, state, err = h, classifyKeepRow(keepCloudRow{Status: status}), nil
		}
	case *torrin:
		job, jerr := p.readJob(ctx, id, &reply) // refuses an answer for another id
		if jerr != nil {
			gone, err = keepGone(&reply, jerr, http.StatusNotFound, func(b []byte) bool { return torrinErrorMessage(b) == "job not found" }), jerr
		} else {
			hash, state, err = job.InfoHash, classifyKeepRow(job), nil
		}
	}
	switch hash = strings.ToLower(hash); {
	case gone && err != nil: // and no row named the item
		return KeepLookup{Answer: KeepGone}
	case err == nil && reInfoHash.MatchString(hash):
		return KeepLookup{Answer: KeepPresent, Hash: hash, State: state}
	}
	return KeepLookup{Err: cmp.Or(err, errKeepLookupAnswer)}
}

// keepGone is the one rule for a gone answer, on every provider: the
// answer was read whole (a failed, cut or refused read leaves no body),
// came with status, the status of the provider's no-such-item answer, is
// exactly that answer (match, on the body), and the provider's own
// classifier read it as gone (err) and as nothing else: not auth, plan,
// throttle, transport or blocked.
func keepGone(reply *apiReply, err error, status int, match func([]byte) bool) bool {
	return reply.body != nil && reply.status == status && errors.Is(err, ErrGone) && match(reply.body) &&
		!errors.Is(err, ErrAuth) && !errors.Is(err, ErrRateLimited) && !errors.Is(err, ErrTransport) && !errors.Is(err, ErrBlocked)
}
