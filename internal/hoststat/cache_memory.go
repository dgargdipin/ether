package hoststat

import (
	"context"
	"runtime/debug"
	"runtime/metrics"
	"time"
)

// CacheMemory measures headroom for optional playback retention. The cache
// lives in the Go heap, so its contents are counted by GOMEMLIMIT and the
// memory guard like any other live allocation.
type CacheMemory struct {
	hard    int64
	groups  []cacheMemoryGroup
	sampler NodeSampler
	samples [3]metrics.Sample
}

func NewCacheMemory() *CacheMemory {
	ram := PhysicalMemory()
	return &CacheMemory{
		hard:    int64(ram - ram/10),
		groups:  memoryGroups(""),
		sampler: newNativeNodeSampler(time.Now, ""),
		samples: [3]metrics.Sample{
			{Name: "/memory/classes/total:bytes"},
			{Name: "/memory/classes/heap/released:bytes"},
			{Name: "/memory/classes/heap/free:bytes"},
		},
	}
}

// Budget reports the maximum optional retention and the additional room
// available now. Headroom may be negative when the cache needs to shrink.
func (m *CacheMemory) Budget() (capacity, headroom int64) {
	hard, groupRoom, ok := cacheGroupBudget(m.groups, m.hard)
	limit := min(debug.SetMemoryLimit(-1), hard)
	if !ok || limit <= 0 {
		return 0, 0
	}
	metrics.Read(m.samples[:])
	accounted := int64(m.samples[0].Value.Uint64()) -
		int64(m.samples[1].Value.Uint64()) - int64(m.samples[2].Value.Uint64())
	// Keep space for ongoing reads, non-cache allocations and GC. The guard
	// may change the soft limit, so do not snapshot GOMEMLIMIT at startup.
	headroom = min(limit-limit/5-accounted, groupRoom)
	reading, _ := m.sampler.Sample(context.Background())
	if available := reading.HostMemoryAvailableBytes.Value; available != nil {
		headroom = min(headroom, int64(*available)-min(ramReserve, limit/5))
	}
	if cacheMemoryPressure() {
		return 0, 0
	}
	return min(limit, OptionalMemoryLimit()) / 2, headroom
}
