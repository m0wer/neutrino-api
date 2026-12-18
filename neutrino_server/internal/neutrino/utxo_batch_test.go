package neutrino

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/gcs"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog"
)

// batchTestChain is an in-memory chain whose filters contain every output
// script and every spent prevout script, like BIP158 basic filters.
type batchTestChain struct {
	hashes  []chainhash.Hash
	blocks  map[chainhash.Hash]*btcutil.Block
	filters map[chainhash.Hash]*gcs.Filter

	blockFetches atomic.Int32
	mu           sync.Mutex
	hashHook     func(height int64, hash *chainhash.Hash) (*chainhash.Hash, error)
	filterHook   func(height int32) error
	blockHook    func(height int32) error
}

func batchTestHash(height int32, salt byte) chainhash.Hash {
	var hash chainhash.Hash
	binary.LittleEndian.PutUint32(hash[:], uint32(height))
	hash[31] = salt
	return hash
}

func newBatchTestChain(t *testing.T, tip int32, txsAt map[int32][]*wire.MsgTx) *batchTestChain {
	t.Helper()

	chain := &batchTestChain{
		blocks:  make(map[chainhash.Hash]*btcutil.Block),
		filters: make(map[chainhash.Hash]*gcs.Filter),
	}
	scripts := make(map[wire.OutPoint][]byte)
	for height := int32(0); height <= tip; height++ {
		hash := batchTestHash(height, 0xbb)
		chain.hashes = append(chain.hashes, hash)
		block := newRescanTestBlock(txsAt[height]...)
		elements := [][]byte{hash[:4]}
		for _, tx := range txsAt[height] {
			for _, txIn := range tx.TxIn {
				if script, ok := scripts[txIn.PreviousOutPoint]; ok {
					elements = append(elements, script)
				}
			}
			for vout, txOut := range tx.TxOut {
				scripts[wire.OutPoint{Hash: tx.TxHash(), Index: uint32(vout)}] = txOut.PkScript
				elements = append(elements, txOut.PkScript)
			}
		}
		chain.blocks[hash] = block
		chain.filters[hash] = newRescanTestFilter(t, &hash, elements)
	}
	return chain
}

func (c *batchTestChain) BestBlock() (int32, error) {
	return int32(len(c.hashes) - 1), nil
}

func (c *batchTestChain) GetBlockHash(height int64) (*chainhash.Hash, error) {
	if height < 0 || height >= int64(len(c.hashes)) {
		return nil, errors.New("height out of range")
	}
	hash := c.hashes[height]
	c.mu.Lock()
	hook := c.hashHook
	c.mu.Unlock()
	if hook != nil {
		return hook(height, &hash)
	}
	return &hash, nil
}

func (c *batchTestChain) GetCFilter(blockHash chainhash.Hash) (*gcs.Filter, error) {
	if c.filterHook != nil {
		if err := c.filterHook(int32(binary.LittleEndian.Uint32(blockHash[:]))); err != nil {
			return nil, err
		}
	}
	return c.filters[blockHash], nil
}

func (c *batchTestChain) GetBlock(blockHash chainhash.Hash) (*btcutil.Block, error) {
	c.blockFetches.Add(1)
	if c.blockHook != nil {
		if err := c.blockHook(int32(binary.LittleEndian.Uint32(blockHash[:]))); err != nil {
			return nil, err
		}
	}
	return c.blocks[blockHash], nil
}

func batchTestAddress(t *testing.T, seed byte) (string, []byte) {
	t.Helper()

	addr, err := btcaddress.NewAddressWitnessScriptHash(
		[]byte(strings.Repeat(string(rune(seed)), 32)), &chaincfg.RegressionNetParams)
	if err != nil {
		t.Fatalf("NewAddressWitnessScriptHash() error: %v", err)
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatalf("PayToAddrScript() error: %v", err)
	}
	return addr.String(), script
}

func batchTestTx(inputs []wire.OutPoint, outputs ...[]byte) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	for _, input := range inputs {
		tx.AddTxIn(wire.NewTxIn(&input, nil, nil))
	}
	if len(inputs) == 0 {
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: uint32(len(outputs))}, []byte{byte(len(outputs))}, nil))
	}
	for i, script := range outputs {
		tx.AddTxOut(wire.NewTxOut(int64(1_000_000*(i+1)), script))
	}
	return tx
}

func newBatchTestNode() *Node {
	return &Node{chainParams: &chaincfg.RegressionNetParams, logger: btclog.Disabled}
}

func TestLookupUTXOsReportsEveryStatusInRequestOrder(t *testing.T) {
	bondAddr, bondScript := batchTestAddress(t, 'a')
	otherAddr, otherScript := batchTestAddress(t, 'b')
	spentAddr, spentScript := batchTestAddress(t, 'c')
	sameBlockAddr, sameBlockScript := batchTestAddress(t, 'd')

	funding := batchTestTx(nil, otherScript, bondScript)
	spentFunding := batchTestTx(nil, spentScript)
	sameBlockFunding := batchTestTx(nil, sameBlockScript)
	spend := batchTestTx([]wire.OutPoint{
		{Hash: spentFunding.TxHash(), Index: 0},
		{Hash: sameBlockFunding.TxHash(), Index: 0},
	}, otherScript)
	chain := newBatchTestChain(t, 40, map[int32][]*wire.MsgTx{
		5:  {funding, spentFunding},
		30: {sameBlockFunding, spend},
	})

	queries := []BatchUTXOQuery{
		{TxID: funding.TxHash().String(), Vout: 1, Address: bondAddr},
		{TxID: spentFunding.TxHash().String(), Vout: 0, Address: spentAddr},
		{TxID: funding.TxHash().String(), Vout: 1, Address: otherAddr},
		{TxID: strings.Repeat("ab", 32), Vout: 0, Address: bondAddr},
		{TxID: funding.TxHash().String(), Vout: 7, Address: bondAddr},
		{TxID: sameBlockFunding.TxHash().String(), Vout: 0, Address: sameBlockAddr},
	}
	report, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 0, queries, chain, 3)
	if err != nil {
		t.Fatalf("lookupUTXOsWithSource() error: %v", err)
	}

	if report.TipHeight != 40 || report.TipHash != chain.hashes[40].String() || report.StartHeight != 0 {
		t.Fatalf("unexpected report range: %+v", report)
	}
	want := []BatchUTXOStatus{
		BatchUTXOUnspent, BatchUTXOSpent, BatchUTXOScriptMismatch,
		BatchUTXONotFound, BatchUTXONotFound, BatchUTXOSpent,
	}
	for i, result := range report.Results {
		if result.TxID != queries[i].TxID || result.Vout != queries[i].Vout || result.Address != queries[i].Address {
			t.Fatalf("result %d does not echo its query: %+v", i, result)
		}
		if result.Status != want[i] {
			t.Errorf("result %d status = %q, want %q", i, result.Status, want[i])
		}
	}
	unspent := report.Results[0]
	if unspent.Value == nil || *unspent.Value != 2_000_000 || unspent.BlockHeight != 5 || unspent.ScriptPubKey == "" {
		t.Errorf("unexpected unspent result: %+v", unspent)
	}
	spent := report.Results[1]
	if spent.SpendingTxID != spend.TxHash().String() || spent.SpendingHeight != 30 ||
		spent.SpendingInput == nil || *spent.SpendingInput != 0 || spent.BlockHeight != 5 {
		t.Errorf("unexpected spent result: %+v", spent)
	}
	if sameBlock := report.Results[5]; sameBlock.SpendingInput == nil || *sameBlock.SpendingInput != 1 {
		t.Errorf("same-block spend input = %+v, want 1", sameBlock.SpendingInput)
	}
}

func TestLookupUTXOsMissesOutputsBeforeStartHeight(t *testing.T) {
	addr, script := batchTestAddress(t, 'a')
	funding := batchTestTx(nil, script)
	chain := newBatchTestChain(t, 20, map[int32][]*wire.MsgTx{5: {funding}})
	query := []BatchUTXOQuery{{TxID: funding.TxHash().String(), Address: addr}}

	for start, want := range map[int32]BatchUTXOStatus{5: BatchUTXOUnspent, 6: BatchUTXONotFound} {
		report, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), start, query, chain, 2)
		if err != nil {
			t.Fatalf("start %d: error: %v", start, err)
		}
		if report.Results[0].Status != want {
			t.Errorf("start %d: status = %q, want %q", start, report.Results[0].Status, want)
		}
	}
}

func TestLookupUTXOsFetchesOnlyMatchedBlocks(t *testing.T) {
	addr, script := batchTestAddress(t, 'a')
	funding := batchTestTx(nil, script)
	chain := newBatchTestChain(t, 200, map[int32][]*wire.MsgTx{150: {funding}})

	_, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 0,
		[]BatchUTXOQuery{{TxID: funding.TxHash().String(), Address: addr}}, chain, 4)
	if err != nil {
		t.Fatalf("lookupUTXOsWithSource() error: %v", err)
	}
	if fetches := chain.blockFetches.Load(); fetches != 1 {
		t.Fatalf("block fetches = %d, want 1", fetches)
	}
}

func TestLookupUTXOsRejectsInvalidRequests(t *testing.T) {
	addr, _ := batchTestAddress(t, 'a')
	txid := strings.Repeat("ab", 32)
	tooMany := make([]BatchUTXOQuery, MaxBatchUTXOLookupOutpoints+1)
	for i := range tooMany {
		tooMany[i] = BatchUTXOQuery{TxID: txid, Address: addr}
	}
	mainnetAddr := "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"

	tests := map[string]struct {
		start   int32
		queries []BatchUTXOQuery
	}{
		"empty":          {queries: nil},
		"too many":       {queries: tooMany},
		"negative start": {start: -1, queries: []BatchUTXOQuery{{TxID: txid, Address: addr}}},
		"short txid":     {queries: []BatchUTXOQuery{{TxID: "ab", Address: addr}}},
		"missing addr":   {queries: []BatchUTXOQuery{{TxID: txid}}},
		"wrong network":  {queries: []BatchUTXOQuery{{TxID: txid, Address: mainnetAddr}}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			chain := newBatchTestChain(t, 2, nil)
			_, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), tt.start, tt.queries, chain, 2)
			var badRequest *BadRequestError
			if !errors.As(err, &badRequest) {
				t.Fatalf("expected BadRequestError, got %v", err)
			}
		})
	}
}

func TestLookupUTXOsRejectsStartAboveTip(t *testing.T) {
	addr, _ := batchTestAddress(t, 'a')
	chain := newBatchTestChain(t, 10, nil)
	_, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 11,
		[]BatchUTXOQuery{{TxID: strings.Repeat("ab", 32), Address: addr}}, chain, 2)
	var badRequest *BadRequestError
	if !errors.As(err, &badRequest) {
		t.Fatalf("expected BadRequestError, got %v", err)
	}
}

func TestLookupUTXOsPrefersDeadlineOverFilterFailure(t *testing.T) {
	addr, _ := batchTestAddress(t, 'a')
	chain := newBatchTestChain(t, 200, nil)
	ctx, cancel := context.WithCancel(context.Background())
	var reads atomic.Int32
	chain.filterHook = func(int32) error {
		if reads.Add(1) >= 10 {
			cancel()
			return errors.New("query aborted")
		}
		return nil
	}

	_, err := newBatchTestNode().lookupUTXOsWithSource(ctx, 0,
		[]BatchUTXOQuery{{TxID: strings.Repeat("ab", 32), Address: addr}}, chain, 4)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestBatchUTXOResultKeepsZeroValue(t *testing.T) {
	addr, script := batchTestAddress(t, 'a')
	funding := wire.NewMsgTx(2)
	funding.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 9}, []byte{9}, nil))
	funding.AddTxOut(wire.NewTxOut(0, script))
	chain := newBatchTestChain(t, 5, map[int32][]*wire.MsgTx{3: {funding}})

	report, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 0,
		[]BatchUTXOQuery{{TxID: funding.TxHash().String(), Address: addr}}, chain, 2)
	if err != nil {
		t.Fatalf("lookupUTXOsWithSource() error: %v", err)
	}
	data, err := json.Marshal(report.Results[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"value":0`) {
		t.Fatalf("zero-value unspent output lost its value: %s", data)
	}
}

func TestLookupUTXOsFailsClosedOnUnavailableFilter(t *testing.T) {
	addr, _ := batchTestAddress(t, 'a')
	chain := newBatchTestChain(t, 50, nil)
	chain.filterHook = func(height int32) error {
		if height == 17 {
			return errors.New("peer did not provide filter")
		}
		return nil
	}

	report, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 0,
		[]BatchUTXOQuery{{TxID: strings.Repeat("ab", 32), Address: addr}}, chain, 4)
	var unavailable *UnavailableError
	if report != nil || !errors.As(err, &unavailable) || unavailable.Resource != "compact filter" {
		t.Fatalf("expected compact filter UnavailableError and no report, got %v, %v", report, err)
	}
}

func TestLookupUTXOsRejectsChainChangeDuringScan(t *testing.T) {
	addr, _ := batchTestAddress(t, 'a')
	chain := newBatchTestChain(t, 30, nil)
	var calls atomic.Int32
	chain.hashHook = func(height int64, hash *chainhash.Hash) (*chainhash.Hash, error) {
		if height == 10 && calls.Add(1) > 1 {
			replaced := batchTestHash(10, 0xcc)
			return &replaced, nil
		}
		return hash, nil
	}

	report, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 0,
		[]BatchUTXOQuery{{TxID: strings.Repeat("ab", 32), Address: addr}}, chain, 2)
	var unavailable *UnavailableError
	if report != nil || !errors.As(err, &unavailable) || unavailable.Resource != "chain validation" {
		t.Fatalf("expected chain validation UnavailableError for a negative-only batch, got %v, %v", report, err)
	}
}

func TestLookupUTXOsStopsOnCancellation(t *testing.T) {
	addr, _ := batchTestAddress(t, 'a')
	chain := newBatchTestChain(t, 500, nil)
	ctx, cancel := context.WithCancel(context.Background())
	var filters atomic.Int32
	chain.filterHook = func(int32) error {
		if filters.Add(1) == 20 {
			cancel()
		}
		return nil
	}

	_, err := newBatchTestNode().lookupUTXOsWithSource(ctx, 0,
		[]BatchUTXOQuery{{TxID: strings.Repeat("ab", 32), Address: addr}}, chain, 4)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if read := filters.Load(); read > 100 {
		t.Fatalf("scan kept reading filters after cancellation: %d", read)
	}
}

func TestLookupUTXOsEnforcesMatchedBlockBudget(t *testing.T) {
	addr, script := batchTestAddress(t, 'a')
	busy := make(map[int32][]*wire.MsgTx)
	for height := int32(1); height <= int32(batchMatchedBlockBudget(1))+1; height++ {
		busy[height] = []*wire.MsgTx{batchTestTx(nil, script, []byte{byte(height), byte(height >> 8)})}
	}
	chain := newBatchTestChain(t, int32(len(busy))+1, busy)

	_, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 0,
		[]BatchUTXOQuery{{TxID: strings.Repeat("ab", 32), Address: addr}}, chain, 4)
	var budget *ScanBudgetError
	if !errors.As(err, &budget) || budget.Budget != batchMatchedBlockBudget(1) {
		t.Fatalf("expected ScanBudgetError, got %v", err)
	}
	if fetches := chain.blockFetches.Load(); fetches != 0 {
		t.Fatalf("budget check ran after %d block fetches", fetches)
	}
}

func TestGetStatusReportsPrefetchProgressOnlyWhenKnown(t *testing.T) {
	node := &Node{prefetchLastHeight: -1}
	if status := node.GetStatus(); !status.UTXOBatchLookup ||
		status.FilterPrefetchStart != nil || status.FilterPrefetchHeight != nil {
		t.Fatalf("unexpected status before prefetch: %+v", status)
	}

	node.prefetchStartKnown = true
	node.prefetchStartHeight = 1000
	node.prefetchLastHeight = 999
	if status := node.GetStatus(); status.FilterPrefetchStart == nil ||
		*status.FilterPrefetchStart != 1000 || status.FilterPrefetchHeight != nil {
		t.Fatalf("unexpected status at prefetch start: %+v", status)
	}

	node.prefetchLastHeight = 5000
	if status := node.GetStatus(); status.FilterPrefetchHeight == nil || *status.FilterPrefetchHeight != 5000 {
		t.Fatalf("unexpected status during prefetch: %+v", status)
	}
}

func TestLookupUTXOsProcessesConcurrentBlockDownloadsInHeightOrder(t *testing.T) {
	addr, script := batchTestAddress(t, 'a')
	txsAt := make(map[int32][]*wire.MsgTx)
	prev := batchTestTx(nil, script)
	txsAt[1] = []*wire.MsgTx{prev}
	first := prev
	for height := int32(2); height <= 30; height++ {
		next := batchTestTx([]wire.OutPoint{{Hash: prev.TxHash(), Index: 0}}, script)
		txsAt[height] = []*wire.MsgTx{next}
		prev = next
	}
	chain := newBatchTestChain(t, 31, txsAt)
	var active, peak atomic.Int32
	chain.blockHook = func(height int32) error {
		now := active.Add(1)
		defer active.Add(-1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		time.Sleep(time.Duration(40-height) * time.Millisecond)
		return nil
	}

	report, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 0, []BatchUTXOQuery{
		{TxID: first.TxHash().String(), Address: addr},
		{TxID: prev.TxHash().String(), Address: addr},
	}, chain, 4)
	if err != nil {
		t.Fatalf("lookupUTXOsWithSource() error: %v", err)
	}
	if got := report.Results[0]; got.Status != BatchUTXOSpent || got.SpendingHeight != 2 {
		t.Errorf("first output = %+v, want spent at height 2", got)
	}
	if got := report.Results[1]; got.Status != BatchUTXOUnspent || got.BlockHeight != 30 {
		t.Errorf("last output = %+v, want unspent at height 30", got)
	}
	if p := peak.Load(); p < 2 || p > batchBlockFetchWindow {
		t.Errorf("peak concurrent block downloads = %d, want 2..%d", p, batchBlockFetchWindow)
	}
}

func TestLookupUTXOsFailsClosedOnUnavailableBlock(t *testing.T) {
	addr, script := batchTestAddress(t, 'a')
	txsAt := make(map[int32][]*wire.MsgTx)
	for height := int32(1); height <= 20; height++ {
		txsAt[height] = []*wire.MsgTx{batchTestTx(nil, script, []byte{byte(height)})}
	}
	chain := newBatchTestChain(t, 21, txsAt)
	chain.blockHook = func(height int32) error {
		if height == 12 {
			return errors.New("peer timed out")
		}
		return nil
	}

	report, err := newBatchTestNode().lookupUTXOsWithSource(context.Background(), 0,
		[]BatchUTXOQuery{{TxID: txsAt[3][0].TxHash().String(), Address: addr}}, chain, 4)
	var unavailable *UnavailableError
	if report != nil || !errors.As(err, &unavailable) || unavailable.Resource != "block" {
		t.Fatalf("expected block UnavailableError and no report, got %v, %v", report, err)
	}
}
