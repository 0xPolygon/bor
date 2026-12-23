package p2p

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"

	"golang.org/x/sync/semaphore"
)

const (
	bulkPeerBufferLimit     = 2 * bulkMaxMessageSize
	bulkNodeBufferLimit     = 128 * 1024 * 1024
	bulkNodeSmallFrameLimit = 8 * 1024 * 1024
)

// Split the application-copy allowance evenly between reads and writes so
// remote write flow control cannot consume receive capacity.
type bulkBufferPool struct {
	global      *semaphore.Weighted
	writeGlobal *semaphore.Weighted
	smallGlobal *semaphore.Weighted
}

func newBulkBufferPool() *bulkBufferPool {
	return &bulkBufferPool{
		global:      semaphore.NewWeighted(bulkNodeBufferLimit / 2),
		writeGlobal: semaphore.NewWeighted(bulkNodeBufferLimit / 2),
		smallGlobal: semaphore.NewWeighted(bulkNodeSmallFrameLimit),
	}
}

func (p *bulkBufferPool) newBudget() *bulkBufferBudget {
	return &bulkBufferBudget{
		total:       semaphore.NewWeighted(bulkPeerBufferLimit),
		peer:        semaphore.NewWeighted(bulkPeerBufferLimit / 2),
		global:      p.global,
		writePeer:   semaphore.NewWeighted(bulkPeerBufferLimit / 2),
		writeGlobal: p.writeGlobal,
		smallGlobal: p.smallGlobal,
	}
}

type bulkBufferBudget struct {
	total       *semaphore.Weighted
	peer        *semaphore.Weighted
	global      *semaphore.Weighted
	writePeer   *semaphore.Weighted
	writeGlobal *semaphore.Weighted
	smallGlobal *semaphore.Weighted
}

// Standalone peers have no server pool and need a private allowance.
func newBulkBufferBudget() *bulkBufferBudget {
	return newBulkBufferPool().newBudget()
}

func bulkBuffersFor(rw MsgReadWriter) *bulkBufferBudget {
	if source, ok := rw.(interface{ bulkBuffers() *bulkBufferBudget }); ok {
		if budget := source.bulkBuffers(); budget != nil {
			return budget
		}
	}
	return newBulkBufferBudget()
}

func (b *bulkBufferBudget) acquire(ctx context.Context, size uint32) error {
	if err := b.peer.Acquire(ctx, int64(size)); err != nil {
		return err
	}
	if err := b.total.Acquire(ctx, int64(size)); err != nil {
		b.peer.Release(int64(size))
		return err
	}
	if err := b.global.Acquire(ctx, int64(size)); err != nil {
		b.total.Release(int64(size))
		b.peer.Release(int64(size))
		return err
	}
	return nil
}

func (b *bulkBufferBudget) tryAcquire(size uint32) bool {
	return tryAcquireBulkBuffers(int64(size), b.peer, b.total, b.global)
}

func (b *bulkBufferBudget) release(size uint32) {
	b.global.Release(int64(size))
	b.total.Release(int64(size))
	b.peer.Release(int64(size))
}

// Small credits count against the node's receive pool and the peer's total.
// Leaving the explicit-frame allowance available lets a credited peer still
// receive a maximum-size frame when its other buffers are idle.
func (b *bulkBufferBudget) tryAcquireSmall() bool {
	return tryAcquireBulkBuffers(bulkSmallFrameSize, b.smallGlobal, b.total, b.global)
}

func (b *bulkBufferBudget) releaseSmall() {
	b.global.Release(bulkSmallFrameSize)
	b.total.Release(bulkSmallFrameSize)
	b.smallGlobal.Release(bulkSmallFrameSize)
}

func (b *bulkBufferBudget) tryAcquireWrite(size uint32) bool {
	return tryAcquireBulkBuffers(int64(size), b.writePeer, b.total, b.writeGlobal)
}

func (b *bulkBufferBudget) releaseWrite(size uint32) {
	b.writeGlobal.Release(int64(size))
	b.total.Release(int64(size))
	b.writePeer.Release(int64(size))
}

func tryAcquireBulkBuffers(size int64, limits ...*semaphore.Weighted) bool {
	for i, limit := range limits {
		if !limit.TryAcquire(size) {
			for _, acquired := range limits[:i] {
				acquired.Release(size)
			}
			return false
		}
	}
	return true
}

type bulkBufferedPayload struct {
	mu      sync.Mutex
	reader  bytes.Reader
	pending [][]byte
	budget  *bulkBufferBudget
	grant   *bulkFrameGrant
	size    uint32
}

// Reserve the whole frame before reading so partial frames cannot exhaust the
// allowance while waiting for one another. Allocate only as data arrives.
func (b *bulkBufferBudget) readPayload(ctx context.Context, msg Msg) (*bulkBufferedPayload, error) {
	if admitted, ok := msg.Payload.(*bulkGrantedPayload); ok {
		if err := ctx.Err(); err != nil {
			admitted.grant.release()
			return nil, err
		}
		if err := admitted.grant.takeBuffer(); err != nil {
			return nil, err
		}
		msg.Payload = admitted.reader
		return admitted.grant.owner.buffers.copyPayload(msg, admitted.grant)
	}
	if msg.Size == 0 {
		return new(bulkBufferedPayload), nil
	}
	if err := b.acquire(ctx, msg.Size); err != nil {
		return nil, err
	}
	return b.copyPayload(msg, nil)
}

func (b *bulkBufferBudget) copyPayload(msg Msg, grant *bulkFrameGrant) (*bulkBufferedPayload, error) {
	p := &bulkBufferedPayload{budget: b, size: msg.Size, grant: grant}
	for read := uint32(0); read < msg.Size; {
		n := min(msg.Size-read, bulkPayloadChunkSize)
		chunk := make([]byte, n)
		if _, err := io.ReadFull(msg.Payload, chunk); err != nil {
			p.release()
			return nil, fmt.Errorf("buffer routed message payload: %w", err)
		}
		if read == 0 {
			p.reader.Reset(chunk)
		} else {
			p.pending = append(p.pending, chunk)
		}
		read += n
	}
	return p, nil
}

func (p *bulkBufferedPayload) Read(buf []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reader.Len() == 0 && len(p.pending) != 0 {
		p.reader.Reset(p.pending[0])
		p.pending[0] = nil
		p.pending = p.pending[1:]
	}
	return p.reader.Read(buf)
}

func (p *bulkBufferedPayload) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.budget != nil {
		// A handler may retain its Msg after shutdown. Drop the backing array
		// before returning its allowance, including when Read races with close.
		p.reader.Reset(nil)
		p.pending = nil
		if p.grant != nil {
			p.grant.release()
		} else {
			p.budget.release(p.size)
		}
		p.budget = nil
	}
}
