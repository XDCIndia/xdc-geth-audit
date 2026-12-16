// Copyright (c) 2024 XDC Network
// Timeout handling for XDPoS 2.0 BFT consensus

package engine_v2

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/XDPoS/utils"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"
)

// VerifyTimeoutMessage verifies a timeout message from a peer
func (x *XDPoS_v2) VerifyTimeoutMessage(chain consensus.ChainReader, timeoutMsg *types.Timeout) (bool, error) {
	// Ensure engine is initialized (seeds the gap-0 snapshot on fresh devnet start).
	// This mirrors the same guard in YourTurn — VerifyTimeoutMessage can be called
	// before the mining loop has had a chance to call initial().
	if !x.isInitialized {
		x.lock.Lock()
		if !x.isInitialized { // double-checked under write lock
			head := chain.CurrentHeader()
			if head == nil {
				head = chain.GetHeaderByNumber(0)
			}
			if head != nil {
				if err := x.initial(chain, head); err != nil {
					log.Warn("[VerifyTimeoutMessage] init on first timeout failed — snapshot may be missing",
						"err", err, "head", head.Number.Uint64())
				}
			}
		}
		x.lock.Unlock()
	}

	// Snapshot currentRound under RLock.  setNewRound writes x.currentRound
	// under x.lock.Lock(); reading it without any lock is a data race.
	x.lock.RLock()
	currentRound := x.currentRound
	x.lock.RUnlock()

	// Check if timeout round is current
	if timeoutMsg.Round < currentRound {
		log.Debug("[VerifyTimeoutMessage] Timeout round too old",
			"timeoutRound", timeoutMsg.Round,
			"currentRound", currentRound)
		return false, nil
	}

	// The gap number is chosen by the sender. Check it against the epoch of the
	// round before getSnapshot builds and stores a snapshot for it (#2062).
	// This is the check that used to run after the signature check.
	if epochInfo, epochErr := x.getTCEpochInfo(chain, &types.TimeoutCert{Round: timeoutMsg.Round}); epochErr == nil {
		if err := x.timeoutGapMatchesEpoch(chain, epochInfo, timeoutMsg.Round, timeoutMsg.GapNumber); err != nil {
			return false, err
		}
	}

	// Get snapshot
	snap, err := x.getSnapshot(chain, timeoutMsg.GapNumber, true, nil)
	if err != nil || snap == nil {
		log.Error("[VerifyTimeoutMessage] Failed to get snapshot",
			"gapNumber", timeoutMsg.GapNumber,
			"error", err)
		return false, err
	}

	// Canonical XDPoSChain (engine.go VerifyTimeoutMessage) checks the signer
	// against NextEpochCandidates only, without the penalty union.
	if len(snap.NextEpochCandidates) == 0 {
		log.Error("[VerifyTimeoutMessage] Empty masternode list",
			"gapNumber", timeoutMsg.GapNumber)
		return false, errors.New("empty masternode list")
	}

	// Verify signature
	verified, signer, err := x.verifyMsgSignature(
		types.TimeoutSigHash(&types.TimeoutForSign{
			Round:     timeoutMsg.Round,
			GapNumber: timeoutMsg.GapNumber,
		}),
		timeoutMsg.Signature,
		snap.NextEpochCandidates,
	)
	if err != nil {
		log.Warn("[VerifyTimeoutMessage] Signature verification failed", "error", err)
		return false, err
	}

	timeoutMsg.SetSigner(signer)
	return verified, nil
}

// TimeoutHandler processes a timeout message
func (x *XDPoS_v2) TimeoutHandler(chain consensus.ChainReader, timeout *types.Timeout) error {
	x.lock.Lock()
	defer x.lock.Unlock()
	return x.timeoutHandler(chain, timeout)
}

func (x *XDPoS_v2) timeoutHandler(chain consensus.ChainReader, timeout *types.Timeout) error {
	// Check round
	if timeout.Round != x.currentRound {
		return &utils.ErrIncomingMessageRoundNotEqualCurrentRound{
			Type:          "timeout",
			IncomingRound: timeout.Round,
			CurrentRound:  x.currentRound,
		}
	}
	if epochInfo, epochErr := x.getTCEpochInfo(chain, &types.TimeoutCert{Round: timeout.Round}); epochErr == nil {
		if err := x.timeoutGapMatchesEpoch(chain, epochInfo, timeout.Round, timeout.GapNumber); err != nil {
			return err
		}
	}

	// Add to pool
	numberOfTimeouts, pooledTimeouts := x.timeoutPool.Add(timeout)
	log.Debug("[timeoutHandler] collected timeout", "count", numberOfTimeouts)
	if x.ForensicsProcessor != nil {
		go x.ForensicsProcessor.DetectEquivocationInTimeoutPool(timeout, x.timeoutPool)
	}

	// Get epoch info
	epochInfo, err := x.getEpochSwitchInfo(chain, chain.CurrentHeader(), chain.CurrentHeader().Hash())
	if err != nil {
		log.Error("[timeoutHandler] Failed to get epoch info", "error", err)
		return fmt.Errorf("failed to get epoch switch info: %s", err)
	}

	// Check threshold using per-round config (fix #63)
	certThreshold := x.config.V2.Config(uint64(timeout.Round)).CertThreshold
	// Count distinct masternode signers, not pool entries (#1552).
	signers := countPoolSigners(pooledTimeouts, epochInfo.Masternodes)
	isThresholdReached := float64(signers) >= float64(epochInfo.MasternodesLen)*certThreshold

	if isThresholdReached {
		log.Info("[timeoutHandler] Timeout threshold reached",
			"count", numberOfTimeouts,
			"signers", signers,
			"threshold", float64(epochInfo.MasternodesLen)*certThreshold)

		// Build the TC against the epoch that contains the timeout round, the
		// set verifyTC checks it against, as in canonical XDPoSChain
		// onTimeoutPoolThresholdReached. The head epoch can differ at an
		// epoch boundary.
		tcEpochInfo, err := x.getTCEpochInfo(chain, &types.TimeoutCert{Round: timeout.Round})
		if err != nil {
			return err
		}
		if err := x.onTimeoutPoolThresholdReached(chain, pooledTimeouts, timeout, timeout.GapNumber, tcEpochInfo); err != nil {
			return err
		}
	}

	return nil
}

// onTimeoutPoolThresholdReached generates a TC when enough timeouts are collected.
// epochInfo is the epoch switch info of the epoch containing the timeout round
// (getTCEpochInfo); it carries the active (non-penalized) masternode set.
func (x *XDPoS_v2) onTimeoutPoolThresholdReached(chain consensus.ChainReader, pooledTimeouts map[common.Hash]utils.PoolObj, currentTimeoutMsg utils.PoolObj, gapNumber uint64, epochInfo *types.EpochSwitchInfo) error {
	timeoutRound := currentTimeoutMsg.(*types.Timeout).Round

	// F-2026-19596, F-2026-19612: build the TC only from the active masternode set
	// of the round's epoch, not the full candidate pool (which includes penalized
	// addresses). Canonical XDPoSChain builds from every pooled timeout and its
	// verifyTC accepts candidate signers; verifyTC here ignores signers outside
	// the active set, so a canonical-built TC is accepted. Only active signers
	// count toward the threshold, so a TC built here carries just those.
	activeMNs := make(map[common.Address]struct{}, len(epochInfo.Masternodes))
	for _, mn := range epochInfo.Masternodes {
		activeMNs[mn] = struct{}{}
	}

	// Collect signatures, deduped by recovered signer address, restricted to
	// the active masternode set. The pool keys entries by message hash (which
	// includes signature bytes), so one signer can produce multiple pool entries
	// with distinct nonces. Only one signature per unique active signer is kept.
	emptySigner := common.Address{}
	seenSigners := make(map[common.Address]struct{})
	signatures := make([]types.Signature, 0, len(pooledTimeouts))
	for _, v := range pooledTimeouts {
		signer := v.GetSigner()
		if signer == emptySigner {
			continue
		}
		if _, active := activeMNs[signer]; !active {
			log.Warn("[onTimeoutPoolThresholdReached] Signer not in active masternode set, skipping (F-2026-19596)",
				"signer", signer, "tcRound", timeoutRound)
			continue
		}
		if _, seen := seenSigners[signer]; seen {
			log.Warn("[onTimeoutPoolThresholdReached] Duplicate signer in pool, skipping", "signer", signer)
			continue
		}
		seenSigners[signer] = struct{}{}
		signatures = append(signatures, v.(*types.Timeout).Signature)
	}

	// Re-check threshold with active-only signatures: timeoutHandler counted
	// against the head epoch, which can differ from the round's epoch.
	certThreshold := x.config.V2.Config(uint64(timeoutRound)).CertThreshold
	if float64(len(signatures)) < float64(epochInfo.MasternodesLen)*certThreshold {
		log.Warn("[onTimeoutPoolThresholdReached] Not enough active signatures after membership filter",
			"numValid", len(signatures), "certThreshold", float64(epochInfo.MasternodesLen)*certThreshold,
			"tcRound", timeoutRound)
		return nil
	}

	// Same rule as a vote certificate: only signatures recoverUniqueSigners
	// accepts may form a timeout certificate. A high-S timeout must not
	// advance the round on a certificate peers reject.
	current := currentTimeoutMsg.(*types.Timeout)
	signedHash := types.TimeoutSigHash(&types.TimeoutForSign{
		Round:     current.Round,
		GapNumber: current.GapNumber,
	})
	accepted, _, err := recoverUniqueSigners(signedHash, lowSSignatures(signatures), epochInfo.Masternodes)
	if err != nil || float64(len(accepted)) < float64(epochInfo.MasternodesLen)*certThreshold {
		log.Warn("[onTimeoutPoolThresholdReached] certificate signatures rejected",
			"accepted", len(accepted), "err", err, "tcRound", timeoutRound)
		return nil
	}

	// Generate TC with only active-masternode signatures.
	timeoutCert := &types.TimeoutCert{
		Round:      timeoutRound,
		Signatures: accepted,
		GapNumber:  gapNumber,
	}

	// Process TC
	if err := x.processTC(chain, timeoutCert); err != nil {
		log.Error("[onTimeoutPoolThresholdReached] Failed to process TC",
			"round", timeoutCert.Round,
			"signatures", len(timeoutCert.Signatures),
			"error", err)
		return err
	}

	// Broadcast SyncInfo
	syncInfo := x.getSyncInfo()
	x.broadcastToBftChannel(syncInfo)

	log.Info("[onTimeoutPoolThresholdReached] TC processed successfully",
		"round", timeoutCert.Round,
		"signatures", len(timeoutCert.Signatures))
	return nil
}

// sendTimeout sends a timeout message
func (x *XDPoS_v2) sendTimeout(chain consensus.ChainReader) error {
	gapNumber, err := x.timeoutGap(chain, chain.CurrentHeader(), x.currentRound)
	if err != nil {
		return err
	}

	// Sign timeout
	signedHash, err := x.signSignature(types.TimeoutSigHash(&types.TimeoutForSign{
		Round:     x.currentRound,
		GapNumber: gapNumber,
	}))
	if err != nil {
		log.Error("[sendTimeout] Failed to sign", "error", err)
		return err
	}

	timeoutMsg := &types.Timeout{
		Round:     x.currentRound,
		Signature: signedHash,
		GapNumber: gapNumber,
	}
	timeoutMsg.SetSigner(x.signer)

	log.Warn("[sendTimeout] Timeout message generated",
		"round", timeoutMsg.Round,
		"gapNumber", timeoutMsg.GapNumber,
		"whosTurn", x.whosTurn)

	// Process locally
	if err := x.timeoutHandler(chain, timeoutMsg); err != nil {
		log.Error("[sendTimeout] Local handler error", "error", err)
		return err
	}

	// Broadcast
	x.broadcastToBftChannel(timeoutMsg)
	return nil
}

// OnCountdownTimeout is called when the countdown timer expires
func (x *XDPoS_v2) OnCountdownTimeout(t time.Time, chain interface{}) error {
	x.lock.Lock()
	defer x.lock.Unlock()

	chainReader := chain.(consensus.ChainReader)

	// Check if we're a masternode
	if !x.allowedToSend(chainReader, chainReader.CurrentHeader(), "timeout") {
		return nil
	}

	// Send timeout
	if err := x.sendTimeout(chainReader); err != nil {
		log.Error("[OnCountdownTimeout] Failed to send timeout",
			"time", t,
			"error", err)
		return err
	}

	x.timeoutCount++

	// Send SyncInfo periodically (use per-round config, fix #63)
	if x.timeoutCount%x.config.V2.Config(uint64(x.currentRound)).TimeoutSyncThreshold == 0 {
		log.Warn("[OnCountdownTimeout] Timeout sync threshold reached, sending SyncInfo")
		syncInfo := x.getSyncInfo()
		x.broadcastToBftChannel(syncInfo)
	}

	return nil
}

// getTCEpochInfo returns the epoch switch info that corresponds to the round
// in the given TimeoutCert. Matches v2.6.8 engines/engine_v2/timeout.go getTCEpochInfo.
// Fix #64: verifyTC must use TC's round epoch, not chain.CurrentHeader().
func (x *XDPoS_v2) getTCEpochInfo(chain consensus.ChainReader, timeoutCert *types.TimeoutCert) (*types.EpochSwitchInfo, error) {
	currentHeader := chain.CurrentHeader()
	epochSwitchInfo, err := x.getEpochSwitchInfo(chain, currentHeader, currentHeader.Hash())
	if err != nil {
		log.Error("[getTCEpochInfo] Error getting current epoch switch info", "error", err)
		return nil, fmt.Errorf("[getTCEpochInfo] failed to get epoch switch info: %s", err)
	}

	epochRound := epochSwitchInfo.EpochSwitchBlockInfo.Round
	switchEpoch := x.config.V2.SwitchEpoch
	tempTCEpoch := switchEpoch + uint64(epochRound)/x.config.Epoch

	epochBlockInfo := &types.BlockInfo{
		Hash:   epochSwitchInfo.EpochSwitchBlockInfo.Hash,
		Round:  epochRound,
		Number: epochSwitchInfo.EpochSwitchBlockInfo.Number,
	}
	log.Debug("[getTCEpochInfo] init", "epochRound", epochRound, "tcRound", timeoutCert.Round, "tempTCEpoch", tempTCEpoch)

	for epochBlockInfo.Round > timeoutCert.Round && tempTCEpoch > 0 {
		tempTCEpoch--
		epochBlockInfo, err = x.GetBlockByEpochNumber(chain, tempTCEpoch)
		if err != nil {
			log.Error("[getTCEpochInfo] Error getting epoch block by epoch number", "epoch", tempTCEpoch, "error", err)
			return nil, fmt.Errorf("[getTCEpochInfo] failed to get epoch block info for epoch %d: %s", tempTCEpoch, err)
		}
		log.Debug("[getTCEpochInfo] walking back", "epochRound", epochBlockInfo.Round, "tcRound", timeoutCert.Round, "epoch", tempTCEpoch)
	}

	log.Debug("[getTCEpochInfo] found", "epochRound", epochBlockInfo.Round, "tcRound", timeoutCert.Round, "epoch", tempTCEpoch)
	epochInfo, err := x.getEpochSwitchInfo(chain, nil, epochBlockInfo.Hash)
	if err != nil {
		log.Error("[getTCEpochInfo] Error getting epoch switch info by hash", "hash", epochBlockInfo.Hash, "error", err)
		return nil, fmt.Errorf("[getTCEpochInfo] failed to get epoch switch info: %s", err)
	}
	return epochInfo, nil
}

// getTCEpochInfoAt is getTCEpochInfo for a certificate carried by the child of
// parent: the epoch of the certificate round is found from the ancestors of the
// header being verified, never from the local head, so every node gives the
// same verdict for the same header. The walk goes back through the
// epoch-switch parent links from the epoch of parent, like getTCEpochInfo goes
// back from the head epoch; a round past the epoch of parent uses that epoch
// (the certified round opens a new epoch whose switch block does not exist yet).
func (x *XDPoS_v2) getTCEpochInfoAt(chain consensus.ChainReader, timeoutCert *types.TimeoutCert, parent *types.Header, parents []*types.Header) (*types.EpochSwitchInfo, error) {
	info, err := x.getEpochSwitchInfoWithParents(chain, parent, parent.Hash(), parents)
	if err != nil {
		return nil, fmt.Errorf("[getTCEpochInfoAt] failed to get epoch switch info: %s", err)
	}
	for info.EpochSwitchBlockInfo.Round > timeoutCert.Round {
		parentHash, ok, err := x.epochSwitchParentHashOrErr(chain, info)
		if err != nil {
			return nil, err
		}
		if !ok {
			break // no earlier epoch
		}
		if info, err = x.getEpochSwitchInfoWithParents(chain, nil, parentHash, parents); err != nil {
			return nil, fmt.Errorf("[getTCEpochInfoAt] failed to get epoch switch info: %s", err)
		}
	}
	return info, nil
}

// verifyTC verifies a timeout certificate
func (x *XDPoS_v2) verifyTC(chain consensus.ChainReader, timeoutCert *types.TimeoutCert) error {
	return x.verifyTCAt(chain, timeoutCert, nil, nil)
}

// verifyTCAt verifies a timeout certificate. With parent nil the epoch of the
// certificate and the gap rule are taken from the local head (the normal path,
// as canonical). With parent set they are taken from that header and the
// in-batch parents, for the certificate inside a header (verifyRoundSkip).
func (x *XDPoS_v2) verifyTCAt(chain consensus.ChainReader, timeoutCert *types.TimeoutCert, parent *types.Header, parents []*types.Header) error {
	if timeoutCert == nil || timeoutCert.Signatures == nil {
		log.Warn("[verifyTC] TC or signatures is nil")
		return utils.ErrInvalidTC
	}

	// F-2026-19612: resolve the epoch of the certificate round and check the
	// certificate gap against it BEFORE the gap snapshot is loaded. The gap is
	// attacker-chosen; it must not select a snapshot load until it is known to be
	// the gap of the round's epoch. An unresolved epoch is an error.
	var epochInfo *types.EpochSwitchInfo
	var err error
	if parent == nil {
		epochInfo, err = x.getTCEpochInfo(chain, timeoutCert)
	} else {
		epochInfo, err = x.getTCEpochInfoAt(chain, timeoutCert, parent, parents)
	}
	if err != nil {
		log.Error("[verifyTC] Failed to get TC epoch info", "tcRound", timeoutCert.Round, "error", err)
		return err
	}
	if tcEpochUnresolved(epochInfo) {
		log.Error("[verifyTC] TC epoch info or its switch block is unresolved", "tcRound", timeoutCert.Round)
		return fmt.Errorf("unable to resolve the epoch of timeout certificate round %d", timeoutCert.Round)
	}
	ref := (*types.Header)(nil)
	if parent == nil {
		ref = chain.CurrentHeader()
	} else {
		ref = parent
	}
	if err := x.timeoutGapMatchesEpochAt(chain, ref, epochInfo, timeoutCert.Round, timeoutCert.GapNumber); err != nil {
		return err
	}

	// Get snapshot
	snap, err := x.getSnapshot(chain, timeoutCert.GapNumber, true, nil)
	if err != nil {
		log.Error("[verifyTC] Failed to get snapshot",
			"gapNumber", timeoutCert.GapNumber,
			"error", err)
		return fmt.Errorf("unable to get snapshot: %s", err)
	}

	// The gap snapshot is only a sanity check, as in canonical XDPoSChain
	// (timeout.go verifyTC). Signers are checked against the TC round's epoch
	// masternodes below, so penalized or old-epoch keys do not count.
	if snap == nil || len(snap.NextEpochCandidates) == 0 {
		log.Error("[verifyTC] Empty snapshot",
			"gapNumber", timeoutCert.GapNumber)
		return errors.New("empty masternode list")
	}

	// A signer outside the active set is ignored below, not rejected, so the
	// early abort on the first foreign signer is gone. Bound the recovery work
	// instead: a certificate cannot honestly carry many times more signatures
	// than there are candidates.
	// ponytail: 4x is an arbitrary generous ceiling, tighten if the candidate pool is capped
	if max := 4 * len(snap.NextEpochCandidates); len(timeoutCert.Signatures) > max {
		log.Warn("[verifyTC] Too many signatures", "signatures", len(timeoutCert.Signatures), "max", max)
		return utils.ErrInvalidTCSignatures
	}

	// #1074 fix: dedupe by recovered ADDRESS and reject high-S (ECDSA
	// malleability) signatures, matching canonical XDPoSChain
	// (engines/engine_v2/timeout.go:177) and native eth2030 #136. Byte-level
	// dedup (the old UniqueSignatures call previously here) is unsafe: a
	// malleated (high-S) counterpart of a valid low-S signature is a
	// byte-distinct encoding of the SAME signer's timeout vote, so
	// byte-dedup lets one masternode key inflate the counted total toward
	// the 2/3 threshold — a BFT safety violation.
	signedTimeoutObj := types.TimeoutSigHash(&types.TimeoutForSign{
		Round:     timeoutCert.Round,
		GapNumber: timeoutCert.GapNumber,
	})
	// F-2026-19596: canonical XDPoSChain builds a TC from every pooled timeout and
	// accepts candidate (standby) signers, so a signer outside the round epoch's
	// active set must not fail the certificate. Recover with no allowed set, then
	// count and verify only the active-set signers; the rest are ignored.
	signatures, duplicates, err := recoverUniqueSigners(signedTimeoutObj, timeoutCert.Signatures, nil)
	if err != nil {
		log.Error("[verifyTC] Failed to recover TC signers", "tcRound", timeoutCert.Round, "error", err)
		return err
	}
	signatures = activeSignatures(signedTimeoutObj, signatures, epochInfo.Masternodes)
	if len(duplicates) > 0 {
		for _, d := range duplicates {
			log.Warn("[verifyTC] Duplicate signature in TC",
				"signature", common.Bytes2Hex(d))
		}
	}
	// Fix #64: Use TC's round epoch, not current chain head epoch.

	// Use per-round config for cert threshold (fix #63 benefit)
	certThreshold := x.config.V2.Config(uint64(timeoutCert.Round)).CertThreshold
	// P0 fix #894 diagnostic: log masternodesLen at the threshold gate.
	log.Debug("[verifyTC] threshold gate",
		"tcRound", timeoutCert.Round,
		"masternodesLen", epochInfo.MasternodesLen,
		"threshold", float64(epochInfo.MasternodesLen)*certThreshold,
		"signatures", len(signatures))
	if float64(len(signatures)) < float64(epochInfo.MasternodesLen)*certThreshold {
		log.Warn("[verifyTC] Not enough signatures",
			"signatures", len(signatures),
			"threshold", float64(epochInfo.MasternodesLen)*certThreshold,
			"masternodesLen", epochInfo.MasternodesLen,
			"tcRound", timeoutCert.Round)
		return utils.ErrInvalidTCSignatures
	}

	// Verify signatures in parallel
	var wg sync.WaitGroup
	var mutex sync.Mutex
	var verifyError error

	wg.Add(len(signatures))
	for _, signature := range signatures {
		go func(sig types.Signature) {
			defer wg.Done()
			verified, _, err := x.verifyMsgSignature(signedTimeoutObj, sig, epochInfo.Masternodes)
			if err != nil || !verified {
				mutex.Lock()
				if verifyError == nil {
					if err != nil {
						verifyError = fmt.Errorf("signature verification error: %s", err)
					} else {
						verifyError = errors.New("signature verification failed")
					}
				}
				mutex.Unlock()
			}
		}(signature)
	}
	wg.Wait()

	return verifyError
}

// tcEpochUnresolved reports whether the epoch info of a TC round, or its switch
// block, is missing. timeoutGapMatchesEpochAt passes in that case, so verifyTCAt
// must refuse it first (F-2026-19612).
func tcEpochUnresolved(info *types.EpochSwitchInfo) bool {
	return info == nil || info.EpochSwitchBlockInfo == nil || info.EpochSwitchBlockInfo.Number == nil
}

// activeSignatures returns the signatures whose signer is in active. Signatures
// from any other signer are dropped without error. The input is already unique
// by signer and low-S (recoverUniqueSigners).
func activeSignatures(signedHash common.Hash, sigs []types.Signature, active []common.Address) []types.Signature {
	member := make(map[common.Address]struct{}, len(active))
	for _, a := range active {
		member[a] = struct{}{}
	}
	kept := make([]types.Signature, 0, len(sigs))
	for _, sig := range sigs {
		pub, err := crypto.Ecrecover(signedHash.Bytes(), sig)
		if err != nil {
			continue
		}
		var addr common.Address
		copy(addr[:], crypto.Keccak256(pub[1:])[12:])
		if _, ok := member[addr]; ok {
			kept = append(kept, sig)
		}
	}
	return kept
}

// processTC processes a timeout certificate
func (x *XDPoS_v2) processTC(chain consensus.ChainReader, timeoutCert *types.TimeoutCert) error {
	// Update highest TC
	if timeoutCert.Round > x.highestTimeoutCert.Round {
		x.highestTimeoutCert = timeoutCert
	}

	// Advance round if needed
	if timeoutCert.Round >= x.currentRound {
		x.setNewRound(chain, timeoutCert.Round+1)
	}

	return nil
}

// timeoutGap is the gap a timeout for round signs, given the head. It comes
// from a block number only, never from the round (issue #2323): the switch
// block of the head's epoch, or head + 1 when round opens a new epoch (the
// switch block does not exist yet). Both go through gapFromSwitch, the same
// function the receive path (timeoutGapMatchesEpochAt) uses.
func (x *XDPoS_v2) timeoutGap(chain consensus.ChainReader, head *types.Header, round types.Round) (uint64, error) {
	isEpochSwitch, epochNum, err := x.isEpochSwitchAtRound(round, head)
	if err != nil {
		log.Error("[sendTimeout] isEpochSwitchAtRound error", "currentRound", round, "error", err)
		return 0, err
	}
	if isEpochSwitch {
		headNumber := head.Number.Uint64()
		if headNumber == math.MaxUint64 {
			return 0, fmt.Errorf("timeout gap: head %d + 1 overflows", headNumber)
		}
		gapNumber := x.gapFromSwitch(headNumber + 1)
		log.Debug("[sendTimeout] epoch switch", "currentNumber", headNumber+1, "gapNumber", gapNumber)
		return gapNumber, nil
	}
	epochSwitchInfo, err := x.getEpochSwitchInfo(chain, head, head.Hash())
	if err != nil {
		log.Error("[sendTimeout] Failed to get epoch switch info", "currentRound", round, "epochNum", epochNum, "error", err)
		return 0, err
	}
	if epochSwitchInfo == nil || epochSwitchInfo.EpochSwitchBlockInfo == nil || epochSwitchInfo.EpochSwitchBlockInfo.Number == nil {
		return 0, errors.New("timeout gap: epoch switch block of the head is unresolved")
	}
	return x.gapFromSwitch(epochSwitchInfo.EpochSwitchBlockInfo.Number.Uint64()), nil
}

// isEpochSwitchAtRound checks if a round is an epoch switch
// Aligned with v2.6.8: compares parent round with epoch start round, not just round%Epoch==0.
func (x *XDPoS_v2) isEpochSwitchAtRound(round types.Round, parentHeader *types.Header) (bool, uint64, error) {
	epochNum := x.config.V2.SwitchEpoch + uint64(round)/x.config.Epoch
	// if parent is last v1 block and this is first v2 block, this is treated as epoch switch
	if parentHeader.Number.Cmp(x.config.V2.SwitchBlock) == 0 {
		return true, epochNum, nil
	}

	_, parentRound, err := x.getExtraFieldsNoChain(parentHeader)
	if err != nil {
		log.Error("[isEpochSwitchAtRound] decode header error", "err", err, "header", parentHeader, "extra", common.Bytes2Hex(parentHeader.Extra))
		return false, 0, err
	}
	if round <= parentRound {
		// this round is no larger than parentRound, should return false
		return false, epochNum, nil
	}

	epochStartRound := round - round%types.Round(x.config.Epoch)
	return parentRound < epochStartRound, epochNum, nil
}

// hygieneTimeoutPool cleans up old timeouts
func (x *XDPoS_v2) hygieneTimeoutPool() {
	x.lock.RLock()
	currentRound := x.currentRound
	x.lock.RUnlock()

	timeoutPoolKeys := x.timeoutPool.PoolObjKeysList()

	for _, k := range timeoutPoolKeys {
		keyedRound, err := strconv.ParseInt(strings.Split(k, ":")[0], 10, 64)
		if err != nil {
			log.Error("[hygieneTimeoutPool] Parse error", "error", err)
			continue
		}
		if keyedRound < int64(currentRound)-PoolHygieneRound {
			log.Debug("[hygieneTimeoutPool] Cleaning timeout pool",
				"round", keyedRound,
				"currentRound", currentRound)
			x.timeoutPool.ClearByPoolKey(k)
		}
	}
}

// ReceivedTimeouts returns all received timeouts
func (x *XDPoS_v2) ReceivedTimeouts() map[string]map[common.Hash]utils.PoolObj {
	return x.timeoutPool.Get()
}
