/*
Package api provides the REST API for the neutrino server.
*/
package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog"
	"github.com/gorilla/mux"

	"github.com/m0wer/neutrino-api/neutrino_server/internal/neutrino"
)

// UTXOLookupTimeout bounds the synchronous single-UTXO scan before the HTTP
// server write timeout expires.
const UTXOLookupTimeout = 25 * time.Second

// BatchUTXOLookupTimeout bounds one POST /v1/utxos/lookup scan, including the
// time spent waiting for the scan slot.
const BatchUTXOLookupTimeout = 180 * time.Second

// BatchUTXOLookupBodyLimit fits the maximum number of outpoints with
// maximum-length addresses plus JSON framing.
const BatchUTXOLookupBodyLimit = 256 << 10

// batchUTXOLookupQueue is how many batch lookups may wait for the single scan
// slot before new requests are rejected with 429.
const batchUTXOLookupQueue = 4

// writeTimeoutSlack covers a canceled scan finishing its current bounded peer
// query and the response being written.
const writeTimeoutSlack = 35 * time.Second

// WatchAddressRemovalBodyLimit leaves room for 1,000 maximum-length Bitcoin
// addresses plus JSON framing without allowing unbounded request allocation.
const WatchAddressRemovalBodyLimit = 128 << 10

// NodeInterface defines the interface for neutrino node operations.
type NodeInterface interface {
	GetStatus() neutrino.Status
	GetBlockHeader(height int32) (*wire.BlockHeader, error)
	GetBlockHash(height int32) (*chainhash.Hash, error)
	BroadcastTransaction(tx *wire.MsgTx) error
	GetUTXOs(addresses []string) ([]neutrino.UTXO, error)
	GetUTXO(ctx context.Context, txid string, vout uint32, address string, startHeight int32) (*neutrino.UTXOSpendReport, error)
	LookupUTXOs(ctx context.Context, startHeight int32, queries []neutrino.BatchUTXOQuery) (*neutrino.BatchUTXOReport, error)
	WatchAddress(address string) error
	RemoveWatchedAddresses(addresses []string) (neutrino.WatchAddressRemoval, error)
	StartRescan(startHeight int32, addresses []string, force bool) error
	IsRescanInProgress() bool
	RescanStatus() neutrino.RescanStatus

	// Mempool — return zero values when the tracker is disabled.
	GetMempoolUTXOs(addresses []string) []neutrino.MempoolUTXO
	GetMempoolSpend(txid string, vout uint32) (neutrino.MempoolSpend, bool)
	GetMempoolTx(txid string) (*wire.MsgTx, bool)
	MempoolStats() neutrino.MempoolStats

	// GetTxHistory returns confirmed watched-tx records above sinceHeight plus
	// current mempool entries. Empty when tx-history tracking is disabled.
	GetTxHistory(sinceHeight int32) (neutrino.TxHistoryResponse, error)
}

// Handler provides REST API endpoints for the neutrino node.
type Handler struct {
	node              NodeInterface
	logger            btclog.Logger
	version           string
	utxoLookupTimeout time.Duration

	batchLookupTimeout time.Duration
	batchLookupSlot    chan struct{}
	batchLookupPending atomic.Int32
}

// NewHandler creates a new API handler.
func NewHandler(node NodeInterface, logger btclog.Logger, version ...string) *Handler {
	resolvedVersion := ""
	if len(version) > 0 {
		resolvedVersion = version[0]
	}

	return &Handler{
		node:              node,
		logger:            logger,
		version:           resolvedVersion,
		utxoLookupTimeout: UTXOLookupTimeout,

		batchLookupTimeout: BatchUTXOLookupTimeout,
		batchLookupSlot:    make(chan struct{}, 1),
	}
}

// RegisterRoutes registers all API routes.
func (h *Handler) RegisterRoutes(r *mux.Router) {
	// Add request logging middleware.
	r.Use(h.loggingMiddleware)

	// Status
	r.HandleFunc("/v1/status", h.handleGetStatus).Methods("GET")
	r.HandleFunc("/v1/version", h.handleGetVersion).Methods("GET")

	// Block queries
	r.HandleFunc("/v1/block/{height}/header", h.handleGetBlockHeader).Methods("GET")
	r.HandleFunc("/v1/block/{height}/filter_header", h.handleGetFilterHeader).Methods("GET")

	// Transaction operations
	r.HandleFunc("/v1/transactions", h.handleGetTransactions).Methods("GET")
	r.HandleFunc("/v1/tx/{txid}", h.handleGetTransaction).Methods("GET")
	r.HandleFunc("/v1/tx/broadcast", h.handleBroadcastTransaction).Methods("POST")

	// UTXO operations
	r.HandleFunc("/v1/utxos", h.handleGetUTXOs).Methods("POST")
	r.HandleFunc("/v1/utxos/lookup", h.handleLookupUTXOs).Methods("POST")
	r.HandleFunc("/v1/utxo/{txid}/{vout}", h.handleGetUTXO).Methods("GET")

	// Watch operations
	r.HandleFunc("/v1/watch/address", h.handleWatchAddress).Methods("POST")
	r.HandleFunc("/v1/watch/addresses", h.handleRemoveWatchedAddresses).Methods("DELETE")
	r.HandleFunc("/v1/watch/outpoint", h.handleWatchOutpoint).Methods("POST")

	// Rescan
	r.HandleFunc("/v1/rescan", h.handleRescan).Methods("POST")
	r.HandleFunc("/v1/rescan/status", h.handleGetRescanStatus).Methods("GET")

	// Peers
	r.HandleFunc("/v1/peers", h.handleGetPeers).Methods("GET")
}

// statusRecorder wraps http.ResponseWriter to capture the status code.
type statusRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (rec *statusRecorder) WriteHeader(code int) {
	rec.statusCode = code
	rec.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (rec *statusRecorder) Unwrap() http.ResponseWriter {
	return rec.ResponseWriter
}

// loggingMiddleware logs every HTTP request with method, path, status, and duration.
func (h *Handler) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(rec, r)
		duration := time.Since(start)

		// Use Warn level for errors (4xx/5xx), Info for everything else.
		if rec.statusCode >= 400 {
			h.logger.Warnf("%s %s -> %d (%s)", r.Method, r.URL.Path, rec.statusCode, duration.Round(time.Millisecond))
		} else {
			h.logger.Infof("%s %s -> %d (%s)", r.Method, r.URL.Path, rec.statusCode, duration.Round(time.Millisecond))
		}
	})
}

// Response helpers

func (h *Handler) jsonResponse(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	if version := h.effectiveVersion(); version != "" {
		w.Header().Set("X-Neutrino-Version", version)
	}
	json.NewEncoder(w).Encode(data)
}

func (h *Handler) effectiveVersion() string {
	if h.version != "" {
		return h.version
	}

	status := h.node.GetStatus()
	return status.Version
}

func (h *Handler) errorResponse(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// Status endpoint
func (h *Handler) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	status := h.node.GetStatus()
	if status.Version == "" {
		status.Version = h.effectiveVersion()
	}
	h.jsonResponse(w, status)
}

// Version endpoint.
func (h *Handler) handleGetVersion(w http.ResponseWriter, r *http.Request) {
	h.jsonResponse(w, map[string]any{"version": h.effectiveVersion()})
}

// Block header endpoint
func (h *Handler) handleGetBlockHeader(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	heightStr := vars["height"]

	height, err := strconv.ParseInt(heightStr, 10, 32)
	if err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid height")
		return
	}

	header, err := h.node.GetBlockHeader(int32(height))
	if err != nil {
		h.errorResponse(w, http.StatusNotFound, err.Error())
		return
	}

	blockHash, _ := h.node.GetBlockHash(int32(height))

	h.jsonResponse(w, map[string]any{
		"hash":        blockHash.String(),
		"height":      height,
		"timestamp":   header.Timestamp.Unix(),
		"version":     header.Version,
		"prev_block":  header.PrevBlock.String(),
		"merkle_root": header.MerkleRoot.String(),
		"bits":        header.Bits,
		"nonce":       header.Nonce,
	})
}

// Filter header endpoint
func (h *Handler) handleGetFilterHeader(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	heightStr := vars["height"]

	height, err := strconv.ParseInt(heightStr, 10, 32)
	if err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid height")
		return
	}

	// Filter headers would come from the filter header store
	// This is a placeholder - full implementation needed
	h.jsonResponse(w, map[string]any{
		"height":        height,
		"filter_header": "",
	})
}

// Transaction endpoint
func (h *Handler) handleGetTransaction(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	txid := vars["txid"]

	// Mempool tracker holds the full tx for every watched unconfirmed
	// entry; serve those without needing a block download.
	if tx, ok := h.node.GetMempoolTx(txid); ok {
		var buf bytes.Buffer
		if err := tx.Serialize(&buf); err != nil {
			h.errorResponse(w, http.StatusInternalServerError, "failed to serialize transaction")
			return
		}
		h.jsonResponse(w, map[string]any{
			"txid":    txid,
			"hex":     hex.EncodeToString(buf.Bytes()),
			"mempool": true,
		})
		return
	}

	// Confirmed-tx lookup is unimplemented — neutrino doesn't store full
	// blocks/txs by default.
	h.errorResponse(w, http.StatusNotImplemented, "transaction lookup requires full block download")
}

// handleGetTransactions serves GET /v1/transactions?since_height=N.
//
// Returns confirmed watched-transaction records with height strictly above N
// (0 by default), plus every current mempool entry, each with raw hex. The
// response cursor is the highest confirmed height included (or the requested
// height when there were none), which the client passes back as since_height on
// the next poll for incremental enumeration.
func (h *Handler) handleGetTransactions(w http.ResponseWriter, r *http.Request) {
	sinceHeight := int32(0)
	if sh := r.URL.Query().Get("since_height"); sh != "" {
		parsed, err := strconv.ParseInt(sh, 10, 32)
		if err != nil || parsed < 0 {
			h.errorResponse(w, http.StatusBadRequest, "invalid since_height")
			return
		}
		sinceHeight = int32(parsed)
	}

	resp, err := h.node.GetTxHistory(sinceHeight)
	if err != nil {
		h.errorResponse(w, http.StatusInternalServerError, "failed to load transaction history")
		return
	}
	h.jsonResponse(w, resp)
}

// Broadcast transaction endpoint
func (h *Handler) handleBroadcastTransaction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TxHex string `json:"tx_hex"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}

	txBytes, err := hex.DecodeString(req.TxHex)
	if err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid transaction hex")
		return
	}

	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(txBytes)); err != nil {
		h.errorResponse(w, http.StatusBadRequest, "failed to deserialize transaction")
		return
	}

	if err := h.node.BroadcastTransaction(&tx); err != nil {
		h.errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	txid := tx.TxHash().String()
	h.logger.Infof("Broadcast transaction: %s", txid)

	h.jsonResponse(w, map[string]string{
		"txid": txid,
	})
}

// UTXOs endpoint
func (h *Handler) handleGetUTXOs(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Addresses      []string `json:"addresses"`
		IncludeMempool *bool    `json:"include_mempool,omitempty"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}

	utxos, err := h.node.GetUTXOs(req.Addresses)
	if err != nil {
		h.errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	// include_mempool defaults to true; clients opt out by sending false.
	includeMempool := true
	if req.IncludeMempool != nil {
		includeMempool = *req.IncludeMempool
	}

	if includeMempool {
		mempoolUTXOs := h.node.GetMempoolUTXOs(req.Addresses)
		// Drop confirmed UTXOs that the mempool tracker hasn't yet
		// evicted post-confirmation: a (txid,vout) appearing in both
		// sets is the confirmed copy. Keying on "txid:vout" preserves
		// the confirmed entry (Height>=1) over the mempool sentinel.
		seen := make(map[string]struct{}, len(utxos))
		for _, u := range utxos {
			seen[utxoKey(u.TxID, u.Vout)] = struct{}{}
		}
		for _, mu := range mempoolUTXOs {
			if _, ok := seen[utxoKey(mu.TxID, mu.Vout)]; ok {
				continue
			}
			utxos = append(utxos, neutrino.UTXO{
				TxID:         mu.TxID,
				Vout:         mu.Vout,
				Value:        mu.Value,
				Address:      mu.Address,
				ScriptPubKey: mu.ScriptPubKey,
				Height:       0, // mempool sentinel
			})
		}
	}

	h.jsonResponse(w, map[string]any{
		"utxos": utxos,
	})
}

// utxoKey builds the dedup key used when merging confirmed and mempool UTXOs.
func utxoKey(txid string, vout uint32) string {
	return txid + ":" + strconv.FormatUint(uint64(vout), 10)
}

// UTXO lookup endpoint
func (h *Handler) handleGetUTXO(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	txid := vars["txid"]
	voutStr := vars["vout"]

	vout, err := strconv.ParseUint(voutStr, 10, 32)
	if err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid vout")
		return
	}

	// Required address query parameter (needed for compact block filter matching)
	address := r.URL.Query().Get("address")
	if address == "" {
		h.errorResponse(w, http.StatusBadRequest, "address parameter is required")
		return
	}

	// Optional start_height query parameter
	startHeight := int32(0)
	if sh := r.URL.Query().Get("start_height"); sh != "" {
		if parsed, err := strconv.ParseInt(sh, 10, 32); err == nil {
			startHeight = int32(parsed)
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.utxoLookupTimeout)
	defer cancel()

	report, err := h.node.GetUTXO(ctx, txid, uint32(vout), address, startHeight)
	if err != nil {
		h.lookupErrorResponse(w, err)
		return
	}

	// include_mempool defaults to true; clients opt out with ?include_mempool=false.
	includeMempool := true
	if v := r.URL.Query().Get("include_mempool"); v != "" {
		if parsed, perr := strconv.ParseBool(v); perr == nil {
			includeMempool = parsed
		}
	}

	// If the UTXO is reported unspent on-chain but a mempool spend exists,
	// surface it via dedicated mempool fields without overwriting confirmed
	// state. Confirmed-spend wins over mempool-spend.
	if includeMempool && report.Unspent {
		if spend, ok := h.node.GetMempoolSpend(txid, uint32(vout)); ok {
			h.jsonResponse(w, map[string]any{
				"unspent":                  report.Unspent,
				"value":                    report.Value,
				"scriptpubkey":             report.ScriptPubKey,
				"block_height":             report.BlockHeight,
				"mempool_spending_txid":    spend.SpendingTxID,
				"mempool_spending_input":   spend.InputIndex,
				"mempool_spend_first_seen": spend.FirstSeen,
			})
			return
		}
	}

	h.jsonResponse(w, report)
}

// lookupErrorResponse maps typed UTXO lookup errors to HTTP status codes.
func (h *Handler) lookupErrorResponse(w http.ResponseWriter, err error) {
	var notFoundErr *neutrino.NotFoundError
	var badRequestErr *neutrino.BadRequestError
	var unavailableErr *neutrino.UnavailableError
	var budgetErr *neutrino.ScanBudgetError

	if errors.Is(err, context.DeadlineExceeded) {
		h.errorResponse(w, http.StatusGatewayTimeout, "UTXO lookup timed out")
	} else if errors.As(err, &budgetErr) {
		h.errorResponse(w, http.StatusUnprocessableEntity, err.Error())
	} else if errors.As(err, &unavailableErr) {
		h.errorResponse(w, http.StatusServiceUnavailable, err.Error())
	} else if errors.As(err, &notFoundErr) {
		h.errorResponse(w, http.StatusNotFound, err.Error())
	} else if errors.As(err, &badRequestErr) {
		h.errorResponse(w, http.StatusBadRequest, err.Error())
	} else {
		h.errorResponse(w, http.StatusInternalServerError, err.Error())
	}
}

// Batch UTXO lookup endpoint. One compact filter pass answers every outpoint;
// scans run one at a time and a short queue waits for the slot.
func (h *Handler) handleLookupUTXOs(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, BatchUTXOLookupBodyLimit)
	var req struct {
		StartHeight    *int32                    `json:"start_height"`
		Outpoints      []neutrino.BatchUTXOQuery `json:"outpoints"`
		IncludeMempool *bool                     `json:"include_mempool,omitempty"`
	}
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.StartHeight == nil {
		h.errorResponse(w, http.StatusBadRequest, "start_height is required")
		return
	}

	if h.batchLookupPending.Add(1) > batchUTXOLookupQueue+1 {
		h.batchLookupPending.Add(-1)
		w.Header().Set("Retry-After", strconv.Itoa(int(h.batchLookupTimeout/time.Second)/2))
		h.errorResponse(w, http.StatusTooManyRequests, "batch UTXO lookup queue is full")
		return
	}
	defer h.batchLookupPending.Add(-1)

	if err := http.NewResponseController(w).SetWriteDeadline(
		time.Now().Add(h.batchLookupTimeout + writeTimeoutSlack)); err != nil {
		h.logger.Warnf("Batch UTXO lookup: cannot extend write deadline: %v", err)
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.batchLookupTimeout)
	defer cancel()

	select {
	case h.batchLookupSlot <- struct{}{}:
	case <-ctx.Done():
		h.lookupErrorResponse(w, ctx.Err())
		return
	}

	// The scan owns the slot until it actually exits. Filter reads are not
	// context-aware, so a canceled scan may outlive this request; the next
	// batch waits for it instead of running alongside.
	type outcome struct {
		report *neutrino.BatchUTXOReport
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() { <-h.batchLookupSlot }()
		report, err := h.node.LookupUTXOs(ctx, *req.StartHeight, req.Outpoints)
		done <- outcome{report: report, err: err}
	}()
	var res outcome
	select {
	case res = <-done:
	case <-ctx.Done():
		select {
		case res = <-done:
		default:
			h.lookupErrorResponse(w, ctx.Err())
			return
		}
	}
	report, err := res.report, res.err
	if err != nil {
		h.lookupErrorResponse(w, err)
		return
	}

	if req.IncludeMempool == nil || *req.IncludeMempool {
		for i := range report.Results {
			result := &report.Results[i]
			if result.Status != neutrino.BatchUTXOUnspent {
				continue
			}
			if spend, ok := h.node.GetMempoolSpend(strings.ToLower(result.TxID), result.Vout); ok {
				inputIndex := int(spend.InputIndex)
				result.MempoolSpendingTxID = spend.SpendingTxID
				result.MempoolSpendingInput = &inputIndex
				result.MempoolSpendFirstSeen = spend.FirstSeen
			}
		}
	}

	h.jsonResponse(w, report)
}

// Watch address endpoint
func (h *Handler) handleWatchAddress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Address string `json:"address"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := h.node.WatchAddress(req.Address); err != nil {
		h.errorResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	h.jsonResponse(w, map[string]string{
		"status": "ok",
	})
}

// Remove watched addresses endpoint.
func (h *Handler) handleRemoveWatchedAddresses(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Addresses []string `json:"addresses"`
	}

	r.Body = http.MaxBytesReader(w, r.Body, WatchAddressRemovalBodyLimit)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.Addresses) == 0 {
		h.errorResponse(w, http.StatusBadRequest, neutrino.ErrWatchedAddressRemovalEmpty.Error())
		return
	}
	if len(req.Addresses) > neutrino.MaxWatchedAddressRemovalBatch {
		h.errorResponse(w, http.StatusBadRequest, neutrino.ErrWatchedAddressRemovalTooLarge.Error())
		return
	}

	removal, err := h.node.RemoveWatchedAddresses(req.Addresses)
	if err != nil {
		if errors.Is(err, neutrino.ErrRescanBusy) {
			h.errorResponse(w, http.StatusConflict, err.Error())
			return
		}
		h.errorResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	h.jsonResponse(w, struct {
		Status string `json:"status"`
		neutrino.WatchAddressRemoval
	}{
		Status:              "ok",
		WatchAddressRemoval: removal,
	})
}

// Watch outpoint endpoint
func (h *Handler) handleWatchOutpoint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TxID string `json:"txid"`
		Vout uint32 `json:"vout"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Store outpoint for watching
	// Full implementation would track this and notify on spend
	h.jsonResponse(w, map[string]string{
		"status": "ok",
	})
}

// Rescan endpoint
func (h *Handler) handleRescan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		StartHeight int32    `json:"start_height"`
		Addresses   []string `json:"addresses"`
		Force       bool     `json:"force"`
		Outpoints   []struct {
			TxID string `json:"txid"`
			Vout uint32 `json:"vout"`
		} `json:"outpoints"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.errorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}

	h.logger.Infof("Rescan requested: start_height=%d, addresses=%d, outpoints=%d, force=%t",
		req.StartHeight, len(req.Addresses), len(req.Outpoints), req.Force)

	// Admission is synchronous: the in-progress flag is already set when this
	// returns, so clients can poll /v1/rescan/status without racing startup.
	// The scan itself runs in the background inside the node.
	if err := h.node.StartRescan(req.StartHeight, req.Addresses, req.Force); err != nil {
		if errors.Is(err, neutrino.ErrRescanBusy) {
			h.errorResponse(w, http.StatusConflict, err.Error())
			return
		}
		h.errorResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	h.jsonResponse(w, map[string]string{
		"status": "started",
	})
}

// Rescan status endpoint
func (h *Handler) handleGetRescanStatus(w http.ResponseWriter, r *http.Request) {
	nodeStatus := h.node.GetStatus()
	status := h.node.RescanStatus()
	h.jsonResponse(w, map[string]any{
		"in_progress":            status.InProgress,
		"last_started":           status.LastStarted,
		"last_finished":          status.LastFinished,
		"last_start_height":      status.LastStartHeight,
		"last_scanned_tip":       status.LastScannedTip,
		"last_error":             status.LastError,
		"force_rescan_supported": true,
		"watched_addresses":      nodeStatus.WatchedAddresses,
		"server_version":         h.effectiveVersion(),
	})
}

// Peers endpoint
func (h *Handler) handleGetPeers(w http.ResponseWriter, r *http.Request) {
	status := h.node.GetStatus()

	h.jsonResponse(w, map[string]any{
		"peers": []any{}, // Would list connected peers
		"count": status.Peers,
	})
}
