package config

import (
	"errors"
	"math"
	"slices"
)

var errSourceFileOrder = errors.New("the sources file fixes some priorities; choose another position or change the file")

// indexerOrderPriorities assigns positions on the existing priority scale.
// Mounted priorities are fixed. Fill gaps from the next fixed priority
// backwards so a row can move to either side of a file entry.
func (c Config) indexerOrderPriorities(order []string) ([]int, error) {
	locked := c.SourceFileLocks().Indexers
	fixed := make(map[string]int, len(locked))
	for _, ix := range c.Indexers {
		if slices.Contains(locked, ix.ID) {
			fixed[ix.ID] = ix.Priority
		}
	}
	positions := make([]int, len(order))
	start, previous := 0, 0
	for i, id := range order {
		priority, ok := fixed[id]
		if !ok {
			continue
		}
		count := i - start
		if priority < math.MinInt+count || (start > 0 && (priority < previous || (count > 0 && priority-count <= previous))) {
			return nil, errSourceFileOrder
		}
		for j := start; j < i; j++ {
			positions[j] = priority - (i - j)
		}
		positions[i] = priority
		start, previous = i+1, priority
	}
	if start == 0 {
		previous = -1
	}
	count := len(order) - start
	if previous > math.MaxInt-count {
		return nil, errSourceFileOrder
	}
	for i := start; i < len(order); i++ {
		positions[i] = previous + 1 + (i - start)
	}
	return positions, nil
}
