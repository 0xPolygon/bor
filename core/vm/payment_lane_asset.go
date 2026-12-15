package vm

import (
	"slices"

	"github.com/ethereum/go-ethereum/common"
)

// The refund windows of uncredited calls into listed assets: what code in a
// listed asset earns back after a payment in that asset was credited is owed
// by that credit, net of the work that settles its own refunds (payments,
// calls into other assets, hooks up to their gas).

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
