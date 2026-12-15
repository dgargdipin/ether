package core

import "context"

// DurableSlot identifies a disk segment required by a durable prefetch. Tagged
// blocks also carry their expected payload size and file tag.
type DurableSlot struct {
	Index int    `json:"index"`
	Size  int64  `json:"size,omitempty"`
	Tag   []byte `json:"tag,omitempty"`
}

type durableSlotObserver struct{}

// ObserveDurableSlots records the slots verified by DurablePrefetch.
func ObserveDurableSlots(ctx context.Context, observe func(DurableSlot)) context.Context {
	return context.WithValue(ctx, durableSlotObserver{}, observe)
}

func ReportDurableSlot(ctx context.Context, slot DurableSlot) {
	if observe, ok := ctx.Value(durableSlotObserver{}).(func(DurableSlot)); ok {
		observe(slot)
	}
}
