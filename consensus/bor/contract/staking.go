package contract

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	borabi "github.com/ethereum/go-ethereum/consensus/bor/abi"
	"github.com/ethereum/go-ethereum/consensus/bor/staking"
	"github.com/ethereum/go-ethereum/consensus/bor/statefull"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

const (
	lastStatusIDMethod             = "lastStatusId"
	applyValidatorStatusMethod     = "applyValidatorStatus"
	logStakeUpdatesMethod          = "logStakeUpdates"
	lastReportIDMethod             = "lastReportId"
	applyParticipationReportMethod = "applyParticipationReport"
	producerFeeShareMethod         = "producerFeeShare"
)

// maxProducerFeeShare is the highest percentage the distributor may return.
const maxProducerFeeShare = 100

var (
	errLastIDOverflow        = errors.New("last record ID does not fit in 64 bits")
	errProducerFeeShareRange = errors.New("producer fee share is above 100 percent")
)

// StakingContractsClient makes Bor's system calls to the Polygon staking
// contract and the distributor.
type StakingContractsClient struct {
	stakingABI     abi.ABI
	distributorABI abi.ABI
	staking        common.Address
	distributor    common.Address
	chainConfig    *params.ChainConfig
}

func NewStakingContractsClient(chainConfig *params.ChainConfig) *StakingContractsClient {
	return &StakingContractsClient{
		stakingABI:     borabi.Staking(),
		distributorABI: borabi.Distributor(),
		staking:        common.HexToAddress(chainConfig.Bor.StakingContract),
		distributor:    common.HexToAddress(chainConfig.Bor.DistributorContract),
		chainConfig:    chainConfig,
	}
}

type validatorStatusArg struct {
	ValidatorID   *big.Int `abi:"validatorId"`
	InSet         bool     `abi:"inSet"`
	AcceptedNonce *big.Int `abi:"acceptedNonce"`
}

type participationArg struct {
	ValidatorID     *big.Int `abi:"validatorId"`
	MilestonesVoted *big.Int `abi:"milestonesVoted"`
	EthereumStake   *big.Int `abi:"ethereumStake"`
	PolygonStake    *big.Int `abi:"polygonStake"`
	InTransit       *big.Int `abi:"inTransit"`
	VotingPower     *big.Int `abi:"votingPower"`
}

// PackValidatorStatus builds the applyValidatorStatus call data. The record's
// fields go through unchanged.
func PackValidatorStatus(record *staking.ValidatorStatusRecord) ([]byte, error) {
	validators := make([]validatorStatusArg, len(record.Validators))
	for i, v := range record.Validators {
		validators[i] = validatorStatusArg{
			ValidatorID:   new(big.Int).SetUint64(v.ValidatorID),
			InSet:         v.InSet,
			AcceptedNonce: new(big.Int).SetUint64(v.AcceptedNonce),
		}
	}

	return borabi.Staking().Pack(applyValidatorStatusMethod, new(big.Int).SetUint64(record.ID), validators)
}

// PackParticipationReport builds the applyParticipationReport call data. The
// report's fields go through unchanged.
func PackParticipationReport(report *staking.ParticipationReport) ([]byte, error) {
	validators := make([]participationArg, len(report.Validators))
	for i, v := range report.Validators {
		if v.EthereumStake == nil || v.PolygonStake == nil || v.InTransit == nil {
			return nil, fmt.Errorf("participation report %d: validator %d has a missing stake amount", report.ID, v.ValidatorID)
		}

		validators[i] = participationArg{
			ValidatorID:     new(big.Int).SetUint64(v.ValidatorID),
			MilestonesVoted: new(big.Int).SetUint64(v.MilestonesVoted),
			EthereumStake:   v.EthereumStake,
			PolygonStake:    v.PolygonStake,
			InTransit:       v.InTransit,
			VotingPower:     new(big.Int).SetUint64(v.VotingPower),
		}
	}

	return borabi.Distributor().Pack(
		applyParticipationReportMethod,
		new(big.Int).SetUint64(report.ID),
		new(big.Int).SetUint64(report.StartBlock),
		new(big.Int).SetUint64(report.EndBlock),
		new(big.Int).SetUint64(report.Milestones),
		validators,
	)
}

// LastStatusID reads the ID of the last validator status record the staking
// contract took.
func (sc *StakingContractsClient) LastStatusID(state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	return sc.readLastID(sc.stakingABI, lastStatusIDMethod, sc.staking, state, header, chCtx, vmCfg)
}

// LastReportID reads the ID of the last participation report the distributor took.
func (sc *StakingContractsClient) LastReportID(state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	return sc.readLastID(sc.distributorABI, lastReportIDMethod, sc.distributor, state, header, chCtx, vmCfg)
}

// ApplyValidatorStatus delivers one validator status record to the staking contract.
func (sc *StakingContractsClient) ApplyValidatorStatus(record *staking.ValidatorStatusRecord, state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	data, err := PackValidatorStatus(record)
	if err != nil {
		return 0, fmt.Errorf("packing validator status record %d: %w", record.ID, err)
	}

	return sc.systemCall(sc.staking, data, state, header, chCtx, vmCfg)
}

// ApplyParticipationReport delivers one participation report to the distributor.
func (sc *StakingContractsClient) ApplyParticipationReport(report *staking.ParticipationReport, state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	data, err := PackParticipationReport(report)
	if err != nil {
		return 0, fmt.Errorf("packing participation report %d: %w", report.ID, err)
	}

	return sc.systemCall(sc.distributor, data, state, header, chCtx, vmCfg)
}

// LogStakeUpdates has the staking contract log one stake update for each
// validator whose stake changed since its last one.
func (sc *StakingContractsClient) LogStakeUpdates(state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	data, err := sc.stakingABI.Pack(logStakeUpdatesMethod)
	if err != nil {
		return 0, fmt.Errorf("packing %s: %w", logStakeUpdatesMethod, err)
	}

	return sc.systemCall(sc.staking, data, state, header, chCtx, vmCfg)
}

// systemCall runs one call from the system address. Like a state sync, a call
// that reverts or runs out of gas does not fail the block.
func (sc *StakingContractsClient) systemCall(to common.Address, data []byte, state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	gasUsed, err := sc.execute(to, data, state, header, chCtx, vmCfg)
	if err != nil {
		log.Error("Staking system call failed", "number", header.Number, "to", to, "selector", hexutil.Encode(data[:min(len(data), 4)]), "gas", gasUsed, "err", err)
	}

	return gasUsed, nil
}

// execute runs the call the way statefull.ApplyMessage does and returns the
// EVM's error. ApplyMessage reports a call that returns no data as failed,
// which is right for the state receiver and wrong for these calls: they
// return nothing when they succeed.
func (sc *StakingContractsClient) execute(to common.Address, data []byte, state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	statefull.PrepareStateSyncContext(state, sc.chainConfig, header.Number, header.Time, header.Coinbase, to)

	evm := vm.NewEVM(core.NewEVMBlockContext(header, chCtx, &header.Coinbase), state, sc.chainConfig, vmCfg)
	evm.SetTxContext(core.NewEVMTxContextForStateSync())

	_, gasLeft, err := evm.Call(params.BorSystemAddress, to, data, params.MaxTxGas, new(uint256.Int))
	if err != nil {
		state.Finalise(true)
	}

	return params.MaxTxGas - gasLeft, err
}

// ProducerFeeShare reads the percentage of a block's priority fees that goes
// to the block's producer, from the distributor on the block's working state.
func (sc *StakingContractsClient) ProducerFeeShare(state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	share, err := sc.readUint(sc.distributorABI, producerFeeShareMethod, sc.distributor, state, header, chCtx, vmCfg)
	if err != nil {
		return 0, err
	}

	if !share.IsUint64() || share.Uint64() > maxProducerFeeShare {
		return 0, fmt.Errorf("%s on %s returned %s: %w", producerFeeShareMethod, sc.distributor, share, errProducerFeeShareRange)
	}

	return share.Uint64(), nil
}

// readLastID reads a list's last delivered ID. A contract with no code returns
// nothing, which fails here, so the block fails instead of delivering from ID 1
// again.
func (sc *StakingContractsClient) readLastID(contractABI abi.ABI, method string, to common.Address, state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (uint64, error) {
	lastID, err := sc.readUint(contractABI, method, to, state, header, chCtx, vmCfg)
	if err != nil {
		return 0, err
	}

	if !lastID.IsUint64() {
		return 0, fmt.Errorf("%s on %s: %w", method, to, errLastIDOverflow)
	}

	return lastID.Uint64(), nil
}

// readUint runs a view call that returns one uint256 on the block's working
// state.
func (sc *StakingContractsClient) readUint(contractABI abi.ABI, method string, to common.Address, state vm.StateDB, header *types.Header, chCtx statefull.ChainContext, vmCfg vm.Config) (*big.Int, error) {
	data, err := contractABI.Pack(method)
	if err != nil {
		return nil, fmt.Errorf("packing %s: %w", method, err)
	}

	statefull.PrepareStateSyncContext(state, sc.chainConfig, header.Number, header.Time, header.Coinbase, to)

	evm := vm.NewEVM(core.NewEVMBlockContext(header, chCtx, &header.Coinbase), state, sc.chainConfig, vmCfg)
	evm.SetTxContext(core.NewEVMTxContextForStateSync())

	ret, _, err := evm.StaticCall(params.BorSystemAddress, to, data, params.MaxTxGas)
	if err != nil {
		return nil, fmt.Errorf("calling %s on %s: %w", method, to, err)
	}

	value := new(*big.Int)
	if err := contractABI.UnpackIntoInterface(value, method, ret); err != nil {
		return nil, fmt.Errorf("unpacking %s from %s: %w", method, to, err)
	}

	return *value, nil
}
