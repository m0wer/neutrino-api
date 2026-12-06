package neutrino

import (
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/chainhash/v2"
)

// maxScanAnchors bounds how many recently scanned block hashes are retained
// for reorg detection. A reorg deeper than this window falls back to a full
// rescan from the earliest covered height.
const maxScanAnchors = 288

// scanAnchor records the hash of a block that a committed global scan
// evaluated. Coverage is only valid while these hashes remain canonical.
type scanAnchor struct {
	Height int32  `json:"height"`
	Hash   string `json:"hash"`
}

// spentRecord keeps a watched output that a committed scan removed, with the
// height of the block that spent it, so a reorg that orphans the spending
// block can restore the output without rescanning from its creation height.
type spentRecord struct {
	UTXO        UTXO  `json:"utxo"`
	SpentHeight int32 `json:"spent_height"`
}

// reorgRewind describes the last height whose scanned block is still
// canonical. Coverage above forkHeight must be rescanned. forkHash is empty
// when no retained anchor survived and the whole covered range is redone.
type reorgRewind struct {
	forkHeight int32
	forkHash   string
}

// detectScanReorg compares retained scan anchors against the canonical chain.
// It returns nil when the newest anchor is still canonical or when no anchors
// exist yet (state written by older versions proves nothing either way).
func detectScanReorg(
	anchors []scanAnchor, bestHeight, lastStartHeight int32, source utxoScanSource,
) (*reorgRewind, error) {
	for i := len(anchors) - 1; i >= 0; i-- {
		anchor := anchors[i]
		canonical, err := isCanonicalAnchor(anchor, bestHeight, source)
		if err != nil {
			return nil, err
		}
		if !canonical {
			continue
		}
		if i == len(anchors)-1 {
			return nil, nil
		}
		return &reorgRewind{forkHeight: anchor.Height, forkHash: anchor.Hash}, nil
	}
	if len(anchors) == 0 {
		return nil, nil
	}
	return &reorgRewind{forkHeight: lastStartHeight - 1}, nil
}

func isCanonicalAnchor(anchor scanAnchor, bestHeight int32, source utxoScanSource) (bool, error) {
	if anchor.Height > bestHeight {
		// The block is no longer connected at all.
		return false, nil
	}
	anchorHash, err := chainhash.NewHashFromStr(anchor.Hash)
	if err != nil {
		return false, nil
	}
	canonicalHash, err := source.GetBlockHash(int64(anchor.Height))
	if err != nil {
		return false, rescanDataUnavailable("reorg check block hash", anchor.Height, err)
	}
	if canonicalHash == nil {
		return false, rescanDataUnavailable("reorg check block hash", anchor.Height, nil)
	}
	return canonicalHash.IsEqual(anchorHash), nil
}

// rewindUTXOView returns the watched UTXO view as of rewind.forkHeight: it
// drops outputs created above the fork, restores watched outputs whose
// recorded spend is above the fork, and lowers provenance that relied on
// orphaned blocks. The scan from forkHeight+1 then rebuilds the rest.
func rewindUTXOView(
	utxos map[string]UTXO, journal map[string]spentRecord, watched map[string]struct{},
	rewind *reorgRewind,
) map[string]UTXO {
	view := make(map[string]UTXO, len(utxos))
	keep := func(key string, utxo UTXO) {
		if utxo.Height > rewind.forkHeight {
			return
		}
		if utxo.VerifiedTipHeight > rewind.forkHeight {
			utxo.VerifiedTipHeight = 0
			utxo.VerifiedTipHash = ""
			if rewind.forkHash != "" && utxo.Height <= rewind.forkHeight {
				utxo.VerifiedTipHeight = rewind.forkHeight
				utxo.VerifiedTipHash = rewind.forkHash
			}
		}
		view[key] = utxo
	}
	for key, utxo := range utxos {
		keep(key, utxo)
	}
	for key, record := range journal {
		if record.SpentHeight <= rewind.forkHeight {
			continue
		}
		if _, ok := watched[record.UTXO.Address]; !ok {
			continue
		}
		keep(key, record.UTXO)
	}
	return view
}

// mergeScanAnchors adds the canonical hashes observed by a committed scan of
// [startHeight, endHeight] and keeps only the newest maxScanAnchors heights.
// Anchors at or above startHeight are replaced because that range was redone.
func mergeScanAnchors(
	existing []scanAnchor, observed map[int32]chainhash.Hash, startHeight, endHeight int32,
) []scanAnchor {
	merged := make([]scanAnchor, 0, maxScanAnchors)
	for _, anchor := range existing {
		if anchor.Height < startHeight {
			merged = append(merged, anchor)
		}
	}
	from := max(startHeight, endHeight-maxScanAnchors+1)
	for height := from; height <= endHeight; height++ {
		blockHash, ok := observed[height]
		if !ok {
			continue
		}
		merged = append(merged, scanAnchor{Height: height, Hash: blockHash.String()})
	}
	slices.SortFunc(merged, func(a, b scanAnchor) int { return int(a.Height - b.Height) })
	if len(merged) > maxScanAnchors {
		merged = merged[len(merged)-maxScanAnchors:]
	}
	return merged
}

// pruneSpentJournal drops records that no retained anchor could restore: a
// rewind never goes below the oldest anchor except through a full rescan,
// which rediscovers those outputs from their creation.
func pruneSpentJournal(journal map[string]spentRecord, anchors []scanAnchor) {
	if len(anchors) == 0 {
		clear(journal)
		return
	}
	oldest := anchors[0].Height
	for key, record := range journal {
		if record.SpentHeight <= oldest {
			delete(journal, key)
		}
	}
}

func (r reorgRewind) String() string {
	if r.forkHash == "" {
		return fmt.Sprintf("no retained anchor survived; rescanning from height %d", r.forkHeight+1)
	}
	return fmt.Sprintf("last canonical scanned block %d (%s); rescanning from height %d",
		r.forkHeight, r.forkHash, r.forkHeight+1)
}
