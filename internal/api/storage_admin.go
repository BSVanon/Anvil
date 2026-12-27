package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/storage"
)

// storageAdminFile is one GET /admin/storage/files entry: every stored file,
// expired ones flagged, with the uploader's identity key.
type storageAdminFile struct {
	ObjectID   string `json:"object_id"`
	UhrpURL    string `json:"uhrpUrl"`
	Size       int64  `json:"size"`
	MimeType   string `json:"mime_type"`
	ExpiryTime int64  `json:"expiryTime"`
	Expired    bool   `json:"expired"`
	Uploader   string `json:"uploader"`
	Created    int64  `json:"created"`
}

// handleAdminStorage answers GET /admin/storage, the capacity read `anvil
// storage status` prints: the settings, the bytes used and reserved, the
// free disk and the file count. With storage off it reports the settings and
// the free disk. listing is whether this node will mint UHRP adverts for its
// files: it lists them, as decided at boot (ServerConfig.StorageUnlisted),
// and has an advertiser (wallet, overlay submit path, HTTPS public URL).
func (s *Server) handleAdminStorage(w http.ResponseWriter, r *http.Request) {
	state := s.storageInstalled()
	var response struct {
		storage.Status
		Allow   string `json:"allow,omitempty"`
		Listing bool   `json:"listing"`
	}
	response.Listing = !s.storageUnlisted && state.advertiser != nil
	if state.active() {
		response.Status = state.store.Status()
		response.Draining = state.drainingState()
		response.DrainingReason = state.drainingReason()
	} else {
		response.Status = storage.StatusWithoutStore(state.opts)
	}
	// Open is implicit in the capacity response for existing clients.
	if mode := s.storageAllowMode(); mode != config.AllowOpen {
		response.Allow = mode
	}
	writeJSON(w, http.StatusOK, response)
}

// handleAdminStorageFiles answers GET /admin/storage/files: every stored file,
// the list GET /list gives the operator, with expired files included and
// flagged. truncated reports a list cut at the answer bound.
func (s *Server) handleAdminStorageFiles(w http.ResponseWriter, r *http.Request) {
	store := s.storageStore()
	if store == nil {
		writeStorageDisabled(w)
		return
	}
	objects, truncated, err := store.List("", true, maxStorageListed)
	if err != nil {
		s.storageInternalError(w, "ERR_LIST", "admin list", err)
		return
	}
	now := store.Options().Now()
	files := make([]storageAdminFile, 0, len(objects))
	for _, obj := range objects {
		uhrpURL, err := storageUHRPURL(obj.Hash)
		if err != nil {
			s.storageInternalError(w, "ERR_LIST", "admin list", err)
			return
		}
		files = append(files, storageAdminFile{
			ObjectID: obj.ID, UhrpURL: uhrpURL, Size: obj.Size, MimeType: obj.MimeType,
			ExpiryTime: obj.Expiry, Expired: obj.Expired(now), Uploader: obj.Uploader, Created: obj.Created,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "files": files, "truncated": truncated})
}

// adminDoctorStorageResults are the storage prerequisite and capacity checks.
func (s *Server) adminDoctorStorageResults() []doctor.Result {
	state := s.storageInstalled()
	store := s.storageStore()
	if store == nil {
		return nil
	}
	publicStatus := doctor.StatusOK
	if storage.ValidatePublicURL(s.publicURL) != nil {
		publicStatus = doctor.StatusWarn
	}
	blocklistStatus := doctor.StatusOK
	if store.BlocklistHealth() != nil {
		blocklistStatus = doctor.StatusFail
	}
	results := []doctor.Result{
		{ID: "storage.public_url_missing", Status: publicStatus},
		{ID: "storage.blocklist", Status: blocklistStatus},
		// A price of 0 is the operator's explicit subsidy: noted, never a warning.
		{ID: "storage.price_zero", Status: doctor.StatusOK, Fields: map[string]any{
			"price_per_gb_month_sats": store.Options().PricePerGBMonthSats,
		}},
	}
	st := store.Status()
	// reason is present only while draining: the doctor schema refuses an
	// empty string, which would turn a healthy check into an invalid result.
	drainFields := map[string]any{"files": st.FileCount, "last_expiry": st.LastExpiry, "allow": s.storageAllowMode()}
	if reason := state.drainingReason(); reason != "" {
		drainFields["reason"] = reason
	}
	results = append(results, doctor.Result{ID: "storage.draining", Status: doctor.StatusOK, Fields: drainFields})
	if st.FreeDisk == nil {
		return results
	}
	free := *st.FreeDisk
	freeLeft := max(free-st.Reserved, 0) // free space less what reservations will still write
	capStatus := doctor.StatusOK
	if st.CapExceedsDisk() {
		capStatus = doctor.StatusWarn
	}
	floorStatus := doctor.StatusOK
	if st.FloorReached() {
		floorStatus = doctor.StatusWarn
	}
	return append(results,
		doctor.Result{ID: "storage.cap_exceeds_disk", Status: capStatus, Fields: map[string]any{
			"max_bytes": st.MaxBytes, "limit_bytes": addStorageBytes(free, st.Used),
		}},
		doctor.Result{ID: "storage.floor_reached", Status: floorStatus, Fields: map[string]any{
			"free_bytes": freeLeft, "floor_bytes": st.Floor,
		}},
	)
}

// addStorageBytes adds two non-negative byte counts, saturating.
func addStorageBytes(a, b int64) int64 {
	if sum := a + b; sum >= a {
		return sum
	}
	return int64(^uint64(0) >> 1)
}
