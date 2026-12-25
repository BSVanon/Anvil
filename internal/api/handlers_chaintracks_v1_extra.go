package api

import (
	"bytes"
	"encoding/hex"
	"net/http"
	"strconv"

	"github.com/libsv/go-p2p/wire"
)

// Chaintracks v1 completion routes. The canonical service
// (@bsv/wallet-toolbox ChaintracksService.js, startJsonRpcServer) answers each
// route in a {status:"success", value:...} envelope:
//
//	/getChain                value = "main" | "test"        (appGet('/getChain'))
//	/getInfo                 value = ChaintracksInfoApi     (appGet('/getInfo'))
//	/findChainTipHeaderHex   value = BlockHeader object     (appGet('/findChainTipHeaderHex'))
//	/findChainTipHashHex     value = display-order hash hex (appGet('/findChainTipHashHex'))
//	/getHeaders?height&count value = concatenated 80-byte wire headers as hex
//	                         (Chaintracks.getHeaders: asString(getHeadersUint8Array))
//
// The BlockHeader value is the same 8-field object the existing v1 routes
// emit (chaintracksHeaderFor). ChaintracksServiceClient (v1.x) passes every
// value through unchanged. Errors use the existing writeChaintracksError
// envelope. Mounted via openPublic like the other v1 routes.

// chaintracksInfo mirrors ChaintracksInfoApi (ChaintracksClientApi.d.ts).
type chaintracksInfo struct {
	Chain         string   `json:"chain"`
	HeightBulk    uint32   `json:"heightBulk"`
	HeightLive    uint32   `json:"heightLive"`
	Storage       string   `json:"storage"`
	BulkIngestors []string `json:"bulkIngestors"`
	LiveIngestors []string `json:"liveIngestors"`
	Packages      []string `json:"packages"`
}

func (s *Server) chaintracksTip(w http.ResponseWriter) (wire.BlockHeader, uint32, bool) {
	height := s.headerStore.Tip()
	raw, err := s.headerStore.HeaderAtHeight(height)
	if err != nil {
		writeChaintracksStoreError(w)
		return wire.BlockHeader{}, 0, false
	}
	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
		writeChaintracksStoreError(w)
		return wire.BlockHeader{}, 0, false
	}
	return hdr, height, true
}

// handleGetChain serves GET /getChain.
func (s *Server) handleGetChain(w http.ResponseWriter, _ *http.Request) {
	writeChaintracksValue(w, chaintracksV2Network())
}

// handleGetInfo serves GET /getInfo.
func (s *Server) handleGetInfo(w http.ResponseWriter, _ *http.Request) {
	tip := s.headerStore.Tip()
	writeChaintracksValue(w, chaintracksInfo{
		Chain:         chaintracksV2Network(),
		HeightBulk:    tip,
		HeightLive:    tip,
		Storage:       "anvil-header-store",
		BulkIngestors: []string{},
		LiveIngestors: []string{},
		Packages:      []string{},
	})
}

// handleFindChainTipHeaderHex serves GET /findChainTipHeaderHex.
func (s *Server) handleFindChainTipHeaderHex(w http.ResponseWriter, _ *http.Request) {
	hdr, height, ok := s.chaintracksTip(w)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeChaintracksValue(w, chaintracksHeaderFor(hdr, height))
}

// handleFindChainTipHashHex serves GET /findChainTipHashHex.
func (s *Server) handleFindChainTipHashHex(w http.ResponseWriter, _ *http.Request) {
	hdr, _, ok := s.chaintracksTip(w)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	hash := hdr.BlockHash()
	writeChaintracksValue(w, hash.String())
}

// handleGetHeadersHex serves GET /getHeaders?height=N&count=M. Like the
// canonical storage it truncates at the tip (zero headers past it, value ""),
// and it clamps count to chaintracksV2MaxHeadersRange, the same bound the v2
// /headers route uses.
func (s *Server) handleGetHeadersHex(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	height64, err := strconv.ParseUint(q.Get("height"), 10, 32)
	if err != nil {
		writeChaintracksError(w, http.StatusBadRequest, "height must be a non-negative integer")
		return
	}
	count64, err := strconv.ParseUint(q.Get("count"), 10, 32)
	if err != nil || count64 < 1 {
		writeChaintracksError(w, http.StatusBadRequest, "count must be a positive integer")
		return
	}
	count := uint32(count64)
	if count > chaintracksV2MaxHeadersRange {
		count = chaintracksV2MaxHeadersRange
	}
	raws, _, err := s.headerStore.RangeHeadersTruncated(uint32(height64), count)
	if err != nil {
		writeChaintracksStoreError(w)
		return
	}
	buf := make([]byte, 0, len(raws)*80)
	for _, raw := range raws {
		buf = append(buf, raw...)
	}
	writeChaintracksValue(w, hex.EncodeToString(buf))
}
