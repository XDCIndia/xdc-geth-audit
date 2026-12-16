// Copyright 2026 The XDC Network Authors
// XDPoS reward-schedule gap check (xOneSH/xOneRS#5579).

package params

import "fmt"

// RewardScheduleGaps reports where the XDPoS reward rules of c pay no reward
// or apply no penalty. It changes no rule; the node logs each line as a
// warning at start. QNet 5051 is the case that led to it: tipFixedRewardBlock
// 1400 ends the flat reward, and the first V2 config that pays starts at round
// 50,000, so no reward was paid for about 50,000 blocks.
//
// Fork rows are blocks and V2 configs are rounds. The round at a block is an
// estimate: the blocks since the V2 switch, plus 5% for timeout rounds
// (Apothem ran about 2.2% timeout rounds over its first 26.8M V2 blocks).
func (c *ChainConfig) RewardScheduleGaps() []string {
	if c == nil || c.XDPoS == nil || c.XDPoS.V2 == nil || c.XDPoS.V2.SwitchBlock == nil {
		return nil
	}
	x, v2 := c.XDPoS, c.XDPoS.V2
	sw := v2.SwitchBlock.Uint64()
	round := func(block uint64) uint64 {
		if block <= sw {
			return 0
		}
		return (block - sw) * 105 / 100
	}
	cfgAt := func(r uint64) *V2Config {
		var best *V2Config
		var key uint64
		for k, cfg := range v2.AllConfigs {
			if k <= r && (best == nil || k >= key) {
				best, key = cfg, k
			}
		}
		if best == nil {
			return v2.CurrentConfig
		}
		return best
	}
	firstPaying, paying := uint64(0), false
	for k, cfg := range v2.AllConfigs {
		if cfg != nil && cfg.MasternodeReward > 0 && (!paying || k < firstPaying) {
			firstPaying, paying = k, true
		}
	}
	if !paying && v2.CurrentConfig != nil && v2.CurrentConfig.MasternodeReward > 0 {
		paying = true
	}
	epoch := x.Epoch
	if epoch == 0 {
		epoch = 1
	}
	until := func(r uint64) string {
		if !paying {
			return "no V2 config pays a reward"
		}
		if r >= firstPaying {
			return "a later V2 config pays 0"
		}
		return fmt.Sprintf("first paying V2 config at round %d, about %d unpaid epochs", firstPaying, (firstPaying-r)/epoch)
	}
	var gaps []string
	if b := c.TIPFixedRewardBlock; b != nil {
		r := round(b.Uint64())
		if cfg := cfgAt(r); cfg == nil || cfg.MasternodeReward == 0 {
			gaps = append(gaps, fmt.Sprintf("tipFixedRewardBlock %d ends the flat reward, but the V2 config at round ~%d pays 0 (%s)", b, r, until(r)))
		}
		cp := x.RewardCheckpoint
		if cp == 0 {
			cp = x.Epoch
		}
		if first := (sw/cp + 1) * cp; x.Reward > 0 && cp > 0 && first >= b.Uint64() {
			gaps = append(gaps, fmt.Sprintf("flat reward %d is never paid: the first reward checkpoint after the V2 switch is block %d, at or after tipFixedRewardBlock %d", x.Reward, first, b))
		}
	}
	if b := c.TIPUpgradePenaltyBlock; b != nil {
		r := round(b.Uint64())
		if cfg := cfgAt(r); cfg == nil || cfg.LimitPenaltyEpoch == 0 || cfg.MinimumMinerBlockPerEpoch == 0 {
			gaps = append(gaps, fmt.Sprintf("tipUpgradePenaltyBlock %d does nothing: the V2 config at round ~%d has a zero limitPenaltyEpoch or minimumMinerBlockPerEpoch", b, r))
		}
	}
	if b := c.TIPProportionalRewardBlock; b != nil {
		if r := round(b.Uint64()); !paying || r < firstPaying {
			gaps = append(gaps, fmt.Sprintf("tipProportionalRewardBlock %d (round ~%d) comes before any paying V2 config (%s)", b, r, until(r)))
		}
	}
	return gaps
}
