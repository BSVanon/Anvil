package api

import "github.com/BSVanon/Anvil/internal/doctor"

// adminDoctorWatchResults reads the background observation for the operator.
func (s *Server) adminDoctorWatchResults() []doctor.Result {
	if read := s.admin.cfg.WatchDoctor; read != nil {
		return read()
	}
	return nil
}
