package plugins

// RuntimeGeneration identifies the current runtime for adapter caches. Bundle
// replacement advances it even when the package keeps the same version.
func (m *Manager) RuntimeGeneration(id string) (generation uint64, available bool) {
	if m == nil {
		return 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runtimeEpoch[id], !m.runtimeReplacing[id]
}
