// Copyright 2024 XDC Network
// Extended XDPoS API functions ported from v2.6.8
// Missing RPC functions for explorer/tooling compatibility

package XDPoS

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/XDPoS/utils"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
)

// V2BlockInfo contains V2-specific block information for RPC responses
type V2BlockInfo struct {
	Hash        common.Hash      `json:"hash"`
	Number      *big.Int         `json:"number"`
	Round       types.Round      `json:"round"`
	Masternodes []common.Address `json:"masternodes"`
	EncodedQC   string           `json:"encodedQC"`
	Error       string           `json:"error,omitempty"`
}

// MasternodesStatus is the XDPoS_getMasternodesByNumber response. Field names,
// order and omitempty tags match XinFinOrg/XDPoSChain consensus/XDPoS/api.go
// (v3.0.0-testnet-1, the version Apothem runs): PascalCase keys, the
// protector/observer/standby keys are omitted when empty, Error is null on
// success.
type MasternodesStatus struct {
	Epoch           uint64
	Number          uint64
	Round           types.Round
	MasternodesLen  int
	Masternodes     []common.Address
	PenaltyLen      int
	Penalty         []common.Address
	ProtectorLen    int              `json:",omitempty"`
	Protectornodes  []common.Address `json:",omitempty"`
	ObserverLen     int              `json:",omitempty"`
	Observernodes   []common.Address `json:",omitempty"`
	StandbynodesLen int              `json:",omitempty"`
	Standbynodes    []common.Address `json:",omitempty"`
	Error           error
}

// mainnetMasternodesStatus is the response of the XDPoSChain v2.6.8 mainnet
// nodes (consensus/XDPoS/api.go:68): no Epoch, and the standby list is always
// present, [] when empty.
type mainnetMasternodesStatus struct {
	Number          uint64
	Round           types.Round
	MasternodesLen  int
	Masternodes     []common.Address
	PenaltyLen      int
	Penalty         []common.Address
	StandbynodesLen int
	Standbynodes    []common.Address
	Error           error
}

// MessageStatus contains pool status information
type MessageStatus struct {
	VotePool    int `json:"votePool"`
	TimeoutPool int `json:"timeoutPool"`
}

// NetworkInfo contains network summary information
// The capitalised fields are the XDPoSChain NetworkInformation schema
// (consensus/XDPoS/api.go:61-69), so XDPoSChain consumers work unchanged; the
// lower-case fields are kept for existing XDC-Geth consumers (#2365).
type NetworkInfo struct {
	NetworkId     *big.Int `json:"networkId"`
	XDCValidators int      `json:"xdcValidators"`
	Epoch         uint64   `json:"epoch"`
	V2SwitchBlock *big.Int `json:"v2SwitchBlock,omitempty"`

	ChainNetworkId             *big.Int           `json:"NetworkId"`
	XDCValidatorAddress        common.Address     `json:"XDCValidatorAddress"`
	RelayerRegistrationAddress common.Address     `json:"RelayerRegistrationAddress"`
	XDCXListingAddress         common.Address     `json:"XDCXListingAddress"`
	XDCZAddress                common.Address     `json:"XDCZAddress"`
	LendingAddress             common.Address     `json:"LendingAddress"`
	ConsensusConfigs           params.XDPoSConfig `json:"ConsensusConfigs"`
}

// AccountRewardResponse contains reward query results. EpochRewards and Total
// are the XDPoSChain schema (api.go:101-120); Rewards is kept for existing
// XDC-Geth consumers (#2365).
type AccountRewardResponse struct {
	Rewards      []AccountEpochReward    `json:"rewards"`
	EpochRewards []XDPoSChainEpochReward `json:"EpochRewards"`
	Total        XDPoSChainTotalRewards  `json:"Total"`
}

// XDPoSChainEpochReward is one epoch of XDPoS_getRewardByAccount in the
// XDPoSChain schema: the account's own node reward and status when it signed
// as a masternode, protector or observer, and what it paid each holder.
type XDPoSChainEpochReward struct {
	EpochBlockNum   uint64
	Address         common.Address
	AccountStatus   string
	AccountReward   *big.Int
	DelegatedReward map[string]*big.Int
}

// XDPoSChainTotalRewards sums XDPoSChainEpochReward over the range.
type XDPoSChainTotalRewards struct {
	Address              common.Address
	StartBlockNum        uint64
	EndBlockNum          uint64
	TotalAccountReward   *big.Int
	TotalDelegatedReward map[string]*big.Int
}

// xdposChainEpochReward reads one reward file the way XDPoSChain
// getRewardAndStatus does: the first signer table (masternode, protector,
// observer) that lists the account gives its status, its node reward and its
// holder table. Files in the legacy layout have no signer tables and give an
// entry with no status, as in XDPoSChain.
func xdposChainEpochReward(data []byte, account common.Address, blockNum uint64) XDPoSChainEpochReward {
	r := XDPoSChainEpochReward{EpochBlockNum: blockNum, Address: account, DelegatedReward: map[string]*big.Int{}}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return r
	}
	key := strings.ToLower(account.Hex())
	for _, tier := range []struct{ signers, rewards, status string }{
		{"signers", "rewards", "MasterNode"},
		{"signersProtector", "rewardsProtector", "ProtectorNode"},
		{"signersObserver", "rewardsObserver", "ObserverNode"},
	} {
		var signers map[string]RewardLog
		if json.Unmarshal(raw[tier.signers], &signers) != nil {
			continue
		}
		for addr, rl := range signers {
			if strings.ToLower(addr) != key {
				continue
			}
			r.AccountStatus, r.AccountReward = tier.status, rl.Reward
			var table map[string]map[string]*big.Int
			if json.Unmarshal(raw[tier.rewards], &table) == nil {
				for a, holders := range table {
					if strings.ToLower(a) == key {
						for h, amt := range holders {
							if amt != nil {
								r.DelegatedReward[h] = amt
							}
						}
					}
				}
			}
			return r
		}
	}
	return r
}

// AccountEpochReward contains per-epoch reward data
type AccountEpochReward struct {
	Epoch       uint64 `json:"epoch"`
	BlockNumber uint64 `json:"blockNumber"`
	Reward      string `json:"reward"`
	Status      string `json:"status"`
}

// rewardFileName helper for reward file lookups
type rewardFileName struct {
	Number uint64
	Hash   string
}

// getHeaderFromApiBlockNum resolves an RPC block number to a header
func (api *API) getHeaderFromApiBlockNum(number *rpc.BlockNumber) *types.Header {
	var header *types.Header
	if number == nil || *number == rpc.LatestBlockNumber {
		header = api.chain.CurrentHeader()
	} else {
		header = api.chain.GetHeaderByNumber(uint64(number.Int64()))
	}
	return header
}

// GetV2BlockByNumber returns V2-specific block information
func (api *API) GetV2BlockByNumber(number *rpc.BlockNumber) *V2BlockInfo {
	header := api.getHeaderFromApiBlockNum(number)
	if header == nil {
		return &V2BlockInfo{Error: "block not found"}
	}
	return api.GetV2BlockByHeader(header, false)
}

// GetV2BlockByHash returns V2-specific block information by hash
func (api *API) GetV2BlockByHash(blockHash common.Hash) *V2BlockInfo {
	header := api.chain.GetHeaderByHash(blockHash)
	if header == nil {
		return &V2BlockInfo{Error: "block not found"}
	}
	return api.GetV2BlockByHeader(header, false)
}

// GetV2BlockByHeader extracts V2-specific info from a header.
// For V2 blocks, recovers the round from the header seal via the V2 engine (issue #1482).
func (api *API) GetV2BlockByHeader(header *types.Header, uncle bool) *V2BlockInfo {
	info := &V2BlockInfo{
		Hash:   header.Hash(),
		Number: header.Number,
	}

	if api.xdpos.config.V2 != nil && api.xdpos.config.V2.SwitchBlock != nil &&
		header.Number.Uint64() > api.xdpos.config.V2.SwitchBlock.Uint64() &&
		api.xdpos.EngineV2 != nil {
		round, err := api.xdpos.EngineV2.GetRoundNumber(header)
		if err == nil {
			info.Round = round
		}
		// Resolve masternodes only for a header this node has, as canonical
		// does: the lookup writes engine caches, and the header here comes
		// from the caller (#2073).
		if api.chain.GetHeaderByHash(header.Hash()) != nil {
			info.Masternodes = api.xdpos.GetMasternodes(api.chain, header)
		}
		// F-2026-19639: return the quorum certificate carried in the header.
		var extra types.ExtraFields_v2
		if err := utils.DecodeBytesExtraFields(header.Extra, &extra); err == nil && extra.QuorumCert != nil {
			if enc, err := rlp.EncodeToBytes(extra.QuorumCert); err == nil {
				info.EncodedQC = base64.StdEncoding.EncodeToString(enc)
			}
		}
	}

	return info
}

// GetMasternodesByNumber reports the node set at a block like canonical
// XDPoSChain: the epoch's masternodes and penalties (both from the epoch-switch
// header) and its standby pool, which from TIPUpgradeReward on is split into the
// protector and observer reward tiers. V1 blocks have no V2 epoch info, so the
// lists are empty and Round is 0, as on canonical. Mainnet runs an older
// canonical release whose response has no Epoch and no tiers (see
// mainnetMasternodesStatus), so that is what mainnet returns.
func (api *API) GetMasternodesByNumber(number *rpc.BlockNumber) interface{} {
	st := api.masternodesStatus(number)
	if cfg := api.chain.Config(); cfg != nil && cfg.ChainID != nil && cfg.ChainID.Cmp(params.XDCMainnetChainConfig.ChainID) == 0 {
		m := mainnetMasternodesStatus{st.Number, st.Round, st.MasternodesLen, st.Masternodes, st.PenaltyLen, st.Penalty, st.StandbynodesLen, st.Standbynodes, st.Error}
		if st.Error == nil && m.Standbynodes == nil {
			m.Standbynodes = []common.Address{}
		}
		return m
	}
	return st
}

func (api *API) masternodesStatus(number *rpc.BlockNumber) MasternodesStatus {
	header := api.getHeaderFromApiBlockNum(number)
	if header == nil {
		if number == nil {
			return MasternodesStatus{Error: errors.New("can not get header by nil number")}
		}
		return MasternodesStatus{Error: fmt.Errorf("can not get header by number %d", number.Int64())}
	}
	st := MasternodesStatus{
		Number:      header.Number.Uint64(),
		Masternodes: []common.Address{},
		Penalty:     []common.Address{},
	}
	var standby []common.Address
	if api.xdpos.IsV2Block(header) && api.xdpos.EngineV2 != nil {
		round, err := api.xdpos.EngineV2.GetRoundNumber(header)
		if err != nil {
			return MasternodesStatus{Error: err}
		}
		st.Round = round
		st.Masternodes = api.xdpos.GetMasternodes(api.chain, header)
		if cr, ok := api.chain.(consensus.ChainReader); ok {
			st.Penalty, _ = api.xdpos.EngineV2.GetPreviousPenaltyByHash(cr, header.Hash(), 0)
			// Legacy reads the standby pool at the epoch-switch block of this
			// block's epoch (getEpochSwitchInfo), so every block in an epoch
			// reports the same list.
			switchHdr := header
			if n, _, err := api.xdpos.EngineV2.GetCurrentEpochSwitchBlock(cr, header.Number); err == nil {
				if h := cr.GetHeaderByNumber(n); h != nil {
					switchHdr = h
				}
			}
			standby, _ = api.xdpos.EngineV2.GetStandbynodes(cr, switchHdr)
		}
	}
	if st.Masternodes == nil {
		st.Masternodes = []common.Address{}
	}
	if st.Penalty == nil {
		st.Penalty = []common.Address{}
	}
	if api.xdpos.config.V2 != nil {
		st.Epoch = api.xdpos.config.V2.SwitchEpoch
	}
	st.Epoch += uint64(st.Round) / api.xdpos.config.Epoch
	st.MasternodesLen, st.PenaltyLen = len(st.Masternodes), len(st.Penalty)

	cfg := api.chain.Config()
	if cfg == nil || !cfg.IsTIPTieredReward(header.Number) {
		st.Standbynodes, st.StandbynodesLen = standby, len(standby)
		return st
	}
	var maxProtector, maxObserver int
	if v2 := api.xdpos.config.V2.Config(uint64(st.Round)); v2 != nil {
		maxProtector, maxObserver = v2.MaxProtectorNodes, v2.MaxObserverNodes
	}
	pEnd := min(maxProtector, len(standby))
	oEnd := min(pEnd+maxObserver, len(standby))
	st.Protectornodes, st.ProtectorLen = standby[:pEnd], pEnd
	st.Observernodes, st.ObserverLen = standby[pEnd:oEnd], oEnd-pEnd
	st.Standbynodes, st.StandbynodesLen = standby[oEnd:], len(standby)-oEnd
	return st
}

// GetBlockInfoByEpochNum returns block info for a specific epoch number.
// For V2 epochs, uses the V2 engine's round-based lookup (issue #1482).
// For V1 epochs (before SwitchEpoch), falls back to block-number arithmetic.
func (api *API) GetBlockInfoByEpochNum(epochNumber uint64) (*utils.EpochNumInfo, error) {
	if api.xdpos.config.V2 != nil && epochNumber >= api.xdpos.config.V2.SwitchEpoch &&
		api.xdpos.EngineV2 != nil {
		chainReader, ok := api.chain.(consensus.ChainReader)
		if !ok {
			return nil, fmt.Errorf("chain does not implement ChainReader")
		}
		blockInfo, err := api.xdpos.EngineV2.GetBlockByEpochNumber(chainReader, epochNumber)
		if err != nil {
			return nil, err
		}
		info := &utils.EpochNumInfo{
			EpochBlockHash:        blockInfo.Hash,
			EpochRound:            types.Round(blockInfo.Round),
			EpochFirstBlockNumber: blockInfo.Number,
		}
		// Best-effort: look up the last block of this epoch (first block of next epoch - 1).
		nextInfo, err := api.xdpos.EngineV2.GetBlockByEpochNumber(chainReader, epochNumber+1)
		if err == nil {
			info.EpochLastBlockNumber = new(big.Int).Sub(nextInfo.Number, big.NewInt(1))
		}
		return info, nil
	}
	// V1: the same checkpoint as eth_getCandidates and friends read through
	// GetCheckpointFromEpoch, which is canonical XDPoSChain's convention:
	// 0 below epoch 2, else Epoch*(epochNumber-1) (F-2026-19639).
	epoch := api.xdpos.config.Epoch
	var epochBlockNum uint64
	if epochNumber >= 2 {
		epochBlockNum = epoch * (epochNumber - 1)
	}
	return &utils.EpochNumInfo{
		EpochRound:            types.Round(epochBlockNum),
		EpochFirstBlockNumber: new(big.Int).SetUint64(epochBlockNum),
		EpochLastBlockNumber:  new(big.Int).SetUint64(epochBlockNum + epoch - 1),
	}, nil
}

// GetEpochNumbersBetween returns the epoch-switch block numbers between two block numbers.
// For V2 ranges, uses the V2 engine's round-based epoch switch lookup (issue #1482).
func (api *API) GetEpochNumbersBetween(begin, end *rpc.BlockNumber) ([]uint64, error) {
	beginHeader := api.getHeaderFromApiBlockNum(begin)
	endHeader := api.getHeaderFromApiBlockNum(end)
	if beginHeader == nil || endHeader == nil {
		return nil, nil
	}

	// Use V2 engine for ranges fully in V2 (both headers past the switch block).
	if api.xdpos.IsV2Block(beginHeader) && api.xdpos.EngineV2 != nil {
		// Reject ranges that span more than 1000 epochs to prevent a single RPC
		// call from walking the entire chain (review R1-R02).
		const maxEpochSpan = uint64(1000)
		epoch := api.xdpos.config.Epoch
		endNum := endHeader.Number.Uint64()
		beginNum := beginHeader.Number.Uint64()
		if endNum > beginNum && endNum-beginNum > maxEpochSpan*epoch {
			return nil, fmt.Errorf("range spans %d blocks, exceeding the %d-epoch limit of %d blocks",
				endNum-beginNum, maxEpochSpan, maxEpochSpan*epoch)
		}

		chainReader, ok := api.chain.(consensus.ChainReader)
		if !ok {
			return nil, fmt.Errorf("chain does not implement ChainReader")
		}
		epochSwitchInfos, err := api.xdpos.EngineV2.GetEpochSwitchInfoBetween(chainReader, beginHeader, endHeader)
		if err != nil {
			return nil, err
		}
		result := make([]uint64, len(epochSwitchInfos))
		for i, info := range epochSwitchInfos {
			result[i] = info.EpochSwitchBlockInfo.Number.Uint64()
		}
		return result, nil
	}

	// F-2026-19639: a range that starts at or before the V2 switch has no
	// round-based epoch switches to report, and block-number division gave
	// wrong values. Return the canonical XDPoSChain error instead.
	return nil, errors.New("not supported in the v1 consensus")
}

// GetMissedRoundsInEpochByBlockNum returns missed rounds info for the epoch containing the given block.
// For V2 blocks, delegates to the V2 engine's round-based calculation (issue #1482).
func (api *API) GetMissedRoundsInEpochByBlockNum(number *rpc.BlockNumber) (*utils.PublicApiMissedRoundsMetadata, error) {
	header := api.getHeaderFromApiBlockNum(number)
	if header == nil {
		return nil, nil
	}

	if api.xdpos.IsV2Block(header) && api.xdpos.EngineV2 != nil {
		chainReader, ok := api.chain.(consensus.ChainReader)
		if !ok {
			return nil, fmt.Errorf("chain does not implement ChainReader")
		}
		return api.xdpos.EngineV2.CalculateMissingRounds(chainReader, header)
	}

	// V1: block-number arithmetic.
	num := header.Number.Uint64()
	epochStart := num - num%api.xdpos.config.Epoch
	return &utils.PublicApiMissedRoundsMetadata{
		EpochRound:       types.Round(epochStart),
		EpochBlockNumber: new(big.Int).SetUint64(epochStart),
	}, nil
}

// GetLatestPoolStatus returns current vote/timeout pool sizes
func (api *API) GetLatestPoolStatus() MessageStatus {
	return MessageStatus{
		VotePool:    0, // TODO: integrate with v2 engine vote pool
		TimeoutPool: 0, // TODO: integrate with v2 engine timeout pool
	}
}

// NetworkInformation returns network summary
func (api *API) NetworkInformation() NetworkInfo {
	// Issue #694 §G: prefer the V2 config's MaxMasternodes when available.
	// V1 has 18 masternodes (common.MaxMasternodes); V2 expands to 108 (or
	// whatever the chain config specifies). The V2 engine queries
	// x.config.V2.Config(round).MaxMasternodes for the same reason — this
	// API now does the same so V2-active chains return 108, not the V1
	// constant. Falls back to common.MaxMasternodes when V2 isn't set.
	maxValidators := common.MaxMasternodes
	if api.xdpos.config.V2 != nil &&
		api.xdpos.config.V2.CurrentConfig != nil &&
		api.xdpos.config.V2.CurrentConfig.MaxMasternodes > 0 {
		maxValidators = api.xdpos.config.V2.CurrentConfig.MaxMasternodes
	}
	// Use the configured chain ID (review R1-R03): Apothem (51), devnets and
	// private networks must not report 50. Fall back to 50 only when the chain
	// config is unavailable, which should not happen in production.
	networkID := big.NewInt(50)
	if cfg := api.chain.Config(); cfg != nil && cfg.ChainID != nil {
		networkID = new(big.Int).Set(cfg.ChainID)
	}
	info := NetworkInfo{
		NetworkId:           networkID,
		XDCValidators:       maxValidators,
		Epoch:               api.xdpos.config.Epoch,
		ChainNetworkId:      networkID,
		XDCValidatorAddress: common.MasternodeVotingSMCBinary,
		ConsensusConfigs:    *api.xdpos.config,
	}
	if cfg := api.chain.Config(); cfg != nil {
		for dst, src := range map[*common.Address]*common.Address{
			&info.RelayerRegistrationAddress: cfg.RelayerRegistrationSMC,
			&info.XDCXListingAddress:         cfg.XDCXListingSMC,
			&info.XDCZAddress:                cfg.TRC21IssuerSMC,
			&info.LendingAddress:             cfg.LendingRegistrationSMC,
		} {
			if src != nil {
				*dst = *src
			}
		}
	}
	if api.xdpos.config.V2 != nil && api.xdpos.config.V2.SwitchBlock != nil {
		info.V2SwitchBlock = api.xdpos.config.V2.SwitchBlock
	}
	return info
}

// GetRewardByAccount returns reward history for an account by scanning reward files in the --store-reward folder.
// Fix #65: Reads per-block reward JSON files written by Finalize and filters by account address.
// Reward file format: map[string]map[string]map[string]*big.Int (validator -> voter -> field -> amount)
// TODO: Support reward DB lookup for non-file-based storage.
func (api *API) GetRewardByAccount(account common.Address, begin rpc.BlockNumber, end rpc.BlockNumber) (AccountRewardResponse, error) {
	log.Debug("[GetRewardByAccount]", "account", account.Hex(), "begin", begin, "end", end)

	if len(common.StoreRewardFolder) == 0 {
		return AccountRewardResponse{Rewards: make([]AccountEpochReward, 0)},
			fmt.Errorf("reward folder not configured; start node with --store-reward to enable reward history")
	}

	// Resolve block range
	var beginNum, endNum uint64
	currentHeader := api.chain.CurrentHeader()
	if currentHeader == nil {
		return AccountRewardResponse{Rewards: make([]AccountEpochReward, 0)}, fmt.Errorf("cannot get current header")
	}
	currentNum := currentHeader.Number.Uint64()

	if begin == rpc.LatestBlockNumber || begin < 0 {
		beginNum = currentNum
	} else {
		beginNum = uint64(begin.Int64())
	}
	if end == rpc.LatestBlockNumber || end < 0 {
		endNum = currentNum
	} else {
		endNum = uint64(end.Int64())
	}

	epoch := api.xdpos.config.Epoch
	accountHex := strings.ToLower(account.Hex())

	// Reject ranges that span more than 1000 epochs to prevent a single RPC call
	// from listing and decoding every reward file the node has stored (review R2-N01).
	const maxEpochSpan = uint64(1000)
	if endNum > beginNum && endNum-beginNum > maxEpochSpan*epoch {
		return AccountRewardResponse{Rewards: make([]AccountEpochReward, 0)},
			fmt.Errorf("range spans %d blocks, exceeding the %d-epoch limit of %d blocks",
				endNum-beginNum, maxEpochSpan, maxEpochSpan*epoch)
	}

	// Read all reward files in the folder and match by block range and account
	entries, err := os.ReadDir(common.StoreRewardFolder)
	if err != nil {
		return AccountRewardResponse{Rewards: make([]AccountEpochReward, 0)},
			fmt.Errorf("cannot read reward folder %s: %w", common.StoreRewardFolder, err)
	}

	rewards := make([]AccountEpochReward, 0)
	epochRewards := make([]XDPoSChainEpochReward, 0)
	seenV1 := make(map[uint64]struct{})
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		// Filename format: "<blockNumber>.<blockHash>"
		name := entry.Name()
		parts := strings.SplitN(name, ".", 2)
		var blockNum uint64
		if _, err := fmt.Sscanf(parts[0], "%d", &blockNum); err != nil || len(parts) != 2 {
			continue
		}
		if blockNum < beginNum || blockNum > endNum {
			continue
		}
		// Use only the file of the block this node has at that height. A miner
		// also writes a file under a pre-seal hash, and a side chain epoch-switch
		// block leaves its own file: counting them would pay one epoch twice.
		// A V1 block is saved under its pre-seal hash only (V1 has no save after
		// sealing), so for V1 the hash cannot be compared and one file per
		// height is used.
		header := api.chain.GetHeaderByNumber(blockNum)
		if header == nil {
			continue
		}
		if api.xdpos.IsV2Block(header) {
			if !strings.EqualFold(parts[1], header.Hash().Hex()) {
				continue
			}
		} else if _, dup := seenV1[blockNum]; dup {
			continue
		} else {
			seenV1[blockNum] = struct{}{}
		}

		data, err := os.ReadFile(filepath.Join(common.StoreRewardFolder, name))
		if err != nil {
			log.Warn("[GetRewardByAccount] cannot read reward file", "file", name, "err", err)
			continue
		}

		total, err := AccountRewardFromFile(data, accountHex)
		if err != nil {
			log.Warn("[GetRewardByAccount] reward file did not decode", "file", name, "err", err)
			return AccountRewardResponse{Rewards: rewards}, fmt.Errorf("reward file %s: %w", name, err)
		}

		epochRewards = append(epochRewards, xdposChainEpochReward(data, account, blockNum))
		if total.Sign() > 0 {
			epochNum := blockNum / epoch
			rewards = append(rewards, AccountEpochReward{
				Epoch:       epochNum,
				BlockNumber: blockNum,
				Reward:      total.String(),
				Status:      "paid",
			})
		}
	}

	sort.Slice(epochRewards, func(i, j int) bool { return epochRewards[i].EpochBlockNum < epochRewards[j].EpochBlockNum })
	total := XDPoSChainTotalRewards{
		Address:              account,
		StartBlockNum:        beginNum,
		EndBlockNum:          endNum,
		TotalAccountReward:   new(big.Int),
		TotalDelegatedReward: map[string]*big.Int{},
	}
	for _, r := range epochRewards {
		if r.AccountReward != nil {
			total.TotalAccountReward.Add(total.TotalAccountReward, r.AccountReward)
		}
		for h, amt := range r.DelegatedReward {
			if total.TotalDelegatedReward[h] == nil {
				total.TotalDelegatedReward[h] = new(big.Int)
			}
			total.TotalDelegatedReward[h].Add(total.TotalDelegatedReward[h], amt)
		}
	}
	return AccountRewardResponse{Rewards: rewards, EpochRewards: epochRewards, Total: total}, nil
}

// GetCheckpointByEpochNumber returns the epoch-switch block of a V2 epoch
// (epochNum >= V2.SwitchEpoch) from the round-based V2 engine. ok is false
// for V1 epochs, which keep the block-number formula. F-2026-19639.
func (x *XDPoS) GetCheckpointByEpochNumber(chain consensus.ChainReader, epochNum uint64) (number uint64, ok bool, err error) {
	if x.config.V2 == nil || x.config.V2.SwitchBlock == nil || epochNum < x.config.V2.SwitchEpoch || x.EngineV2 == nil {
		return 0, false, nil
	}
	info, err := x.EngineV2.GetBlockByEpochNumber(chain, epochNum)
	if err != nil {
		return 0, true, err
	}
	return info.Number.Uint64(), true, nil
}
