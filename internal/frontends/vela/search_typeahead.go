package vela

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	typeAheadTurnTTL  = time.Minute
	typeAheadPollWait = 15 * time.Second
	typeAheadTurnsMax = 128
	typeAheadWorkMax  = 16
	typeAheadSources  = 8
)

type typeAheadClient struct {
	viewer int64
	device string
}

type typeAheadTurn struct {
	client     typeAheadClient
	generation int
	scope      string
	id         string
	expires    time.Time
	ranked     []frontend.RatingKey
	match      string
	exact      bool
	global     bool

	submitted bool
	handle    string
	cancel    context.CancelFunc
	pending   int
	polling   bool
	sources   []object
	batches   []typeAheadBatch
	changed   chan struct{}
}

type typeAheadBatch struct {
	sourceID, state string
	keys            []frontend.RatingKey
}

type typeAheadState struct {
	mu      sync.Mutex
	clients map[typeAheadClient]*typeAheadTurn
	handles map[string]*typeAheadTurn
	workers chan struct{}
}

func (s *typeAheadState) remove(t *typeAheadTurn) {
	if t.cancel != nil {
		t.cancel()
	}
	delete(s.clients, t.client)
	delete(s.handles, t.handle)
	close(t.changed)
}

func (s *typeAheadState) find(client typeAheadClient, generation int, now time.Time) (*typeAheadTurn, bool) {
	for _, t := range s.clients {
		if !now.Before(t.expires) {
			s.remove(t)
		}
	}
	t := s.clients[client]
	if t == nil || t.generation == generation {
		return t, true
	}
	if t.generation > generation {
		return nil, false
	}
	s.remove(t)
	return nil, true
}

func searchTypeAheadMatch(page frontend.TypeAheadPage) string {
	if len(page.Ranked) == 0 {
		return "none"
	}
	if page.Confident || page.Exact {
		return "title"
	}
	return "weak"
}

func (i *instance) typeAheadSearch(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, token string, b searchRequest, iq frontend.ItemQuery, targetView *frontend.View, kindLibrary frontend.LibraryID) {
	source, ok := i.host.Experience.(frontend.TypeAheadSearcher)
	if !ok {
		problem(w, 400, "request", "invalid_search_mode")
		return
	}
	if (b.Intent != "typing" && b.Intent != "submitted") || b.Generation <= 0 || len(b.IdempotencyKey) == 0 || len(b.IdempotencyKey) > 128 || len(b.Query) > 256 || strings.TrimSpace(b.Query) == "" {
		problem(w, 400, "request", "invalid_request")
		return
	}
	if targetView != nil {
		if (kindLibrary != 0 && targetView.LibraryID != kindLibrary) || (len(iq.Types) > 0 && targetView.Type != "" && !containsType(iq.Types, targetView.Type)) {
			send(w, 200, object{"query": b.Query, "generation": b.Generation, "match": "none", "items": []object{}})
			return
		}
		iq.SearchView = targetView.ID
	} else if kindLibrary != 0 {
		iq.SearchView = i.viewForLibrary(r, v, kindLibrary)
		if iq.SearchView == "" {
			problem(w, 400, "request", "invalid_kind")
			return
		}
	}
	iq.Limit = frontend.TypeAheadMaxCards
	if b.Limit > 0 {
		iq.Limit = min(b.Limit, iq.Limit)
	}
	client := typeAheadClient{viewer: v.ID, device: requestDevice(r).ID}
	scope := searchCursorScope(b)
	state := &i.typeAhead
	now := i.serverNow()
	state.mu.Lock()
	turn, current := state.find(client, b.Generation, now)
	if !current || (turn != nil && turn.scope != scope) {
		state.mu.Unlock()
		problem(w, 409, "conflict", "cursor_expired")
		return
	}
	offset := 0
	if b.Cursor != "" {
		id, rawOffset, ok := strings.Cut(b.Cursor, ".")
		offset, _ = strconv.Atoi(rawOffset)
		if !ok || turn == nil || id != turn.id || offset <= 0 || offset >= len(turn.ranked) {
			state.mu.Unlock()
			problem(w, 409, "conflict", "cursor_expired")
			return
		}
	}
	iq.SearchSupplements = b.Intent == "submitted" && offset == 0 && (turn == nil || (!turn.exact && !turn.submitted))
	state.mu.Unlock()

	if r.Header.Get("X-Vela-Diagnostics") == "1" {
		r = r.WithContext(frontend.WithSearchTiming(r.Context()))
	}
	started := time.Now()
	var page frontend.TypeAheadPage
	if turn == nil || iq.SearchSupplements {
		var err error
		page, err = source.SearchTypeAhead(r.Context(), v, requestDevice(r), b.Query, iq)
		if err != nil {
			failForSearch(w, r, err)
			return
		}
	}
	keysAt := func(t *typeAheadTurn) []frontend.RatingKey {
		return t.ranked[offset:min(len(t.ranked), offset+iq.Limit)]
	}
	state.mu.Lock()
	known, current := state.find(client, b.Generation, i.serverNow())
	if !current || (known != nil && known.scope != scope) || (b.Cursor != "" && known != turn) {
		state.mu.Unlock()
		problem(w, 409, "conflict", "cursor_expired")
		return
	}
	useFirstRead := known == nil
	if known == nil {
		if len(state.clients) >= typeAheadTurnsMax {
			state.mu.Unlock()
			problem(w, 429, "conflict", "search_busy")
			return
		}
		if state.clients == nil {
			state.clients = make(map[typeAheadClient]*typeAheadTurn)
			state.handles = make(map[string]*typeAheadTurn)
			state.workers = make(chan struct{}, typeAheadWorkMax)
		}
		known = &typeAheadTurn{
			client: client, generation: b.Generation, scope: scope, id: rand.Text(), expires: now.Add(typeAheadTurnTTL),
			ranked: page.Ranked, match: searchTypeAheadMatch(page), exact: page.Exact, global: iq.SearchView == "", changed: make(chan struct{}),
		}
		state.clients[client] = known
	}
	turn = known
	if iq.SearchSupplements && !turn.exact && !turn.submitted {
		turn.submitted = true
		i.startTypeAheadSources(turn, page.Sources)
	}
	out := object{"query": b.Query, "generation": b.Generation, "match": turn.match}
	if turn.handle != "" && offset == 0 && b.Intent == "submitted" {
		out["updates"] = object{"handle": turn.handle, "sources": turn.sources}
	}
	if next := offset + iq.Limit; next < len(turn.ranked) {
		out["nextCursor"] = turn.id + "." + strconv.Itoa(next)
	}
	state.mu.Unlock()
	localTime := time.Since(started)

	titles := page.Page.Items
	if !useFirstRead {
		var err error
		titles, err = visibleTypeAheadTitles(r.Context(), source, v, keysAt(turn))
		if err != nil {
			failForSearch(w, r, err)
			return
		}
	}
	if turn.global && !useFirstRead {
		titles = i.globalSearchTitles(r.Context(), titles)
	}
	cardsAt := time.Now()
	cards, err := i.typeAheadCards(r, v, token, titles)
	if err != nil {
		failForSearch(w, r, err)
		return
	}
	out["items"] = cards
	cardTime := time.Since(cardsAt)
	liveAt := time.Now()
	if offset == 0 && iq.SearchView == "" && b.Kind == "" {
		if live := i.typeAheadLive(r, v, b.Query); live != nil {
			out["live"] = live
		}
	}
	sendTypeAhead(w, r, out, localTime, cardTime, time.Since(liveAt))
}

func (i *instance) globalSearchTitles(ctx context.Context, titles []frontend.Title) []frontend.Title {
	if policy, ok := i.host.Experience.(frontend.GlobalSearchPolicy); ok {
		return policy.GlobalSearchTitles(ctx, titles)
	}
	return titles
}

func failForSearch(w http.ResponseWriter, r *http.Request, err error) {
	if frontend.SearchWasSuperseded(r.Context()) {
		problem(w, 409, "conflict", "cursor_expired")
		return
	}
	fail(w, err, r)
}

func visibleTypeAheadTitles(ctx context.Context, source frontend.TypeAheadSearcher, viewer *frontend.Viewer, keys []frontend.RatingKey) ([]frontend.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	visible, err := source.AISearchVisible(ctx, viewer, keys)
	if err != nil {
		return nil, err
	}
	byKey := make(map[frontend.RatingKey]frontend.Title, len(visible))
	for _, t := range visible {
		byKey[t.Key] = t
	}
	result := make([]frontend.Title, 0, len(visible))
	for _, key := range keys {
		if title, ok := byKey[key]; ok {
			result = append(result, title)
		}
	}
	return result, nil
}

func (i *instance) startTypeAheadSources(turn *typeAheadTurn, sources []frontend.TypeAheadSource) {
	state := &i.typeAhead
	seen := make(map[string]bool, len(sources))
	var work context.Context
	for _, source := range sources {
		if turn.pending == typeAheadSources || source.Read == nil || seen[source.ID] {
			continue
		}
		select {
		case state.workers <- struct{}{}:
		default:
			return
		}
		seen[source.ID] = true
		if turn.handle == "" {
			work, turn.cancel = context.WithDeadline(i.ctx, turn.expires)
			turn.handle = rand.Text()
			state.handles[turn.handle] = turn
		}
		id := strconv.Itoa(turn.pending + 1)
		placement := "after"
		if source.Lead {
			placement = "lead"
		}
		label := strings.Join(strings.Fields(source.Label), " ")
		runes := []rune(label)
		label = string(runes[:min(len(runes), 48)])
		turn.sources = append(turn.sources, object{"id": id, "kind": source.Kind, "label": label, "placement": placement})
		turn.pending++
		go i.runTypeAheadSource(work, turn, id, source.Read)
	}
}

func (i *instance) runTypeAheadSource(ctx context.Context, turn *typeAheadTurn, id string, read func(context.Context) ([]frontend.Title, error)) {
	titles, err := read(ctx)
	state := &i.typeAhead
	<-state.workers
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.handles[turn.handle] != turn {
		return
	}
	batch := typeAheadBatch{sourceID: id, state: "complete"}
	switch {
	case ctx.Err() != nil:
		batch.state = "cancelled"
	case err != nil:
		batch.state = "failed"
	default:
		for _, title := range titles[:min(len(titles), frontend.TypeAheadMaxCards)] {
			batch.keys = append(batch.keys, title.Key)
		}
	}
	turn.batches = append(turn.batches, batch)
	turn.pending--
	close(turn.changed)
	turn.changed = make(chan struct{})
}

func (i *instance) typeAheadUpdates(w http.ResponseWriter, r *http.Request) {
	viewer, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	source, ok := i.host.Experience.(frontend.TypeAheadSearcher)
	if !ok {
		problem(w, 404, "not-found", "not_found")
		return
	}
	handle := r.URL.Query().Get("handle")
	after := 0
	if value := r.URL.Query().Get("after"); value != "" {
		after, err = strconv.Atoi(value)
		if err != nil || after < 0 {
			problem(w, 400, "request", "invalid_cursor")
			return
		}
	}
	state := &i.typeAhead
	state.mu.Lock()
	turn := state.handles[handle]
	if turn == nil || !i.serverNow().Before(turn.expires) {
		if turn != nil {
			state.remove(turn)
		}
		state.mu.Unlock()
		problem(w, 410, "conflict", "search_expired")
		return
	}
	if turn.client != (typeAheadClient{viewer: viewer.ID, device: requestDevice(r).ID}) {
		state.mu.Unlock()
		problem(w, 404, "not-found", "not_found")
		return
	}
	if after > len(turn.batches) || turn.polling {
		state.mu.Unlock()
		problem(w, 409, "conflict", "invalid_cursor")
		return
	}
	turn.polling = true
	state.mu.Unlock()
	defer func() {
		state.mu.Lock()
		defer state.mu.Unlock()
		turn.polling = false
		if r.Context().Err() != nil && state.handles[handle] == turn && turn.pending > 0 {
			state.remove(turn)
		}
	}()

	timeout := time.NewTimer(typeAheadPollWait)
	defer timeout.Stop()
	for {
		state.mu.Lock()
		alive := state.handles[handle] == turn && i.serverNow().Before(turn.expires)
		terminal := turn.pending == 0
		batches := append([]typeAheadBatch(nil), turn.batches[after:]...)
		changed := turn.changed
		state.mu.Unlock()
		if !alive {
			problem(w, 410, "conflict", "search_expired")
			return
		}
		if len(batches) > 0 || terminal {
			i.sendTypeAheadBatches(w, r, source, viewer, token, turn.generation, turn.global, batches, after, terminal)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-timeout.C:
			i.sendTypeAheadBatches(w, r, source, viewer, token, turn.generation, turn.global, nil, after, false)
			return
		case <-changed:
		}
	}
}

func (i *instance) sendTypeAheadBatches(w http.ResponseWriter, r *http.Request, source frontend.TypeAheadSearcher, viewer *frontend.Viewer, token string, generation int, global bool, batches []typeAheadBatch, after int, terminal bool) {
	out := make([]object, 0, len(batches))
	for n, batch := range batches {
		titles, err := visibleTypeAheadTitles(r.Context(), source, viewer, batch.keys)
		if err != nil {
			fail(w, err, r)
			return
		}
		if global {
			titles = i.globalSearchTitles(r.Context(), titles)
		}
		cards, err := i.typeAheadCards(r, viewer, token, titles)
		if err != nil {
			fail(w, err, r)
			return
		}
		out = append(out, object{"sourceId": batch.sourceID, "deliveryId": batch.sourceID + "." + strconv.Itoa(after+n+1), "items": cards, "state": batch.state})
	}
	send(w, 200, object{"generation": generation, "batches": out, "after": strconv.Itoa(after + len(batches)), "terminal": terminal})
}

func sendTypeAhead(w http.ResponseWriter, r *http.Request, out object, local, cards, live time.Duration) {
	if r.Header.Get("X-Vela-Diagnostics") != "1" {
		send(w, 200, out)
		return
	}
	encodeAt := time.Now()
	data, err := json.Marshal(out)
	if err != nil {
		fail(w, err, r)
		return
	}
	timings := []string{
		serverTiming("local", local), serverTiming("cards", cards), serverTiming("live", live),
		serverTiming("encoding", time.Since(encodeAt)),
	}
	spans := frontend.SearchTimings(r.Context())
	for _, stage := range slices.Sorted(maps.Keys(spans)) {
		timings = append(timings, serverTiming(stage, spans[stage]))
	}
	w.Header().Set("Server-Timing", strings.Join(timings, ", "))
	if origin := r.Header.Get("Origin"); origin != "" {
		w.Header().Set("Timing-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}
