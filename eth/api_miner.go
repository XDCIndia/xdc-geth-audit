// Copyright 2023 The go-ethereum Authors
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

package eth

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rpc"
)

// MinerAPI provides an API to control the miner.
type MinerAPI struct {
	e *Ethereum
}

// NewMinerAPI creates a new MinerAPI instance.
func NewMinerAPI(e *Ethereum) *MinerAPI {
	return &MinerAPI{e}
}

// SetExtra sets the extra data string that is included when this miner mines a block.
func (api *MinerAPI) SetExtra(extra string) (bool, error) {
	if err := api.e.Miner().SetExtra([]byte(extra)); err != nil {
		return false, err
	}
	return true, nil
}

// SetGasPrice sets the minimum accepted gas price for the miner.
func (api *MinerAPI) SetGasPrice(gasPrice hexutil.Big) bool {
	api.e.lock.Lock()
	api.e.gasPrice = (*big.Int)(&gasPrice)
	api.e.lock.Unlock()

	api.e.txPool.SetGasTip((*big.Int)(&gasPrice))
	api.e.Miner().SetGasTip((*big.Int)(&gasPrice))
	return true
}

// SetGasLimit sets the gaslimit to target towards during mining.
func (api *MinerAPI) SetGasLimit(gasLimit hexutil.Uint64) bool {
	api.e.Miner().SetGasCeil(uint64(gasLimit))
	return true
}

// StartSigner loads a validator key without a restart: it unlocks address,
// which must already be in the node's keystore (--keystore, or a key file
// dropped into the keystore directory), makes it the etherbase and starts
// XDPoS block production, the same path as --mine --unlock at startup.
//
// The node reads the password from passwordFile, so the password is not part
// of the request. The call is refused unless it arrives over IPC, even when
// the miner namespace is enabled on HTTP or WebSocket.
func (api *MinerAPI) StartSigner(ctx context.Context, address common.Address, passwordFile string) (bool, error) {
	if rpc.PeerInfoFromContext(ctx).Transport != "ipc" {
		return false, errors.New("miner_startSigner is only available over IPC")
	}
	if w := api.e.xdcWorker; w != nil && w.Mining() {
		return false, errors.New("already mining")
	}
	data, err := os.ReadFile(passwordFile)
	if err != nil {
		return false, fmt.Errorf("read password file: %w", err)
	}
	password := strings.TrimRight(string(data), "\r\n")
	if err := unlockKeystoreAccount(api.e.accountManager, address, password); err != nil {
		return false, err
	}
	api.e.lock.Lock()
	api.e.config.Miner.PendingFeeRecipient = address
	api.e.lock.Unlock()
	log.Info("XDPoS2: signer key hot-loaded", "address", address)
	if err := api.e.StartMining(); err != nil {
		return false, err
	}
	return true, nil
}

// unlockKeystoreAccount unlocks address in whichever keystore holds it.
func unlockKeystoreAccount(am *accounts.Manager, address common.Address, password string) error {
	for _, b := range am.Backends(keystore.KeyStoreType) {
		ks := b.(*keystore.KeyStore)
		if ks.HasAddress(address) {
			return ks.Unlock(accounts.Account{Address: address}, password)
		}
	}
	return fmt.Errorf("account %s not found in the keystore", address.Hex())
}
