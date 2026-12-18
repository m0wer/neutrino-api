package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/gcs/builder"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// MaxBatchUTXOLookupOutpoints bounds the outpoints accepted by one batch lookup.
const MaxBatchUTXOLookupOutpoints = 1000

// batchMatchedBlockBudget bounds full block downloads per batch lookup. Each
// outpoint legitimately matches its creation and spend blocks; the remainder
// absorbs BIP158 false positives (about one per script per 784931 blocks) and
// scripts that receive a few more payments.
func batchMatchedBlockBudget(scripts int) int {
	return 4*scripts + 256
}

// batchBlockFetchWindow bounds full blocks downloaded concurrently, and held
// in memory ahead of in-order processing, by one batch lookup.
const batchBlockFetchWindow = 8

// BatchUTXOQuery identifies one output to look up. Address is required because
// compact block filters match scripts, not outpoints.
type BatchUTXOQuery struct {
	TxID    string `json:"txid"`
	Vout    uint32 `json:"vout"`
	Address string `json:"address"`
}

// BatchUTXOStatus is the chain conclusion for one queried output.
type BatchUTXOStatus string

// Batch lookup statuses. ScriptMismatch means the output was observed and its
// script differs from the queried address.
const (
	BatchUTXOUnspent        BatchUTXOStatus = "unspent"
	BatchUTXOSpent          BatchUTXOStatus = "spent"
	BatchUTXONotFound       BatchUTXOStatus = "not_found"
	BatchUTXOScriptMismatch BatchUTXOStatus = "script_mismatch"
)

// BatchUTXOResult is the conclusion for one query, in request order.
type BatchUTXOResult struct {
	TxID           string          `json:"txid"`
	Vout           uint32          `json:"vout"`
	Address        string          `json:"address"`
	Status         BatchUTXOStatus `json:"status"`
	Value          *int64          `json:"value,omitempty"`
	ScriptPubKey   string          `json:"scriptpubkey,omitempty"`
	BlockHeight    uint32          `json:"block_height,omitempty"`
	SpendingTxID   string          `json:"spending_txid,omitempty"`
	SpendingInput  *uint32         `json:"spending_input,omitempty"`
	SpendingHeight uint32          `json:"spending_height,omitempty"`

	MempoolSpendingTxID   string `json:"mempool_spending_txid,omitempty"`
	MempoolSpendingInput  *int   `json:"mempool_spending_input,omitempty"`
	MempoolSpendFirstSeen int64  `json:"mempool_spend_first_seen,omitempty"`
}

// BatchUTXOReport certifies every result against the chain from StartHeight
// through the block TipHash at TipHeight.
type BatchUTXOReport struct {
	StartHeight int32             `json:"start_height"`
	TipHeight   int32             `json:"tip_height"`
	TipHash     string            `json:"tip_hash"`
	Results     []BatchUTXOResult `json:"results"`
}

type batchQuery struct {
	BatchUTXOQuery
	outpoint wire.OutPoint
	pkScript []byte
}

type batchOutpointState struct {
	found          bool
	height         int32
	txOut          *wire.TxOut
	spendingTxID   string
	spendingInput  uint32
	spendingHeight int32
}

// LookupUTXOs reports creation and spend state for many outputs with one
// compact filter pass over [startHeight, tip]. It reads chain data only and
// never changes watched addresses, the UTXO set, or rescan coverage.
func (n *Node) LookupUTXOs(
	ctx context.Context, startHeight int32, queries []BatchUTXOQuery,
) (*BatchUTXOReport, error) {
	if n.chainService == nil {
		return nil, errors.New("chain service not initialized")
	}
	return n.lookupUTXOsWithSource(ctx, startHeight, queries, chainServiceUTXOScanSource{
		chainService: n.chainService,
	}, computeFilterWorkerCount(runtime.GOMAXPROCS(0)))
}

func (n *Node) lookupUTXOsWithSource(
	ctx context.Context, startHeight int32, queries []BatchUTXOQuery,
	source utxoScanSource, workers int,
) (*BatchUTXOReport, error) {
	parsed, scripts, err := n.parseBatchQueries(startHeight, queries)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	endHeight, err := source.BestBlock()
	if err != nil {
		return nil, NewUnavailableError("chain tip", -1, err)
	}
	tipHash, err := source.GetBlockHash(int64(endHeight))
	if err != nil || tipHash == nil {
		return nil, NewUnavailableError("block hash", endHeight, err)
	}
	if startHeight > endHeight {
		return nil, NewBadRequestError(fmt.Sprintf(
			"start_height %d is above the chain tip %d", startHeight, endHeight))
	}
	scanSource := newConsistentScanSource(source, endHeight, *tipHash)

	n.logger.Infof("Batch UTXO lookup: %d outpoints, %d scripts, heights %d..%d",
		len(parsed), len(scripts), startHeight, endHeight)

	scanStart := time.Now()
	matched, err := matchFilterRange(ctx, scanSource, startHeight, endHeight, scripts, workers)
	if err != nil {
		return nil, err
	}
	n.logger.Infof("Batch UTXO lookup: %d filter matches in %s",
		len(matched), time.Since(scanStart).Round(time.Millisecond))
	if budget := batchMatchedBlockBudget(len(scripts)); len(matched) > budget {
		return nil, &ScanBudgetError{Matched: len(matched), Budget: budget}
	}

	states, err := scanMatchedBlocks(ctx, scanSource, matched, parsed)
	if err != nil {
		return nil, err
	}

	if err := scanSource.validate(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, NewUnavailableError("chain validation", endHeight, err)
	}
	n.logger.Infof("Batch UTXO lookup: finished in %s", time.Since(scanStart).Round(time.Millisecond))

	report := &BatchUTXOReport{
		StartHeight: startHeight,
		TipHeight:   endHeight,
		TipHash:     tipHash.String(),
		Results:     make([]BatchUTXOResult, len(parsed)),
	}
	for i, query := range parsed {
		report.Results[i] = batchResult(query, states[query.outpoint])
	}
	return report, nil
}

func (n *Node) parseBatchQueries(
	startHeight int32, queries []BatchUTXOQuery,
) ([]batchQuery, [][]byte, error) {
	if len(queries) == 0 {
		return nil, nil, NewBadRequestError("outpoints must not be empty")
	}
	if len(queries) > MaxBatchUTXOLookupOutpoints {
		return nil, nil, NewBadRequestError(
			"too many outpoints: maximum is " + strconv.Itoa(MaxBatchUTXOLookupOutpoints))
	}
	if startHeight < 0 {
		return nil, nil, NewBadRequestError("start_height must not be negative")
	}

	parsed := make([]batchQuery, len(queries))
	scripts := make([][]byte, 0, len(queries))
	seenScripts := make(map[string]struct{}, len(queries))
	for i, query := range queries {
		txHash, err := chainhash.NewHashFromStr(query.TxID)
		if err != nil || len(query.TxID) != chainhash.MaxHashStringSize {
			return nil, nil, NewBadRequestError(fmt.Sprintf("outpoints[%d]: invalid txid", i))
		}
		if query.Address == "" {
			return nil, nil, NewBadRequestError(fmt.Sprintf("outpoints[%d]: address is required", i))
		}
		addr, err := btcaddress.DecodeAddress(query.Address, n.chainParams)
		if err != nil || !addr.IsForNet(n.chainParams) {
			return nil, nil, NewBadRequestError(fmt.Sprintf("outpoints[%d]: invalid address", i))
		}
		pkScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			return nil, nil, NewBadRequestError(fmt.Sprintf("outpoints[%d]: unsupported address", i))
		}
		parsed[i] = batchQuery{
			BatchUTXOQuery: query,
			outpoint:       wire.OutPoint{Hash: *txHash, Index: query.Vout},
			pkScript:       pkScript,
		}
		key := hex.EncodeToString(pkScript)
		if _, ok := seenScripts[key]; !ok {
			seenScripts[key] = struct{}{}
			scripts = append(scripts, pkScript)
		}
	}
	return parsed, scripts, nil
}

// matchFilterRange returns the ascending heights in [start, end] whose regular
// compact filter matches any script. Every height must be read successfully;
// all workers have exited when it returns.
func matchFilterRange(
	ctx context.Context, source utxoScanSource, start, end int32, scripts [][]byte, workers int,
) ([]int32, error) {
	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	type filterResult struct {
		height  int32
		matched bool
		err     error
	}
	jobs := make(chan int32, workers*4)
	results := make(chan filterResult, workers*4)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for height := range jobs {
				if ctx.Err() != nil {
					continue
				}
				matched, err := matchFilterAt(source, height, scripts)
				results <- filterResult{height: height, matched: matched, err: err}
			}
		}()
	}
	go func() {
		defer func() {
			close(jobs)
			wg.Wait()
			close(results)
		}()
		for height := start; height <= end; height++ {
			select {
			case <-ctx.Done():
				return
			case jobs <- height:
			}
		}
	}()

	var matched []int32
	var scanErr error
	for res := range results {
		if res.err != nil && scanErr == nil {
			scanErr = res.err
			cancel()
		}
		if res.matched {
			matched = append(matched, res.height)
		}
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if scanErr != nil {
		return nil, scanErr
	}
	slices.Sort(matched)
	return matched, nil
}

func matchFilterAt(source utxoScanSource, height int32, scripts [][]byte) (bool, error) {
	blockHash, err := source.GetBlockHash(int64(height))
	if err != nil || blockHash == nil {
		return false, NewUnavailableError("block hash", height, err)
	}
	filter, err := source.GetCFilter(*blockHash)
	if err != nil || filter == nil {
		return false, NewUnavailableError("compact filter", height, err)
	}
	matched, err := filter.MatchAny(builder.DeriveKey(blockHash), scripts)
	if err != nil {
		return false, NewUnavailableError("compact filter", height, err)
	}
	return matched, nil
}

// scanMatchedBlocks walks matched blocks in height order and records creation
// and the first spend of each queried outpoint. Within a block, transactions are
// processed in order so an output created and spent in the same block is seen
// as spent. Downloads run ahead of processing within a bounded window, and all
// of them have finished when it returns.
func scanMatchedBlocks(
	ctx context.Context, source utxoScanSource, heights []int32, queries []batchQuery,
) (map[wire.OutPoint]*batchOutpointState, error) {
	states := make(map[wire.OutPoint]*batchOutpointState, len(queries))
	byTxID := make(map[chainhash.Hash][]uint32)
	for _, query := range queries {
		if _, ok := states[query.outpoint]; ok {
			continue
		}
		states[query.outpoint] = &batchOutpointState{}
		byTxID[query.outpoint.Hash] = append(byTxID[query.outpoint.Hash], query.outpoint.Index)
	}

	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	type fetchedBlock struct {
		block *btcutil.Block
		err   error
	}
	fetched := make([]chan fetchedBlock, len(heights))
	for i := range fetched {
		fetched[i] = make(chan fetchedBlock, 1)
	}
	window := make(chan struct{}, batchBlockFetchWindow)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i, height := range heights {
			select {
			case <-ctx.Done():
				return
			case window <- struct{}{}:
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				block, err := fetchBlockAt(source, height)
				fetched[i] <- fetchedBlock{block: block, err: err}
			}()
		}
	}()

	for i, height := range heights {
		var result fetchedBlock
		select {
		case <-ctx.Done():
			return nil, parent.Err()
		case result = <-fetched[i]:
		}
		<-window
		if err := parent.Err(); err != nil {
			return nil, err
		}
		if result.err != nil {
			return nil, result.err
		}

		for _, tx := range result.block.Transactions() {
			msgTx := tx.MsgTx()
			for _, vout := range byTxID[*tx.Hash()] {
				state := states[wire.OutPoint{Hash: *tx.Hash(), Index: vout}]
				if state.found || int(vout) >= len(msgTx.TxOut) {
					continue
				}
				state.found = true
				state.height = height
				state.txOut = msgTx.TxOut[vout]
			}
			for inputIdx, txIn := range msgTx.TxIn {
				state, ok := states[txIn.PreviousOutPoint]
				if !ok || !state.found || state.spendingTxID != "" {
					continue
				}
				state.spendingTxID = tx.Hash().String()
				state.spendingInput = uint32(inputIdx)
				state.spendingHeight = height
			}
		}
	}
	return states, nil
}

func fetchBlockAt(source utxoScanSource, height int32) (*btcutil.Block, error) {
	blockHash, err := source.GetBlockHash(int64(height))
	if err != nil || blockHash == nil {
		return nil, NewUnavailableError("block hash", height, err)
	}
	block, err := source.GetBlock(*blockHash)
	if err != nil || block == nil {
		return nil, NewUnavailableError("block", height, err)
	}
	return block, nil
}

func batchResult(query batchQuery, state *batchOutpointState) BatchUTXOResult {
	result := BatchUTXOResult{TxID: query.TxID, Vout: query.Vout, Address: query.Address}
	switch {
	case !state.found:
		result.Status = BatchUTXONotFound
	case !bytes.Equal(state.txOut.PkScript, query.pkScript):
		result.Status = BatchUTXOScriptMismatch
	case state.spendingTxID != "":
		result.Status = BatchUTXOSpent
		result.BlockHeight = uint32(state.height)
		result.SpendingTxID = state.spendingTxID
		spendingInput := state.spendingInput
		result.SpendingInput = &spendingInput
		result.SpendingHeight = uint32(state.spendingHeight)
	default:
		result.Status = BatchUTXOUnspent
		value := state.txOut.Value
		result.Value = &value
		result.ScriptPubKey = hex.EncodeToString(state.txOut.PkScript)
		result.BlockHeight = uint32(state.height)
	}
	return result
}
