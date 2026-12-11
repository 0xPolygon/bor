// Copyright 2026 The go-ethereum Authors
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

package tracers

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/bor/statefull"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// errStateRead marks a replay or trace that failed because the StateDB could
// not read state. Such errors are returned instead of the execution error the
// failed read may have caused.
var errStateRead = errors.New("state read failed")

// stateReadError returns the error recorded by statedb, wrapped with
// errStateRead, if there is one, and err otherwise. A failed state read does
// not abort EVM execution: the EVM continues with zero values, so the
// transaction may fail with a misleading error (e.g. "nonce too high") or
// succeed with a wrong result. The recorded error therefore takes precedence.
func stateReadError(statedb *state.StateDB, err error) error {
	if dbErr := statedb.Error(); dbErr != nil {
		return fmt.Errorf("%w: %w", errStateRead, dbErr)
	}
	return err
}

// replayInput holds the arguments of replayTx.
type replayInput struct {
	evm     *vm.EVM
	statedb *state.StateDB
	tx      *types.Transaction
	msg     *core.Message
}

// replayTx applies a transaction without tracing it, sending post-Madhugiri
// state-sync transactions to the state receiver contract. The fork rules come
// from the EVM's chain config and block context. Errors are passed through
// stateReadError.
func replayTx(ctx context.Context, in replayInput) error {
	var (
		err    error
		config = in.evm.ChainConfig()
	)
	if in.tx.Type() == types.StateSyncTxType && config.Bor != nil && config.Bor.IsMadhugiri(in.evm.Context.BlockNumber) {
		receiver := common.HexToAddress(config.Bor.StateReceiverContract)
		_, err = statefull.ApplyStateSyncEvents(ctx, in.evm, in.tx, in.msg, receiver)
	} else {
		_, err = core.ApplyMessage(in.evm, in.msg, new(core.GasPool).AddGas(in.msg.GasLimit))
	}
	return stateReadError(in.statedb, err)
}
