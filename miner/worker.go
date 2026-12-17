// Copyright 2015 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package miner

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/txorder"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/internal/telemetry"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

var (
	errBlockInterruptedByNewHead  = errors.New("new head arrived while building block")
	errBlockInterruptedByRecommit = errors.New("recommit interrupt while building block")
	errBlockInterruptedByTimeout  = errors.New("timeout while building block")
	errStateReadFailure           = errors.New("state read failed while building block")
)

// maxBlobsPerBlock returns the maximum number of blobs per block.
// Users can specify the maximum number of blobs per block if necessary.
func (miner *Miner) maxBlobsPerBlock(time uint64) int {
	maxBlobs := eip4844.MaxBlobsPerBlock(miner.chainConfig, time)
	if configured := miner.config.MaxBlobsPerBlock; configured != 0 && configured < maxBlobs {
		maxBlobs = configured
	}
	return maxBlobs
}

// environment is the worker's current environment and holds all
// information of the sealing block generation.
type environment struct {
	signer   types.Signer
	state    *state.StateDB // apply state changes here
	tcount   int            // tx count in cycle
	size     uint64         // size of the block we are building
	gasPool  *core.GasPool  // available gas used to pack transactions
	coinbase common.Address
	// blockOwner is the candidate-owner of coinbase read from the parent state
	// when the environment is made, i.e. the fee recipient that applies to the
	// whole block before TIPUpgradePenalty (F-2026-20641), as in core.Process.
	blockOwner common.Address

	// XDC TRC21 token fees, mirroring core/state_processor.go Process: the
	// capacities read from the pre-tx state, drawn down as txs are committed and
	// written back (UpdateTRC21Fee) before the block is finalized.
	trc21Fee     map[common.Address]*big.Int
	trc21Updated map[common.Address]*big.Int
	trc21FeeUsed *big.Int
	evm          *vm.EVM

	header   *types.Header
	txs      []*types.Transaction
	receipts []*types.Receipt
	sidecars []*types.BlobTxSidecar
	blobs    int
	bal      *bal.ConstructionBlockAccessList

	// revertedTxs and revertedIdx record transactions that were executed during
	// block building but then reverted (excluded from the block), together with
	// the index each was tried at.
	revertedTxs []*types.Transaction
	revertedIdx []uint32

	witness *stateless.Witness

	// softGasCap (XDC, --miner.blockvotegascap, #1665) stops packing once the
	// gas used reaches it. It does not shrink gasPool, so a transaction whose
	// declared gas exceeds the cap is still eligible and its sender is not
	// stalled. Zero means no cap.
	softGasCap uint64

	// signingTxCount (XDC, F-2026-19467) counts the 0x89 BlockSigners signing
	// transactions committed so far. Signing txs bypass the gas pool, so
	// softGasCap and pool-depletion checks do not bound them; only txFitsSize
	// bounds them by raw block size (~30 000 at 8 MiB). The per-block cap
	// maxSigningTxsPerBlock keeps that under 2 × MaxMasternodesV2.
	signingTxCount int
}

// txFitsSize reports whether the transaction fits into the block size limit.
func (env *environment) txFitsSize(tx *types.Transaction) bool {
	return env.size+tx.Size() < params.MaxBlockSize-maxBlockSizeBufferZone
}

// maxSigningTxsPerBlock returns the producer-side cap on 0x89 BlockSigners
// signing transactions per block. It is set to twice the chain's
// MaxMasternodesV2 (mainnet: 108 × 2 = 216) so every masternode can sign and
// there is room for any future masternode-set expansion, while keeping the cap
// far below what txFitsSize alone would allow (~30 000 txs at 8 MiB).
func maxSigningTxsPerBlock(cfg *params.ChainConfig) int {
	if cfg != nil && cfg.XDPoS != nil && cfg.XDPoS.MaxMasternodesV2 > 0 {
		return 2 * cfg.XDPoS.MaxMasternodesV2
	}
	return 256 // non-XDC chains: generous fallback
}

// discard terminates the background threads before discarding it.
func (env *environment) discard() {
	env.state.StopPrefetcher()
	if env.evm != nil {
		env.evm.Release()
	}
}

const (
	commitInterruptNone int32 = iota
	commitInterruptNewHead
	commitInterruptResubmit
	commitInterruptTimeout
)

// Block size is capped by the protocol at params.MaxBlockSize. When producing blocks, we
// try to say below the size including a buffer zone, this is to avoid going over the
// maximum size with auxiliary data added into the block.
const maxBlockSizeBufferZone = 1_000_000

// newPayloadResult is the result of payload generation.
type newPayloadResult struct {
	err      error
	block    *types.Block
	fees     *big.Int               // total block fees
	sidecars []*types.BlobTxSidecar // collected blobs of blob transactions
	stateDB  *state.StateDB         // StateDB after executing the transactions
	receipts []*types.Receipt       // Receipts collected during construction
	requests [][]byte               // Consensus layer requests collected during block construction
	witness  *stateless.Witness     // Witness is an optional stateless proof

	// revertedTxs and revertedIdx record the transactions tried-and-reverted
	// during construction and the index each was assigned.
	revertedTxs []*types.Transaction
	revertedIdx []uint32
}

// generateParams wraps various settings for generating sealing task.
type generateParams struct {
	timestamp      uint64            // The timestamp for sealing task
	forceTime      bool              // Flag whether the given timestamp is immutable or not
	parentHash     common.Hash       // Parent block hash, empty means the latest chain head
	coinbase       common.Address    // The fee recipient address for including transaction
	random         common.Hash       // The randomness generated by beacon chain, empty before the merge
	withdrawals    types.Withdrawals // List of withdrawals to include in block (shanghai field)
	beaconRoot     *common.Hash      // The beacon root (cancun field).
	slotNum        *uint64           // The slot number (amsterdam field).
	targetGasLimit *uint64           // The target gas limit requested by the CL (amsterdam field).
	noTxs          bool              // Flag whether an empty block without any transaction is expected

	forceOverrides    bool // Flag whether we should overwrite extraData and transactions
	overrideExtraData []byte
	overrideTxs       []*types.Transaction
}

// generateWork generates a sealing block based on the given parameters.
func (miner *Miner) generateWork(ctx context.Context, genParam *generateParams, witness bool) (result *newPayloadResult) {
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "miner.generateWork")
	defer func() {
		if result != nil && result.err == nil {
			span.SetAttributes(
				telemetry.IntAttribute("txs.count", len(result.block.Transactions())),
				telemetry.Int64Attribute("gas.used", int64(result.block.GasUsed())),
				telemetry.StringAttribute("fees", result.fees.String()),
			)
		}
		if result != nil {
			spanEnd(&result.err)
		} else {
			spanEnd(nil)
		}
	}()
	work, err := miner.prepareWork(ctx, genParam, witness)
	if err != nil {
		return &newPayloadResult{err: err}
	}
	defer work.discard()

	// Check withdrawals fit max block size.
	// Due to the cap on withdrawal count, this can actually never happen, but we still need to
	// check to ensure the CL notices there's a problem if the withdrawal cap is ever lifted.
	maxBlockSize := params.MaxBlockSize - maxBlockSizeBufferZone
	if genParam.withdrawals.Size() > maxBlockSize {
		return &newPayloadResult{err: errors.New("withdrawals exceed max block size")}
	}
	// Also add size of withdrawals to work block size.
	work.size += uint64(genParam.withdrawals.Size())

	if !genParam.noTxs {
		// If forceOverrides is true and overrideTxs is not empty, commit the override transactions
		// otherwise, fill the block with the current transactions from the txpool
		if genParam.forceOverrides && len(genParam.overrideTxs) > 0 {
			for _, tx := range genParam.overrideTxs {
				work.state.SetTxContext(tx.Hash(), work.tcount, uint32(work.tcount+1))
				if err := miner.commitTransaction(ctx, work, tx); err != nil {
					// all passed transactions HAVE to be valid at this point
					return &newPayloadResult{err: err}
				}
			}
		} else {
			interrupt := new(atomic.Int32)
			timer := time.AfterFunc(miner.config.Recommit, func() {
				interrupt.Store(commitInterruptTimeout)
			})
			defer timer.Stop()

			err := miner.fillTransactions(ctx, interrupt, work)
			if errors.Is(err, errBlockInterruptedByTimeout) {
				log.Warn("Block building is interrupted", "allowance", common.PrettyDuration(miner.config.Recommit))
			}
		}
	}
	// Construct the block body, the withdrawal list should never be null
	// if Shanghai has been activated.
	body := types.Body{
		Transactions: work.txs,
		Withdrawals:  genParam.withdrawals,
	}
	if miner.chainConfig.IsXDC() {
		// XDPoS rejects headers with a WithdrawalsHash (#1417).
		body.Withdrawals = nil
	} else if !miner.chainConfig.IsShanghai(work.header.Number, work.header.Time) {
		if body.Withdrawals != nil {
			return &newPayloadResult{err: errors.New("unexpected withdrawals before shanghai")}
		}
	} else {
		if body.Withdrawals == nil {
			body.Withdrawals = make([]*types.Withdrawal, 0)
		}
	}

	allLogs := make([]*types.Log, 0)
	for _, r := range work.receipts {
		allLogs = append(allLogs, r.Logs...)
	}

	// Collect consensus-layer requests if Prague is enabled.
	requests, bal, err := core.PostExecution(ctx, miner.chainConfig, work.header.Number, work.header.Time, allLogs, genParam.withdrawals, work.evm, uint32(work.tcount+1))
	if err != nil {
		return &newPayloadResult{err: err}
	}
	if requests != nil && !miner.chainConfig.IsXDC() {
		reqHash := types.CalcRequestsHash(requests)
		work.header.RequestsHash = &reqHash
	}
	work.bal.Merge(bal)

	// Apply the consensus-specific post-transaction changes
	miner.engine.Finalize(miner.chain, work.header, work.state, &body)

	// Assemble the block for delivery.
	_, _, assembleSpanEnd := telemetry.StartSpan(ctx, "miner.AssembleBlock")
	block := core.AssembleBlock(miner.chain, work.header, work.state, &body, work.receipts, work.bal)
	assembleSpanEnd(nil)

	// Check for db errors. If anything happened during the mining or IntermediateRoot, such as a
	// weird flush or a trie node missing, we need to bail out and not create a block.
	if dbErr := work.state.Error(); dbErr != nil {
		return &newPayloadResult{err: fmt.Errorf("%w: %v", errStateReadFailure, dbErr)}
	}
	// The receipts were made before the block hash was known (see applyTransaction).
	hash := block.Hash()
	for _, receipt := range work.receipts {
		receipt.BlockHash = hash
		for _, l := range receipt.Logs {
			l.BlockHash = hash
		}
	}
	return &newPayloadResult{
		block:       block,
		fees:        totalFees(block, work.receipts),
		sidecars:    work.sidecars,
		stateDB:     work.state,
		receipts:    work.receipts,
		requests:    requests,
		witness:     work.witness,
		revertedTxs: work.revertedTxs,
		revertedIdx: work.revertedIdx,
	}
}

// prepareWork constructs the sealing task according to the given parameters,
// either based on the last chain head or specified parent. In this function
// the pending transactions are not filled yet, only the empty task returned.
func (miner *Miner) prepareWork(ctx context.Context, genParams *generateParams, witness bool) (result *environment, err error) {
	_, _, spanEnd := telemetry.StartSpan(ctx, "miner.prepareWork")
	defer spanEnd(&err)
	miner.confMu.RLock()
	defer miner.confMu.RUnlock()

	// Find the parent block for sealing task
	parent := miner.chain.CurrentBlock()
	if genParams.parentHash != (common.Hash{}) {
		block := miner.chain.GetBlockByHash(genParams.parentHash)
		if block == nil {
			return nil, errors.New("missing parent")
		}
		parent = block.Header()
	}
	// Sanity check the timestamp correctness, recap the timestamp
	// to parent+1 if the mutation is allowed.
	timestamp := genParams.timestamp
	if parent.Time >= timestamp {
		if genParams.forceTime {
			return nil, fmt.Errorf("invalid timestamp, parent %d given %d", parent.Time, timestamp)
		}
		timestamp = parent.Time + 1
	}
	// Post-Amsterdam use TargetGasLimit provided by CL
	number := new(big.Int).Add(parent.Number, common.Big1)
	gasCeil := miner.config.GasCeil
	if miner.chainConfig.IsAmsterdam(number, timestamp) && genParams.targetGasLimit != nil {
		gasCeil = *genParams.targetGasLimit
	}
	// Construct the sealing block header.
	header := &types.Header{
		ParentHash: parent.Hash(),
		Number:     number,
		GasLimit:   core.CalcGasLimit(parent.GasLimit, gasCeil),
		Time:       timestamp,
		Coinbase:   genParams.coinbase,
	}
	// DynamicGasLimitBlock (#1528): XDC chains that set this field use the
	// static GasCeil before the fork, and CalcGasLimit after it. When nil
	// (mainnet, unset), the CalcGasLimit value set above is kept unchanged —
	// preserving the existing behavior. Canonical: v2.9.3 miner/worker.go.
	if miner.chainConfig.XDPoS != nil && miner.chainConfig.DynamicGasLimitBlock != nil {
		if miner.chainConfig.IsDynamicGasLimit(header.Number) {
			header.GasLimit = core.CalcGasLimit(parent.GasLimit, gasCeil)
		} else {
			header.GasLimit = gasCeil
		}
	}
	// Set the extra field.
	if len(miner.config.ExtraData) != 0 {
		header.Extra = miner.config.ExtraData
	}
	if genParams.forceOverrides {
		header.Extra = genParams.overrideExtraData
	}
	// Set the randomness field from the beacon chain if it's available.
	if genParams.random != (common.Hash{}) {
		header.MixDigest = genParams.random
	}
	// Set baseFee and GasLimit if we are on an EIP-1559 chain
	if miner.chainConfig.IsLondon(header.Number) {
		header.BaseFee = eip1559.CalcBaseFee(miner.chainConfig, parent)
		if !miner.chainConfig.IsLondon(parent.Number) {
			parentGasLimit := parent.GasLimit * miner.chainConfig.ElasticityMultiplier()
			header.GasLimit = core.CalcGasLimit(parentGasLimit, miner.config.GasCeil)
		}
	}
	// Run the consensus preparation with the default or customized consensus engine.
	// Note that the `header.Time` may be changed.
	if err := miner.engine.Prepare(miner.chain, header); err != nil {
		log.Error("Failed to prepare header for sealing", "err", err)
		return nil, err
	}
	// Apply EIP-4844, EIP-4788. XDPoS headers never carry these fields (#1417).
	if miner.chainConfig.IsCancun(header.Number, header.Time) && !miner.chainConfig.IsXDC() {
		var excessBlobGas uint64
		if miner.chainConfig.IsCancun(parent.Number, parent.Time) {
			excessBlobGas = eip4844.CalcExcessBlobGas(miner.chainConfig, parent, timestamp)
		}
		header.BlobGasUsed = new(uint64)
		header.ExcessBlobGas = &excessBlobGas
		header.ParentBeaconRoot = genParams.beaconRoot
	}
	// Apply EIP-7843.
	if miner.chainConfig.IsAmsterdam(header.Number, header.Time) && !miner.chainConfig.IsXDC() {
		if genParams.slotNum == nil {
			return nil, errors.New("no slot number set post-amsterdam")
		}
		header.SlotNumber = genParams.slotNum
	}
	// Could potentially happen if starting to mine in an odd state.
	// Note genParams.coinbase can be different with header.Coinbase
	// since clique algorithm can modify the coinbase field in header.
	env, err := miner.makeEnv(parent, header, genParams.coinbase, witness)
	if err != nil {
		log.Error("Failed to create sealing context", "err", err)
		return nil, err
	}
	// Run pre-execution system calls
	env.bal.Merge(core.PreExecution(ctx, header.ParentBeaconRoot, parent, miner.chainConfig, env.evm, header.Number, header.Time))
	return env, nil
}

// makeEnv creates a new environment for the sealing block.
func (miner *Miner) makeEnv(parent *types.Header, header *types.Header, coinbase common.Address, witness bool) (*environment, error) {
	// Retrieve the parent state to execute on top.
	statedb, err := miner.chain.StateAtForkBoundary(parent, header)
	if err != nil {
		return nil, err
	}
	var bundle *stateless.Witness
	if witness {
		bundle, err = stateless.NewWitness(header, miner.chain, false)
		if err != nil {
			return nil, err
		}
	}
	statedb.StartPrefetcher("miner", bundle)
	evm := vm.NewEVM(core.NewEVMBlockContext(header, miner.chain, &coinbase), statedb, miner.chainConfig, vm.Config{})
	evm.SetJumpDestCache(miner.chain.JumpDestCache())
	evm.SetPrecompileCache(miner.chain.PrecompileCache())

	// Note the passed coinbase may be different with header.Coinbase.
	return &environment{
		signer:     types.MakeSigner(miner.chainConfig, header.Number, header.Time),
		state:      statedb,
		size:       uint64(header.Size()),
		coinbase:   coinbase,
		blockOwner: state.GetCandidateOwner(statedb, coinbase),
		gasPool:    core.NewGasPool(header.GasLimit),
		header:     header,
		bal:        bal.NewConstructionBlockAccessList(),
		witness:    statedb.Witness(),
		evm:        evm,
	}, nil
}

func (miner *Miner) commitTransaction(ctx context.Context, env *environment, tx *types.Transaction) (err error) {
	ctx, _, spanEnd := telemetry.StartSpan(ctx, "miner.commitTransaction")
	defer spanEnd(&err)
	if tx.Type() == types.BlobTxType {
		return miner.commitBlobTransaction(ctx, env, tx)
	}
	receipt, bal, err := miner.applyTransaction(ctx, env, tx)
	if err != nil {
		return err
	}
	env.txs = append(env.txs, tx)
	env.receipts = append(env.receipts, receipt)
	env.size += tx.Size()
	env.tcount++
	// Track committed signing txs for the per-block cap (F-2026-19467).
	if core.RouteTransaction(miner.chainConfig, env.header.Number, tx) == core.TxRouteSign {
		env.signingTxCount++
	}
	env.bal.Merge(bal)
	return nil
}

func (miner *Miner) commitBlobTransaction(ctx context.Context, env *environment, tx *types.Transaction) error {
	sc := tx.BlobTxSidecar()
	if sc == nil {
		panic("blob transaction without blobs in miner")
	}
	// Checking against blob gas limit: It's kind of ugly to perform this check here, but there
	// isn't really a better place right now. The blob gas limit is checked at block validation time
	// and not during execution. This means core.ApplyTransaction will not return an error if the
	// tx has too many blobs. So we have to explicitly check it here.
	maxBlobs := miner.maxBlobsPerBlock(env.header.Time)
	if env.blobs+len(sc.Blobs) > maxBlobs {
		return errors.New("max data blobs reached")
	}
	receipt, bal, err := miner.applyTransaction(ctx, env, tx)
	if err != nil {
		return err
	}
	txNoBlob := tx.WithoutBlobTxSidecar()
	env.txs = append(env.txs, txNoBlob)
	env.receipts = append(env.receipts, receipt)
	env.sidecars = append(env.sidecars, sc)
	env.blobs += len(sc.Blobs)
	env.size += txNoBlob.Size()
	*env.header.BlobGasUsed += receipt.BlobGasUsed
	env.tcount++
	env.bal.Merge(bal)
	return nil
}

// applyTransaction runs the transaction. If execution fails, state and gas pool are reverted.
//
// XDC: this MUST mirror the special-transaction dispatch in
// core/state_processor.go Process, or the mine-path and import-path compute
// different state roots and the producer rejects its own block with
// "invalid merkle root" (#952 / apothem 83,088,792). Specifically:
//   - signing txs to BlockSignersBinary (0x89) after TIPSigning run through
//     ApplySigningTransaction (zero-gas, no EVM), NOT the normal EVM path;
//   - XDCx txs to 0x91-0x94 in the TIPXDCXReceiver window run through
//     ApplyEmptyTransaction (both via core.RouteTransaction);
//   - all other txs route the TRC21 gas fee to the candidate-owner of env.coinbase:
//     read at block start before TIPUpgradePenalty, from state for each tx after.
func (miner *Miner) applyTransaction(ctx context.Context, env *environment, tx *types.Transaction) (*types.Receipt, *bal.ConstructionBlockAccessList, error) {
	var (
		snap        = env.state.Snapshot()
		gp          = env.gasPool.Snapshot()
		config      = miner.chainConfig
		blockNumber = env.header.Number
		// blockHash is tentative (block not sealed yet); it is only stamped into
		// the receipt's BlockHash (fixed up at assembly) and is NOT part of the
		// state root or the receipts trie, so a tentative value is safe here.
		blockHash = env.header.Hash()
		receipt   *types.Receipt
		txBAL     *bal.ConstructionBlockAccessList
		err       error
	)
	// Recover the sender first and route through core.RouteTransaction, the
	// same order and helper core.StateProcessor.Process uses.
	var (
		msg   *core.Message
		route = core.RouteTransaction(config, blockNumber, tx)
	)
	msg, err = core.TransactionToMessage(tx, types.MakeSigner(config, blockNumber, env.header.Time), env.header.BaseFee)
	if err == nil {
		switch route {
		case core.TxRouteSign:
			receipt, err = core.ApplySigningTransaction(config, env.state, blockNumber, blockHash, tx, env.gasPool.Used())
		case core.TxRouteEmpty:
			receipt, err = core.ApplyEmptyTransaction(config, env.state, blockNumber, blockHash, tx, env.gasPool.Used())
		default:
			tokenFee := env.trc21Fee != nil && core.ApplyTRC21TokenFee(config, msg, env.trc21Fee, tx, blockNumber)
			// The fee owner follows core.Process, so a block holds the same fee
			// routing when it is built and when it is imported: read per tx from
			// TIPUpgradePenalty, the block-start owner before it (F-2026-20641).
			owner := env.blockOwner
			if config.IsTIPUpgradePenalty(blockNumber) {
				owner = state.GetCandidateOwner(env.state, env.coinbase)
			}
			receipt, txBAL, err = core.ApplyTransactionWithEVM(ctx, msg, env.gasPool, env.state, blockNumber, blockHash, env.header.Time, tx, env.evm, owner)
			if err == nil && tokenFee {
				core.SettleTRC21TokenFee(config, env.state, msg, tx, receipt, blockNumber, env.trc21Fee, env.trc21Updated, env.trc21FeeUsed)
			}
		}
	}
	if err != nil {
		// A failed signing tx returns before it finalises the state, so it
		// changes nothing and there is nothing to revert. Its success path
		// finalises the state, which drops every snapshot, so reverting to
		// snap is never safe for this route ("revision id 0 cannot be
		// reverted").
		if route != core.TxRouteSign {
			env.state.RevertToSnapshot(snap)
		}
		env.gasPool.Set(gp)

		env.revertedTxs = append(env.revertedTxs, tx.WithoutBlobTxSidecar())
		env.revertedIdx = append(env.revertedIdx, uint32(env.tcount))
		return nil, nil, err
	}
	env.header.GasUsed = env.gasPool.Used()
	return receipt, txBAL, nil
}

func minerSkipsBlacklisted(number uint64, from common.Address, to *common.Address) bool {
	if number < common.BlackListHFNumber {
		return false
	}
	return common.IsInBlacklist(&from) || common.IsInBlacklist(to)
}

func (miner *Miner) commitTransactions(ctx context.Context, env *environment, plainTxs, blobTxs *txorder.TransactionsByPriceAndNonce, interrupt *atomic.Int32) error {
	ctx, _, spanEnd := telemetry.StartSpan(ctx, "miner.commitTransactions")
	defer spanEnd(nil)

	var (
		isCancun    = miner.chainConfig.IsCancun(env.header.Number, env.header.Time)
		isAmsterdam = miner.chainConfig.IsAmsterdam(env.header.Number, env.header.Time)
	)
	// The smallest gas limit a transaction may carry, EIP-2780 lowers
	// the intrinsic floor after Amsterdam.
	minTxGas := params.TxGas
	if isAmsterdam {
		minTxGas = params.TxBaseCost2780
	}
	for {
		// Check interruption signal and abort building if it's fired.
		if interrupt != nil {
			if signal := interrupt.Load(); signal != commitInterruptNone {
				return signalToErr(signal)
			}
		}
		// If we don't have enough gas for any further transactions then we're done.
		if env.gasPool.Available(isAmsterdam) < minTxGas {
			log.Trace("Not enough gas for further transactions", "have", env.gasPool, "want", minTxGas)
			break
		}
		// XDC: stop once the soft per-block cap is reached (#1665).
		if env.softGasCap > 0 && env.gasPool.Used() >= env.softGasCap {
			log.Trace("Soft block gas cap reached", "used", env.gasPool.Used(), "cap", env.softGasCap)
			break
		}
		// If we don't have enough blob space for any further blob transactions,
		// skip that list altogether
		if !blobTxs.Empty() && env.blobs >= miner.maxBlobsPerBlock(env.header.Time) {
			log.Trace("Not enough blob space for further blob transactions")
			blobTxs.Clear()
			// Fall though to pick up any plain txs
		}
		// Retrieve the next transaction and abort if all done.
		var (
			ltx *txpool.LazyTransaction
			txs *txorder.TransactionsByPriceAndNonce
		)
		pltx, ptip := plainTxs.Peek()
		bltx, btip := blobTxs.Peek()

		switch {
		case pltx == nil:
			txs, ltx = blobTxs, bltx
		case bltx == nil:
			txs, ltx = plainTxs, pltx
		default:
			if ptip.Lt(btip) {
				txs, ltx = blobTxs, bltx
			} else {
				txs, ltx = plainTxs, pltx
			}
		}
		if ltx == nil {
			break
		}
		// If we don't have enough space for the next transaction, skip the account.
		if env.gasPool.Available(isAmsterdam) < ltx.Gas {
			log.Trace("Not enough gas left for transaction", "hash", ltx.Hash, "have", env.gasPool, "needed", ltx.Gas)
			txs.Pop()
			continue
		}

		// Most of the blob gas logic here is agnostic as to if the chain supports
		// blobs or not, however the max check panics when called on a chain without
		// a defined schedule, so we need to verify it's safe to call.
		if isCancun {
			left := miner.maxBlobsPerBlock(env.header.Time) - env.blobs
			if left < int(ltx.BlobGas/params.BlobTxBlobGasPerBlob) {
				log.Trace("Not enough blob space left for transaction", "hash", ltx.Hash, "left", left, "needed", ltx.BlobGas/params.BlobTxBlobGasPerBlob)
				txs.Pop()
				continue
			}
		}

		// Transaction seems to fit, pull it up from the pool
		tx := ltx.Resolve()
		if tx == nil {
			log.Trace("Ignoring evicted transaction", "hash", ltx.Hash)
			txs.Pop()
			continue
		}

		// if inclusion of the transaction would put the block size over the
		// maximum we allow, don't add any more txs to the payload.
		if !env.txFitsSize(tx) {
			break
		}
		// Error may be ignored here. The error has already been checked
		// during transaction acceptance in the transaction pool.
		from, _ := types.Sender(env.signer, tx)
		if minerSkipsBlacklisted(env.header.Number.Uint64(), from, tx.To()) {
			log.Trace("Skipping blacklisted transaction", "hash", ltx.Hash, "from", from)
			txs.Pop()
			continue
		}

		// Check whether the tx is replay protected. If we're not in the EIP155 hf
		// phase, start ignoring the sender until we do.
		if tx.Protected() && !miner.chainConfig.IsEIP155(env.header.Number) {
			log.Trace("Ignoring replay protected transaction", "hash", ltx.Hash, "eip155", miner.chainConfig.EIP155Block)
			txs.Pop()
			continue
		}
		// XDC: canonical miner filter for 0x89 signing txs (XDPoSChain
		// miner/worker.go:1141-1150). Skip short data and txs that sign a
		// block at or above the one being built. Import is not affected.
		if to := tx.To(); to != nil && *to == common.BlockSignersBinary {
			data := tx.Data()
			if len(data) < 68 {
				log.Trace("Ignoring signing transaction with short data", "hash", ltx.Hash, "len", len(data))
				txs.Pop()
				continue
			}
			if signed := new(big.Int).SetBytes(data[4:36]).Uint64(); signed >= env.header.Number.Uint64() {
				log.Trace("Ignoring signing transaction for a future block", "hash", ltx.Hash, "signed", signed, "number", env.header.Number)
				txs.Pop()
				continue
			}
			// Cap signing txs per block at 2 × MaxMasternodesV2 (mainnet: 216).
			// Signing txs bypass the gas pool so softGasCap and pool-depletion
			// checks cannot bound them; txFitsSize alone allows ~30 000 at 8 MiB.
			// This limit stops padding by spam accounts while leaving 2× headroom
			// above the masternode ceiling for any legitimate signing burst
			// (F-2026-19467). Import is not affected.
			if env.signingTxCount >= maxSigningTxsPerBlock(miner.chainConfig) {
				log.Trace("Signing tx per-block cap reached, skipping", "hash", ltx.Hash, "count", env.signingTxCount)
				txs.Pop()
				continue
			}
		}
		// XDC: empty-route txs (0x91-0x94, ApplyEmptyTransaction) do not advance
		// the sender's nonce. Skip any such tx already in the canonical chain so
		// the same payload is never included in two consecutive blocks (Fixes #1702).
		if core.RouteTransaction(miner.chainConfig, env.header.Number, tx) == core.TxRouteEmpty {
			if lookup, _ := miner.chain.GetCanonicalTransaction(tx.Hash()); lookup != nil {
				log.Trace("Skipping already-included empty-route tx", "hash", ltx.Hash)
				txs.Pop()
				continue
			}
		}
		// Start executing the transaction
		env.state.SetTxContext(tx.Hash(), env.tcount, uint32(env.tcount+1))

		err := miner.commitTransaction(ctx, env, tx)
		switch {
		case errors.Is(err, core.ErrNonceTooLow):
			// New head notification data race between the transaction pool and miner, shift
			log.Trace("Skipping transaction with low nonce", "hash", ltx.Hash, "sender", from, "nonce", tx.Nonce())
			txs.Shift()

		case errors.Is(err, nil):
			// Everything ok, collect the logs and shift in the next transaction from the same account
			txs.Shift()

		default:
			// Transaction is regarded as invalid, drop all consecutive transactions from
			// the same sender because of `nonce-too-high` clause.
			log.Debug("Transaction failed, account skipped", "hash", ltx.Hash, "err", err)
			txs.Pop()
		}
	}
	return nil
}

// minerMinTip returns the tip floor for pending-tx selection. On XDC,
// --miner.gasprice is a floor on the total gas price, so the tip floor is
// max(gasPrice - baseFee, 0) as in XDPoSChain pendingMinTipForHeader; a tx
// that pays exactly the base fee is included (#2359). Other chains keep the
// upstream meaning (gasPrice is the tip floor).
func minerMinTip(cfg *params.ChainConfig, gasPrice, baseFee *big.Int) *big.Int {
	if !cfg.IsXDC() || baseFee == nil || gasPrice == nil {
		return gasPrice
	}
	tip := new(big.Int).Sub(gasPrice, baseFee)
	if tip.Sign() < 0 {
		return new(big.Int)
	}
	return tip
}

// fillTransactions retrieves the pending transactions from the txpool and fills them
// into the given sealing block. The transaction selection and ordering strategy can
// be customized with the plugin in the future.
func (miner *Miner) fillTransactions(ctx context.Context, interrupt *atomic.Int32, env *environment) (err error) {
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "miner.fillTransactions")
	defer spanEnd(&err)

	miner.confMu.RLock()
	tip := miner.config.GasPrice
	prio := miner.prio
	miner.confMu.RUnlock()

	tip = minerMinTip(miner.chainConfig, tip, env.header.BaseFee)
	// Retrieve the pending transactions pre-filtered by the 1559/4844 dynamic fees
	filter := txpool.PendingFilter{
		MinTip: uint256.MustFromBig(tip),
	}
	if env.header.BaseFee != nil {
		filter.BaseFee = uint256.MustFromBig(env.header.BaseFee)
	}
	if env.header.ExcessBlobGas != nil && !miner.chainConfig.IsXDC() {
		filter.BlobFee = uint256.MustFromBig(eip4844.CalcBlobFee(miner.chainConfig, env.header))
	}
	if miner.chainConfig.IsOsaka(env.header.Number, env.header.Time) && !miner.chainConfig.IsAmsterdam(env.header.Number, env.header.Time) {
		filter.GasLimitCap = params.MaxTxGas
	}
	filter.BlobTxs = false
	pendingPlainTxs, plainTxCount := miner.txpool.Pending(filter)

	filter.BlobTxs = true
	if miner.chainConfig.IsOsaka(env.header.Number, env.header.Time) {
		filter.BlobVersion = types.BlobSidecarVersion1
	} else {
		filter.BlobVersion = types.BlobSidecarVersion0
	}
	pendingBlobTxs, blobTxCount := miner.txpool.Pending(filter)
	span.SetAttributes(
		telemetry.IntAttribute("pending.plain.count", plainTxCount),
		telemetry.IntAttribute("pending.blob.count", blobTxCount),
	)

	// XDC: special txs (0x89 signing, 0x90 randomize) are built with gasPrice 0
	// and are price-exempt. Fed through the price heap with a base fee set, a
	// 0-price tx fails ErrGasFeeCapTooLow and its whole account is dropped
	// (#1428). Commit them first, outside the base-fee check, as canonical
	// XDPoSChain does (miner/ordering.go:137-160, miner/worker.go:1088).
	if specialTxs := splitSpecialTxs(pendingPlainTxs); len(specialTxs) > 0 {
		txs := txorder.NewTransactionsByPriceAndNonce(env.signer, specialTxs, nil)
		noBlobs := txorder.NewTransactionsByPriceAndNonce(env.signer, nil, nil)
		if err := miner.commitTransactions(ctx, env, txs, noBlobs, interrupt); err != nil {
			return err
		}
	}
	// Split the pending transactions into locals and remotes.
	prioPlainTxs, normalPlainTxs := make(map[common.Address][]*txpool.LazyTransaction), pendingPlainTxs
	prioBlobTxs, normalBlobTxs := make(map[common.Address][]*txpool.LazyTransaction), pendingBlobTxs

	for _, account := range prio {
		if txs := normalPlainTxs[account]; len(txs) > 0 {
			delete(normalPlainTxs, account)
			prioPlainTxs[account] = txs
		}
		if txs := normalBlobTxs[account]; len(txs) > 0 {
			delete(normalBlobTxs, account)
			prioBlobTxs[account] = txs
		}
	}
	// Fill the block with all available pending transactions.
	if len(prioPlainTxs) > 0 || len(prioBlobTxs) > 0 {
		plainTxs := txorder.NewTransactionsByPriceAndNonce(env.signer, prioPlainTxs, env.header.BaseFee)
		blobTxs := txorder.NewTransactionsByPriceAndNonce(env.signer, prioBlobTxs, env.header.BaseFee)

		if err := miner.commitTransactions(ctx, env, plainTxs, blobTxs, interrupt); err != nil {
			return err
		}
	}
	if len(normalPlainTxs) > 0 || len(normalBlobTxs) > 0 {
		plainTxs := txorder.NewTransactionsByPriceAndNonce(env.signer, normalPlainTxs, env.header.BaseFee)
		blobTxs := txorder.NewTransactionsByPriceAndNonce(env.signer, normalBlobTxs, env.header.BaseFee)

		if err := miner.commitTransactions(ctx, env, plainTxs, blobTxs, interrupt); err != nil {
			return err
		}
	}
	return nil
}

// splitSpecialTxs moves leading special txs (0x89/0x90) out of pending and
// returns them for priority commit.  Only the uninterrupted run of special txs
// at the front of each account's nonce queue is moved; a special tx that sits
// behind a paid nonce is kept in pending so newTxWithMinerFee can include it
// via Shift after the paid tx is committed (F-2026-19727).
// Accounts left without txs are removed from pending.
func splitSpecialTxs(pending map[common.Address][]*txpool.LazyTransaction) map[common.Address][]*txpool.LazyTransaction {
	special := make(map[common.Address][]*txpool.LazyTransaction)
	for from, txs := range pending {
		var normal []*txpool.LazyTransaction
		for _, ltx := range txs {
			if len(normal) == 0 {
				// Still in the leading special-tx prefix for this account.
				if tx := ltx.Resolve(); tx != nil && tx.KnownSpecialCall() {
					special[from] = append(special[from], ltx)
					continue
				}
			}
			normal = append(normal, ltx)
		}
		if len(normal) == 0 {
			delete(pending, from)
		} else {
			pending[from] = normal
		}
	}
	return special
}

// totalFees computes total consumed miner fees in Wei. Block transactions and receipts have to have the same order.
func totalFees(block *types.Block, receipts []*types.Receipt) *big.Int {
	baseFee := block.BaseFee()
	feesWei := new(big.Int)
	var gasUsed, product big.Int
	for i, tx := range block.Transactions() {
		minerFee, _ := tx.EffectiveGasTip(baseFee)
		gasUsed.SetUint64(receipts[i].GasUsed)
		product.Mul(&gasUsed, minerFee)
		feesWei.Add(feesWei, &product)
	}
	return feesWei
}

// signalToErr converts the interruption signal to a concrete error type for return.
// The given signal must be a valid interruption signal.
func signalToErr(signal int32) error {
	switch signal {
	case commitInterruptNewHead:
		return errBlockInterruptedByNewHead
	case commitInterruptResubmit:
		return errBlockInterruptedByRecommit
	case commitInterruptTimeout:
		return errBlockInterruptedByTimeout
	default:
		panic(fmt.Errorf("undefined signal %d", signal))
	}
}

// initTRC21Fee reads the TRC21 token fee capacities from the pre-tx state of
// env, as core/state_processor.go Process does before executing a block.
func (env *environment) initTRC21Fee() {
	env.trc21Fee = state.GetTRC21FeeCapacityFromState(env.state)
	env.trc21Updated = map[common.Address]*big.Int{}
	env.trc21FeeUsed = new(big.Int)
}

// finalizeTRC21Fee writes the drawn-down TRC21 capacities back before the
// block is finalized (core/state_processor.go Process: UpdateTRC21Fee).
func (env *environment) finalizeTRC21Fee() {
	if env.trc21Fee != nil {
		state.UpdateTRC21Fee(env.state, env.trc21Updated, env.trc21FeeUsed)
	}
}
