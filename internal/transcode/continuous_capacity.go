package transcode

import "github.com/braedonsaunders/ether/internal/hoststat"

// continuousHostShare is the share of the CPU allowance continuous (Live TV)
// outputs may use together; the rest stays free for on-demand playback and
// the server itself.
const continuousHostShare = 0.6

func cpuCoresAllowed() float64 { return hoststat.CPUAllowance().Cores }

// ContinuousBudgetKnown reports whether every CPU limit behind ContinuousBudget
// could be read. Optional work must not be sized by a partial reading.
func (m *Manager) ContinuousBudgetKnown() bool { return hoststat.CPUAllowance().Complete }

// ContinuousBudget reports the CPU cores continuous outputs may use within
// this process's affinity and container quota, and whether a hardware video encoder takes their encode work.
func (m *Manager) ContinuousBudget() (cores float64, hardware bool) {
	hw := m.HWAccel()
	return hoststat.CPUAllowance().Cores * continuousHostShare, hw.Name != "" && hw.Name != AccelNone
}
