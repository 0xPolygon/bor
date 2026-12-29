package p2p

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func TestBulkBufferWriteHeadroom(t *testing.T) {
	for _, scope := range []string{"peer", "process"} {
		t.Run(scope, func(t *testing.T) {
			budget := testBulkBudget(4, 4)
			if scope == "peer" {
				budget.writePeer = semaphore.NewWeighted(2)
			} else {
				budget.writeGlobal = semaphore.NewWeighted(2)
			}
			require.True(t, budget.tryAcquireWrite(2))
			require.False(t, budget.tryAcquireWrite(1))
			require.True(t, budget.tryAcquire(4), "writes must leave the entire receive allowance available")
			budget.release(4)
			budget.releaseWrite(2)
			assertBulkBudgetAvailable(t, budget, 2)
			peerLimit, processLimit := int64(4), int64(4)
			if scope == "peer" {
				peerLimit = 2
			} else {
				processLimit = 2
			}
			require.True(t, budget.writePeer.TryAcquire(peerLimit))
			budget.writePeer.Release(peerLimit)
			require.True(t, budget.writeGlobal.TryAcquire(processLimit))
			budget.writeGlobal.Release(processLimit)
		})
	}
}

func TestBulkBufferReadWriteIsolation(t *testing.T) {
	budget := testBulkBudget(4, 4)
	require.True(t, budget.tryAcquire(4))
	require.True(t, budget.tryAcquireWrite(4), "read reservations must not block writes")
	require.False(t, budget.tryAcquire(1))
	require.False(t, budget.tryAcquireWrite(1))
	budget.releaseWrite(4)
	require.False(t, budget.tryAcquire(1), "releasing writes must not return receive allowance")
	budget.release(4)
	assertBulkBudgetAvailable(t, budget, 4)
}

func TestBulkBufferDefaultReadLimits(t *testing.T) {
	budget := newBulkBufferBudget()
	require.True(t, budget.peer.TryAcquire(bulkPeerBufferLimit/2))
	require.False(t, budget.peer.TryAcquire(1))
	budget.peer.Release(bulkPeerBufferLimit / 2)
	require.True(t, budget.global.TryAcquire(bulkNodeBufferLimit/2))
	require.False(t, budget.global.TryAcquire(1))
	budget.global.Release(bulkNodeBufferLimit / 2)
}

func TestBulkBufferWriteAdmissionRollback(t *testing.T) {
	for _, scope := range []string{"peer", "global"} {
		t.Run(scope, func(t *testing.T) {
			budget := testBulkBudget(4, 4)
			occupied := budget.writePeer
			if scope == "global" {
				occupied = budget.writeGlobal
			}
			require.True(t, occupied.TryAcquire(4))
			require.False(t, budget.tryAcquireWrite(4))
			occupied.Release(4)
			assertBulkBudgetAvailable(t, budget, 4)
		})
	}
}

func TestBulkBufferDefaultWriteLimits(t *testing.T) {
	// Budgets from one pool share the write aggregate; standalone fallbacks do
	// not, so draining one node's write allowance leaves another untouched.
	pool := newBulkBufferPool()
	first, second := pool.newBudget(), pool.newBudget()
	standalone := newBulkBufferBudget()
	require.Same(t, first.writeGlobal, second.writeGlobal)
	require.NotSame(t, first.writeGlobal, standalone.writeGlobal)
	require.NotSame(t, first.writePeer, second.writePeer)
	require.True(t, first.writePeer.TryAcquire(bulkPeerBufferLimit/2))
	require.False(t, first.writePeer.TryAcquire(1))
	first.writePeer.Release(bulkPeerBufferLimit / 2)
	require.True(t, first.writeGlobal.TryAcquire(bulkNodeBufferLimit/2))
	require.False(t, second.writeGlobal.TryAcquire(1))
	require.True(t, standalone.writeGlobal.TryAcquire(1), "separate pool keeps its own allowance")
	standalone.writeGlobal.Release(1)
	first.writeGlobal.Release(bulkNodeBufferLimit / 2)
}
