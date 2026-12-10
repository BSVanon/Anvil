package api

import "net/http"

const storageDrainingDescription = "This node is not taking new files or renewals."

func (state *storageState) active() bool {
	return state.store != nil && (!state.disabledWithFiles || state.store.FileCount() > 0)
}

func (state *storageState) drainingState() bool {
	return state.active() && (state.disabledWithFiles || state.draining.Load())
}

func (state *storageState) drainingReason() string {
	if !state.drainingState() {
		return ""
	}
	if state.disabledWithFiles {
		return "disabled_with_files"
	}
	return "setting"
}

func (s *Server) storageDraining() bool { return s.storageInstalled().drainingState() }

func (s *Server) setStorageDraining(draining bool) {
	state := s.storageInstalled()
	if state.store != nil {
		state.draining.Store(draining)
	}
}

func writeStorageDraining(w http.ResponseWriter, status int) {
	writeCodedError(w, status, "ERR_STORAGE_DRAINING", storageDrainingDescription)
}
