package debrid

import (
	"time"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

func blockMemoryCost(_ int64, data []byte) int64 {
	return int64(cap(data))
}

// Give the normal playback window room first. Share the budget between open
// files, including source preparations and tails that still own a reference.
func (e *Engine) fileMemoryBudget() int64 {
	return hoststat.OptionalMemoryLimit() / 16 / max(1, e.memoryFiles.Load())
}

// Called with the file's block lock held. Edge blocks remain preferred over
// blocks already traversed, while their bytes still count against the budget.
func (f *remoteFile) trimMemoryLocked(budget int64) {
	for f.mem.Cost()+f.edgeBytes > budget && f.mem.Len() > 0 {
		idx, _, _ := f.mem.Oldest()
		f.mem.Remove(idx)
	}
	for idx, data := range f.edges {
		if f.edgeBytes <= budget {
			break
		}
		delete(f.edges, idx)
		f.edgeBytes -= int64(cap(data))
	}
}

func (e *Engine) watchMemory() {
	defer close(e.memoryDone)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			if e.ctx.Err() != nil {
				return
			}
			e.trimMemory()
		}
	}
}

func (e *Engine) trimMemory() {
	budget := e.fileMemoryBudget()
	e.mu.Lock()
	for _, f := range e.files {
		f.bmu.Lock()
		f.trimMemoryLocked(budget)
		f.bmu.Unlock()
	}
	e.mu.Unlock()

	e.historyMu.Lock()
	defer e.historyMu.Unlock()
	if e.history == nil {
		return
	}
	budget = hoststat.OptionalMemoryLimit() / 32
	for e.history.Cost() > budget {
		key, _, _ := e.history.Oldest()
		e.history.Remove(key)
	}
}
