package plugins

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// HotRuntime is implemented by hosted runtimes whose plugin exports the
// hot-path ABI (SPEC §5.2): ranking steps and rule conditions. The ranking
// adapters reach it through Manager.Hot. Budgets are the manifest's
// (lowered, never raised) and every call reports a classified outcome.
type HotRuntime interface {
	Runtime
	// RankBatch returns one key per candidate (higher ranks first). A
	// candidate that exceeded its budget gets the neutral key 0 and counts
	// in HotOutcome.Slow; a batch that ran out of time returns neutral keys
	// for the rest.
	RankBatch(ctx context.Context, cands []CandidateFacts, config json.RawMessage) (keys []int64, out HotOutcome, err error)
	// CondMatch evaluates a rule condition; false when the budget runs out.
	CondMatch(ctx context.Context, cand CandidateFacts, operator string, value json.RawMessage) (match bool, out HotOutcome, err error)
	HasRankKey() bool
	HasCondMatch() bool
	// Budgets reports the effective per-candidate and per-batch limits.
	Budgets() HotBudgets
}

// HotOutcome classifies one hot-path call for health and replay.
type HotOutcome struct {
	// Status is ok, error, timeout, forbidden, aborted or governance.
	Status   string        `json:"status"`
	Duration time.Duration `json:"durationNs"`
	Units    int64         `json:"units"`
	// Slow counts candidates that went neutral on budget.
	Slow     int  `json:"slow"`
	MemoHits int  `json:"memoHits"`
	Trap     bool `json:"trap,omitempty"`
}

// Timeout reports whether the call ran out of time or budget.
func (o HotOutcome) Timeout() bool {
	return o.Status == string(wasm.StatusTimeout) || o.Status == string(wasm.StatusGovernance)
}

// HotBudgets are the effective hot-path limits for one plugin.
type HotBudgets struct {
	PerCandidate time.Duration `json:"perCandidateNs"`
	PerBatch     time.Duration `json:"perBatchNs"`
}

// rankingBudget is the manifest's per-step budget (SPEC §4.3: budget).
type rankingBudget struct {
	PerCandidateMicros int64 `json:"perCandidateMicros"`
	PerBatchMicros     int64 `json:"perBatchMicros"`
	PerBatchMillis     int64 `json:"perBatchMillis"`
}

// HotLimits lowers the runtime's hot-path defaults to the tightest budget a
// manifest declares across its ranking steps. The engine clamps anything
// above its defaults, so a manifest can lower budgets but never raise them.
// Studio replay uses it to run a plugin under its installed budgets.
func HotLimits(m Manifest) wasm.Limits {
	lim := RuntimeLimitsFor(m)
	if m.Ether == nil {
		return lim
	}
	for _, step := range m.Ether.Contributes.RankingSteps {
		if len(step.Budget) == 0 {
			continue
		}
		var b rankingBudget
		if json.Unmarshal(step.Budget, &b) != nil {
			continue
		}
		if b.PerCandidateMicros > 0 {
			d := time.Duration(b.PerCandidateMicros) * time.Microsecond
			if lim.RankPerCandidate == 0 || d < lim.RankPerCandidate {
				lim.RankPerCandidate = d
			}
		}
		batch := time.Duration(b.PerBatchMicros) * time.Microsecond
		if b.PerBatchMillis > 0 {
			batch = time.Duration(b.PerBatchMillis) * time.Millisecond
		}
		if batch > 0 && (lim.RankBatch == 0 || batch < lim.RankBatch) {
			lim.RankBatch = batch
		}
	}
	return lim
}

func hotOutcome(o wasm.Outcome) HotOutcome {
	return HotOutcome{Status: string(o.Status), Duration: o.Duration, Units: o.Units, Slow: o.SlowCandidates, MemoHits: o.MemoHits, Trap: o.Trap}
}

// HostedRuntimeFactory opens hosted plugins (runtime.kind "hosted") on the
// wazero engine: JavaScript and TypeScript entries run on QuickJS, raw
// modules through the documented WASM ABI.
func HostedRuntimeFactory(eng *wasm.Engine) RuntimeFactory {
	return func(inst Installed) (Runtime, error) {
		if inst.Manifest.Ether == nil {
			return nil, fmt.Errorf("plugin %s: hosted plugins need an ether block", inst.ID)
		}
		decl := inst.Manifest.Ether.Runtime
		host := hostBridge{h: inst.Host}
		lim := HotLimits(inst.Manifest)
		lim.Stremio = inst.Manifest.SpeaksStremio()
		lim.IsolateSourceSearch = inst.Manifest.Ether.Kind == KindContent && inst.Manifest.SourceSearch() != nil
		if inst.RuntimeLimits != nil {
			l := inst.RuntimeLimits
			lim.MemoryBytes = l.MemoryBytes
			lim.Deadline, _ = time.ParseDuration(l.Deadline)
			lim.UnitBudget = l.UnitBudget
			lim.PoolSize = l.PoolSize
		}
		lim.Busy = inst.Busy
		switch {
		case decl.Module != "":
			module, ok := inst.Files(decl.Module)
			if !ok {
				return nil, fmt.Errorf("plugin %s: module %q is missing", inst.ID, decl.Module)
			}
			p, err := eng.LoadWASM(inst.ID, inst.Manifest.Version, module, host, lim)
			if err != nil {
				return nil, err
			}
			return newHostedRuntime(p, inst.Manifest.Ether.Permissions.TCP != nil), nil
		case decl.Entry != "":
			src, ok := inst.Files(decl.Entry)
			if !ok {
				return nil, fmt.Errorf("plugin %s: entry %q is missing", inst.ID, decl.Entry)
			}
			js := string(src)
			if ext := strings.ToLower(path.Ext(decl.Entry)); ext == ".ts" || ext == ".tsx" || ext == ".mts" {
				out, _, diags := wasm.Compile(map[string]string{decl.Entry: js}, decl.Entry)
				if err := diagnosticsError(diags); err != nil {
					return nil, fmt.Errorf("plugin %s: %w", inst.ID, err)
				}
				js = string(out)
			}
			p, err := eng.LoadJS(inst.ID, inst.Manifest.Version, js, host, lim)
			if err != nil {
				return nil, err
			}
			return newHostedRuntime(p, inst.Manifest.Ether.Permissions.TCP != nil), nil
		default:
			return nil, fmt.Errorf("plugin %s: hosted runtime needs an entry or a module", inst.ID)
		}
	}
}

func diagnosticsError(diags []wasm.Diagnostic) error {
	var msgs []string
	for _, d := range diags {
		if d.Severity == "error" {
			msgs = append(msgs, d.Text)
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	return errors.New("compile: " + strings.Join(msgs, "; "))
}

type hostedRuntime struct {
	p        *wasm.Plugin
	lifetime context.Context
	stop     context.CancelFunc
	tcpMu    sync.Mutex
	scopes   map[*tcpScope]struct{}
}

func newHostedRuntime(p *wasm.Plugin, tcp bool) *hostedRuntime {
	r := &hostedRuntime{p: p}
	if tcp {
		r.lifetime, r.stop = context.WithCancel(context.Background())
	}
	return r
}

// EffectiveBudgets mirrors the engine's clamping: the budgets a manifest
// gets as SPEC 5.2 states them, in reference-machine time. The engine
// scales them by its measured speed (wasm.HotScale); Budgets reports that.
func EffectiveBudgets(lim wasm.Limits) HotBudgets {
	per, batch := lim.RankPerCandidate, lim.RankBatch
	if per <= 0 || per > wasm.DefaultRankPerCandidate {
		per = wasm.DefaultRankPerCandidate
	}
	if batch <= 0 || batch > wasm.DefaultRankBatch {
		batch = wasm.DefaultRankBatch
	}
	return HotBudgets{PerCandidate: per, PerBatch: batch}
}

// Budgets reports the limits in force on this machine: the manifest's,
// scaled by the engine's measured speed.
func (r *hostedRuntime) Budgets() HotBudgets {
	per, batch := r.p.Budgets()
	return HotBudgets{PerCandidate: per, PerBatch: batch}
}

func (r *hostedRuntime) Call(ctx context.Context, req Request) (Response, error) {
	if req.Path == byteSourceReadPath {
		session, _ := ctx.Value(byteSourceContextKey{}).(*byteSourceSession)
		if session == nil || session.plugin != req.PluginID || r.lifetime == nil {
			return Response{}, ErrPermissionDenied
		}
		scope, err := r.byteSourceScope(session)
		if err != nil {
			return Response{}, err
		}
		ctx = context.WithValue(ctx, tcpScopeKey{}, scope)
	} else if r.lifetime != nil {
		r.tcpMu.Lock()
		if r.lifetime.Err() != nil {
			r.tcpMu.Unlock()
			return Response{}, ErrDisabled
		}
		callCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(r.lifetime, cancel)
		// Shadow mode cancels TCP work without interrupting the guest.
		tcpCtx, cancelTCP := context.WithCancel(callCtx)
		scope := &tcpScope{ctx: tcpCtx, cancel: cancelTCP, sockets: make(map[int]*tcpSocket)}
		if r.scopes == nil {
			r.scopes = make(map[*tcpScope]struct{})
		}
		r.scopes[scope] = struct{}{}
		r.tcpMu.Unlock()
		defer func() {
			stop()
			cancel()
			scope.closeAll()
			r.tcpMu.Lock()
			delete(r.scopes, scope)
			r.tcpMu.Unlock()
		}()
		ctx = context.WithValue(callCtx, tcpScopeKey{}, scope)
	}
	q := make(map[string][]string, len(req.Query))
	for k, v := range req.Query {
		q[k] = []string{v}
	}
	for k, v := range req.RepeatedQuery {
		if len(v) > 1 {
			q[k] = append([]string(nil), v...)
		}
	}
	headers := req.Headers
	if req.Locale != "" {
		headers = cloneHeaders(headers)
		headers["X-Ether-Locale"] = req.Locale
	}
	resp, err := r.p.Call(ctx, wasm.Request{HostAPIVersion: HostedAPIVersion, SearchPurpose: req.SearchPurpose, Op: req.Op, ID: req.ID, Method: req.Method, Path: req.Path, Query: q, Headers: headers, Body: req.Body, BodyBase64: req.BodyBase64, ContentType: req.ContentType, Upload: req.Upload, Foreground: req.Foreground, Deadline: req.Deadline, AISearch: req.AISearch, CacheHintSearch: req.CacheHintSearch, TitleDetail: req.TitleDetail})
	if err != nil {
		return Response{}, err
	}
	var blob *FrontendBlob
	if len(resp.Blob) > 0 {
		if err := json.Unmarshal(resp.Blob, &blob); err != nil {
			return Response{}, fmt.Errorf("invalid frontend blob response: %w", err)
		}
	}
	var media *FrontendMedia
	if len(resp.Media) > 0 && string(resp.Media) != "null" {
		if err := json.Unmarshal(resp.Media, &media); err != nil {
			return Response{}, fmt.Errorf("invalid frontend media response: %w", err)
		}
	}
	var art *FrontendArt
	if len(resp.Art) > 0 && string(resp.Art) != "null" {
		if err := json.Unmarshal(resp.Art, &art); err != nil {
			return Response{}, fmt.Errorf("invalid frontend art response: %w", err)
		}
	}
	return Response{Status: resp.Status, Headers: resp.Headers, Body: resp.Body, Blob: blob, Media: media, Art: art}, nil
}

func (r *hostedRuntime) Close() error {
	if r.stop != nil {
		r.stop()
		r.closeTCPScopes()
	}
	return r.p.Close()
}

func (r *hostedRuntime) closeTCPScopes() {
	r.tcpMu.Lock()
	defer r.tcpMu.Unlock()
	for scope := range r.scopes {
		scope.closeAll()
	}
}

func (m *Manager) closeHostedTCPScopes(id string) {
	m.mu.Lock()
	r, _ := m.runtimes[id].(*hostedRuntime)
	m.mu.Unlock()
	if r != nil && r.lifetime != nil {
		r.closeTCPScopes()
	}
}

func (m *Manager) closeHostedPlaybackTCPScopes() {
	m.mu.Lock()
	var runtimes []*hostedRuntime
	for _, rt := range m.runtimes {
		if r, ok := rt.(*hostedRuntime); ok && r != nil && r.lifetime != nil {
			runtimes = append(runtimes, r)
		}
	}
	m.mu.Unlock()
	for _, r := range runtimes {
		r.tcpMu.Lock()
		for scope := range r.scopes {
			if scope.playback != nil {
				scope.closeAll()
			}
		}
		r.tcpMu.Unlock()
	}
}

func (r *hostedRuntime) HasRankKey() bool          { return r.p.HasRankKey() }
func (r *hostedRuntime) HasCondMatch() bool        { return r.p.HasCondMatch() }
func (r *hostedRuntime) PoolStats() wasm.PoolStats { return r.p.PoolStats() }

func (r *hostedRuntime) RankBatch(ctx context.Context, cands []CandidateFacts, config json.RawMessage) ([]int64, HotOutcome, error) {
	in := make([]wasm.Candidate, len(cands))
	for i, c := range cands {
		facts, err := json.Marshal(c)
		if err != nil {
			return nil, HotOutcome{Status: string(wasm.StatusError)}, err
		}
		in[i] = wasm.Candidate{ReleaseID: c.ReleaseID, Facts: facts}
	}
	keys, out, err := r.p.RankBatch(ctx, in, config)
	return keys, hotOutcome(out), err
}

func (r *hostedRuntime) CondMatch(ctx context.Context, cand CandidateFacts, operator string, value json.RawMessage) (bool, HotOutcome, error) {
	facts, err := json.Marshal(cand)
	if err != nil {
		return false, HotOutcome{Status: string(wasm.StatusError)}, err
	}
	ok, out, err := r.p.CondMatch(ctx, wasm.Candidate{ReleaseID: cand.ReleaseID, Facts: facts}, operator, value)
	return ok, hotOutcome(out), err
}

func cloneHeaders(h map[string]string) map[string]string {
	out := make(map[string]string, len(h)+1)
	for k, v := range h {
		out[k] = v
	}
	return out
}

// Hot returns the hosted runtime of an enabled plugin when it exports the
// hot-path ABI, loading it if needed. It may block on a load, so it is for
// background work (replay, Studio); the play path uses HotReady.
func (m *Manager) Hot(ctx context.Context, pluginID string) (HotRuntime, bool) {
	r, err := m.Get(ctx, pluginID)
	if err != nil || !r.Enabled {
		return nil, false
	}
	rt, err := m.runtimeFor(ctx, r)
	if err != nil {
		return nil, false
	}
	hot, ok := rt.(HotRuntime)
	return hot, ok
}

// HotReady is the play-path accessor. It never blocks: it returns the
// plugin's hosted runtime only when it is already loaded, and otherwise
// starts loading it in the background and reports false, so the caller
// treats the plugin's steps and conditions as neutral for this resolve.
// Plugins in shadow mode are never ready on the play path. Runtimes are dropped on update, disable, remove and failure (closeRuntime)
// and warmed again when descriptors sync.
func (m *Manager) HotReady(pluginID string) (HotRuntime, bool) {
	m.mu.Lock()
	rt, ok := m.runtimes[pluginID]
	shadow := m.shadow[pluginID]
	replacing := m.runtimeReplacing[pluginID]
	m.mu.Unlock()
	if replacing {
		return nil, false
	}
	if shadow {
		// A plugin in shadow mode never changes real picks; replay and the
		// shadow report show what it would have done.
		return nil, false
	}
	if !ok {
		m.warmAsync(pluginID)
		return nil, false
	}
	hot, ok := rt.(HotRuntime)
	return hot, ok
}

// HotShadow reports a plugin in shadow mode: HotReady never offers it, so
// a resolve ranks without it until the owner changes the mode.
func (m *Manager) HotShadow(pluginID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.shadow[pluginID]
}

// HotTunnel reports a plugin whose runtime needs a tunnel. A record that
// cannot be read returns the error: it is not proof of either.
func (m *Manager) HotTunnel(ctx context.Context, pluginID string) (bool, error) {
	r, err := m.Get(ctx, pluginID)
	if err != nil {
		return false, err
	}
	return m.UsesTunnel(r), nil
}

// prewarmHot loads, in the background, the runtime of an enabled plugin
// that contributes ranking steps or rule conditions, so the first resolve
// after start, install, update or enable finds it ready.
func (m *Manager) prewarmHot(r Record) {
	if !r.Enabled || r.Manifest.Ether == nil {
		return
	}
	c := r.Manifest.Ether.Contributes
	if len(c.RankingSteps) == 0 && len(c.RuleConditions) == 0 {
		return
	}
	m.warmAsync(r.ID)
}

// warmAsync loads one plugin's runtime once in the background.
func (m *Manager) warmAsync(pluginID string) {
	m.mu.Lock()
	if m.warming[pluginID] {
		m.mu.Unlock()
		return
	}
	m.warming[pluginID] = true
	m.mu.Unlock()
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.warming, pluginID)
			m.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for attempt := 0; attempt < 3; attempt++ {
			r, err := m.Get(ctx, pluginID)
			if err != nil || !r.Enabled {
				return
			}
			_, err = m.runtimeFor(ctx, r)
			if err == nil {
				return
			}
			if errors.Is(err, ErrUnavailable) && attempt < 2 {
				continue
			}
			m.log.Warn("plugins: warm hot runtime", "plugin", pluginID, "err", err)
			return
		}
	}()
}

// DecodeKVValue converts a kv.put argument to its stored string. JSON null
// decodes to the empty string, and other non-string values keep their JSON text.
func DecodeKVValue(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return string(raw)
	}
	return value
}

// hostBridge maps the hosted runtime's dotted host calls (positional JSON
// argument arrays) onto the Host interface. Grant checks, journalling and
// shadow mode all live behind Host.
type hostBridge struct{ h Host }

func (b hostBridge) CallHost(ctx context.Context, name string, raw json.RawMessage) (json.RawMessage, error) {
	if ctx.Value(signInCallKey{}) == true && name == "log" {
		return json.RawMessage("null"), nil
	}
	if isFrontendPublic(ctx) {
		return nil, wasm.Forbidden("public adapter paths cannot call host services")
	}
	if localLaunchPrefetch(ctx) && (strings.HasPrefix(name, "http.") || strings.HasPrefix(name, "tcp.") || name == "sources.resolve") {
		return nil, &wasm.Fault{Code: "play_required", Message: "Network and indexed sources require playback"}
	}

	if b.h == nil {
		return nil, wasm.Forbidden("no host services are configured for this plugin")
	}
	var args []json.RawMessage
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "host arguments must be an array"}
		}
	}
	str := func(i int) string {
		var s string
		if i < len(args) {
			_ = json.Unmarshal(args[i], &s)
		}
		return s
	}
	num := func(i int) int64 {
		var n float64
		if i < len(args) {
			_ = json.Unmarshal(args[i], &n)
		}
		return int64(n)
	}
	result := func(v any, err error) (json.RawMessage, error) {
		if err != nil {
			return nil, mapHostError(err)
		}
		if v == nil {
			return json.RawMessage("null"), nil
		}
		if r, ok := v.(json.RawMessage); ok {
			return r, nil
		}
		out, err := json.Marshal(v)
		return out, err
	}
	if pairing := frontendPairingFromContext(ctx); pairing != nil {
		if len(args) != 1 {
			return nil, wasm.Forbidden("only pairing calls are available on pairing paths")
		}
		return result(pairing(ctx, name, args[0]))
	}
	if strings.HasPrefix(name, "crypto.") {
		return result(callCrypto(ctx, name, args))
	}
	if name == "byteSource.state" {
		scope, _ := ctx.Value(tcpScopeKey{}).(*tcpScope)
		if scope == nil || scope.playback == nil || len(args) > 1 || len(raw) > 32<<10 {
			return nil, wasm.Forbidden("byte source state is only available during a stream read")
		}
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.ctx.Err() != nil {
			return nil, wasm.Forbidden("the byte source is closed")
		}
		if len(args) == 1 {
			scope.state = append(scope.state[:0], args[0]...)
		}
		if len(scope.state) == 0 {
			return result(nil, nil)
		}
		return result(scope.state, nil)
	}
	if strings.HasPrefix(name, "tcp.") {
		h, ok := b.h.(*host)
		scope, _ := ctx.Value(tcpScopeKey{}).(*tcpScope)
		if !ok || scope == nil {
			return nil, wasm.Forbidden("TCP is only available inside hosted requests")
		}
		return result(h.callTCP(ctx, scope, name, args))
	}
	if strings.HasPrefix(name, "kinds.") {
		if vs, ok := b.h.(interface {
			callViewerState(context.Context, string, []json.RawMessage) (any, error, bool)
		}); ok {
			if v, err, handled := vs.callViewerState(ctx, name, args); handled {
				return result(v, err)
			}
		}
	}
	switch name {
	case "runtime.limits", "http.hash", "http.fetchToCache", "cache.read", "cache.stat", "cache.usage", "cache.rasterize", "archive.list", "archive.open", "archive.read", "archive.extract":
		out, err := CallDataHost(ctx, b.h, name, raw)
		if err != nil {
			return nil, mapHostError(err)
		}
		return out, nil
	case "kv.get":
		v, ok, err := b.h.KVGet(ctx, str(0))
		if err != nil || !ok {
			return result(nil, err)
		}
		return result(string(v), nil)
	case "kv.put":
		var value string
		if len(args) > 1 {
			value = DecodeKVValue(args[1])
		}
		return result(nil, b.h.KVPut(ctx, str(0), []byte(value)))
	case "kv.delete":
		return result(nil, b.h.KVDelete(ctx, str(0)))
	case "kv.list":
		keys, err := b.h.KVList(ctx, str(0))
		return result(keys, err)
	case "kv.usage":
		usage, err := b.h.KVUsage(ctx)
		return result(usage, err)
	case "badges.set":
		var entries []BadgeEntry
		if len(args) > 1 && len(args[1]) > 0 && string(args[1]) != "null" {
			if err := json.Unmarshal(args[1], &entries); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "badges.set takes (setKey, entries[])"}
			}
		}
		return result(nil, b.h.BadgesSet(ctx, str(0), entries))
	case "badges.clear":
		return result(nil, b.h.BadgesClear(ctx, str(0)))
	case "badges.usage":
		usage, err := b.h.BadgesUsage(ctx)
		return result(usage, err)
	case "settings.get":
		v, err := b.h.Settings(ctx)
		return result(v, err)
	case "secret.get":
		v, err := b.h.SecretGet(ctx, str(0))
		return result(v, err)
	case "secret.set":
		if len(args) < 2 {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "secret.set takes (name, value, ttlSec?)"}
		}
		var secName, secVal string
		if err := json.Unmarshal(args[0], &secName); err != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "secret.set name must be a string"}
		}
		if err := json.Unmarshal(args[1], &secVal); err != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "secret.set value must be a string"}
		}
		var ttlSec int64
		if len(args) > 2 && len(args[2]) > 0 && string(args[2]) != "null" {
			var ttl float64
			if err := json.Unmarshal(args[2], &ttl); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "secret.set ttlSec must be a number"}
			}
			if math.IsNaN(ttl) || math.IsInf(ttl, 0) || math.Trunc(ttl) != ttl || ttl < 0 || ttl > float64(MaxDerivedSecretTTLSec) {
				return nil, &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: fmt.Sprintf("secret.set ttlSec must be an integer between 0 and %d", MaxDerivedSecretTTLSec)}
			}
			ttlSec = int64(ttl)
		}
		return result(nil, b.h.SecretSet(ctx, secName, secVal, ttlSec))
	case "secret.delete":
		return result(nil, b.h.SecretDelete(ctx, str(0)))
	case "http.fetch":
		var rawReq wireFetchRequest
		if len(args) > 0 {
			if err := json.Unmarshal(args[0], &rawReq); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "http.fetch takes {method, url, headers, body}"}
			}
		}
		req, fault := rawReq.toFetchRequest()
		if fault != nil {
			return nil, fault
		}
		resp, err := b.h.HTTPFetch(ctx, req)
		if err != nil {
			return nil, mapHostError(err)
		}
		return result(FetchResult(resp), nil)
	case "http.fetchMany":
		reqs, opts, fault := ParseFetchManyArgs(args)
		if fault != nil {
			return nil, fault
		}
		var results []FetchManyResult
		var err error
		if mh, ok := b.h.(interface {
			HTTPFetchMany(context.Context, []FetchRequest, FetchManyOptions) ([]FetchManyResult, error)
		}); ok {
			results, err = mh.HTTPFetchMany(ctx, reqs, opts)
		} else {
			results, err = runFetchMany(ctx, reqs, opts, func(itemCtx context.Context, req FetchRequest, budget *fetchByteBudget) (FetchResponse, error) {
				resp, ferr := b.h.HTTPFetch(itemCtx, req)
				if ferr != nil {
					return FetchResponse{}, ferr
				}
				if !budget.reserve(int64(len(resp.Body))) {
					return FetchResponse{}, fmt.Errorf("plugins: fetchMany batch response larger than %d bytes", budget.limit)
				}
				return resp, nil
			})
		}
		if err != nil {
			return nil, mapHostError(err)
		}
		return result(FetchManyResultWire(results), nil)
	case "catalog.search":
		v, err := b.h.CatalogSearch(ctx, str(0), int(num(1)), int(num(2)))
		return result(v, err)
	case "catalog.get":
		v, err := b.h.CatalogGet(ctx, str(0))
		return result(v, err)
	case "addon.get":
		ah, ok := b.h.(interface {
			AddonGet(ctx context.Context, route string) (json.RawMessage, error)
		})
		if !ok {
			return nil, &wasm.Fault{Code: "unavailable", Message: "this plugin is not bound to an add-on"}
		}
		v, err := ah.AddonGet(ctx, str(0))
		return result(v, err)
	case "viewers.granted":
		v, err := b.h.ViewerGranted(ctx)
		return result(v, err)
	case "viewers.history":
		v, err := b.h.ViewerHistory(ctx, num(0), int(num(1)), int(num(2)))
		return result(v, err)
	case "viewers.setWatchState":
		var viewerID int64
		var watched *bool
		if len(args) != 3 || json.Unmarshal(args[0], &viewerID) != nil || viewerID <= 0 ||
			str(1) == "" || json.Unmarshal(args[2], &watched) != nil || watched == nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "viewerId, titleId and watched are required"}
		}
		return result(nil, b.h.SetWatchState(ctx, viewerID, str(1), *watched))
	case "collections.upsert":
		var col json.RawMessage
		if len(args) > 0 {
			col = args[0]
		}
		return result(nil, b.h.CollectionsUpsert(ctx, col))
	case "kinds.upsert":
		var items []core.KindItem
		if len(args) > 1 {
			if err := json.Unmarshal(args[1], &items); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "kinds.upsert takes (kind, items[])"}
			}
		}
		var upserted KindUpsertResult
		var err error
		if wh, ok := b.h.(interface {
			KindUpsertWithResult(context.Context, string, []core.KindItem) (KindUpsertResult, error)
		}); ok {
			upserted, err = wh.KindUpsertWithResult(ctx, str(0), items)
		} else {
			var accepted int
			accepted, err = b.h.KindUpsert(ctx, str(0), items)
			upserted.Accepted = accepted
		}
		if err != nil {
			return nil, mapHostError(err)
		}
		return result(map[string]any{
			"accepted": upserted.Accepted, "added": upserted.Added,
			"updated": upserted.Updated, "unchanged": upserted.Unchanged,
		}, nil)
	case "kinds.delete":
		var ids []string
		if len(args) > 1 {
			if err := json.Unmarshal(args[1], &ids); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "kinds.delete takes (kind, ids[])"}
			}
		}
		return result(nil, b.h.KindDelete(ctx, str(0), ids))
	case "kinds.items":
		page, err := b.h.KindItems(ctx, str(0), str(1), int(num(2)))
		return result(page, err)
	case "kinds.visible":
		var ids []string
		if len(args) > 1 && string(args[1]) != "null" {
			if err := json.Unmarshal(args[1], &ids); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "kinds.visible takes (kind, ids[])"}
			}
		}
		visible, err := b.h.KindVisible(ctx, str(0), ids)
		return result(visible, err)
	case "kinds.browse":
		var q core.KindBrowseRequest
		if len(args) > 1 && string(args[1]) != "null" {
			if err := json.Unmarshal(args[1], &q); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "kinds.browse takes (kind, query?)"}
			}
		}
		page, err := b.h.KindBrowse(ctx, str(0), q)
		return result(page, err)
	case "frontend.streamURL":
		var opts StreamURLOptions
		if len(args) > 1 {
			rawArg := bytes.TrimSpace(args[1])
			if len(rawArg) > 0 && string(rawArg) != "null" {
				if rawArg[0] == '{' {
					dec := json.NewDecoder(bytes.NewReader(rawArg))
					dec.DisallowUnknownFields()
					if err := dec.Decode(&opts); err != nil {
						return nil, &wasm.Fault{Code: "bad_arguments", Message: "frontend.streamURL options must be { partIndex?, source?, fallback?, absolute?, wait?, deviceName? }"}
					}
					if opts.PartIndex != nil && *opts.PartIndex < 0 {
						return nil, &wasm.Fault{Code: "bad_arguments", Message: "frontend.streamURL partIndex must be a non-negative integer"}
					}
				} else {
					var n int
					if err := json.Unmarshal(rawArg, &n); err != nil || n < 0 {
						return nil, &wasm.Fault{Code: "bad_arguments", Message: "frontend.streamURL partIndex must be a non-negative integer"}
					}
					opts.PartIndex = &n
				}
			}
		}
		if opts.Fallback && opts.Source == "" {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "frontend.streamURL fallback requires a source"}
		}
		if opts.Wait != nil && opts.Wait.MaxSeconds <= 0 {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "frontend.streamURL wait.maxSeconds must be a positive integer"}
		}
		u, err := b.h.StreamURLWithOptions(ctx, str(0), opts)
		if err != nil {
			return nil, mapHostError(err)
		}
		return result(map[string]any{"url": u}, nil)
	case "frontend.artURL":
		var opts ArtURLOptions
		var itemRef string
		valid := false
		switch len(args) {
		case 1:
			valid = json.Unmarshal(args[0], &itemRef) == nil ||
				(json.Unmarshal(args[0], &opts) == nil && opts.BlobRef != "")
		case 2:
			valid = json.Unmarshal(args[0], &itemRef) == nil && json.Unmarshal(args[1], &opts) == nil
		}
		if !valid {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "Provide an item reference or an owned artwork blob reference"}
		}
		host, ok := b.h.(ArtURLHost)
		if !ok {
			return nil, mapHostError(ErrUnavailable)
		}
		u, err := host.ArtURL(ctx, itemRef, opts)
		if err != nil {
			return nil, mapHostError(err)
		}
		return result(map[string]any{"url": u}, nil)
	case "frontend.reportPlayback":
		var report FrontendPlaybackReport
		if len(args) != 1 || json.Unmarshal(args[0], &report) != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "Provide a playback report"}
		}
		return result(struct{}{}, b.h.ReportPlayback(ctx, report))
	case "sources.resolve":
		var q core.SourceQuery
		if len(args) > 0 {
			if err := json.Unmarshal(args[0], &q); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "sources.resolve takes a query object"}
			}
		}
		var (
			res core.SourceResolveResult
			err error
		)
		if rh, ok := b.h.(interface {
			ResolveSourcesWithResult(context.Context, core.SourceQuery) (core.SourceResolveResult, error)
		}); ok {
			res, err = rh.ResolveSourcesWithResult(ctx, q)
		} else {
			res.Candidates, err = b.h.ResolveSources(ctx, q)
		}
		if err != nil {
			return nil, mapHostError(err)
		}
		if res.Candidates == nil {
			res.Candidates = []core.SourceCandidate{}
		}
		return result(res, nil)
	case "cache.put":
		return result(callCachePut(ctx, b.h, args))
	case "cache.open":
		readCap := int64(MinDataReadBytes)
		if provider, ok := b.h.(interface {
			DataLimits(context.Context) RuntimeLimits
		}); ok {
			readCap = dataReadLimit(provider.DataLimits(ctx))
		}
		rc, err := b.h.CacheOpen(ctx, str(0))
		if err != nil {
			return nil, mapHostError(err)
		}
		defer rc.Close()
		data, err := io.ReadAll(io.LimitReader(rc, readCap+1))
		if err != nil {
			return nil, mapHostError(err)
		}
		if int64(len(data)) > readCap {
			return nil, &wasm.Fault{Code: "host_error", Message: "cached blob exceeds per-call readBytes limit"}
		}
		out := map[string]any{}
		if utf8.Valid(data) {
			out["body"] = string(data)
		} else {
			out["body"] = ""
			out["bodyBase64"] = base64.StdEncoding.EncodeToString(data)
		}
		return result(out, nil)
	case "cache.delete":
		return result(nil, b.h.CacheDelete(ctx, str(0)))
	case "media.identifyListing":
		h, ok := b.h.(*host)
		var files []ListedMediaFile
		var selected []string
		if !ok || len(args) != 3 || json.Unmarshal(args[1], &files) != nil || json.Unmarshal(args[2], &selected) != nil {
			return nil, wasm.Forbidden("file listing identification requires a hosted background job")
		}
		return result(h.identifyListing(ctx, str(0), files, selected))
	case "folders.roots":
		v, err := b.h.FoldersRoots(ctx)
		return result(v, err)
	case "folders.list":
		var opts FolderListOptions
		if len(args) > 2 && json.Unmarshal(args[2], &opts) != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "invalid folder list options"}
		}
		v, err := b.h.FoldersList(ctx, str(0), str(1), opts)
		return result(v, err)
	case "folders.matchNFO":
		matcher, ok := b.h.(interface {
			MatchFolderNFO(context.Context, string, string, string, int64) (*LocalNFOMatch, error)
		})
		if !ok {
			return result(nil, nil)
		}
		v, err := matcher.MatchFolderNFO(ctx, str(0), str(1), str(2), num(3))
		return result(v, err)
	case "folders.hashStart":
		var opts FolderHashOptions
		if len(args) > 2 && json.Unmarshal(args[2], &opts) != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "invalid folder hash options"}
		}
		v, err := b.h.FoldersHashStart(ctx, str(0), str(1), opts)
		return result(v, err)
	case "folders.hashPoll":
		v, err := b.h.FoldersHashPoll(ctx, str(0))
		return result(v, err)
	case "folders.hashCancel":
		v, err := b.h.FoldersHashCancel(ctx, str(0))
		return result(v, err)
	case "folders.hash":
		var opts FolderHashOptions
		if len(args) > 2 && json.Unmarshal(args[2], &opts) != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "invalid folder hash options"}
		}
		v, err := b.h.FoldersHash(ctx, str(0), str(1), opts)
		return result(v, err)
	case "folders.frame":
		var opts FolderFrameOptions
		if len(args) <= 2 || json.Unmarshal(args[2], &opts) != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: "invalid folder frame options"}
		}
		v, err := b.h.FoldersFrame(ctx, str(0), str(1), opts)
		return result(v, err)
	case "folders.stat":
		v, err := b.h.FoldersStat(ctx, str(0), str(1))
		return result(v, err)
	case "events.publish":
		key := str(0)
		payload := json.RawMessage(`{}`)
		if len(args) > 1 && len(bytes.TrimSpace(args[1])) > 0 && string(bytes.TrimSpace(args[1])) != "null" {
			payload = args[1]
		}
		var corr events.Correlation
		if len(args) > 2 && len(bytes.TrimSpace(args[2])) > 0 && string(bytes.TrimSpace(args[2])) != "null" {
			if err := json.Unmarshal(args[2], &corr); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "events.publish correlation must be an object"}
			}
		}
		return result(nil, b.h.PublishEvent(ctx, key, payload, corr))
	case "screens.invalidate":
		n, err := b.h.ScreensInvalidate(ctx)
		return result(map[string]int{"streams": n}, err)
	case "screens.putRecords":
		var raw json.RawMessage = json.RawMessage(`[]`)
		if len(args) > 0 && len(bytes.TrimSpace(args[0])) > 0 {
			raw = args[0]
		}
		n, err := b.h.ScreensPutRecords(ctx, raw)
		return result(map[string]int{"streams": n}, err)
	case "ai.complete":
		var req AICompleteRequest
		if len(args) > 0 && len(bytes.TrimSpace(args[0])) > 0 && string(bytes.TrimSpace(args[0])) != "null" {
			if err := json.Unmarshal(args[0], &req); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "ai.complete argument must be a request object"}
			}
		}
		v, err := b.h.AIComplete(ctx, req)
		return result(v, err)
	case "media.probe":
		var src core.PlayableSource
		if len(args) > 0 && len(bytes.TrimSpace(args[0])) > 0 && string(bytes.TrimSpace(args[0])) != "null" {
			if err := json.Unmarshal(args[0], &src); err != nil {
				return nil, &wasm.Fault{Code: "bad_arguments", Message: "media.probe argument must be a playable source object"}
			}
		}
		v, err := b.h.MediaProbe(ctx, src)
		return result(v, err)
	case "notify.owner":
		return result(nil, b.h.NotifyOwner(ctx, str(0)))
	case "calendar.active":
		ok, err := CalendarActive(raw, time.Now())
		if err != nil {
			return nil, &wasm.Fault{Code: "bad_arguments", Message: err.Error()}
		}
		return result(ok, nil)
	case "log":
		level, msg := str(0), str(1)
		if len(args) == 1 {
			level, msg = "info", str(0)
		}
		var attrs map[string]any
		if len(args) > 2 {
			_ = json.Unmarshal(args[2], &attrs)
		}
		return result(nil, b.h.Log(ctx, level, msg, attrs))
	default:
		return nil, wasm.Forbidden("unknown host service " + name)
	}
}

func mapHostError(err error) error {
	var fault *wasm.Fault
	var input *CollectionInputError
	var valid *ValidationError
	var blocked *BlockedLocalHostError
	var blockedOp *BlockedOperatorHostError
	switch {
	case errors.As(err, &blocked):
		return &wasm.Fault{Code: "host_error", Message: blocked.PluginMessage()}
	case errors.As(err, &blockedOp):
		return wasm.Forbidden(blockedOp.PluginMessage())
	case errors.As(err, &fault):
		return fault
	case errors.As(err, &input):
		return &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: input.Message}
	case errors.As(err, &valid):
		return &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: valid.Error()}
	case errors.Is(err, ErrInvalidPairingInput):
		return &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: "invalid pairing input"}
	case errors.Is(err, ErrPermissionDenied):
		return wasm.Forbidden(err.Error())
	case errors.Is(err, ErrNotFound):
		return &wasm.Fault{Code: "not_found", Message: err.Error()}
	case errors.Is(err, ErrNotConfigured):
		return &wasm.Fault{Code: "not_configured", Message: "language model is not configured"}
	case errors.Is(err, ErrInvalidOutput):
		return &wasm.Fault{Code: "invalid_output", Message: strings.TrimPrefix(err.Error(), "plugins: invalid language model output: ")}
	case errors.Is(err, ErrUnavailable):
		return &wasm.Fault{Code: "unavailable", Message: err.Error()}
	case errors.Is(err, ErrQuotaExceeded):
		return &wasm.Fault{Code: "quota_exceeded", Message: err.Error()}
	case errors.Is(err, ErrRateLimited):
		f := &wasm.Fault{Code: "rate_limited", Message: err.Error()}
		var rl *RateLimitError
		if errors.As(err, &rl) {
			f.RetryAfterSec = rl.RetryAfterSeconds(time.Now())
			if !rl.RetryAt.IsZero() {
				f.RetryAt = rl.RetryAt.UTC().Format(time.RFC3339)
			}
		}
		return f
	case errors.Is(err, context.DeadlineExceeded):
		return &wasm.Fault{Code: string(wasm.StatusTimeout), Message: "host call timed out"}
	default:
		return &wasm.Fault{Code: "host_error", Message: err.Error()}
	}
}

// FetchResult is the guest-facing http.fetch answer. body is the response
// as text (JSON, HTML, playlists); bodyBase64 carries the exact bytes only
// for responses that are not valid UTF-8 (archives, images), so a large
// text response is not sent twice into guest memory.
func FetchResult(resp FetchResponse) map[string]any {
	out := map[string]any{"status": resp.Status, "headers": resp.Headers}
	if utf8.Valid(resp.Body) {
		out["body"] = string(resp.Body)
	} else {
		out["body"] = ""
		out["bodyBase64"] = base64.StdEncoding.EncodeToString(resp.Body)
	}
	return out
}

// RuntimeLimitsFor returns the granted hosted resources, also used by Studio.
func RuntimeLimitsFor(m Manifest) wasm.Limits {
	return runtimeLimitsWithCeilings(m, defaultRuntimeCeilings())
}

// GrantedRuntimeLimits reports the default-policy grant for standalone tools.
func GrantedRuntimeLimits(m Manifest) *RuntimeLimits { return (&Manager{}).grantedRuntimeLimits(m) }
