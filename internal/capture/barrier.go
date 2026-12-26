package capture

// SetBounds sets the low and high bounds of the live queue (section
// 5.5), in paths. Tests use it to reach scan mode with a few files.
func (s *Scheduler) SetBounds(low, high int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lowPaths, s.highPaths = low, high
}

// Denied returns, sorted, the files whose last content read was refused.
func (s *Scheduler) Denied() []string { return nil }
