// Copyright 2023 The XDC Network Authors
// This file is part of the XDC Network library.
//
// The XDC Network library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// Package web3ext contains XDPoS-specific web3 extensions.
package web3ext

// XDPoSJs is the console module for the XDPoS namespace. Names are
// case-sensitive and must match the runtime namespace "XDPoS"
// (consensus/XDPoS/xdpos.go APIs); the Modules key is the same string (#2367).
const XDPoSJs = `
web3._extend({
	property: 'XDPoS',
	methods: [
		new web3._extend.Method({
			name: 'getSnapshot',
			call: 'XDPoS_getSnapshot',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getSnapshotAtHash',
			call: 'XDPoS_getSnapshotAtHash',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getSigners',
			call: 'XDPoS_getSigners',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getSignersAtHash',
			call: 'XDPoS_getSignersAtHash',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getMasternodes',
			call: 'XDPoS_getMasternodes',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getCandidates',
			call: 'XDPoS_getCandidates',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getV2BlockByNumber',
			call: 'XDPoS_getV2BlockByNumber',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getV2BlockByHash',
			call: 'XDPoS_getV2BlockByHash',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getMasternodesByNumber',
			call: 'XDPoS_getMasternodesByNumber',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getLatestPoolStatus',
			call: 'XDPoS_getLatestPoolStatus'
		}),
		new web3._extend.Method({
			name: 'getMissedRoundsInEpochByBlockNum',
			call: 'XDPoS_getMissedRoundsInEpochByBlockNum',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getEpochNumbersBetween',
			call: 'XDPoS_getEpochNumbersBetween',
			params: 2,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter, web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getBlockInfoByEpochNum',
			call: 'XDPoS_getBlockInfoByEpochNum',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getRewardByAccount',
			call: 'XDPoS_getRewardByAccount',
			params: 3,
			inputFormatter: [null, web3._extend.formatters.inputBlockNumberFormatter, web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getPqSchedule',
			call: 'XDPoS_getPqSchedule'
		}),
		new web3._extend.Method({
			name: 'propose',
			call: 'XDPoS_propose',
			params: 2
		}),
		new web3._extend.Method({
			name: 'discard',
			call: 'XDPoS_discard',
			params: 1
		})
	],
	properties: [
		new web3._extend.Property({
			name: 'networkInformation',
			getter: 'XDPoS_networkInformation'
		}),
		new web3._extend.Property({
			name: 'proposals',
			getter: 'XDPoS_proposals'
		})
	]
});
`

// XDCJs is the console module for the "xdc" namespace (eth/backend.go). It
// lists only the XDC methods of internal/ethapi/api_xdc.go.
const XDCJs = `
web3._extend({
	property: 'xdc',
	methods: [
		new web3._extend.Method({
			name: 'getBlockSignersByNumber',
			call: 'xdc_getBlockSignersByNumber',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getBlockSignersByHash',
			call: 'xdc_getBlockSignersByHash',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getBlockFinalityByNumber',
			call: 'xdc_getBlockFinalityByNumber',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getBlockFinalityByHash',
			call: 'xdc_getBlockFinalityByHash',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getMasternodes',
			call: 'xdc_getMasternodes',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getCandidates',
			call: 'xdc_getCandidates',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getCandidateStatus',
			call: 'xdc_getCandidateStatus',
			params: 2,
			inputFormatter: [null, web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getRewardByHash',
			call: 'xdc_getRewardByHash',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getTransactionAndReceiptProof',
			call: 'xdc_getTransactionAndReceiptProof',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getAccountInfo',
			call: 'xdc_getAccountInfo',
			params: 2,
			inputFormatter: [null, web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getCheckpointFromEpoch',
			call: 'xdc_getCheckpointFromEpoch',
			params: 1,
			inputFormatter: [web3._extend.formatters.inputBlockNumberFormatter]
		}),
		new web3._extend.Method({
			name: 'getStakerROI',
			call: 'xdc_getStakerROI'
		}),
		new web3._extend.Method({
			name: 'getStakerROIMasternode',
			call: 'xdc_getStakerROIMasternode',
			params: 1
		}),
		new web3._extend.Method({
			name: 'getStateHealStatus',
			call: 'xdc_getStateHealStatus'
		})
	]
});
`
