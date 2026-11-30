package api

import "net/http"

func (s *Server) buildAdminMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/node", s.handleAdminNode)
	mux.HandleFunc("GET /admin/settings", s.handleAdminSettings)
	mux.HandleFunc("PATCH /admin/settings", s.handleAdminSettingsPatch)
	mux.HandleFunc("POST /admin/restart", s.handleAdminRestart)
	mux.HandleFunc("GET /admin/sites", s.handleAdminSites)
	mux.HandleFunc("POST /admin/sites", s.handleAdminSitesAdd)
	mux.HandleFunc("DELETE /admin/sites/{entry}", s.handleAdminSitesRemove)
	mux.HandleFunc("GET /admin/peers", s.handleAdminPeers)
	mux.HandleFunc("POST /admin/peers", s.handleAdminPeersAdd)
	mux.HandleFunc("DELETE /admin/peers", s.handleAdminPeersRemove)
	mux.HandleFunc("DELETE /admin/peers/{identity}", s.handleAdminPeersRemove)
	mux.HandleFunc("GET /admin/upgrade", s.handleAdminUpgrade)
	mux.HandleFunc("GET /admin/doctor", s.handleAdminDoctor)
	return mux
}
