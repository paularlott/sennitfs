package chunkd

import "time"

// meterFor is how long rates are taken over at least.
const meterFor = 4 * time.Second

// meter makes rates of counters. Only one goroutine uses it.
type meter struct {
	at  time.Time
	was []uint64
	now []float64
}

// add takes what the counters are at, and returns how much they went up a second
// lately. One that is lower than before began at zero again.
func (m *meter) add(at time.Time, n ...uint64) []float64 {
	d := at.Sub(m.at)
	switch {
	case m.was == nil:
		m.now = make([]float64, len(n))
	case d < meterFor:
		return m.now
	default:
		m.now = make([]float64, len(n))
		for i := range n {
			by := n[i]
			if by >= m.was[i] {
				by -= m.was[i]
			}
			m.now[i] = float64(by) / d.Seconds()
		}
	}
	m.at, m.was = at, n
	return m.now
}
