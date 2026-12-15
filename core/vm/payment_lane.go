package vm

import (
	"bytes"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
)

var (
	selTransfer            = [4]byte{0xa9, 0x05, 0x9c, 0xbb} // transfer(address,uint256)
	selTransferFrom        = [4]byte{0x23, 0xb8, 0x72, 0xdd} // transferFrom(address,address,uint256)
	selTransferWithAuth    = [4]byte{0xe3, 0xee, 0x16, 0x0e} // EIP-3009 transferWithAuthorization (v,r,s)
	selTransferWithAuthSig = [4]byte{0xcf, 0x09, 0x29, 0x95} // EIP-3009 transferWithAuthorization (bytes signature)
	selReceiveWithAuth     = [4]byte{0xef, 0x55, 0xbe, 0xc6} // EIP-3009 receiveWithAuthorization (v,r,s)
	selReceiveWithAuthSig  = [4]byte{0x88, 0xb7, 0xab, 0x63} // EIP-3009 receiveWithAuthorization (bytes signature)

	// keccak256("Transfer(address,address,uint256)")
	transferEventSig = common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")
)

const (
	// maxPaymentSignatureLen bounds the bytes signature of the EIP-3009
	// variants, which the asset copies and hashes.
	maxPaymentSignatureLen = 512

	// maxPaymentTrailingBytes is the calldata a payment call may carry
	// after its ABI encoding (e.g. the 20-byte sender appended by
	// meta-transaction self-calls). Listed assets are proxies that copy
	// the whole calldata into memory, so more would let a caller inflate
	// the payment frame's gas.
	maxPaymentTrailingBytes = 32
)

// paymentMove is the movement a payment call asks for.
type paymentMove struct {
	from, to common.Address
	amount   [32]byte
	n        int    // ABI-encoded length of the call, 0 if not a payment
	maxGas   uint64 // most gas the frame may be credited with
}

// DirectPaymentCall reports whether a transaction from sender calling to
// with input is a payment attempt the lane recognises: a listed asset, a
// payment-shaped call for at least the asset's minimum amount. Whether it
// is discounted is only known after execution (the asset must log the
// transfer); this is what the capacity rule and the miner see beforehand.
// It returns the canonical calldata length of the payment and the most gas
// its frame may be credited with, or zeros if it is not one.
func DirectPaymentCall(lane *params.PaymentLaneConfig, sender, to common.Address, input []byte) (callLen int, maxGas uint64) {
	if lane == nil || !lane.IsAsset(to) {
		return 0, 0
	}

	m := paymentCall(sender, to, input, lane.CountAllowancePulls)
	if m.n == 0 || !lane.MeetsMinAmount(to, m.amount[:]) {
		return 0, 0
	}

	return m.n, m.maxGas
}

// paymentCall decodes a payment call to asset made by caller: a non-zero
// movement between two distinct addresses that the payer authorised
// directly. Allowance pulls (transferFrom by a third party) are how
// exchanges and routers settle, so they only count when allowPulls is set.
// The returned move has n == 0 if input is not a payment call.
func paymentCall(caller, asset common.Address, input []byte, allowPulls bool) paymentMove {
	m := decodePaymentCall(caller, asset, input, allowPulls)
	if m.n == 0 || len(input) > m.n+maxPaymentTrailingBytes || m.amount == ([32]byte{}) || m.from == m.to {
		return paymentMove{}
	}

	return m
}

func decodePaymentCall(caller, asset common.Address, input []byte, allowPulls bool) paymentMove {
	if len(input) < 4+2*32 {
		return paymentMove{}
	}

	sel := [4]byte(input[:4])
	if sel == selTransfer {
		return paymentMove{
			from: metaTxSender(caller, asset, input, 4+2*32), to: common.Address(input[4+12 : 4+32]),
			amount: [32]byte(input[4+32 : 4+64]), n: 4 + 2*32, maxGas: params.PaymentLaneMaxTransferFrameGas,
		}
	}

	if len(input) < 4+3*32 {
		return paymentMove{}
	}

	m := paymentMove{from: common.Address(input[4+12 : 4+32]), to: common.Address(input[4+32+12 : 4+64]), amount: [32]byte(input[4+64 : 4+96]), maxGas: params.PaymentLaneMaxFrameGas}
	switch sel {
	case selTransferFrom:
		if allowPulls || m.from == metaTxSender(caller, asset, input, 4+3*32) {
			m.n, m.maxGas = 4+3*32, params.PaymentLaneMaxTransferFrameGas
		}
	case selTransferWithAuth, selReceiveWithAuth:
		if len(input) >= 4+9*32 {
			m.n = 4 + 9*32
		}
	case selTransferWithAuthSig, selReceiveWithAuthSig:
		m.n = signedPaymentLen(input)
	}

	return m
}

// metaTxSender is the account a call acts for. Tokens with native
// meta-transactions (e.g. the Polygon PoS bridged UChildERC20) execute them
// as a call to themselves with the signer appended to the calldata; only the
// asset's own code can make such a call.
func metaTxSender(caller, asset common.Address, input []byte, n int) common.Address {
	if caller == asset && len(input) == n+common.AddressLength {
		return common.Address(input[n:])
	}

	return caller
}

// signedPaymentLen is the length of the bytes-signature EIP-3009 variants:
// six static words, the offset of the signature (always right after them),
// its length word and its padded bytes.
func signedPaymentLen(input []byte) int {
	const head = 4 + 7*32
	if len(input) < head+32 || new(big.Int).SetBytes(input[head-32:head]).Cmp(big.NewInt(6*32+32)) != 0 {
		return 0
	}

	sigLen := new(big.Int).SetBytes(input[head : head+32])
	if sigLen.Sign() == 0 || sigLen.Cmp(big.NewInt(maxPaymentSignatureLen)) > 0 {
		return 0
	}

	n := head + 32 + (int(sigLen.Int64())+31)/32*32
	if len(input) < n {
		return 0
	}

	return n
}

// laneMeter is the payment lane bookkeeping of the current transaction.
type laneMeter struct {
	cfg           *params.PaymentLaneConfig // non-nil from the fork on; metering runs even at zero discount scale
	gas           uint64                    // asset gas of successful payment frames
	txCallLen     int                       // canonical calldata length when the tx-level call is a payment
	inFrame       bool                      // a payment frame is on the call stack
	asset         common.Address            // asset of the open payment frame
	inForeign     bool                      // code outside asset is running inside the payment frame
	foreign       uint64                    // gas used by foreign frames inside the open payment frame
	refund        uint64                    // refund counter when the open payment frame started
	refundDebt    uint64                    // refunds credited frames earned beyond their own gas
	netted        uint64                    // refund taken off credited frames' gas
	refundTaken   uint64                    // refund credited frames earned, including what their bound hid
	credited      []common.Address          // assets of the payment frames credited so far
	inAsset       bool                      // an uncredited call into a listed asset is on the call stack
	assetAddr     common.Address            // the asset that call runs
	assetNested   int64                     // refund change of credited frames inside that call, already accounted
	assetBase     uint64                    // refund counter that call's debt is measured from
	inAssetFgn    bool                      // code outside the asset is running inside that call
	assetFgnGas   uint64                    // gas used by such code
	assetFgnRef   int64                     // refund counter change made by such code
	fgnStart      int64                     // refund counter the open such call is measured from
	fgnGasOff     uint64                    // gas inside it that is not its own (payments, calls back into the asset)
	fgnNoCap      bool                      // its own gas is unknown (the first credit landed inside it)
	inReentry     bool                      // that call called back into the asset
	reentryStart  int64                     // refund counter the call back is measured from
	reentrySettl  int64                     // innerSettled when the call back started
	inInner       bool                      // an inner asset call is open
	innerSettled  int64                     // refund change already settled by inner calls nested in the open ones
	innerBack     int64                     // refund change of calls back into the asset made inside them
	inInnerFgn    bool                      // code outside any asset is running inside an inner asset call
	innerFgnStart int64                     // refund counter that code is measured from
	innerFgnOff   uint64                    // gas inside it that is not its own
	innerFgnRef   int64                     // refund change made by such code
	innerFgnGas   uint64                    // gas used by such code
	foreignRefund int64                     // refund counter change made by foreign frames inside the open payment frame
	move          paymentMove               // movement the open payment frame asked for
	moved         bool                      // the asset logged that movement
}

func paymentLaneAt(config *params.ChainConfig, number *big.Int) *params.PaymentLaneConfig {
	if config.Bor == nil {
		return nil
	}

	return config.Bor.PaymentLaneAt(number)
}

func (evm *EVM) initPaymentLane(config *params.ChainConfig) {
	evm.lane.cfg = paymentLaneAt(config, evm.Context.BlockNumber)
	if evm.Context.PaymentLaneScaleBps != 0 && evm.lane.cfg == nil {
		// The block context was priced for a block whose lane parameters this
		// EVM does not have (an RPC block-number override, or a caller bug):
		// without them nothing is metered. Fail safe to full price rather
		// than trust a scale nothing can apply. Debug only, since any RPC
		// caller can reach this.
		log.Debug("Payment lane scale without lane parameters, pricing at full price",
			"block", evm.Context.BlockNumber)
		evm.Context.PaymentLaneScaleBps = 0
	}
}

// laneFrame is the payment lane bookkeeping of one call frame.
type laneFrame struct {
	checkpoint uint64 // laneGas when the frame started, restored if it fails
	moved      bool   // laneMoved when the frame started, restored if it fails
	fRefund    int64  // foreignRefund when the frame started, restored if it fails
	debt       uint64 // refundDebt when the frame started, restored if it fails
	netted     uint64 // netted when the frame started, restored if it fails
	taken      uint64 // refundTaken when the frame started, restored if it fails
	credited   int    // len(credited) when the frame started, restored if it fails
	nested     int64  // assetNested when the frame started, restored if it fails
	base       uint64 // assetBase when the frame started, restored if it fails
	fgnGas     uint64 // assetFgnGas when the frame started, restored if it fails
	fgnRef     int64  // assetFgnRef when the frame started, restored if it fails
	fgnStart   int64  // fgnStart when the frame started, restored if it fails
	fgnGasOff  uint64 // fgnGasOff when the frame started, restored if it fails
	fgnNoCap   bool   // fgnNoCap when the frame started, restored if it fails
	reStart    int64  // reentryStart when the frame started, restored if it fails
	settled    int64  // innerSettled when the frame started, restored if it fails
	back       int64  // innerBack when the frame started, restored if it fails
	iFStart    int64  // innerFgnStart when the frame started, restored if it fails
	iFOff      uint64 // innerFgnOff when the frame started, restored if it fails
	iFRef      int64  // innerFgnRef when the frame started, restored if it fails
	iFGas      uint64 // innerFgnGas when the frame started, restored if it fails
	innerFgn   bool   // the frame runs code outside any asset, inside an inner asset call
	reentry    bool   // the frame calls back into the asset from code outside it
	inner      bool   // the frame is an uncredited call into another listed asset, inside an asset call
	innerAddr  common.Address
	innerOuter bool   // the frame is the outermost inner asset call
	innerBase  int64  // innerSettled when the frame started
	assetFgn   bool   // the frame runs code outside the asset, inside an uncredited asset call
	credit     bool   // the frame is a payment frame
	foreign    bool   // the frame runs code outside the asset, inside a payment frame
	asset      bool   // the frame is an uncredited call into a listed asset
	callLen    int    // canonical calldata length of a payment frame
	refund     uint64 // refund counter when a foreign frame started
}

// laneStart opens the bookkeeping of a frame. Every frame that fails drops
// the credits taken inside it, because the payments it made were rolled back.
func (evm *EVM) laneStart() laneFrame {
	return laneFrame{
		checkpoint: evm.lane.gas, moved: evm.lane.moved, fRefund: evm.lane.foreignRefund, debt: evm.lane.refundDebt, netted: evm.lane.netted, taken: evm.lane.refundTaken,
		credited: len(evm.lane.credited), nested: evm.lane.assetNested, base: evm.lane.assetBase,
		fgnGas: evm.lane.assetFgnGas, fgnRef: evm.lane.assetFgnRef, fgnStart: evm.lane.fgnStart,
		fgnGasOff: evm.lane.fgnGasOff, fgnNoCap: evm.lane.fgnNoCap, reStart: evm.lane.reentryStart,
		settled: evm.lane.innerSettled, back: evm.lane.innerBack,
		iFStart: evm.lane.innerFgnStart, iFOff: evm.lane.innerFgnOff, iFRef: evm.lane.innerFgnRef, iFGas: evm.lane.innerFgnGas,
	}
}

// laneDropOnError settles a DELEGATECALL or CALLCODE frame, which can only
// contain payments, never be or meter one.
func (evm *EVM) laneDropOnError(f laneFrame, err error) {
	if err != nil {
		evm.laneRollback(f)
	}
}

// laneRollback drops what a failed frame added to the bookkeeping. The
// refunds it earned were rolled back with it, so the foreign refund delta
// goes too; the foreign gas it consumed stays spent and stays excluded.
func (evm *EVM) laneRollback(f laneFrame) {
	evm.lane.gas, evm.lane.moved, evm.lane.foreignRefund, evm.lane.refundDebt = f.checkpoint, f.moved, f.fRefund, f.debt
	evm.lane.netted, evm.lane.refundTaken = f.netted, f.taken
	evm.lane.credited, evm.lane.assetNested, evm.lane.assetBase = evm.lane.credited[:f.credited], f.nested, f.base
	evm.lane.assetFgnGas, evm.lane.assetFgnRef, evm.lane.fgnStart = f.fgnGas, f.fgnRef, f.fgnStart
	evm.lane.fgnGasOff, evm.lane.fgnNoCap, evm.lane.reentryStart = f.fgnGasOff, f.fgnNoCap, f.reStart
	evm.lane.innerSettled, evm.lane.innerBack = f.settled, f.back
	evm.lane.innerFgnStart, evm.lane.innerFgnOff, evm.lane.innerFgnRef, evm.lane.innerFgnGas = f.iFStart, f.iFOff, f.iFRef, f.iFGas
}

// laneOpenCall is called once a CALL frame is about to run code at addr. A
// CALL into a listed asset with a payment shape opens a payment frame (only
// the outermost one, so proxy delegatecalls are not counted twice).
func (evm *EVM) laneOpenCall(f *laneFrame, caller, addr common.Address, input []byte) {
	if evm.lane.cfg == nil || evm.lane.inFrame {
		evm.laneOpenFrame(f, addr)
		return
	}

	if !evm.lane.cfg.IsAsset(addr) {
		evm.laneOpenAssetForeign(f, addr)
		evm.laneOpenInnerForeign(f)
		return
	}

	m := paymentCall(caller, addr, input, evm.lane.cfg.CountAllowancePulls)
	if m.n == 0 || !evm.lane.cfg.MeetsMinAmount(addr, m.amount[:]) {
		evm.laneOpenAsset(f, addr)
		evm.laneOpenInnerAsset(f, addr)
		if !f.inner {
			evm.laneOpenAssetForeign(f, addr)
		}
		evm.laneOpenReentry(f, addr)
		return
	}

	f.credit, f.callLen = true, m.n
	evm.lane.inFrame, evm.lane.asset, evm.lane.foreign = true, addr, 0
	evm.lane.refund, evm.lane.foreignRefund = evm.StateDB.GetRefund(), 0
	evm.lane.move, evm.lane.moved = m, false
}

// laneOpenAsset is called for a CALL into a listed asset that is not a
// payment (another selector, a self-transfer, an amount below the minimum).
// Only the asset's own code can restore storage a credited payment in it
// paid to set, so what such a call earns back after a credit in the same
// asset is owed by that credit. Only the outermost one is metered, so nested
// calls are not counted twice.
func (evm *EVM) laneOpenAsset(f *laneFrame, addr common.Address) {
	if evm.lane.inAsset {
		return
	}

	f.asset, evm.lane.inAsset, evm.lane.assetAddr = true, true, addr
	evm.lane.assetNested, evm.lane.assetBase = 0, evm.StateDB.GetRefund()
	evm.lane.assetFgnGas, evm.lane.assetFgnRef = 0, 0
}

// laneOpenAssetForeign marks a CALL to code outside the asset, made inside an
// uncredited asset call (a hook, another contract): what it earns back is
// its own work's, not the asset's, so it goes with its gas.
func (evm *EVM) laneOpenAssetForeign(f *laneFrame, addr common.Address) {
	if !evm.lane.inAsset || evm.lane.inInner || evm.lane.inAssetFgn || f.asset || addr == evm.lane.assetAddr {
		return
	}

	f.assetFgn, evm.lane.inAssetFgn, evm.lane.fgnStart = true, true, int64(evm.StateDB.GetRefund())
	evm.lane.fgnGasOff, evm.lane.fgnNoCap = 0, false
}

// laneOpenInnerForeign marks a call to code outside any asset made inside an
// inner asset call (that asset's hook): its refunds go with its gas, as an
// asset call's hooks' do.
func (evm *EVM) laneOpenInnerForeign(f *laneFrame) {
	if !evm.lane.inInner || evm.lane.inInnerFgn || evm.lane.inReentry {
		return
	}

	f.innerFgn, evm.lane.inInnerFgn = true, true
	evm.lane.innerFgnStart, evm.lane.innerFgnOff = int64(evm.StateDB.GetRefund()), 0
}

// laneOpenInnerAsset gives an uncredited call into another listed asset, made
// inside an asset call, its own refund window: what it earns back is owed by
// an earlier credit in that asset. The enclosing call leaves it out, as it
// does a nested payment.
func (evm *EVM) laneOpenInnerAsset(f *laneFrame, addr common.Address) {
	if f.asset || !evm.lane.inAsset || addr == evm.lane.assetAddr {
		return
	}

	f.inner, f.innerAddr, f.refund = true, addr, evm.StateDB.GetRefund()
	f.innerOuter, f.innerBase, evm.lane.inInner = !evm.lane.inInner, evm.lane.innerSettled, true
}

// laneCloseInnerAsset settles an inner asset call: it owes its own refund
// change, net of the inner calls nested in it (they settled theirs). Only the
// outermost one is settled against the enclosing asset call, with everything
// nested in it, so each refund is counted once.
func (evm *EVM) laneCloseInnerAsset(f laneFrame, gasUsed uint64) {
	l := &evm.lane
	total := evm.refundSince(f.refund)
	hooks := min(max(l.innerFgnRef-f.iFRef, 0), int64(l.innerFgnGas-f.iFGas))
	if l.creditedIn(f.innerAddr) {
		l.refundDebt += uint64(max(total-(l.innerSettled-f.innerBase)-hooks, 0))
	}

	// Its hooks were settled here; the enclosing window settles all of it.
	l.innerFgnRef, l.innerFgnGas = f.iFRef, f.iFGas
	if !f.innerOuter {
		l.innerSettled = f.innerBase + total
		if l.inInnerFgn {
			l.innerFgnStart += total
			l.innerFgnOff += gasUsed
		}

		return
	}

	// Calls back into the enclosing asset stay in its window.
	back := l.innerBack - f.back
	l.inInner, l.innerSettled, l.innerBack = false, f.innerBase, f.back
	evm.laneSettleNested(total-back, gasUsed)
}

// laneCloseReentry settles a call back into the asset from inside a hook or
// an inner asset call: its refunds are the asset's own, so they leave the
// hook's window and the inner call's, and stay owed by the asset.
func (evm *EVM) laneCloseReentry(gasUsed uint64) {
	l := &evm.lane
	l.inReentry = false
	back := int64(evm.StateDB.GetRefund()) - l.reentryStart
	if l.inAssetFgn {
		l.fgnStart += back
		l.fgnGasOff += gasUsed
	}

	if l.inInner {
		// Inner calls nested in the call back settled their own refunds.
		own := back - (l.innerSettled - l.reentrySettl)
		l.innerSettled += own
		l.innerBack += own
	}

	if l.inInnerFgn {
		l.innerFgnStart += back
		l.innerFgnOff += gasUsed
	}
}

// laneOpenReentry marks an uncredited call back into the asset made from
// code outside it (a hook calling the asset again): its work and refunds are
// the asset's own, so they stay out of the hook's window and in the asset
// call's debt.
func (evm *EVM) laneOpenReentry(f *laneFrame, addr common.Address) {
	if !(evm.lane.inAssetFgn || evm.lane.inInner) || evm.lane.inReentry || addr != evm.lane.assetAddr {
		return
	}

	f.reentry, evm.lane.inReentry, evm.lane.reentryStart = true, true, int64(evm.StateDB.GetRefund())
	evm.lane.reentrySettl = evm.lane.innerSettled
}

// creditedIn reports whether a payment frame in asset has been credited.
func (l *laneMeter) creditedIn(asset common.Address) bool {
	return slices.Contains(l.credited, asset)
}

// laneOpenFrame is called once a frame is about to run code in the context
// of ctx. Inside a payment frame, code running in any other context
// (signature callbacks, hooks, contracts it creates) is foreign: its gas is
// not the asset's own work and is not credited. DELEGATECALL and CALLCODE
// keep the caller's context, so they are never foreign on their own and
// don't call this. Precompiles never reach here.
func (evm *EVM) laneOpenFrame(f *laneFrame, ctx common.Address) {
	if !evm.lane.inFrame || evm.lane.inForeign || ctx == evm.lane.asset {
		return
	}

	f.foreign, evm.lane.inForeign, f.refund = true, true, evm.StateDB.GetRefund()
}

// laneLog is called for every log emitted. A payment frame is only credited
// once the asset itself logged the exact transfer it was asked for: a call
// that succeeds without moving funds (a false return, a no-op, a
// fee-on-transfer amount) is not a payment.
func (evm *EVM) laneLog(addr common.Address, topics []common.Hash, data []byte) {
	if !evm.lane.inFrame || evm.lane.inForeign || addr != evm.lane.asset || len(topics) != 3 || topics[0] != transferEventSig {
		return
	}

	m := &evm.lane.move
	evm.lane.moved = evm.lane.moved || common.Address(topics[1][12:]) == m.from && common.Address(topics[2][12:]) == m.to && bytes.Equal(data, m.amount[:])
}

// laneClose settles a frame opened with laneStart, given the gas it used.
// A payment frame is credited its gas net of the refunds the asset's own
// code earned (paid back at settlement), and bounded per kind of call: real
// transfers use well under the bound, which caps what memory or returndata
// tricks inside the asset's own context could add. The refund counter is
// journaled, so a failed frame has already rolled back what it earned.
func (evm *EVM) laneClose(f laneFrame, gasUsed uint64, err error) {
	if f.foreign {
		evm.lane.inForeign = false
		evm.lane.foreign += gasUsed
		evm.lane.foreignRefund += evm.refundSince(f.refund)
	}

	if f.inner {
		evm.laneCloseInnerAsset(f, gasUsed)
	}

	if f.reentry {
		evm.laneCloseReentry(gasUsed)
	}

	if f.innerFgn {
		l := &evm.lane
		l.inInnerFgn = false
		l.innerFgnGas += gasUsed - min(l.innerFgnOff, gasUsed)
		l.innerFgnRef += int64(evm.StateDB.GetRefund()) - l.innerFgnStart
	}

	if f.assetFgn {
		evm.laneCloseAssetForeign(gasUsed)
	}

	if f.asset {
		evm.laneCloseAsset()
	}

	if f.credit {
		evm.laneClosePayment(f, gasUsed, err)
	}

	if err != nil {
		evm.laneRollback(f)
	}
}

// refundSince is the refund counter change since it read start.
func (evm *EVM) refundSince(start uint64) int64 {
	return int64(evm.StateDB.GetRefund()) - int64(start)
}

// laneCloseAssetForeign settles a call to code outside the asset made inside
// an uncredited asset call: its own gas and refunds, the ones its refunds go
// with. Its gas is unknown when the first credit landed inside it, so then
// none of its refunds are excluded.
func (evm *EVM) laneCloseAssetForeign(gasUsed uint64) {
	l := &evm.lane
	l.inAssetFgn = false
	if !l.fgnNoCap {
		l.assetFgnGas += gasUsed - min(l.fgnGasOff, gasUsed)
	}

	l.assetFgnRef += int64(evm.StateDB.GetRefund()) - l.fgnStart
}

// laneCloseAsset settles an uncredited call into a listed asset: what it
// earned back, net of the payments made inside it, is owed by an earlier
// credit in that asset.
func (evm *EVM) laneCloseAsset() {
	evm.lane.inAsset = false
	if evm.lane.creditedIn(evm.lane.assetAddr) {
		foreign := min(max(evm.lane.assetFgnRef, 0), int64(evm.lane.assetFgnGas))
		evm.lane.refundDebt += uint64(max(evm.refundSince(evm.lane.assetBase)-evm.lane.assetNested-foreign, 0))
	}
}

// laneClosePayment settles a payment frame.
func (evm *EVM) laneClosePayment(f laneFrame, gasUsed uint64, err error) {
	evm.lane.inFrame = false
	if evm.lane.inAsset {
		evm.laneNestInAsset(gasUsed)
	}

	if err != nil {
		return
	}

	if evm.lane.moved {
		evm.laneCredit(f, gasUsed)
		return
	}

	if evm.lane.creditedIn(evm.lane.asset) {
		// A payment-shaped call that moved nothing is still the asset's
		// own code: what it earns back is owed by an earlier credit.
		// Foreign callbacks' refunds go with their gas, as in laneCredit.
		foreign := min(max(evm.lane.foreignRefund, 0), int64(evm.lane.foreign))
		evm.lane.refundDebt += uint64(max(evm.refundSince(evm.lane.refund)-foreign, 0))
	}
}

// laneNestInAsset settles, for the enclosing uncredited asset call, a
// payment made inside it (a native meta-transaction): the payment accounts
// for its own refund. Before the first credit in that asset there is
// nothing to owe, so the call's debt is measured from there.
func (evm *EVM) laneNestInAsset(gasUsed uint64) {
	l := &evm.lane
	if l.asset != l.assetAddr || l.creditedIn(l.assetAddr) {
		evm.laneSettleNested(evm.refundSince(l.refund), gasUsed)
		return
	}

	// The debt window starts here, for foreign refunds too.
	now := int64(evm.StateDB.GetRefund())
	l.assetBase, l.assetNested = uint64(now), 0
	l.assetFgnGas, l.assetFgnRef, l.fgnStart = 0, 0, now
	l.fgnNoCap = l.fgnNoCap || l.inAssetFgn
	if l.inReentry {
		l.reentryStart = now
	}
}

// laneSettleNested leaves a nested call that settled its own refund (a
// payment, a call into another asset) out of the enclosing asset call's
// window, counted once: out of its hook's refund and gas too, when made
// from one.
func (evm *EVM) laneSettleNested(refund int64, gasUsed uint64) {
	l := &evm.lane
	l.assetNested += refund
	if l.inAssetFgn && !l.inReentry {
		l.fgnStart += refund
		l.fgnGasOff += gasUsed
	}
}

// laneCredit credits a payment frame that moved what it asked for. Foreign
// frames' refunds go with their gas, already excluded in full, up to that
// gas. A refund beyond the gas it comes with (e.g. restoring a slot an
// earlier payment set, from the frame or from a callback re-entering the
// asset) is owed by the credit already taken, so it is carried against the
// transaction's payment gas.
func (evm *EVM) laneCredit(f laneFrame, gasUsed uint64) {
	l := &evm.lane
	earned := uint64(max(evm.refundSince(l.refund)-l.foreignRefund, 0))
	own := gasUsed - min(l.foreign, gasUsed)
	l.refundDebt += earned - min(earned, own)
	l.refundDebt += uint64(max(l.foreignRefund-int64(l.foreign), 0))

	credit := min(own-min(earned, own), l.move.maxGas)
	l.netted += min(own, l.move.maxGas) - credit
	l.refundTaken += min(earned, own)
	l.gas += credit

	if !l.creditedIn(l.asset) {
		l.credited = append(l.credited, l.asset)
	}

	if evm.depth == 0 {
		l.txCallLen = f.callLen
	}
}

// PaymentLaneGas returns the gas the asset code of successful payment frames
// used in the current transaction, and, when the transaction itself is a
// payment call, the length of its canonical calldata (0 otherwise), so the
// intrinsic gas of that calldata can be credited too.
func (evm *EVM) PaymentLaneGas() (gas uint64, txCallLen int) {
	gas, _ = evm.paymentLaneTotals()
	return gas, evm.lane.txCallLen
}

// PaymentLaneRefunds returns the payment gas credited before any refund
// debt, the refund that actually came off credited frames' gas, the refund
// they earned (more, when a frame's bound hid part of it), and the refund
// debt still owed. Settlement takes the debt off the payment gas it also
// credits (the payment calldata), and adds back what the refund cap kept.
func (evm *EVM) PaymentLaneRefunds() (gas, netted, taken, debt uint64) {
	return evm.lane.gas, evm.lane.netted, evm.lane.refundTaken, evm.lane.refundDebt
}

func (evm *EVM) paymentLaneTotals() (gas, netted uint64) {
	gas, netted, _, debt := evm.PaymentLaneRefunds()
	debt = min(debt, gas)

	return gas - debt, netted + debt
}

// PaymentLane returns the lane config from the fork on, nil before it.
func (evm *EVM) PaymentLane() *params.PaymentLaneConfig {
	return evm.lane.cfg
}

func (evm *EVM) resetPaymentLane() {
	evm.lane = laneMeter{cfg: evm.lane.cfg}
}
