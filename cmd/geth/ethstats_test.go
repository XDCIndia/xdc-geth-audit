// Copyright 2026 The go-ethereum Authors
// This file is part of go-ethereum.
//
// go-ethereum is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// go-ethereum is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with go-ethereum. If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/node"
)

// TestRegisterEthStatsOptIn checks that ethstats is registered only when
// --ethstats is set, and then with exactly the URL given (#1410).
func TestRegisterEthStatsOptIn(t *testing.T) {
	var calls []string
	orig := registerEthStatsService
	registerEthStatsService = func(_ *node.Node, _ *eth.EthAPIBackend, url string) {
		calls = append(calls, url)
	}
	defer func() { registerEthStatsService = orig }()

	registerEthStats(nil, nil, "")
	if len(calls) != 0 {
		t.Fatalf("ethstats registered without --ethstats: %v", calls)
	}
	const url = "mynode:sekret@stats.example.org:443"
	registerEthStats(nil, nil, url)
	if len(calls) != 1 || calls[0] != url {
		t.Fatalf("explicit --ethstats: have %v, want [%s]", calls, url)
	}
}

// TestEthStatsClientIdentity pins the node string GP5 sends in the ethstats
// hello. SkyNet tells GP5 apart from the classic XDC v2 node, which also
// starts with "XDC/", by the "-xdc.N" version suffix and files it as client
// "geth" (SkyNet dashboard/lib/clients.ts keyFromVersionTokens). The live
// 5051 follower reports "XDC/v1.17.10-xdc.28-ca253365-20261125/linux-amd64/
// go1.27.4" (SkyNet /api/v1/nodes?chainId=5051, 9 Dec 2026, stop block 1749
// 0xc29d396ffec218e4ec904c81b99b4def0acf6a2cd5f260d543bc1118c315bebf).
// The string is the same on every chain, so this also pins 50 and 51 (#2274).
func TestEthStatsClientIdentity(t *testing.T) {
	for _, ident := range []string{"", "gp5-5051-follower-ubuntu"} {
		cfg := defaultNodeConfig()
		cfg.UserIdent = ident
		name := cfg.NodeName()
		if !strings.HasPrefix(name, "XDC/") || !strings.Contains(name, "-xdc.") {
			t.Fatalf("node name %q: want prefix \"XDC/\" and a \"-xdc.N\" version, or SkyNet files GP5 as the classic XDC client", name)
		}
	}
}
