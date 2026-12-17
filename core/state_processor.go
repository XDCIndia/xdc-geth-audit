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

package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/misc"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/internal/telemetry"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

// StateProcessor is a basic Processor, which takes care of transitioning
// state from one point to another.
//
// StateProcessor implements Processor.
type StateProcessor struct {
	chain ChainContext // Chain context interface
}

// NewStateProcessor initialises a new StateProcessor.
func NewStateProcessor(chain ChainContext) *StateProcessor {
	return &StateProcessor{
		chain: chain,
	}
}

// chainConfig returns the chain configuration.
func (p *StateProcessor) chainConfig() *params.ChainConfig {
	return p.chain.Config()
}

// ApplyMulticall3HardFork installs the canonical Multicall3 runtime code at
// params.Multicall3Address on XDC chains once Prague is active.
//
// XDC cannot CREATE Multicall3 at its usual address (the deployer's nonce 0 is
// spent on XDC), so canonical XDPoSChain v2.9.3 (core/state_processor.go:101-120)
// installs it as a state change. It runs on every Prague block after genesis
// and installs only when the address has no code, so it normally fires once, at
// PragueBlock. Existing balance and storage are kept; the nonce is set to 1, the
// nonce a CREATE-deployed contract carries since EIP-161. Code that differs from
// the canonical runtime code panics, as canonical does.
//
// The legacy devnet (chain ID 5551) is the exception: its sealers run the
// XDPoSChain dev-upgrade line (XDC v2.7.0-devnet, 3bacbce5), which activates
// Prague at 50,000 (common/constants.devnet.go:32) but has no Multicall3
// install. Installing it there gives block 50,000 a different state root.
func ApplyMulticall3HardFork(config *params.ChainConfig, statedb vm.StateDB, blockNumber *big.Int) {
	if !config.IsXDC() || blockNumber.Sign() == 0 || !config.IsPragueBlock(blockNumber) {
		return
	}
	if config.ChainID != nil && config.ChainID.Uint64() == 5551 {
		return
	}
	if code := statedb.GetCode(params.Multicall3Address); len(code) > 0 {
		if !bytes.Equal(code, params.Multicall3RuntimeCode) {
			panic(fmt.Sprintf("multicall3 code mismatch: have %s want %s",
				crypto.Keccak256Hash(code), crypto.Keccak256Hash(params.Multicall3RuntimeCode)))
		}
		return
	}
	statedb.SetCode(params.Multicall3Address, params.Multicall3RuntimeCode, tracing.CodeChangeGenesis)
	statedb.SetNonce(params.Multicall3Address, 1, tracing.NonceChangeUnspecified)
}

// getCoinbaseOwner resolves the TRC21 fee recipient for the block. After
// TIPTRC21Fee (Apothem 23,779,191; mainnet 38,383,838), the masternode's
// owner — looked up from the validator contract (0x88) via GetCandidateOwner —
// receives the transaction-fee credit instead of the masternode itself. When
// no owner is registered the candidate-owner lookup returns the zero address
// and state_transition.go falls back to the standard coinbase routing.
// Mirrors XDPoSChain v2.6.8 core/state_processor.go getCoinbaseOwner.
func getCoinbaseOwner(engine consensus.Engine, statedb *state.StateDB, header *types.Header) common.Address {
	beneficiary, _ := engine.Author(header)
	return state.GetCandidateOwner(statedb, beneficiary)
}

// Process processes the state changes according to the Ethereum rules by running
// the transaction messages using the statedb and applying any rewards to both
// the processor (coinbase) and any included uncles.
//
// Process returns the receipts and logs accumulated during the process and
// returns the amount of gas that was used in the process. If any of the
// transactions failed to execute due to insufficient gas it will return an error.
func (p *StateProcessor) Process(ctx context.Context, block *types.Block, statedb *state.StateDB, jumpDestCache vm.JumpDestCache, precompileCache *vm.PrecompileCache, cfg vm.Config, execIndex *atomic.Int64, stats *ProcessStats) (*ProcessResult, error) {
	reason := sequentialExecutionReason(block, p.chainConfig(), statedb.Witness() != nil, cfg.Tracer != nil, cfg.DisableParallelExecution)
	if reason == nil {
		log.Debug("Executing block", "number", block.NumberU64(), "hash", block.Hash(), "path", "parallel")
		return p.processParallel(ctx, block, statedb, jumpDestCache, precompileCache, cfg, stats)
	}
	// XDC: capture pre-tx state for the XDPoS engine reward calculation.
	// Reward computation at checkpoint blocks must read account balances
	// BEFORE tx execution; without this, reward calculation uses post-tx
	// state and merkle root diverges at every Epoch checkpoint.
	parentState := statedb.Copy()
	log.Debug("Executing block", "number", block.NumberU64(), "hash", block.Hash(), "path", "sequential", "reason", reason)
	var (
		start       = time.Now()
		config      = p.chainConfig()
		receipts    = make(types.Receipts, 0, len(block.Transactions()))
		header      = block.Header()
		blockHash   = block.Hash()
		blockNumber = block.Number()
		allLogs     []*types.Log
		gp          = NewGasPool(block.GasLimit())

		// The receipts are digested on a pipeline of their own, fed as the
		// transactions finish, so the block bloom and the receipt root are
		// ready when the validator asks. With a tracer attached the blooms
		// stay in the loop, it is handed every receipt through OnTxEnd.
		eagerBloom = cfg.Tracer != nil
		pipeline   = newDigestPipeline(len(block.Transactions()), eagerBloom)
	)
	// Run out the pipeline on the paths that abandon the block half way through.
	defer pipeline.abandon()

	var tracingStateDB = vm.StateDB(statedb)
	if hooks := cfg.Tracer; hooks != nil {
		tracingStateDB = state.NewHookedState(statedb, hooks)
	}
	// Mutate the block and state according to any hard-fork specs
	if config.DAOForkSupport && config.DAOForkBlock != nil && config.DAOForkBlock.Cmp(block.Number()) == 0 {
		misc.ApplyDAOHardFork(tracingStateDB)
	}

	ApplyTIPSigningHardFork(config, statedb, blockNumber)

	parent := p.chain.GetHeader(block.ParentHash(), block.NumberU64()-1)
	if parent == nil {
		return nil, fmt.Errorf("missing parent %#x", block.ParentHash())
	}
	var (
		context         = NewEVMBlockContext(header, p.chain, nil)
		signer          = types.MakeSigner(config, header.Number, header.Time)
		evm             = vm.NewEVM(context, tracingStateDB, config, cfg)
		blockAccessList = bal.NewConstructionBlockAccessList()
	)
	defer evm.Release()

	if jumpDestCache != nil {
		evm.SetJumpDestCache(jumpDestCache)
	}
	if precompileCache != nil {
		evm.SetPrecompileCache(precompileCache)
	}
	// Run the pre-execution system calls
	blockAccessList.Merge(PreExecution(ctx, block.BeaconRoot(), parent, config, evm, block.Number(), block.Time()))

	// XDC: the TRC21 fee recipient, read once per block here. Before
	// TIPUpgradePenalty it stays the fee recipient of every tx of the block,
	// whatever an earlier tx did to the candidate's owner (see the loop).
	blockOwner := getCoinbaseOwner(p.chain.Engine(), statedb, header)

	// XDC: TRC21 token fees (XDPoSChain core/blockchain.go + Process). Tokens
	// registered in the TRC21 issuer pay the fees of transactions sent to them
	// from their fee capacity, read once from the parent state here and drawn
	// down as the block executes; UpdateTRC21Fee writes it back after the loop.
	var (
		tokensFee      = state.GetTRC21FeeCapacityFromState(statedb)
		balanceUpdated = map[common.Address]*big.Int{}
		totalFeeUsed   = new(big.Int)
	)

	// Iterate over and process the individual transactions
	for i, tx := range block.Transactions() {
		// Publish the progress, letting the prefetcher skip caught up work.
		// Must come before the XDC dispatch shortcuts below: a block composed
		// entirely of special (0x89/0x92/0x93) txs that `continue` past the
		// normal path would otherwise never publish progress, stalling the
		// coordinated prefetcher against a never-advancing index.
		if execIndex != nil {
			execIndex.Store(int64(i))
		}
		statedb.SetTxContext(tx.Hash(), i, uint32(i))

		// XDC: sender recovery comes before the special-tx dispatch, as in
		// canonical XDPoSChain (TransactionToMessage, then routeTransaction
		// inside ApplyTransactionWithEVM), so a tx with a bad signature is
		// rejected on every route, the 0x91-0x94 empty route included.
		//
		// The 256-bit width checks of TransactionToMessage apply to the EVM
		// route only. Canonical has no width check on its message conversion
		// (core/state_transition.go:170-206) and the signing and empty routes
		// never read the fee or value fields, so a 0x89 tx with a 257-bit gas
		// price is valid there. Only the sender is recovered for those routes.
		route := RouteTransaction(config, blockNumber, tx)
		var msg *Message
		if route == TxRouteEVM {
			var err error
			if msg, err = TransactionToMessage(tx, signer, header.BaseFee); err != nil {
				return nil, fmt.Errorf("could not apply tx %d [%v]: %w", i, tx.Hash().Hex(), err)
			}
		} else {
			from, err := types.Sender(signer, tx)
			if err != nil {
				return nil, fmt.Errorf("could not apply tx %d [%v]: %w", i, tx.Hash().Hex(), err)
			}
			msg = &Message{From: from}
		}
		// XDC: reject transactions from or to blacklisted addresses once the
		// chain has passed BlackListHFNumber.  Canonical XDPoSChain enforces
		// this check in Process (core/state_processor.go:170-180 in v2.9.2-testnet
		// and core/state_processor.go:96-105 in v2.7.1).  Without this check a
		// malicious block producer can transfer funds to/from a listed address;
		// other honest nodes on this client would accept the block while canonical
		// nodes reject it, causing a consensus split.  We keep the fork's naming
		// (blacklist, not denylist).
		if blockNumber.Uint64() >= common.BlackListHFNumber {
			if common.IsInBlacklist(&msg.From) {
				return nil, fmt.Errorf("tx %d [%v]: sender %v is blacklisted", i, tx.Hash().Hex(), msg.From.Hex())
			}
			if common.IsInBlacklist(tx.To()) {
				return nil, fmt.Errorf("tx %d [%v]: recipient %v is blacklisted", i, tx.Hash().Hex(), tx.To().Hex())
			}
		}
		// XDC: signing txs (0x89, from TIPSigning) and XDCx empty txs
		// (0x91-0x94, in the TIPXDCXReceiver window) bypass the EVM; see
		// RouteTransaction. Canonical XDPoSChain produces byte-identical
		// receipts on these paths and the parity gates depend on it.
		switch route {
		case TxRouteSign:
			receipt, err := ApplySigningTransaction(config, statedb, blockNumber, blockHash, tx, gp.Used())
			if err != nil {
				return nil, fmt.Errorf("could not apply signing tx %d [%v]: %w", i, tx.Hash().Hex(), err)
			}
			receipts = append(receipts, receipt)
			pipeline.feedReceipt(receipt)
			allLogs = append(allLogs, receipt.Logs...)
			continue
		case TxRouteEmpty:
			receipt, err := ApplyEmptyTransaction(config, statedb, blockNumber, blockHash, tx, gp.Used())
			if err != nil {
				return nil, fmt.Errorf("could not apply empty tx %d [%v]: %w", i, tx.Hash().Hex(), err)
			}
			receipts = append(receipts, receipt)
			pipeline.feedReceipt(receipt)
			allLogs = append(allLogs, receipt.Logs...)
			continue
		}
		tokenFee := ApplyTRC21TokenFee(config, msg, tokensFee, tx, blockNumber)
		// XDC: TRC21 fee recipient. After TIPTRC21Fee, the masternode's registered
		// candidate-owner (read from the validator contract 0x88) receives the
		// gas-fee credit instead of the masternode. The read point is a consensus
		// rule, gated on TIPUpgradePenalty (F-2026-20641): before it (mainnet,
		// legacy-profile nets; canonical XDPoSChain v2.7.1) the owner read at the
		// start of the block applies to every tx; from it (Apothem 83,600,000;
		// canonical v2.8.0 onward, XDC-HUNT-35) it is read from state for each tx,
		// so an owner change by an earlier tx applies to the fee of a later one.
		coinbaseOwner := blockOwner
		if config.IsTIPUpgradePenalty(blockNumber) {
			coinbaseOwner = getCoinbaseOwner(p.chain.Engine(), statedb, header)
		}
		statedb.SetTxContext(tx.Hash(), i, uint32(i+1))
		receipt, bal, err := applyTransactionWithEVM(ctx, msg, gp, statedb, blockNumber, blockHash, context.Time, tx, evm, eagerBloom, coinbaseOwner)
		if err != nil {
			return nil, fmt.Errorf("could not apply tx %d [%v]: %w", i, tx.Hash().Hex(), err)
		}
		if tokenFee {
			SettleTRC21TokenFee(config, statedb, msg, tx, receipt, blockNumber, tokensFee, balanceUpdated, totalFeeUsed)
		}
		receipts = append(receipts, receipt)
		pipeline.feedReceipt(receipt)
		allLogs = append(allLogs, receipt.Logs...)
		blockAccessList.Merge(bal)
	}
	state.UpdateTRC21Fee(statedb, balanceUpdated, totalFeeUsed)
	requests, bal, err := PostExecution(ctx, config, block.Number(), block.Time(), allLogs, block.Withdrawals(), evm, uint32(len(block.Transactions())+1))
	if err != nil {
		return nil, err
	}
	blockAccessList.Merge(bal)

	// XDC: Set parentState on the engine for reward calculation.
	if xdposEngine, ok := p.chain.Engine().(interface {
		SetParentState(post, pre *state.StateDB)
	}); ok {
		xdposEngine.SetParentState(statedb, parentState)
	}

	// Finalize the block, applying any consensus engine specific extras
	// (e.g. block rewards).
	p.chain.Engine().Finalize(p.chain, header, tracingStateDB, block.Body())

	// The access list is final, let the pipeline encode it while the block is
	// validated.
	pipeline.feedBAL(blockAccessList)

	// Join the receipts. They are only complete, and safe to hand back, once
	// the pipeline has filled in their blooms.
	pipeline.joinReceipts()

	if stats != nil {
		stats.addReads(statedb)
		stats.Total = time.Since(start)
		stats.Execution = stats.Total - stats.stateReads()
	}
	return &ProcessResult{
		Receipts: receipts,
		Requests: requests,
		Logs:     allLogs,
		GasUsed:  gp.Used(),
		pipeline: pipeline,
	}, nil
}

// ApplyTIPSigningHardFork wipes the BlockSigners contract (0x89) at the
// TIPSigning fork block (mainnet 3,000,000; Apothem 23,779,191), as canonical
// XDPoSChain does on import and in its miner (core.ApplyTIPSigningHardFork,
// miner/worker.go:889). After this block, signing transactions are handled by
// ApplySigningTransaction without invoking the contract's EVM code, so the
// on-chain code+storage at 0x89 is no longer needed and removing it shrinks
// the state trie. We MUST match the canonical behaviour exactly or the state
// root diverges at the fork block. Process and the XDPoS mint env both call it
// before the first transaction.
//
// Implementation note: the IntermediateRoot(false) call BEFORE SelfDestruct is
// required for pathdb correctness. Modern geth's pathdb commits mutations
// against the trie that was opened during the previous IntermediateRoot.
// Without first opening the trie here (against the pre-deletion originalRoot),
// the subsequent SelfDestruct + Finalise + IntermediateRoot path leaves the
// trie in a state where the deletion is recorded in mutations but does not
// produce the canonical post-deletion root.
//
// This must run in exactly this order: IntermediateRoot(false) → SelfDestruct
// → Finalise(true) → IntermediateRoot(true).
func ApplyTIPSigningHardFork(config *params.ChainConfig, statedb *state.StateDB, number *big.Int) {
	if config.EffectiveTIPSigningBlock().Cmp(number) == 0 {
		_ = statedb.IntermediateRoot(params.Rules{})
		statedb.SelfDestruct(common.BlockSignersBinary)
		statedb.Finalise(params.Rules{IsEIP158: true})
		_ = statedb.IntermediateRoot(params.Rules{IsEIP158: true})
	}
}

// PreExecution processes pre-execution state changes and system calls.
func PreExecution(ctx context.Context, beaconRoot *common.Hash, parent *types.Header, config *params.ChainConfig, evm *vm.EVM, number *big.Int, time uint64) *bal.ConstructionBlockAccessList {
	_, _, spanEnd := telemetry.StartSpan(ctx, "core.preExecution")
	defer spanEnd(nil)

	var blockAccessList *bal.ConstructionBlockAccessList
	if config.IsAmsterdam(number, time) {
		blockAccessList = bal.NewConstructionBlockAccessList()
	}
	// Mutate the state according to any hard-fork specs
	if config.DAOForkSupport && config.DAOForkBlock != nil && config.DAOForkBlock.Cmp(number) == 0 {
		misc.ApplyDAOHardFork(evm.StateDB)
	}
	// EIP-4788: only on chains with a consensus layer. XDC has no beacon
	// chain; Amsterdam XDC blocks carry ParentBeaconRoot=zeroHash as a
	// mandatory RLP placeholder, but the 4788 contract must not fire.
	if beaconRoot != nil && !config.IsXDC() {
		ProcessBeaconBlockRoot(*beaconRoot, evm, blockAccessList)
	}
	// XDC: Multicall3 install at Prague, before EIP-2935 as in canonical.
	ApplyMulticall3HardFork(config, evm.StateDB, number)
	// EIP-2935
	if config.IsPrague(number, time) {
		ProcessParentBlockHash(parent.Hash(), evm, blockAccessList)
	}
	return blockAccessList
}

// PostExecution processes the withdrawals and then the post-execution system
// calls when Prague is enabled. If Prague is not activated, it returns null
// requests to differentiate from empty requests.
func PostExecution(ctx context.Context, config *params.ChainConfig, number *big.Int, time uint64, allLogs []*types.Log, withdrawals types.Withdrawals, evm *vm.EVM, blockAccessIndex uint32) (requests [][]byte, blockAccessList *bal.ConstructionBlockAccessList, err error) {
	_, _, spanEnd := telemetry.StartSpan(ctx, "core.postExecution")
	defer spanEnd(&err)

	if config.IsAmsterdam(number, time) {
		blockAccessList = bal.NewConstructionBlockAccessList()
	}
	rules := config.Rules(number, true, time) // IsMerge is always true

	// Withdrawals are applied before the system calls
	if rules.IsShanghai {
		ProcessWithdrawals(withdrawals, evm, blockAccessIndex, blockAccessList)
	}
	// Read requests if Prague is enabled. XDC has no consensus layer: canonical
	// XDPoSChain runs no EIP-6110/7002/7251/8282 system calls, its headers carry
	// no requestsHash, and the queue contracts are never deployed. Requests stay
	// nil so ValidateState accepts the header without a requestsHash.
	if rules.IsPrague && !rules.IsXDC {
		requests = [][]byte{}
		// EIP-6110
		if err := ParseDepositLogs(&requests, allLogs, config); err != nil {
			return nil, nil, fmt.Errorf("failed to parse deposit logs: %w", err)
		}
		// EIP-7002
		if err := ProcessWithdrawalQueue(&requests, rules, evm, blockAccessIndex, blockAccessList); err != nil {
			return nil, nil, fmt.Errorf("failed to process withdrawal queue: %w", err)
		}
		// EIP-7251
		if err := ProcessConsolidationQueue(&requests, rules, evm, blockAccessIndex, blockAccessList); err != nil {
			return nil, nil, fmt.Errorf("failed to process consolidation queue: %w", err)
		}
	}

	if rules.IsAmsterdam && !rules.IsXDC {
		// EIP-8282
		if err := ProcessBuilderDepositQueue(&requests, rules, evm, blockAccessIndex, blockAccessList); err != nil {
			return nil, nil, fmt.Errorf("failed to process builder deposit queue: %w", err)
		}
		if err := ProcessBuilderExitQueue(&requests, rules, evm, blockAccessIndex, blockAccessList); err != nil {
			return nil, nil, fmt.Errorf("failed to process builder exit queue: %w", err)
		}
	}
	return requests, blockAccessList, nil
}

// ProcessWithdrawals credits the given withdrawals to their recipients.
func ProcessWithdrawals(withdrawals types.Withdrawals, evm *vm.EVM, blockAccessIndex uint32, blockAccessList *bal.ConstructionBlockAccessList) {
	rules := evm.GetRules()
	evm.StateDB.Prepare(rules, common.Address{}, common.Address{}, nil, nil, nil)
	evm.StateDB.SetTxContext(common.Hash{}, 0, blockAccessIndex)
	for _, w := range withdrawals {
		// Convert amount from gwei to wei.
		amount := new(uint256.Int).SetUint64(w.Amount)
		amount = amount.Mul(amount, uint256.NewInt(params.GWei))
		evm.StateDB.AddBalance(w.Address, amount, tracing.BalanceIncreaseWithdrawal)
	}
	accessList := evm.StateDB.Finalise(rules)
	if rules.IsAmsterdam {
		blockAccessList.Merge(accessList)
	}
}

// ApplyTransactionWithEVM attempts to apply a transaction to the given state database
// and uses the input parameters for its environment similar to ApplyTransaction. However,
// this method takes an already created EVM instance as input.
//
// The optional owner parameter (XDC) specifies the coinbase-owner address used for
// TRC21 fee routing post-TIPTRC21Fee. When no owner is supplied behaviour is
// bit-identical to upstream (refs #740/#742).
func ApplyTransactionWithEVM(ctx context.Context, msg *Message, gp *GasPool, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, blockTime uint64, tx *types.Transaction, evm *vm.EVM, owner ...common.Address) (*types.Receipt, *bal.ConstructionBlockAccessList, error) {
	return applyTransactionWithEVM(ctx, msg, gp, statedb, blockNumber, blockHash, blockTime, tx, evm, true, owner...)
}

// applyTransactionWithEVM is ApplyTransactionWithEVM with the receipt bloom
// filter optional. The block processor leaves it out and lets its receipt
// pipeline hash the logs instead.
func applyTransactionWithEVM(ctx context.Context, msg *Message, gp *GasPool, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, blockTime uint64, tx *types.Transaction, evm *vm.EVM, withBloom bool, owner ...common.Address) (receipt *types.Receipt, bal *bal.ConstructionBlockAccessList, err error) {
	_, _, spanEnd := telemetry.StartSpan(ctx, "core.ApplyTransactionWithEVM",
		telemetry.StringAttribute("tx.hash", tx.Hash().Hex()),
		telemetry.IntAttribute("tx.index", statedb.TxIndex()),
	)
	defer spanEnd(&err)

	var result *ExecutionResult
	if hooks := evm.Config.Tracer; hooks != nil {
		if hooks.OnTxStart != nil {
			hooks.OnTxStart(evm.GetVMContext(), tx, msg.From)
		}
		if hooks.HasTxEndHook() {
			defer func() {
				var usage *tracing.TxGasUsage
				if err == nil {
					usage = result.GasUsage
				}
				hooks.EmitTxEnd(receipt, usage, err)
			}()
		}
	}
	// XDC: canonical sets the sender balance of 60 mainnet blocks to a fixed
	// value before it applies the tx (core/state_processor.go:439 and :650 in
	// XDPoSChain v3.0.0-testnet-2). Non-EVM routes never reach this point.
	applyHistoricalBalanceBypass(statedb, blockNumber, msg.From)
	// Apply the transaction to the current state (included in the env).
	// Thread the optional owner through to ApplyMessage for TRC21 fee routing.
	result, err = ApplyMessage(evm, msg, gp, owner...)
	if err != nil {
		return nil, nil, err
	}
	// Update the state with pending changes.
	var root []byte
	if evm.ChainConfig().IsByzantium(blockNumber) {
		bal = evm.StateDB.Finalise(evm.GetRules())
	} else {
		root = statedb.IntermediateRoot(evm.GetRules()).Bytes()
	}
	receipt = makeReceipt(evm, result, statedb, blockNumber, blockHash, blockTime, tx, gp.CumulativeUsed(), root)
	if withBloom {
		receipt.Bloom = types.CreateBloom(receipt)
	}
	return receipt, bal, nil
}

// MakeReceipt generates the receipt object for a transaction given its execution result.
func MakeReceipt(evm *vm.EVM, result *ExecutionResult, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, blockTime uint64, tx *types.Transaction, cumulativeGas uint64, root []byte) *types.Receipt {
	receipt := makeReceipt(evm, result, statedb, blockNumber, blockHash, blockTime, tx, cumulativeGas, root)
	receipt.Bloom = types.CreateBloom(receipt)
	return receipt
}

// makeReceipt generates the receipt object without its bloom filter, which the
// caller either computes itself or leaves to the receipt pipeline.
func makeReceipt(evm *vm.EVM, result *ExecutionResult, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, blockTime uint64, tx *types.Transaction, cumulativeGas uint64, root []byte) *types.Receipt {
	// Create a new receipt for the transaction, storing the intermediate root
	// and gas used by the tx.
	//
	// The cumulative gas used equals the sum of gasUsed across all preceding
	// txs with refunded gas deducted.
	receipt := &types.Receipt{Type: tx.Type(), PostState: root, CumulativeGasUsed: cumulativeGas}
	if result.Failed() {
		receipt.Status = types.ReceiptStatusFailed
	} else {
		receipt.Status = types.ReceiptStatusSuccessful
	}
	receipt.TxHash = tx.Hash()

	// GasUsed = max(tx_gas_used - gas_refund, calldata_floor_gas_cost), unchanged
	// in the Amsterdam fork.
	receipt.GasUsed = result.UsedGas
	receipt.EffectiveGasPrice = evm.TxContext.GasPrice.ToBig()

	if tx.Type() == types.BlobTxType {
		receipt.BlobGasUsed = uint64(len(tx.BlobHashes()) * params.BlobTxBlobGasPerBlob)
		receipt.BlobGasPrice = evm.Context.BlobBaseFee
	}

	// If the transaction created a contract, store the creation address in the receipt.
	if tx.To() == nil {
		receipt.ContractAddress = crypto.CreateAddress(evm.TxContext.Origin, tx.Nonce())
	}

	// Set the receipt logs.
	receipt.Logs = statedb.GetLogs(tx.Hash(), blockNumber.Uint64(), blockHash, blockTime)
	receipt.BlockHash = blockHash
	receipt.BlockNumber = blockNumber
	receipt.TransactionIndex = uint(statedb.TxIndex())
	return receipt
}

// ApplyTransaction attempts to apply a transaction to the given state database
// and uses the input parameters for its environment. It returns the receipt
// for the transaction and an error if the transaction failed,
// indicating the block was invalid.
func ApplyTransaction(ctx context.Context, evm *vm.EVM, gp *GasPool, statedb *state.StateDB, header *types.Header, tx *types.Transaction) (*types.Receipt, *bal.ConstructionBlockAccessList, error) {
	msg, err := TransactionToMessage(tx, types.MakeSigner(evm.ChainConfig(), header.Number, header.Time), header.BaseFee)
	if err != nil {
		return nil, nil, err
	}
	// Create a new context to be used in the EVM environment
	return ApplyTransactionWithEVM(ctx, msg, gp, statedb, header.Number, header.Hash(), header.Time, tx, evm)
}

// systemCallGasBudget returns the gas budget for system calls.
func systemCallGasBudget(evm *vm.EVM) (gasLimit uint64, gasBudget vm.GasBudget) {
	if !evm.GetRules().IsAmsterdam {
		gasLimit = 30_000_000
		gasBudget = vm.NewGasBudget(gasLimit, 0)
	} else {
		// SYSTEM_MAX_SSTORES_PER_CALL = 16 is the upper bound on the number of
		// new storage slots a single system call is expected to write.
		stateBudget := params.SystemMaxSStoresPerCall * evm.Context.CostPerStateByte * params.StorageCreationSize
		gasLimit = 30_000_000
		gasBudget = vm.NewGasBudget(gasLimit, stateBudget)
	}
	return gasLimit, gasBudget
}

// ProcessBeaconBlockRoot applies the EIP-4788 system call to the beacon block root
// contract. This method is exported to be used in tests.
func ProcessBeaconBlockRoot(beaconRoot common.Hash, evm *vm.EVM, blockAccessList *bal.ConstructionBlockAccessList) {
	if tracer := evm.Config.Tracer; tracer != nil {
		onSystemCallStart(tracer, evm.GetVMContext())
		if tracer.OnSystemCallEnd != nil {
			defer tracer.OnSystemCallEnd()
		}
	}
	gasLimit, gasBudget := systemCallGasBudget(evm)
	msg := &Message{
		From:      params.SystemAddress,
		GasLimit:  gasLimit,
		GasPrice:  uint256.NewInt(0),
		GasFeeCap: uint256.NewInt(0),
		GasTipCap: uint256.NewInt(0),
		To:        &params.BeaconRootsAddress,
		Data:      beaconRoot[:],
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	evm.StateDB.Prepare(evm.GetRules(), common.Address{}, common.Address{}, nil, nil, nil)
	evm.StateDB.SetTxContext(common.Hash{}, 0, 0)
	evm.StateDB.AddAddressToAccessList(params.BeaconRootsAddress)

	// Unchecked system call (EIP-4788), failures are ignored as spec
	_, _, _ = evm.Call(msg.From, *msg.To, msg.Data, gasBudget, common.U2560)
	accessList := evm.StateDB.Finalise(evm.GetRules())
	if evm.GetRules().IsAmsterdam {
		blockAccessList.Merge(accessList)
	}
}

// ProcessParentBlockHash stores the parent block hash in the history storage contract
// as per EIP-2935/7709.
func ProcessParentBlockHash(prevHash common.Hash, evm *vm.EVM, blockAccessList *bal.ConstructionBlockAccessList) {
	// EIP-2935: if the history contract already carries code, it must be the
	// canonical bytecode. (Guards against a mis-seeded genesis alloc.)
	code := evm.StateDB.GetCode(params.HistoryStorageAddress)
	if len(code) > 0 && !bytes.Equal(code, params.HistoryStorageCode) {
		panic(fmt.Sprintf("history storage code mismatch: have %s want %s",
			crypto.Keccak256Hash(code), crypto.Keccak256Hash(params.HistoryStorageCode)))
	}

	// XDC activates Prague by BLOCK number and does NOT ship the history contract
	// in genesis. So at/after the Prague block, if the contract is absent, deploy
	// it and backfill the recent block-hash ring buffer directly — this is the
	// per-block state mutation canonical XDPoSChain applies at the Prague block
	// (e.g. devnet 5551 block 50,000 → stateRoot c0060c78…). Upstream time-based
	// Prague chains ship the contract pre-deployed, so len(code) > 0 and this is
	// skipped. Refs XDCIndia/ethOne#39.
	blockNumber := evm.Context.BlockNumber
	if forkBlock := evm.ChainConfig().PragueBlock; len(code) == 0 && forkBlock != nil &&
		blockNumber != nil && blockNumber.Cmp(forkBlock) >= 0 {
		if !evm.StateDB.Exist(params.HistoryStorageAddress) {
			evm.StateDB.CreateAccount(params.HistoryStorageAddress)
		}
		if evm.StateDB.GetNonce(params.HistoryStorageAddress) == 0 {
			evm.StateDB.SetNonce(params.HistoryStorageAddress, 1, tracing.NonceChangeUnspecified)
		}
		evm.StateDB.SetCode(params.HistoryStorageAddress, params.HistoryStorageCode, tracing.CodeChangeGenesis)
		if blockNumber.Sign() > 0 {
			end := blockNumber.Uint64() - 1
			start := end
			if end+1 > params.HistoryServeWindow {
				start = end + 1 - params.HistoryServeWindow
			}
			if forkBlock.Sign() > 0 {
				if forkStart := forkBlock.Uint64() - 1; forkStart > start {
					start = forkStart
				}
			}
			for n := start; n <= end; n++ {
				hash := evm.Context.GetHash(n)
				if hash == (common.Hash{}) {
					continue
				}
				evm.StateDB.SetState(params.HistoryStorageAddress, historyStorageKey(n), hash)
			}
		}
	}

	if tracer := evm.Config.Tracer; tracer != nil {
		onSystemCallStart(tracer, evm.GetVMContext())
		if tracer.OnSystemCallEnd != nil {
			defer tracer.OnSystemCallEnd()
		}
	}
	gasLimit, gasBudget := systemCallGasBudget(evm)
	msg := &Message{
		From:      params.SystemAddress,
		GasLimit:  gasLimit,
		GasPrice:  uint256.NewInt(0),
		GasFeeCap: uint256.NewInt(0),
		GasTipCap: uint256.NewInt(0),
		To:        &params.HistoryStorageAddress,
		Data:      prevHash.Bytes(),
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	evm.StateDB.Prepare(evm.GetRules(), common.Address{}, common.Address{}, nil, nil, nil)
	evm.StateDB.SetTxContext(common.Hash{}, 0, 0)
	evm.StateDB.AddAddressToAccessList(params.HistoryStorageAddress)

	// Unchecked system call (EIP-2935), failures are ignored as spec
	_, _, _ = evm.Call(msg.From, *msg.To, msg.Data, gasBudget, common.U2560)
	accessList := evm.StateDB.Finalise(evm.GetRules())
	if evm.GetRules().IsAmsterdam {
		blockAccessList.Merge(accessList)
	}
}

// historyStorageKey maps a block number to its slot in the EIP-2935 history
// ring buffer (HISTORY_SERVE_WINDOW entries).
func historyStorageKey(number uint64) common.Hash {
	ringIndex := number % params.HistoryServeWindow
	var key common.Hash
	binary.BigEndian.PutUint64(key[24:], ringIndex)
	return key
}

// ProcessWithdrawalQueue calls the EIP-7002 withdrawal queue contract.
// It returns the opaque request data returned by the contract.
func ProcessWithdrawalQueue(requests *[][]byte, rules params.Rules, evm *vm.EVM, blockAccessIndex uint32, blockAccessList *bal.ConstructionBlockAccessList) error {
	return processRequestsSystemCall(requests, rules, evm, 0x01, params.WithdrawalQueueAddress, blockAccessIndex, blockAccessList)
}

// ProcessConsolidationQueue calls the EIP-7251 consolidation queue contract.
// It returns the opaque request data returned by the contract.
func ProcessConsolidationQueue(requests *[][]byte, rules params.Rules, evm *vm.EVM, blockAccessIndex uint32, blockAccessList *bal.ConstructionBlockAccessList) error {
	return processRequestsSystemCall(requests, rules, evm, 0x02, params.ConsolidationQueueAddress, blockAccessIndex, blockAccessList)
}

// ProcessBuilderDepositQueue calls the EIP-8282 builder deposit contract.
// It returns the opaque request data returned by the contract.
func ProcessBuilderDepositQueue(requests *[][]byte, rules params.Rules, evm *vm.EVM, blockAccessIndex uint32, blockAccessList *bal.ConstructionBlockAccessList) error {
	return processRequestsSystemCall(requests, rules, evm, 0x03, params.BuilderDepositAddress, blockAccessIndex, blockAccessList)
}

// ProcessBuilderExitQueue calls the EIP-8282 builder exit contract.
// It returns the opaque request data returned by the contract.
func ProcessBuilderExitQueue(requests *[][]byte, rules params.Rules, evm *vm.EVM, blockAccessIndex uint32, blockAccessList *bal.ConstructionBlockAccessList) error {
	return processRequestsSystemCall(requests, rules, evm, 0x04, params.BuilderExitAddress, blockAccessIndex, blockAccessList)
}

func processRequestsSystemCall(requests *[][]byte, rules params.Rules, evm *vm.EVM, requestType byte, addr common.Address, blockAccessIndex uint32, blockAccessList *bal.ConstructionBlockAccessList) error {
	if evm.StateDB.GetCodeSize(addr) == 0 {
		return fmt.Errorf("empty system contract: no code at %v", addr)
	}
	if tracer := evm.Config.Tracer; tracer != nil {
		onSystemCallStart(tracer, evm.GetVMContext())
		if tracer.OnSystemCallEnd != nil {
			defer tracer.OnSystemCallEnd()
		}
	}
	gasLimit, gasBudget := systemCallGasBudget(evm)
	msg := &Message{
		From:      params.SystemAddress,
		GasLimit:  gasLimit,
		GasPrice:  uint256.NewInt(0),
		GasFeeCap: uint256.NewInt(0),
		GasTipCap: uint256.NewInt(0),
		To:        &addr,
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	evm.StateDB.Prepare(evm.GetRules(), common.Address{}, common.Address{}, nil, nil, nil)
	evm.StateDB.SetTxContext(common.Hash{}, 0, blockAccessIndex)
	evm.StateDB.AddAddressToAccessList(addr)
	ret, _, err := evm.Call(msg.From, *msg.To, msg.Data, gasBudget, common.U2560)
	bal := evm.StateDB.Finalise(evm.GetRules())
	if err != nil {
		return fmt.Errorf("system call failed to execute: %v", err)
	}
	if rules.IsAmsterdam {
		blockAccessList.Merge(bal)
	}
	if len(ret) == 0 {
		return nil // skip empty output
	}
	// Append prefixed requestsData to the requests list.
	requestsData := make([]byte, len(ret)+1)
	requestsData[0] = requestType
	copy(requestsData[1:], ret)
	*requests = append(*requests, requestsData)
	return nil
}

var depositTopic = common.HexToHash("0x649bbc62d0e31342afea4e5cd82d4049e7e1ee912fc0889aa790803be39038c5")

// ParseDepositLogs extracts the EIP-6110 deposit values from logs emitted by
// BeaconDepositContract.
func ParseDepositLogs(requests *[][]byte, logs []*types.Log, config *params.ChainConfig) error {
	deposits := make([]byte, 1) // note: first byte is 0x00 (== deposit request type)
	for _, log := range logs {
		if log.Address == config.DepositContractAddress && len(log.Topics) > 0 && log.Topics[0] == depositTopic {
			request, err := types.DepositLogToRequest(log.Data)
			if err != nil {
				return fmt.Errorf("unable to parse deposit data: %v", err)
			}
			deposits = append(deposits, request...)
		}
	}
	if len(deposits) > 1 {
		*requests = append(*requests, deposits)
	}
	return nil
}

func onSystemCallStart(tracer *tracing.Hooks, ctx *tracing.VMContext) {
	tracer.EmitSystemCallStart(ctx)
}

// FillAmsterdamHeader fills the mandatory Amsterdam optional header fields
// (canonical-empty placeholder hashes) and sets BlockAccessListHash from the
// accumulated BAL. Returns the encoded access list for attaching to the block
// via types.Block.WithAccessListUnsafe. Mutates header in place.
//
// Called by both AssembleBlock and the XDPoS sealing path
// (miner/xdpos_worker.go) so the two cannot diverge.
//
// gen_header_rlp.go note: the cascading null-placeholder encoder writes 0x80
// for a nil *common.Hash when a later optional field is non-nil; the struct
// decoder cannot decode 0x80 as a 32-byte hash, so every optional field that
// precedes BlockAccessListHash must be non-nil after Amsterdam.
func FillAmsterdamHeader(header *types.Header, blockAccessList *bal.ConstructionBlockAccessList) *bal.BlockAccessList {
	blobZero := uint64(0)
	zeroHash := common.Hash{}
	if header.BlobGasUsed == nil {
		header.BlobGasUsed = &blobZero
	}
	if header.ExcessBlobGas == nil {
		header.ExcessBlobGas = &blobZero
	}
	if header.ParentBeaconRoot == nil {
		// Zero hash, not nil. EIP-4788 is gated out for XDC in PreExecution.
		header.ParentBeaconRoot = &zeroHash
	}
	if header.RequestsHash == nil {
		header.RequestsHash = &types.EmptyRequestsHash
	}
	blal := blockAccessList.ToEncodingObj()
	balHash := blal.Hash()
	header.BlockAccessListHash = &balHash
	return blal
}

// AssembleBlock finalizes the state and assembles the block with provided
// body and receipts.
func AssembleBlock(chain consensus.ChainHeaderReader, header *types.Header, state *state.StateDB, body *types.Body, receipts []*types.Receipt, blockAccessList *bal.ConstructionBlockAccessList) *types.Block {
	var (
		accessList *bal.BlockAccessList
		done       = make(chan struct{})
		rules      = chain.Config().Rules(header.Number, header.Difficulty.Sign() == 0, header.Time)
	)
	go func() {
		header.DeriveBodyFields(body, receipts, trie.NewStackTrie(nil))
		if rules.IsAmsterdam {
			accessList = blockAccessList.ToEncodingObj()
			hash := accessList.Hash()
			header.BlockAccessListHash = &hash
		}
		close(done)
	}()
	defer func() { <-done }()

	root := state.IntermediateRoot(rules)
	<-done
	header.Root = root

	if !rules.IsAmsterdam {
		block := types.NewBlockWithHeader(header)
		if body != nil {
			block = block.WithBody(*body)
		}
		return block
	}
	// XDC Amsterdam: fill the placeholder fields and the access list hash.
	blal := FillAmsterdamHeader(header, blockAccessList)
	// WithdrawalsHash: types.NewBlock overrides it from body.Withdrawals
	// (nil → nil header). Pass an empty non-nil slice so NewBlock sets
	// WithdrawalsHash = &EmptyWithdrawalsHash.
	assemblyBody := body
	if body.Withdrawals == nil {
		assemblyBody = &types.Body{
			Transactions: body.Transactions,
			Uncles:       body.Uncles,
			Withdrawals:  types.Withdrawals{},
		}
	}
	return types.NewBlock(header, assemblyBody, receipts, trie.NewStackTrie(nil)).WithAccessListUnsafe(blal)
}

// TxRoute says which handler a transaction goes through while a block is
// processed or built.
type TxRoute uint8

const (
	// TxRouteEVM is an ordinary transaction executed by the EVM.
	TxRouteEVM TxRoute = iota
	// TxRouteSign is a signing tx handled by ApplySigningTransaction.
	TxRouteSign
	// TxRouteEmpty is an XDCx tx handled by ApplyEmptyTransaction.
	TxRouteEmpty
)

// RouteTransaction is the single place that decides the handler of a
// transaction, shared by block processing (Process) and block building
// (miner) so the two can never drift apart. It mirrors canonical XDPoSChain
// core/state_processor.go routeTransaction, order of checks included:
// 0x89 after TIPSigning is a signing tx; 0x92 (trading state), 0x93
// (lending), 0x91 (trading) and 0x94 (lending finalized trade) inside the
// TIPXDCXReceiver window are empty txs.
func RouteTransaction(config *params.ChainConfig, blockNumber *big.Int, tx *types.Transaction) TxRoute {
	to := tx.To()
	if to == nil {
		return TxRouteEVM
	}
	if *to == common.BlockSignersBinary && config.IsTIPSigning(blockNumber) {
		return TxRouteSign
	}
	switch *to {
	case common.TradingStateAddrBinary, common.XDCXLendingAddressBinary,
		common.XDCXAddrBinary, common.XDCXLendingFinalizedTradeAddressBinary:
		if config.IsTIPXDCXReceiver(blockNumber) {
			return TxRouteEmpty
		}
	}
	return TxRouteEVM
}

// ApplySigningTransaction handles XDC signing transactions at the tipSigning
// fork. Signing transactions to BlockSignersBinary (0x89) are processed without
// consuming gas — matches XDPoSChain behavior at block >= tipSigning
// (3,000,000 on mainnet). The EVM is bypassed entirely; only the sender's nonce
// is bumped and a minimal log is emitted.
//
// The optional cumulativeGasUsed parameter (XDC) is the receipt's cumulative
// gas counter at this index; passed by Process() from gp.CumulativeUsed().
// usedGas is NOT modified (signing txs consume zero gas). Refs #740/#742.
func ApplySigningTransaction(config *params.ChainConfig, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, tx *types.Transaction, cumulativeGasUsed uint64) (*types.Receipt, error) {
	// Check the sender and nonce before finalising the state. The legacy
	// Finalise below clears the journal without recording the pending
	// mutations in the block access list, so a signing tx that fails here
	// after it has finalised drops the nonce change of an earlier signing tx
	// from the BAL while keeping it in the state. A builder that tries a stale
	// signing tx after a valid one then seals a BAL hash that its own import,
	// which never sees the stale tx, rejects (net2040 halt at 1,193,551).
	// On success the order does not change the result: the pending mutations
	// at this point come from finalised system calls or earlier signing txs,
	// and finalising does not change the sender nonce.
	from, err := types.Sender(types.MakeSigner(config, blockNumber, 0), tx)
	if err != nil {
		return nil, err
	}
	nonce := statedb.GetNonce(from)
	if tx.Nonce() < nonce {
		return nil, fmt.Errorf("%w: signing tx nonce %d, state %d", ErrNonceTooLow, tx.Nonce(), nonce)
	}
	if tx.Nonce() > nonce {
		return nil, fmt.Errorf("%w: signing tx nonce %d, state %d", ErrNonceTooHigh, tx.Nonce(), nonce)
	}
	var root []byte
	if config.IsByzantium(blockNumber) {
		statedb.Finalise(params.Rules{IsEIP158: true})
	} else {
		root = statedb.IntermediateRoot(params.Rules{IsEIP158: config.IsEIP158(blockNumber)}).Bytes()
	}
	statedb.SetNonce(from, nonce+1, tracing.NonceChangeUnspecified)

	// Canonical XDPoSChain emits a minimal log with only Address (=
	// BlockSignersBinary) and BlockNumber set. The signing path short-circuits
	// EVM execution entirely, so the BlockSigner contract's
	// Sign(address,uint256,bytes32) event never actually fires on canonical —
	// only the Address bit contributes to the bloom. PR #654 attempted to mint
	// the contract's event manually, but canonical does not, so the rich form
	// caused bloom/receipt-root divergence past TIPSigning.
	sigLog := &types.Log{
		Address:     common.BlockSignersBinary,
		BlockNumber: blockNumber.Uint64(),
	}
	statedb.AddLog(sigLog)

	// Build receipt — gasUsed=0, cumulativeGasUsed unchanged. Canonical
	// XDPoSChain builds it with types.NewReceipt, which is always a legacy
	// receipt whatever the tx type (core/state_processor.go:505,
	// core/types/receipt.go:123-128); the type decides the receipt-trie
	// encoding, so a typed sign tx must still get a legacy receipt.
	receipt := &types.Receipt{
		Type:              types.LegacyTxType,
		PostState:         root,
		Status:            types.ReceiptStatusSuccessful,
		CumulativeGasUsed: cumulativeGasUsed,
		TxHash:            tx.Hash(),
		GasUsed:           0,
		BlockHash:         blockHash,
		BlockNumber:       blockNumber,
		TransactionIndex:  uint(statedb.TxIndex()),
	}
	receipt.Logs = statedb.GetLogs(tx.Hash(), blockNumber.Uint64(), blockHash, 0)
	receipt.Bloom = types.CreateBloom(receipt)
	return receipt, nil
}

// ApplyEmptyTransaction handles XDCx "empty" notifier transactions emitted
// between TIPXDCX (Apothem 23,779,191; mainnet 38,383,838) and
// TIPXDCXReceiverDisable (Apothem 66,825,000; mainnet 80,370,900) that target
// the XDCx contracts 0x91-0x94 (see RouteTransaction). Canonical
// XDPoSChain records the receipt with zero gas, a minimal single log carrying
// only the To address, and no nonce bump. cumulativeGasUsed is passed through
// unchanged. Without this dispatch the tx is run through the EVM, the receipt
// reports non-zero gas, and the state root + receipts root diverge starting
// at the very first TIPXDCX block.
func ApplyEmptyTransaction(config *params.ChainConfig, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, tx *types.Transaction, cumulativeGasUsed uint64) (*types.Receipt, error) {
	// Chain IDs 5151, 5050 and 5551 still have the empty-tx route open.
	// Mainnet and Apothem keep the historical zero-gas receipt with no nonce change.
	// The checks run before Finalise: Finalise drops every state snapshot, and a
	// caller (the miner) must be able to revert to its pre-tx snapshot on error.
	var (
		from    common.Address
		nonce   uint64
		tracked = emptyRouteTracksNonce(config)
	)
	if tracked {
		var err error
		from, err = types.Sender(types.MakeSigner(config, blockNumber, 0), tx)
		if err != nil {
			return nil, err
		}
		nonce = statedb.GetNonce(from)
		if tx.Nonce() < nonce {
			return nil, fmt.Errorf("%w: empty tx nonce %d, state %d", ErrNonceTooLow, tx.Nonce(), nonce)
		}
		if tx.Nonce() > nonce {
			return nil, fmt.Errorf("%w: empty tx nonce %d, state %d", ErrNonceTooHigh, tx.Nonce(), nonce)
		}
	}

	var root []byte
	if config.IsByzantium(blockNumber) {
		statedb.Finalise(params.Rules{IsEIP158: true})
	} else {
		root = statedb.IntermediateRoot(params.Rules{IsEIP158: config.IsEIP158(blockNumber)}).Bytes()
	}
	if tracked {
		statedb.SetNonce(from, nonce+1, tracing.NonceChangeUnspecified)
	}

	emptyLog := &types.Log{
		BlockNumber: blockNumber.Uint64(),
	}
	if to := tx.To(); to != nil {
		emptyLog.Address = *to
	}
	statedb.AddLog(emptyLog)

	// Legacy receipt whatever the tx type, as canonical types.NewReceipt
	// (core/state_processor.go:529); see ApplySigningTransaction.
	receipt := &types.Receipt{
		Type:              types.LegacyTxType,
		PostState:         root,
		Status:            types.ReceiptStatusSuccessful,
		CumulativeGasUsed: cumulativeGasUsed,
		TxHash:            tx.Hash(),
		GasUsed:           0,
		BlockHash:         blockHash,
		BlockNumber:       blockNumber,
		TransactionIndex:  uint(statedb.TxIndex()),
	}
	receipt.Logs = statedb.GetLogs(tx.Hash(), blockNumber.Uint64(), blockHash, 0)
	receipt.Bloom = types.CreateBloom(receipt)
	return receipt, nil
}

// ApplyTRC21TokenFee marks msg as a TRC21 token-fee message when tx is sent to a
// token registered in the TRC21 issuer: the fee is then paid from the token's
// capacity, at the TRC21 gas price of the block (XDPoSChain tx.AsMessage). It
// reports whether msg is one. Call it on the normal (non special-tx) path only.
func emptyRouteTracksNonce(config *params.ChainConfig) bool {
	if config == nil || config.ChainID == nil {
		return false
	}
	switch config.ChainID.Uint64() {
	case 5151, 5050, 5551:
		return true
	default:
		return false
	}
}

func ApplyTRC21TokenFee(config *params.ChainConfig, msg *Message, tokensFee map[common.Address]*big.Int, tx *types.Transaction, blockNumber *big.Int) bool {
	to := tx.To()
	if to == nil {
		return false
	}
	capacity, ok := tokensFee[*to]
	if !ok {
		return false
	}
	msg.BalanceTokenFee = capacity
	msg.GasPrice, _ = uint256.FromBig(params.TRC21GasPriceForBlock(config, blockNumber))
	return true
}

// SettleTRC21TokenFee draws the fee of an applied TRC21 token-fee transaction
// from its token's capacity and, when the transaction failed, charges the
// token's minFee (in tokens) from the sender to the issuer (XDPoSChain
// applyTransaction + Process).
func SettleTRC21TokenFee(config *params.ChainConfig, statedb *state.StateDB, msg *Message, tx *types.Transaction, receipt *types.Receipt, blockNumber *big.Int, tokensFee, balanceUpdated map[common.Address]*big.Int, totalFeeUsed *big.Int) {
	token := *tx.To()
	if receipt.Status == types.ReceiptStatusFailed {
		state.PayFeeWithTRC21TxFail(statedb, msg.From, token)
	}
	fee := params.TRC21GasFee(config, blockNumber, receipt.GasUsed)
	tokensFee[token] = new(big.Int).Sub(tokensFee[token], fee)
	balanceUpdated[token] = tokensFee[token]
	totalFeeUsed.Add(totalFeeUsed, fee)
}

// ApplyTransactionForTrace applies a transaction of a block the way Process
// does, for tracing and state regeneration (eth/tracers, eth/state_accessor):
// signing (0x89) and XDCx empty (0x91-0x94) txs take their non-EVM routes, a
// tx to a TRC21 token pays its fee from the token's capacity, and the fee goes
// to the coinbase owner. Replaying a block with plain ApplyMessage instead
// bumps the nonce on the empty route and charges TRC21 fees to the sender, so
// a later tx of the block fails ("nonce too low", "insufficient funds") where
// canonical XDPoSChain replays it (eth/state_accessor.go, core
// ApplyTransactionForReplay). A non-EVM tx is reported to the tracer as one
// top-level call that uses no gas, like XDPoSChain's call tracer does (#1626).
func ApplyTransactionForTrace(ctx context.Context, msg *Message, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, blockTime uint64, tx *types.Transaction, evm *vm.EVM) (*types.Receipt, error) {
	config := evm.ChainConfig()
	route := RouteTransaction(config, blockNumber, tx)
	if route == TxRouteEVM {
		capacity := state.GetTRC21FeeCapacityFromState(statedb)
		tokenFee := ApplyTRC21TokenFee(config, msg, capacity, tx, blockNumber)
		// Read per tx, i.e. the post-TIPUpgradePenalty rule. Before the fork the
		// consensus rule is the owner at block start, which this path does not
		// have; tracing is not consensus, so it is left as is.
		owner := state.GetCandidateOwner(statedb, evm.Context.Coinbase)
		receipt, _, err := ApplyTransactionWithEVM(ctx, msg, NewGasPool(msg.GasLimit), statedb, blockNumber, blockHash, blockTime, tx, evm, owner)
		if err == nil && tokenFee && receipt.Status == types.ReceiptStatusFailed {
			state.PayFeeWithTRC21TxFail(statedb, msg.From, *tx.To())
		}
		return receipt, err
	}
	hooks := evm.Config.Tracer
	if hooks != nil && hooks.OnTxStart != nil {
		hooks.OnTxStart(evm.GetVMContext(), tx, msg.From)
	}
	if hooks != nil && hooks.OnEnter != nil {
		hooks.OnEnter(0, byte(vm.CALL), msg.From, *tx.To(), tx.Data(), tx.Gas(), tx.Value())
	}
	var (
		receipt *types.Receipt
		err     error
	)
	if route == TxRouteSign {
		receipt, err = ApplySigningTransaction(config, statedb, blockNumber, blockHash, tx, 0)
	} else {
		receipt, err = ApplyEmptyTransaction(config, statedb, blockNumber, blockHash, tx, 0)
	}
	if hooks != nil && hooks.OnExit != nil {
		hooks.OnExit(0, nil, 0, err, err != nil)
	}
	if hooks != nil && hooks.OnTxEnd != nil {
		hooks.OnTxEnd(receipt, err)
	}
	return receipt, err
}
