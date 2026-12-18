package ethapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

// addPaymentLaneFields adds a "paymentLane" object to a marshalled receipt
// when the transaction went through the payment lane. effectiveGasPrice stays
// the nominal price (it is derived from the tx alone); "fee" is what the
// sender actually paid. Receipts fresh from execution (sync send, receipt
// subscriptions) carry no price, so "fee" is left out there rather than
// reported as 0.
func addPaymentLaneFields(fields map[string]interface{}, receipt *types.Receipt) {
	lane, ok := core.PaymentLaneFromLogs(receipt.Logs)
	if !ok {
		return
	}

	out := map[string]interface{}{
		"gas":             hexutil.Uint64(lane.Gas),
		"baseFeeDiscount": (*hexutil.Big)(lane.BaseCut),
		"tipDiscount":     (*hexutil.Big)(lane.TipCut),
	}

	if receipt.EffectiveGasPrice != nil {
		fee := new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), receipt.EffectiveGasPrice)
		out["fee"] = (*hexutil.Big)(fee.Sub(fee, new(big.Int).Add(lane.BaseCut, lane.TipCut)))
	}

	fields["paymentLane"] = out
}

// PaymentLaneQuote simulates args on the latest block and prices the result
// as the next block would: its base fee, the lane discount scale derived from
// the latest block, and the tip from args (or the suggested tip). Wallets use
// it to show the fee a payment will actually pay.
//
// The discount is refunded to the transaction signer (msg.From), the account
// that paid for the gas. With a relayer, bundler or paymaster that account is
// not the end user, so the user may never see the discount this quote reports.
// In the response, discount is that signer refund and fee is the nominal fee
// minus it.
func (api *BorAPI) PaymentLaneQuote(ctx context.Context, args TransactionArgs) (map[string]interface{}, error) {
	if err := checkQuoteFees(args); err != nil {
		return nil, err
	}

	header, err := api.b.HeaderByNumber(ctx, rpc.LatestBlockNumber)
	if err != nil {
		return nil, fmt.Errorf("latest header unavailable: %w", err)
	}

	if header == nil {
		return nil, errors.New("latest header unavailable")
	}

	// The next base fee is an estimate: from Lisovo on, block producers tune
	// the EIP-1559 target at runtime (dynamic target around a base-fee
	// setpoint), so a node without that config is typically ~1% and up to a
	// few percent off the produced value.
	baseFee := eip1559.CalcBaseFee(api.b.ChainConfig(), header)
	if err := checkQuoteFeeCap(args, baseFee); err != nil {
		return nil, err
	}

	tip, err := api.quoteTip(ctx, args, baseFee)
	if err != nil {
		return nil, err
	}

	res, err := api.simulateNextBlock(ctx, args, header, baseFee, tip)
	if err != nil {
		return nil, err
	}

	lane, scale := nextBlockLane(api.b.ChainConfig(), header)
	nominal := new(big.Int).Mul(new(big.Int).SetUint64(res.UsedGas), new(big.Int).Add(baseFee, tip))
	discount := core.PaymentLaneDiscountFor(lane, baseFee, tip, scale, res.PaymentLaneGas)

	return map[string]interface{}{
		"gasUsed":    hexutil.Uint64(res.UsedGas),
		"paymentGas": hexutil.Uint64(res.PaymentLaneGas),
		"baseFee":    (*hexutil.Big)(baseFee),
		"tip":        (*hexutil.Big)(tip),
		"scaleBps":   hexutil.Uint64(scale),
		"nominalFee": (*hexutil.Big)(nominal),
		"discount":   (*hexutil.Big)(discount),
		"fee":        (*hexutil.Big)(new(big.Int).Sub(nominal, discount)),
	}, nil
}

// simulateNextBlock runs args on header's state as the block after it (its
// number, so the lane fork rules apply at the activation boundary), paying
// the quoted price: GASPRICE and BASEFEE read what the submitted transaction
// will see. The caller's fee cap stays on the call, since the upfront balance
// check charges gas at the cap, not at the price. Without a gas limit, the
// call gets what the sender can pay for at that cap, up to the RPC gas cap,
// as in eth_estimateGas.
func (api *BorAPI) simulateNextBlock(ctx context.Context, args TransactionArgs, header *types.Header, baseFee, tip *big.Int) (*core.ExecutionResult, error) {
	// quoteTip keeps baseFee + tip within the caller's cap, so the call
	// still pays exactly the quoted price.
	feeCap := new(big.Int).Add(baseFee, tip)
	if args.MaxFeePerGas != nil {
		feeCap = new(big.Int).Set(args.MaxFeePerGas.ToInt())
	}

	sim := args
	sim.GasPrice = nil
	sim.MaxFeePerGas, sim.MaxPriorityFeePerGas = (*hexutil.Big)(feeCap), (*hexutil.Big)(new(big.Int).Set(tip))

	state, parent, err := api.b.StateAndHeaderByNumberOrHash(ctx, rpc.BlockNumberOrHashWithHash(header.Hash(), false))
	if err != nil {
		return nil, err
	}

	if state == nil {
		return nil, errors.New("latest state unavailable")
	}

	gasCap, err := quoteGasCap(api.b.ChainConfig(), new(big.Int).Add(parent.Number, common.Big1), sim.Gas, api.b.RPCGasCap(), parent.GasLimit)
	if err != nil {
		return nil, err
	}

	if sim.Gas == nil {
		gas := hexutil.Uint64(affordableGas(state.GetBalance(sim.from()).ToBig(), sim.Value, feeCap, gasCap))
		sim.Gas = &gas
	}

	res, err := doCall(ctx, api.b, sim, state, nextHeader(api.b.ChainConfig(), parent, baseFee), nil, nil, api.b.RPCEVMTimeout(), api.b.RPCGasCap())
	if err != nil {
		return nil, err
	}

	if res.Failed() {
		if len(res.Revert()) == 0 {
			return nil, res.Err
		}

		return nil, newRevertError(res.Revert())
	}

	return res, nil
}

// quoteGasCap is the most gas a quote for block number may default to, and
// refuses a gas limit no transaction in that block could carry: doCall skips
// the transaction checks, so the block gas limit and the EIP-7825 cap (Osaka,
// or Madhugiri on Bor) are applied here. rpcGasCap 0 means uncapped.
func quoteGasCap(cfg *params.ChainConfig, number *big.Int, gas *hexutil.Uint64, rpcGasCap, blockGasLimit uint64) (uint64, error) {
	limit := blockGasLimit
	if cfg.IsOsaka(number) || (cfg.Bor != nil && cfg.Bor.IsMadhugiri(number)) {
		if gas != nil && uint64(*gas) > params.MaxTxGas {
			return 0, fmt.Errorf("%w (cap: %d, tx: %d)", core.ErrGasLimitTooHigh, params.MaxTxGas, uint64(*gas))
		}

		limit = min(limit, params.MaxTxGas)
	}

	if gas != nil && uint64(*gas) > blockGasLimit {
		return 0, fmt.Errorf("%w: gas %d above the block gas limit %d", core.ErrGasLimitReached, uint64(*gas), blockGasLimit)
	}

	if rpcGasCap == 0 {
		return limit, nil
	}

	return min(rpcGasCap, limit), nil
}

// nextHeader is the block after parent as far as a call can see it: its
// number, parent hash (so BLOCKHASH resolves the parent), estimated base fee
// and earliest timestamp (parent time plus the Bor period), so time-bound
// payments (EIP-3009 validAfter / validBefore) are judged as the next block
// would judge them. A later producer can only move the timestamp forward.
func nextHeader(cfg *params.ChainConfig, parent *types.Header, baseFee *big.Int) *types.Header {
	next := types.CopyHeader(parent)
	next.ParentHash = parent.Hash()
	next.Number = new(big.Int).Add(parent.Number, common.Big1)
	next.BaseFee = new(big.Int).Set(baseFee)
	next.GasUsed = 0

	if cfg.Bor != nil {
		next.Time += earliestBlockDelay(cfg.Bor, next.Number.Uint64())
	}

	return next
}

// earliestBlockDelay is the in-turn producer's delay after the parent, as
// bor.CalcProducerDelay with succession 0 (consensus/bor imports this package,
// so it can't be called from here): before Rio, a sprint's first block waits
// the producer delay instead of the period.
func earliestBlockDelay(c *params.BorConfig, number uint64) uint64 {
	if !c.IsRio(new(big.Int).SetUint64(number)) && number%c.CalculateSprint(number) == 0 {
		return c.CalculateProducerDelay(number)
	}

	return c.CalculatePeriod(number)
}

// nextBlockLane returns the lane config and discount scale for the block
// after header, or nil and 0 when the lane is not active there.
func nextBlockLane(cfg *params.ChainConfig, header *types.Header) (*params.PaymentLaneConfig, uint64) {
	if cfg.Bor == nil {
		return nil, 0
	}

	lane := cfg.Bor.PaymentLaneAt(new(big.Int).Add(header.Number, common.Big1))
	if lane == nil {
		return nil, 0
	}

	return lane, lane.ScaleForParent(header.GasUsed, header.GasLimit)
}

// quoteTip is the per-gas tip the quote assumes: the caller's, bounded by its
// fee cap, or the node's suggestion.
// checkQuoteFees refuses fee fields no transaction could carry, as
// submission would: the simulation runs without them, so nothing else would.
func checkQuoteFees(args TransactionArgs) error {
	if args.GasPrice != nil && (args.MaxFeePerGas != nil || args.MaxPriorityFeePerGas != nil) {
		return errors.New("both gasPrice and (maxFeePerGas or maxPriorityFeePerGas) specified")
	}

	if args.MaxFeePerGas != nil && args.MaxPriorityFeePerGas != nil && args.MaxFeePerGas.ToInt().Cmp(args.MaxPriorityFeePerGas.ToInt()) < 0 {
		return fmt.Errorf("maxFeePerGas (%v) < maxPriorityFeePerGas (%v)", args.MaxFeePerGas, args.MaxPriorityFeePerGas)
	}

	return nil
}

// checkQuoteFeeCap refuses a fee cap below the estimated next base fee: a
// transaction carrying it could not be included in that block, so there is
// no fee to quote.
func checkQuoteFeeCap(args TransactionArgs, baseFee *big.Int) error {
	feeCap := args.MaxFeePerGas
	if args.GasPrice != nil {
		feeCap = args.GasPrice
	}

	if feeCap != nil && feeCap.ToInt().Cmp(baseFee) < 0 {
		return fmt.Errorf("fee cap %v below the estimated next base fee %v", feeCap.ToInt(), baseFee)
	}

	return nil
}

// affordableGas is the gas balance pays for at price (the fee cap) after
// value, capped at gasCap (0 = uncapped).
func affordableGas(balance *big.Int, value *hexutil.Big, price *big.Int, gasCap uint64) uint64 {
	limit := gasCap
	if limit == 0 {
		limit = math.MaxUint64
	}

	if price.Sign() == 0 {
		return limit
	}

	avail := new(big.Int).Set(balance)
	if value != nil {
		avail.Sub(avail, value.ToInt())
	}

	if avail.Sign() <= 0 {
		return 0
	}

	if gas := avail.Div(avail, price); gas.IsUint64() {
		return min(gas.Uint64(), limit)
	}

	return limit
}

func (api *BorAPI) quoteTip(ctx context.Context, args TransactionArgs, baseFee *big.Int) (*big.Int, error) {
	var tip *big.Int

	switch {
	case args.MaxPriorityFeePerGas != nil:
		tip = new(big.Int).Set(args.MaxPriorityFeePerGas.ToInt())
	case args.GasPrice != nil:
		return nonNegative(new(big.Int).Sub(args.GasPrice.ToInt(), baseFee)), nil
	default:
		suggested, err := api.b.SuggestGasTipCap(ctx)
		if err != nil {
			return nil, err
		}

		tip = suggested
	}

	if args.MaxFeePerGas != nil {
		if headroom := new(big.Int).Sub(args.MaxFeePerGas.ToInt(), baseFee); headroom.Cmp(tip) < 0 {
			tip = headroom
		}
	}

	return nonNegative(tip), nil
}

func nonNegative(v *big.Int) *big.Int {
	if v.Sign() < 0 {
		return new(big.Int)
	}

	return v
}
