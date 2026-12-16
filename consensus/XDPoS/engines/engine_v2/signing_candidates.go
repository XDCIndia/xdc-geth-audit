// Copyright 2026 XDC Network
//
// Node-local candidate lookup for signing transactions and txpool admission.
// Penalty calculation and header validation keep using getSnapshot, which
// still returns ErrV2SnapshotMissing when the gap snapshot is below the snap
// pivot (Refs #1931, #2016).

package engine_v2

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/XDPoS/utils"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// CandidatePoolForSigning returns the candidate set used to decide whether an
// address may emit or relay a signing transaction.
//
// getSnapshot is tried first. When it fails because the gap block is below
// the snap pivot, the pool is taken from contract state at the gap header if
// that state is available, otherwise from contract state at the pivot or the
// current head, otherwise from the cached gap snapshot (elected set plus any
// recorded penalties). Nothing found this way is written back into the gap
// snapshot, so calcMasternodes and header validation are unchanged.
//
// caller labels the warning. The warning is emitted at most once per gap for
// each caller.
func (x *XDPoS_v2) CandidatePoolForSigning(chain consensus.ChainReader, header *types.Header, caller string) ([]common.Address, error) {
	if x == nil || header == nil || header.Number == nil {
		return nil, errors.New("missing header for signing candidate pool")
	}
	snap, err := x.GetSnapshot(chain, header)
	if err == nil {
		if snap == nil {
			return nil, nil
		}
		return snap.CandidatePool(), nil
	}
	gap := x.gapNumberForBlock(header.Number.Uint64())
	pivot := rawdb.ReadLastPivotNumber(x.db)
	if !errors.Is(err, utils.ErrV2SnapshotMissing) || pivot == nil || gap >= *pivot {
		return nil, err
	}

	var (
		pool   []common.Address
		source string
	)
	if gapHeader := chain.GetHeaderByNumber(gap); gapHeader != nil {
		if got := candidatesFromContractState(chain, gapHeader); len(got) > 0 {
			pool, source = got, "gap-state"
		}
	}
	if len(pool) == 0 {
		if got, src := x.candidatesFromNearState(chain, gap, *pivot); len(got) > 0 {
			pool, source = got, src
		}
	}
	if len(pool) == 0 {
		if gapHeader := chain.GetHeaderByNumber(gap); gapHeader != nil {
			if got := x.cachedGapCandidates(gapHeader); len(got) > 0 {
				pool, source = got, "cached-snapshot"
			}
		}
	}
	x.warnSigningPoolOnce(caller, header.Number.Uint64(), gap, *pivot, err, source)
	if len(pool) == 0 {
		return nil, err
	}
	return pool, nil
}

// gapNumberForBlock matches getSnapshot's gap selection for a block number
// passed with forSigning=false.
func (x *XDPoS_v2) gapNumberForBlock(number uint64) uint64 {
	if x == nil || x.config == nil || x.config.Epoch == 0 {
		return 0
	}
	if number%x.config.Epoch == x.config.Epoch-x.config.Gap {
		return number
	}
	gap := number - number%x.config.Epoch
	if gap > x.config.Gap {
		return gap - x.config.Gap
	}
	return 0
}

// candidatesFromContractState reads the masternode-voting contract's candidate
// list at header. It does not store a snapshot.
func candidatesFromContractState(chain consensus.ChainReader, header *types.Header) []common.Address {
	if chain == nil || header == nil {
		return nil
	}
	stateReader, ok := chain.(interface {
		StateAt(common.Hash, *big.Int, uint64) (*state.StateDB, error)
	})
	if !ok {
		return nil
	}
	statedb, err := stateReader.StateAt(header.Root, header.Number, header.Time)
	if err != nil || statedb == nil {
		return nil
	}
	return sortCandidatesByStake(statedb, state.GetCandidates(statedb))
}

// candidatesFromNearState reads the contract at the pivot, then at the current
// head, when the gap block itself has no state. Both are at or above the
// pivot on a fast/snap synced node.
func (x *XDPoS_v2) candidatesFromNearState(chain consensus.ChainReader, gap, pivot uint64) ([]common.Address, string) {
	if pivot > gap {
		if header := chain.GetHeaderByNumber(pivot); header != nil {
			if got := candidatesFromContractState(chain, header); len(got) > 0 {
				return got, "pivot-state"
			}
		}
	}
	if header := chain.CurrentHeader(); header != nil && header.Number != nil && header.Number.Uint64() >= pivot && header.Number.Uint64() != gap {
		if got := candidatesFromContractState(chain, header); len(got) > 0 {
			return got, "head-state"
		}
	}
	return nil, ""
}

// cachedGapCandidates returns the pool getSnapshot refuses to hand out while
// the gap is below the pivot: the stored elected set plus recorded penalties.
func (x *XDPoS_v2) cachedGapCandidates(gapHeader *types.Header) []common.Address {
	if gapHeader == nil {
		return nil
	}
	if x.snapshots != nil {
		if snap, ok := x.snapshots.Get(gapHeader.Hash()); ok && snap != nil {
			return snap.CandidatePool()
		}
	}
	if x.db == nil {
		return nil
	}
	snap, err := loadSnapshot(x.db, gapHeader.Hash())
	if err != nil || snap == nil {
		return nil
	}
	return snap.CandidatePool()
}

// warnSigningPoolOnce logs the below-pivot signing fallback at most once per
// gap for each caller.
func (x *XDPoS_v2) warnSigningPoolOnce(caller string, block, gap, pivot uint64, cause error, fallback string) {
	if caller == "" {
		caller = "signing"
	}
	x.signingWarnMu.Lock()
	if x.signingWarnGaps == nil {
		x.signingWarnGaps = make(map[string]uint64)
	}
	if prev, ok := x.signingWarnGaps[caller]; ok && prev == gap {
		x.signingWarnMu.Unlock()
		return
	}
	x.signingWarnGaps[caller] = gap
	x.signingWarnMu.Unlock()

	if fallback == "" {
		log.Warn("XDPoS2: signing candidate pool unavailable below snap pivot",
			"caller", caller, "block", block, "gap", gap, "pivot", pivot, "err", cause)
		return
	}
	log.Warn("XDPoS2: gap snapshot below snap pivot, using fallback candidate pool",
		"caller", caller, "block", block, "gap", gap, "pivot", pivot, "fallback", fallback, "err", cause)
}
