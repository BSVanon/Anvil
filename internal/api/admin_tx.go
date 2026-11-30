package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/txsource"
)

const maxAdminTxBatchBody = 2*txsource.BatchMaxBytes + 64<<10

var errAdminTxBatchTooLarge = errors.New("transaction batch is too large")

type adminTxStoppedResponse struct {
	Error   string               `json:"error"`
	Results []txsource.PutResult `json:"results"`
}

func (s *Server) adminTxWriter(w http.ResponseWriter) *txsource.FolderWriter {
	cfg := s.admin.cfg
	if cfg.TxFolder == "" {
		writeError(w, http.StatusConflict, "tx_folder is not configured")
		return nil
	}
	if err := txsource.CheckFolderWithinDataDir(cfg.TxFolder, cfg.DataDir); err != nil {
		writeError(w, http.StatusConflict, "tx_folder not writable by the node")
		return nil
	}
	var options []txsource.FolderWriterOption
	if s.admin.txSyncDir != nil {
		options = append(options, txsource.WithDirectorySync(s.admin.txSyncDir))
	}
	return txsource.NewFolderWriter(cfg.TxFolder, cfg.TxFolderMaxBytes, uint64(cfg.TxFolderMinFreeBytes), options...)
}

func (s *Server) takeAdminTxWriteSlot(w http.ResponseWriter) bool {
	select {
	case s.admin.txWriteSlot <- struct{}{}:
		return true
	default:
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusTooManyRequests, "tx write in progress")
		return false
	}
}

func (s *Server) releaseAdminTxWriteSlot() {
	<-s.admin.txWriteSlot
}

func (s *Server) reauthorizeAdminTx(w http.ResponseWriter, r *http.Request) bool {
	if hook := s.admin.beforeTxReauth; hook != nil {
		hook(r)
	}
	if s.operatorAuthorized(r) {
		return true
	}
	writeError(w, http.StatusForbidden, "forbidden")
	return false
}

func (s *Server) handleAdminTxPut(w http.ResponseWriter, r *http.Request) {
	if !s.takeAdminTxWriteSlot(w) {
		return
	}
	defer s.releaseAdminTxWriteSlot()
	r.Body = http.MaxBytesReader(w, r.Body, s.admin.cfg.TxFolderMaxBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeAdminTxBodyError(w, err)
		return
	}
	if !s.reauthorizeAdminTx(w, r) {
		return
	}
	writer := s.adminTxWriter(w)
	if writer == nil {
		return
	}
	results, err := writer.PutBatch([]txsource.PutItem{{TxID: r.PathValue("txid"), Raw: raw}}, nil)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "transaction folder unavailable")
		return
	}
	writeJSON(w, http.StatusOK, results[0])
}

func (s *Server) handleAdminTxPost(w http.ResponseWriter, r *http.Request) {
	if !s.takeAdminTxWriteSlot(w) {
		return
	}
	defer s.releaseAdminTxWriteSlot()
	items, err := decodeAdminTxBatch(w, r, s.admin.cfg.TxFolderMaxBytes)
	if err != nil {
		writeAdminTxBodyError(w, err)
		return
	}
	if !s.reauthorizeAdminTx(w, r) {
		return
	}
	writer := s.adminTxWriter(w)
	if writer == nil {
		return
	}
	results, err := writer.PutBatch(items, func() bool {
		if hook := s.admin.beforeTxStop; hook != nil {
			hook(r)
		}
		return !s.operatorAuthorized(r)
	})
	if errors.Is(err, txsource.ErrBatchStopped) {
		writeJSON(w, http.StatusForbidden, adminTxStoppedResponse{Error: "forbidden", Results: results})
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "transaction folder unavailable")
		return
	}
	writeJSON(w, http.StatusOK, results)
}

func (s *Server) handleAdminTxCheck(w http.ResponseWriter, r *http.Request) {
	writer := s.adminTxWriter(w)
	if writer == nil {
		return
	}
	result, err := writer.Check(r.PathValue("txid"))
	if errors.Is(err, txsource.ErrInvalidTxID) {
		writeError(w, http.StatusBadRequest, "invalid transaction id")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "transaction folder unavailable")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleAdminTxList(w http.ResponseWriter, r *http.Request) {
	writer := s.adminTxWriter(w)
	if writer == nil {
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 || value > txsource.BatchMaxItems {
			writeError(w, http.StatusBadRequest, "invalid transaction list limit")
			return
		}
		limit = value
	}
	entries, err := writer.List(r.URL.Query().Get("after"), limit)
	if errors.Is(err, txsource.ErrInvalidTxID) {
		writeError(w, http.StatusBadRequest, "invalid transaction id")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "transaction folder unavailable")
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func decodeAdminTxBatch(w http.ResponseWriter, r *http.Request, maxItemBytes int64) ([]txsource.PutItem, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminTxBatchBody)
	decoder := json.NewDecoder(r.Body)
	start, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if start != json.Delim('{') {
		return nil, errors.New("invalid transaction batch")
	}
	key, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if key != "txs" {
		return nil, errors.New("invalid transaction batch")
	}
	start, err = decoder.Token()
	if err != nil {
		return nil, err
	}
	if start != json.Delim('[') {
		return nil, errors.New("invalid transaction batch")
	}
	items := make([]txsource.PutItem, 0)
	var total int64
	for decoder.More() {
		if len(items) == txsource.BatchMaxItems {
			return nil, errAdminTxBatchTooLarge
		}
		var encoded string
		if err := decoder.Decode(&encoded); err != nil {
			return nil, err
		}
		if int64(hex.DecodedLen(len(encoded))) > int64(txsource.BatchMaxBytes)-total {
			return nil, errAdminTxBatchTooLarge
		}
		raw, err := hex.DecodeString(encoded)
		if err != nil {
			return nil, err
		}
		total += int64(len(raw))
		item := txsource.PutItem{Raw: raw}
		if int64(len(raw)) <= maxItemBytes {
			item.TxID = txsource.TxID(raw)
		}
		items = append(items, item)
	}
	end, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if end != json.Delim(']') || decoder.More() {
		return nil, errors.New("invalid transaction batch")
	}
	end, err = decoder.Token()
	if err != nil {
		return nil, err
	}
	if end != json.Delim('}') {
		return nil, errors.New("invalid transaction batch")
	}
	if _, err := decoder.Token(); err == nil {
		return nil, errors.New("trailing JSON")
	} else if err != io.EOF {
		return nil, err
	}
	return items, nil
}

func writeAdminTxBodyError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	if errors.Is(err, errAdminTxBatchTooLarge) {
		writeError(w, http.StatusBadRequest, "transaction batch is too large")
		return
	}
	writeError(w, http.StatusBadRequest, "invalid transaction batch")
}
