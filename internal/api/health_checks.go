package api

// HealthCheck is a named subsystem health probe; an empty result is healthy.
type HealthCheck struct {
	Name         string
	Check        func() string
	OperatorOnly bool
}

// RegisterHealthCheck adds a subsystem probe evaluated on every public status request.
func (s *Server) RegisterHealthCheck(name string, check func() string) {
	s.healthChecks = append(s.healthChecks, HealthCheck{Name: name, Check: check})
}

// RegisterOperatorHealthCheck adds a probe visible only through authenticated operator health.
func (s *Server) RegisterOperatorHealthCheck(name string, check func() string) {
	s.healthChecks = append(s.healthChecks, HealthCheck{Name: name, Check: check, OperatorOnly: true})
}
