package githost

import "time"

// SetRequestTimeout shortens the per-request bound, so a test sees it fire.
func (m *Memory) SetRequestTimeout(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestTimeout = d
}

// SetRequestTimeout shortens the per-request bound, so a test sees it fire.
func (l *Local) SetRequestTimeout(d time.Duration) { l.requestTimeout = d }
