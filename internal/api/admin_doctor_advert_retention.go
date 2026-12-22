package api

import "github.com/BSVanon/Anvil/internal/doctor"

func (s *Server) adminDoctorAdvertRetentionResults() []doctor.Result {
	cfg := s.admin.cfg
	if !cfg.TopicsEnabled {
		return nil
	}
	return doctor.DeclaredAdvertRetentionResults(cfg.TopicDir, cfg.TopicBoot, cfg.AdvertRetentionBootError)
}
