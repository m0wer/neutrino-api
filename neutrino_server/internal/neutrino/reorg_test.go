package neutrino

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/gcs"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// reorgTestChain is a fake chain whose blocks can be swapped to model a reorg
// that happens between two scans.
type reorgTestChain struct {
	t       *testing.T
	addr    address.Address
	tip     int32
	hashes  map[int32]chainhash.Hash
	blocks  map[chainhash.Hash]*btcutil.Block
	filters map[chainhash.Hash]*gcs.Filter
}

func newReorgTestChain(t *testing.T, addr address.Address) *reorgTestChain {
	return &reorgTestChain{
		t:       t,
		addr:    addr,
		hashes:  make(map[int32]chainhash.Hash),
		blocks:  make(map[chainhash.Hash]*btcutil.Block),
		filters: make(map[chainhash.Hash]*gcs.Filter),
	}
}

// setBlock connects a block at height. A block with transactions gets a
// filter matching the watched script (its outputs or spent prevouts);
// otherwise the filter matches nothing watched.
func (c *reorgTestChain) setBlock(height int32, id byte, txs ...*wire.MsgTx) chainhash.Hash {
	c.t.Helper()
	blockHash := chainhash.Hash{id}
	c.hashes[height] = blockHash
	c.blocks[blockHash] = newRescanTestBlock(txs...)
	if len(txs) > 0 {
		c.filters[blockHash] = newRescanMatchingFilter(c.t, &blockHash, c.addr)
	} else {
		c.filters[blockHash] = newRescanTestFilter(c.t, &blockHash, [][]byte{[]byte("unrelated script")})
	}
	c.tip = max(c.tip, height)
	return blockHash
}

func (c *reorgTestChain) disconnectAbove(height int32) {
	for h := range c.hashes {
		if h > height {
			delete(c.hashes, h)
		}
	}
	c.tip = height
}

func (c *reorgTestChain) source() *fakeRescanSource {
	return &fakeRescanSource{
		endHeight: c.tip,
		getBlockHash: func(height int64) (*chainhash.Hash, error) {
			blockHash, ok := c.hashes[int32(height)]
			if !ok {
				return nil, fmt.Errorf("no block at height %d", height)
			}
			return &blockHash, nil
		},
		getCFilter: func(blockHash chainhash.Hash) (*gcs.Filter, error) {
			return c.filters[blockHash], nil
		},
		getBlock: func(blockHash chainhash.Hash) (*btcutil.Block, error) {
			return c.blocks[blockHash], nil
		},
	}
}

// autoSyncJob mirrors the job an auto-sync pass runs after a new block.
func autoSyncJob(mgr *RescanManager) *rescanJob {
	return &rescanJob{
		startHeight:    mgr.GetRescanStatus().LastScannedTip + 1,
		addrs:          mgr.watchedAddressList(),
		updateCoverage: true,
	}
}

func spendAndReceiveTx(t *testing.T, addr address.Address, spentTxID string, value int64) *wire.MsgTx {
	t.Helper()
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatalf("PayToAddrScript() error: %v", err)
	}
	prevHash, err := chainhash.NewHashFromStr(spentTxID)
	if err != nil {
		t.Fatalf("NewHashFromStr() error: %v", err)
	}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(prevHash, 0), nil, nil))
	tx.AddTxOut(wire.NewTxOut(value, script))
	return tx
}

// newReorgTestManager returns a manager covering heights 1..5 of chain,
// watching one confirmed UTXO created at height 3.
func newReorgTestManager(t *testing.T) (*RescanManager, *StateStore, *reorgTestChain, UTXO) {
	t.Helper()
	mgr, store, addr := newRescanTestManager(t)
	chain := newReorgTestChain(t, addr)
	for height := int32(1); height <= 5; height++ {
		chain.setBlock(height, byte(height))
	}
	fifth := chain.hashes[5]
	txid := strings.Repeat("0a", chainhash.HashSize)
	utxo := UTXO{
		TxID: txid, Vout: 0, Value: 50_000, Address: rescanTestAddress, Height: 3,
		VerifiedTipHeight: 5, VerifiedTipHash: fifth.String(),
	}
	mgr.utxoSet = map[string]UTXO{txid + ":0": utxo}
	mgr.scanAnchors = []scanAnchor{{Height: 5, Hash: fifth.String()}}
	mgr.spentJournal = make(map[string]spentRecord)
	return mgr, store, chain, utxo
}

func outpointKey(utxo UTXO) string {
	return fmt.Sprintf("%s:%d", utxo.TxID, utxo.Vout)
}

// TestReorgAtScannedTipRescansReplacementBlock covers a block replaced at an
// already-scanned height: the replacement spends a watched UTXO, and the next
// incremental scan must not resume above it.
func TestReorgAtScannedTipRescansReplacementBlock(t *testing.T) {
	mgr, store, chain, watched := newReorgTestManager(t)
	chain.setBlock(6, 0x60) // stale block without the spend
	if err := mgr.runRescanJobWithSource(autoSyncJob(mgr), chain.source()); err != nil {
		t.Fatalf("scan of stale block: %v", err)
	}

	spend := spendAndReceiveTx(t, chain.addr, watched.TxID, 40_000)
	replacement := chain.setBlock(6, 0x61, spend)
	tip := chain.setBlock(7, 0x70)
	if err := mgr.runRescanJobWithSource(autoSyncJob(mgr), chain.source()); err != nil {
		t.Fatalf("scan after reorg: %v", err)
	}

	if _, exists := mgr.utxoSet[outpointKey(watched)]; exists {
		t.Fatal("UTXO spent in the replacement block is still reported unspent")
	}
	received := spend.TxHash().String() + ":0"
	got, exists := mgr.utxoSet[received]
	if !exists || got.Height != 6 || got.VerifiedTipHeight != 7 || got.VerifiedTipHash != tip.String() {
		t.Fatalf("output from the replacement block = %+v (exists=%v)", got, exists)
	}
	assertRescanCoverage(t, mgr, store, 7, 1)
	if last := mgr.scanAnchors[len(mgr.scanAnchors)-2]; last.Height != 6 || last.Hash != replacement.String() {
		t.Fatalf("anchor at 6 = %+v, want replacement %s", last, replacement)
	}
}

// TestReorgRestoresOrphanedSpendAndDropsOrphanedReceive covers a spend and a
// receive that only existed in a block a reorg removed.
func TestReorgRestoresOrphanedSpendAndDropsOrphanedReceive(t *testing.T) {
	mgr, store, chain, watched := newReorgTestManager(t)
	mgr.SetTxHistoryEnabled(true)
	spend := spendAndReceiveTx(t, chain.addr, watched.TxID, 40_000)
	chain.setBlock(6, 0x60, spend)
	if err := mgr.runRescanJobWithSource(autoSyncJob(mgr), chain.source()); err != nil {
		t.Fatalf("scan of orphaned block: %v", err)
	}
	orphanedReceive := spend.TxHash().String() + ":0"
	if _, exists := mgr.utxoSet[orphanedReceive]; !exists {
		t.Fatal("setup: spend block was not applied")
	}

	chain.setBlock(6, 0x61)
	tip := chain.setBlock(7, 0x70)
	if err := mgr.runRescanJobWithSource(autoSyncJob(mgr), chain.source()); err != nil {
		t.Fatalf("scan after reorg: %v", err)
	}

	if _, exists := mgr.utxoSet[orphanedReceive]; exists {
		t.Fatal("output created only in an orphaned block is still reported")
	}
	restored, exists := mgr.utxoSet[outpointKey(watched)]
	if !exists {
		t.Fatal("UTXO spent only in an orphaned block was not restored")
	}
	if restored.VerifiedTipHeight != 7 || restored.VerifiedTipHash != tip.String() {
		t.Fatalf("restored UTXO provenance = (%d, %s), want (7, %s)",
			restored.VerifiedTipHeight, restored.VerifiedTipHash, tip)
	}
	if len(mgr.spentJournal) != 0 {
		t.Fatalf("spent journal kept orphaned records: %+v", mgr.spentJournal)
	}
	assertRescanCoverage(t, mgr, store, 7, 1)
	history, err := store.LoadTxHistorySince(0)
	if err != nil {
		t.Fatalf("LoadTxHistorySince() error: %v", err)
	}
	if len(history) != 0 {
		t.Fatalf("tx history kept a record from an orphaned block: %+v", history)
	}

	// Persisted state must match memory so a restart cannot resurrect it.
	persisted, err := store.LoadUTXOSet()
	if err != nil {
		t.Fatalf("LoadUTXOSet() error: %v", err)
	}
	if _, exists := persisted[orphanedReceive]; exists || len(persisted) != 1 {
		t.Fatalf("persisted UTXO set = %+v", persisted)
	}
	anchors, journal, err := store.LoadReorgState()
	if err != nil {
		t.Fatalf("LoadReorgState() error: %v", err)
	}
	if len(anchors) != len(mgr.scanAnchors) || len(journal) != 0 {
		t.Fatalf("persisted reorg state = (%+v, %+v)", anchors, journal)
	}
}

// TestReorgShorterChainRewindsInsteadOfFailing covers a tip that was
// disconnected without a replacement yet.
func TestReorgShorterChainRewindsInsteadOfFailing(t *testing.T) {
	mgr, store, chain, watched := newReorgTestManager(t)
	spend := spendAndReceiveTx(t, chain.addr, watched.TxID, 40_000)
	chain.setBlock(6, 0x60, spend)
	if err := mgr.runRescanJobWithSource(autoSyncJob(mgr), chain.source()); err != nil {
		t.Fatalf("scan of orphaned block: %v", err)
	}

	chain.disconnectAbove(5)
	job := autoSyncJob(mgr)
	if err := mgr.runRescanJobWithSource(job, chain.source()); err != nil {
		t.Fatalf("scan after disconnect: %v", err)
	}
	if _, exists := mgr.utxoSet[outpointKey(watched)]; !exists {
		t.Fatal("UTXO spent only in a disconnected block was not restored")
	}
	if len(mgr.utxoSet) != 1 {
		t.Fatalf("UTXO set = %+v, want only the restored UTXO", mgr.utxoSet)
	}
	assertRescanCoverage(t, mgr, store, 5, 1)
}

func TestReorgDetectionDataUnavailableFailsClosed(t *testing.T) {
	mgr, store, chain, watched := newReorgTestManager(t)
	source := chain.source()
	source.getBlockHash = func(int64) (*chainhash.Hash, error) {
		return nil, errors.New("header read failed")
	}
	err := mgr.runRescanJobWithSource(autoSyncJob(mgr), source)
	if err == nil || !strings.Contains(err.Error(), "reorg check block hash unavailable") {
		t.Fatalf("runRescanJobWithSource() error = %v, want reorg check failure", err)
	}
	assertRescanCoverage(t, mgr, store, 5, 1)
	if _, exists := mgr.utxoSet[outpointKey(watched)]; !exists {
		t.Fatal("failed reorg check mutated the UTXO set")
	}
}

func TestDetectScanReorg(t *testing.T) {
	hashA := chainhash.Hash{0xa}
	hashB := chainhash.Hash{0xb}
	hashC := chainhash.Hash{0xc}
	canonical := map[int64]chainhash.Hash{4: hashA, 5: hashB, 6: hashC}
	source := &fakeRescanSource{
		getBlockHash: func(height int64) (*chainhash.Hash, error) {
			blockHash, ok := canonical[height]
			if !ok {
				return nil, fmt.Errorf("no block at height %d", height)
			}
			return &blockHash, nil
		},
	}
	stale := chainhash.Hash{0xee}

	tests := []struct {
		name    string
		anchors []scanAnchor
		best    int32
		want    *reorgRewind
	}{
		{name: "no anchors from older versions", anchors: nil, best: 6, want: nil},
		{
			name:    "newest anchor canonical",
			anchors: []scanAnchor{{4, hashA.String()}, {5, hashB.String()}},
			best:    6,
			want:    nil,
		},
		{
			name:    "replaced tip",
			anchors: []scanAnchor{{4, hashA.String()}, {5, stale.String()}},
			best:    6,
			want:    &reorgRewind{forkHeight: 4, forkHash: hashA.String()},
		},
		{
			name:    "disconnected tip",
			anchors: []scanAnchor{{5, hashB.String()}, {6, hashC.String()}},
			best:    5,
			want:    &reorgRewind{forkHeight: 5, forkHash: hashB.String()},
		},
		{
			name:    "deeper than retained anchors",
			anchors: []scanAnchor{{5, stale.String()}},
			best:    6,
			want:    &reorgRewind{forkHeight: 1},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := detectScanReorg(test.anchors, test.best, 2, source)
			if err != nil {
				t.Fatalf("detectScanReorg() error: %v", err)
			}
			if (got == nil) != (test.want == nil) || (got != nil && *got != *test.want) {
				t.Fatalf("detectScanReorg() = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestMergeScanAnchorsKeepsNewestWindow(t *testing.T) {
	observed := make(map[int32]chainhash.Hash)
	for height := int32(1); height <= maxScanAnchors+10; height++ {
		observed[height] = chainhash.Hash{byte(height)}
	}
	existing := []scanAnchor{{Height: 1, Hash: "old"}, {Height: 5, Hash: "replaced"}}

	merged := mergeScanAnchors(existing, observed, 5, maxScanAnchors+10)
	if len(merged) != maxScanAnchors {
		t.Fatalf("len(merged) = %d, want %d", len(merged), maxScanAnchors)
	}
	if merged[0].Height != 11 || merged[len(merged)-1].Height != maxScanAnchors+10 {
		t.Fatalf("merged window = %d..%d", merged[0].Height, merged[len(merged)-1].Height)
	}
	for i := 1; i < len(merged); i++ {
		if merged[i].Height != merged[i-1].Height+1 {
			t.Fatalf("merged anchors are not contiguous at %d", i)
		}
	}
}

func TestReorgStateRemovedWithWatchedAddress(t *testing.T) {
	mgr, store, _, watched := newReorgTestManager(t)
	mgr.spentJournal[outpointKey(watched)] = spentRecord{UTXO: watched, SpentHeight: 6}
	if err := store.SaveReorgState(mgr.scanAnchors, mgr.spentJournal); err != nil {
		t.Fatalf("SaveReorgState() error: %v", err)
	}
	if err := store.SaveWatchedAddr(rescanTestAddress); err != nil {
		t.Fatalf("SaveWatchedAddr() error: %v", err)
	}

	if _, err := mgr.RemoveWatchedAddresses([]string{rescanTestAddress}); err != nil {
		t.Fatalf("RemoveWatchedAddresses() error: %v", err)
	}
	if len(mgr.spentJournal) != 0 {
		t.Fatalf("in-memory spent journal kept removed address: %+v", mgr.spentJournal)
	}
	_, journal, err := store.LoadReorgState()
	if err != nil {
		t.Fatalf("LoadReorgState() error: %v", err)
	}
	if len(journal) != 0 {
		t.Fatalf("persisted spent journal kept removed address: %+v", journal)
	}
}

// TestUpgradedStoreWithoutAnchorsBackfillsWithoutRescan covers state written
// by versions before reorg detection: missing anchors must not trigger a
// rescan of covered blocks, and the next incremental scan records anchors.
func TestUpgradedStoreWithoutAnchorsBackfillsWithoutRescan(t *testing.T) {
	mgr, store, chain, watched := newReorgTestManager(t)
	mgr.scanAnchors = nil
	source := chain.source()
	chain.setBlock(6, 0x60)
	source.endHeight = 6
	getCFilter := source.getCFilter
	source.getCFilter = func(blockHash chainhash.Hash) (*gcs.Filter, error) {
		if blockHash != chain.hashes[6] {
			t.Fatalf("covered block %s was rescanned after upgrade", blockHash)
		}
		return getCFilter(blockHash)
	}

	if err := mgr.runRescanJobWithSource(autoSyncJob(mgr), source); err != nil {
		t.Fatalf("runRescanJobWithSource() error: %v", err)
	}
	if _, exists := mgr.utxoSet[outpointKey(watched)]; !exists {
		t.Fatal("upgrade scan dropped an existing UTXO")
	}
	want := []scanAnchor{{Height: 6, Hash: chain.hashes[6].String()}}
	if !slices.Equal(mgr.scanAnchors, want) {
		t.Fatalf("anchors = %+v, want %+v", mgr.scanAnchors, want)
	}
	anchors, _, err := store.LoadReorgState()
	if err != nil {
		t.Fatalf("LoadReorgState() error: %v", err)
	}
	if !slices.Equal(anchors, want) {
		t.Fatalf("persisted anchors = %+v, want %+v", anchors, want)
	}
}
