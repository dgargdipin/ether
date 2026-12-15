package livetv

import (
	"context"
	"net/http"
	"sync"
)

func providerInputKey(raw string, headers http.Header, rawHeaders map[string]string) string {
	return tapKey(raw+"\x00"+tapKey("", redirectMediaHeaders(rawHeaders)), headers)
}

func (r *tapRegistry) unmanagedInUseLocked(source string) int {
	n := 0
	for t := range r.bySource[source] {
		if !t.managed {
			n++
		}
	}
	return n
}

func (r *tapRegistry) inUseLocked(source string) int {
	return len(r.inputs[source]) + r.unmanagedInUseLocked(source) + r.external[source]
}

func (r *tapRegistry) inUse(source string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inUseLocked(source)
}

// holdProviderInput accounts for one logical upstream, including the gaps
// between HLS requests. Probes, relays and passthrough of the same input
// share it. Finite archive inputs use a distinct key for every range.
func (s *Service) holdProviderInput(source, key string, limit int) (func(), error) {
	return s.acquireProviderInput(context.Background(), source, key, limit)
}

type providerInputRef struct{ source, key string }

func (s *Service) acquireProviderInput(ctx context.Context, source, key string, limit int) (func(), error) {
	if source == "" {
		return nil, nil
	}
	r := &s.inputRelay.taps
	r.mu.Lock()
	keys := r.inputs[source]
	input := providerInputRef{source, key}
	if r.retiringInputs[input] || keys[key] == 0 && (limit > 0 && r.inUseLocked(source) >= limit ||
		ctx.Value(dvrTuneKey{}) != nil && r.waitingViewers[source] > 0) {
		r.mu.Unlock()
		return nil, ErrProviderBusy
	}
	if keys == nil {
		keys = map[string]int{}
		if r.inputs == nil {
			r.inputs = map[string]map[string]int{}
		}
		r.inputs[source] = keys
	}
	keys[key]++
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			keys[key]--
			if keys[key] == 0 {
				delete(keys, key)
				delete(r.retiringInputs, input)
			}
			if len(keys) == 0 {
				delete(r.inputs, source)
			}
			r.mu.Unlock()
		})
	}, nil
}

// A viewer gets preference only while actively retrying admission to this
// account. Recorders sharing an already-open input can still join it.
func (r *tapRegistry) preferViewer(source string) func() {
	r.mu.Lock()
	if r.waitingViewers == nil {
		r.waitingViewers = make(map[string]int)
	}
	r.waitingViewers[source]++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.waitingViewers[source]--
		if r.waitingViewers[source] == 0 {
			delete(r.waitingViewers, source)
		}
		r.mu.Unlock()
	}
}

func (r *tapRegistry) retireInput(input providerInputRef, limit int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.retiringInputs[input] || r.inputs[input.source][input.key] != 1 ||
		limit > 0 && r.inUseLocked(input.source) > limit {
		return false
	}
	if r.retiringInputs == nil {
		r.retiringInputs = make(map[providerInputRef]bool)
	}
	r.retiringInputs[input] = true
	return true
}

func (r *tapRegistry) inputReleased(input providerInputRef) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inputs[input.source][input.key] == 0
}
