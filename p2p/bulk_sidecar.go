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

package p2p

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlogwriter"

	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
)

const (
	bulkSidecarNextProto      = "bor-bulk/7"
	bulkSidecarVersion        = uint64(7)
	bulkAuthControlMaxSize    = 1024
	bulkChannelControlMaxSize = 256
	bulkFrameHeaderSize       = 12
	// Set to the largest ceiling any routed protocol declares (wit's 16MB —
	// witnesses are paged at eth.PageSize, 15MB). A lower cap would silently
	// push every witness page onto the fallback lane. eth and snap cap
	// themselves at 10MB and still reject oversized frames in their own
	// handlers; this is the transport bound, and buffering stays limited by
	// the per-peer and process budgets in bulk_buffer.go.
	bulkMaxMessageSize        = 16 * 1024 * 1024
	bulkDialTimeout           = 5 * time.Second
	bulkAuthTimeout           = 5 * time.Second
	bulkChannelOpenTimeout    = 5 * time.Second
	bulkMessageReadTimeout    = 30 * time.Second
	bulkMessageWriteTimeout   = 20 * time.Second
	bulkSidecarTLSServerName  = "bor-bulk-sidecar"
	bulkSocketReadBufferSize  = 8 * 1024 * 1024
	bulkSocketWriteBufferSize = 8 * 1024 * 1024
	bulkSidecarCloseErrorCode = quic.ApplicationErrorCode(0x424f52)
	bulkSidecarProtocolError  = quic.ApplicationErrorCode(0x424f53)
	bulkSidecarCertLifetime   = 365 * 24 * time.Hour
	// Leave time to retry a failed rotation before the current certificate expires.
	bulkSidecarCertRefresh = 24 * time.Hour
	bulkAuthBindingLabel   = "bor bulk sidecar auth binding"
	bulkAuthBindingLength  = 32
)

// Allow the receiver to read the hello, wait for a claim, and send its ack.
const bulkChannelAckTimeout = bulkChannelOpenTimeout + 2*bulkAuthTimeout

// maxBulkChannelsPerSession bounds the channel table a single remote can grow.
// The allowlist already rejects unknown names, so this is exactly the number of
// lanes that can legitimately exist.
var maxBulkChannelsPerSession = len(bulkChannels)

var (
	errBulkSidecarNoPeer    = errors.New("bulk sidecar peer not connected")
	errBulkSidecarNoQUIC    = errors.New("peer has no bulk sidecar endpoint")
	errBulkChannelTimeout   = errors.New("bulk channel open timed out")
	errBulkChannelLimit     = errors.New("bulk channel limit reached")
	errBulkAdmissionRefused = errors.New("bulk connection refused by peer admission")
)

type BulkSidecar struct {
	srv       *Server
	listener  *quic.Listener
	transport *quic.Transport
	tls       *tls.Config
	config    *quic.Config
	log       log.Logger

	localID enode.ID
	priv    *ecdsa.PrivateKey
	leases  *bulkLeaseBook
	stats   bulkSidecarStatsBook

	closeOnce sync.Once
	closeCh   chan struct{}
	workMu    sync.Mutex
	workWG    sync.WaitGroup

	lock     sync.Mutex
	sessions map[enode.ID]*bulkSession
}

type bulkSession struct {
	sidecar  *BulkSidecar
	peer     *Peer
	remote   *enode.Node
	remoteID enode.ID

	openGates  map[string]chan struct{}
	lock       sync.Mutex
	conn       *quic.Conn
	connClosed <-chan struct{}
	connReady  chan struct{}
	nextLookup time.Time
	dialing    bool
	// Refuse fallback commits while the preferred outgoing dial is in flight.
	preferredDialing bool
	dialWait         chan struct{}
	dialCancel       context.CancelFunc
	closed           bool
	channels         map[string]MsgReadWriter
	opening          map[string]*bulkStreamMsgRW
	waiters          map[string][]chan bulkChannelResult
}

// The dialer waits for this decision before exposing lanes.
type bulkAdmissionResult struct {
	Admitted bool
}

type bulkChannelResult struct {
	rw  MsgReadWriter
	err error
}

type bulkAuthHello struct {
	Version uint64
	From    enode.ID
	To      enode.ID
	Nonce   [32]byte
}

type bulkAuthChallenge struct {
	Nonce     [32]byte
	Signature []byte
}

type bulkAuthResponse struct {
	Signature []byte
}

type bulkChannelHello struct {
	Version uint64
	Channel string
	Frame   *bulkFrameRequest     `rlp:"nil,optional"`
	Small   bool                  `rlp:"optional"`
	Credit  *bulkSmallFrameCredit `rlp:"nil,optional"`
}

type bulkFrameStream interface {
	io.Reader
	io.Writer
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

type bulkStreamMsgRW struct {
	sidecar        *BulkSidecar
	ready          *bulkChannelReady
	stream         bulkFrameStream
	channel        string
	log            log.Logger
	write          sync.Mutex
	writeErr       error
	sentFrame      atomic.Bool
	stats          *bulkSidecarStatsBook
	conn           *quic.Conn
	buffers        *bulkBufferBudget
	grantMu        sync.Mutex
	grant          *bulkFrameGrant
	smallGrant     *bulkFrameGrant
	smallCredit    atomic.Uint64 // Generation in the high bits, available flag in the low bit.
	smallCreditSeq uint64
	updatingCredit bool
	closed         bool
}

func newBulkSidecar(srv *Server, listenAddr string) (*BulkSidecar, error) {
	certs := new(bulkCertRotator)
	// Fail startup if the first certificate cannot be generated.
	if _, err := certs.certificate(nil); err != nil {
		return nil, err
	}
	tlsConf := &tls.Config{
		GetCertificate: certs.certificate,
		NextProtos:     []string{bulkSidecarNextProto},
		MinVersion:     tls.VersionTLS13,
	}
	b := &BulkSidecar{
		srv:      srv,
		tls:      tlsConf,
		log:      srv.log,
		localID:  srv.localnode.ID(),
		priv:     srv.PrivateKey,
		leases:   newBulkLeaseBook(),
		closeCh:  make(chan struct{}),
		sessions: make(map[enode.ID]*bulkSession),
	}
	quicConf := &quic.Config{
		HandshakeIdleTimeout: bulkAuthTimeout,
		MaxIdleTimeout:       60 * time.Second,
		KeepAlivePeriod:      15 * time.Second,
		// Each lane allows a data stream, an admission request and a credit update.
		MaxIncomingStreams:             int64(3*len(bulkChannels) + 1),
		MaxIncomingUniStreams:          -1,
		InitialStreamReceiveWindow:     bulkStreamReceiveWindow,
		MaxStreamReceiveWindow:         bulkStreamReceiveWindowMax,
		InitialConnectionReceiveWindow: bulkConnReceiveWindow,
		MaxConnectionReceiveWindow:     bulkConnReceiveWindowMax,
		Tracer: func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace {
			return b.stats.newConnectionTrace()
		},
	}

	udpAddr, err := net.ResolveUDPAddr("udp", listenAddr)
	if err != nil {
		return nil, err
	}
	udpConn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, err
	}
	socketBuffers := configureBulkSidecarSocketBuffers(udpConn)
	b.stats.setSocketBuffers(socketBuffers)

	transport := &quic.Transport{
		Conn:        udpConn,
		Tracer:      b.stats.newTransportRecorder(),
		ConnContext: bulkServerConnContext(srv),
		// Validate the address before allocating a pending authentication slot.
		VerifySourceAddress: func(net.Addr) bool { return true },
	}
	listener, err := transport.Listen(tlsConf, quicConf)
	if err != nil {
		return nil, errors.Join(err, udpConn.Close())
	}
	b.listener, b.transport, b.config = listener, transport, quicConf
	return b, nil
}

func (b *BulkSidecar) Addr() net.Addr {
	return b.listener.Addr()
}

func (b *BulkSidecar) Close() {
	b.closeOnce.Do(func() {
		b.workMu.Lock()
		close(b.closeCh)
		b.workMu.Unlock()
		if b.transport != nil {
			if err := b.transport.Close(); err != nil {
				b.log.Debug("Bulk transport close failed", "err", err)
			}
			// Transport does not close a caller-owned UDP socket.
			if err := b.transport.Conn.Close(); err != nil {
				b.log.Debug("Bulk socket close failed", "err", err)
			}
		} else if b.listener != nil {
			if err := b.listener.Close(); err != nil {
				b.log.Debug("Bulk listener close failed", "err", err)
			}
		}
		b.lock.Lock()
		sessions := slices.Collect(maps.Values(b.sessions))
		b.lock.Unlock()
		for _, session := range sessions {
			session.close()
		}
		b.workWG.Wait()
	})
}

func (b *BulkSidecar) run() {
	for {
		conn, err := b.listener.Accept(context.Background())
		if err != nil {
			select {
			case <-b.closeCh:
				return
			default:
				// Accept only fails terminally; the sidecar is off from here.
				b.log.Warn("Bulk sidecar listener stopped", "err", err)
				return
			}
		}
		b.startWorker(func() { b.handleIncomingConn(conn) })
	}
}

func (b *BulkSidecar) OpenChannel(peer *Peer, channel string) (MsgReadWriter, error) {
	return b.OpenChannelContext(context.Background(), peer, channel)
}

// OpenChannelContext uses ctx for setup and admission. Once the hello can reach
// the receiver, the acknowledgement's own deadline determines channel ownership.
func (b *BulkSidecar) OpenChannelContext(ctx context.Context, peer *Peer, channel string) (MsgReadWriter, error) {
	if !b.beginWork() {
		return nil, io.EOF
	}
	defer b.workWG.Done()
	if ctx == nil {
		ctx = context.Background()
	}
	if peer == nil || peer.Node() == nil {
		return nil, errBulkSidecarNoPeer
	}
	if err := validateBulkChannel(peer, channel); err != nil {
		return nil, err
	}
	session := b.peerSession(peer.Node(), peer)
	if session == nil {
		return nil, io.EOF
	}
	ctx, cancel := context.WithTimeout(ctx, bulkConnectionSetupTimeout+bulkChannelOpenTimeout)
	defer cancel()
	return session.openChannel(ctx, channel)
}

func (b *BulkSidecar) DropPeer(id enode.ID) {
	b.lock.Lock()
	session := b.sessions[id]
	delete(b.sessions, id)
	b.lock.Unlock()
	if session != nil {
		session.close()
	}
}

func (b *BulkSidecar) session(remote *enode.Node) *bulkSession {
	return b.peerSession(remote, nil)
}

func (b *BulkSidecar) peerSession(remote *enode.Node, peer *Peer) *bulkSession {
	remoteID := remote.ID()
	b.lock.Lock()
	defer b.lock.Unlock()
	if !b.accepting(peer) {
		return nil
	}
	if existing := b.sessions[remoteID]; existing != nil {
		existing.refreshRecord(remote)
		return existing
	}
	session := &bulkSession{
		sidecar:  b,
		peer:     peer,
		remote:   remote,
		remoteID: remoteID,
		channels: make(map[string]MsgReadWriter),
		waiters:  make(map[string][]chan bulkChannelResult),
	}
	b.sessions[remoteID] = session
	return session
}

func (b *BulkSidecar) accepting(peer *Peer) bool {
	select {
	case <-b.closeCh:
		return false
	default:
	}
	if peer != nil {
		select {
		case <-peer.Done():
			return false
		default:
		}
	}
	return true
}

func (b *BulkSidecar) handleIncomingConn(conn *quic.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), bulkAuthTimeout)
	defer cancel()

	stream, err := conn.AcceptStream(ctx)
	if err != nil {
		b.closeConnection(conn, bulkSidecarProtocolError, "missing auth stream")
		return
	}
	remote, err := b.acceptAuth(conn, stream)
	if err != nil {
		b.closeConnection(conn, bulkSidecarProtocolError, err.Error())
		return
	}
	// Arbitrate and commit under the session lock, then tell the dialer the
	// decision on the auth stream. The dialer exposes lanes only on admission, so
	// a refused or superseded connection never carries a lane.
	session := b.adoptConn(remote, conn)
	admitted := session != nil
	writeErr := writeBulkControl(stream, bulkAdmissionResult{Admitted: admitted})
	if err := stream.Close(); err != nil {
		b.log.Debug("Bulk auth stream close failed", "peer", remote.ID(), "err", err)
	}
	if writeErr != nil {
		// The dialer never learned it was admitted, so undo the commit to keep both
		// ends consistent; the dialer times out and retries.
		b.log.Debug("Bulk admission result write failed", "peer", remote.ID(), "err", writeErr)
		if session != nil {
			session.clearConn(conn)
		}
		b.closeConnection(conn, bulkSidecarCloseErrorCode, "bulk admission result not delivered")
		return
	}
	if !admitted {
		b.awaitRefusedClose(conn)
		return
	}
	session.runConn(conn)
}

// Let the dialer read the refusal before closing. The timeout releases pending
// capacity if the dialer disappears.
func (b *BulkSidecar) awaitRefusedClose(conn *quic.Conn) {
	select {
	case <-conn.Context().Done():
	case <-b.closeCh:
	case <-time.After(bulkAuthTimeout):
	}
	b.closeConnection(conn, bulkSidecarCloseErrorCode, "bulk connection not admitted")
}

func (b *BulkSidecar) closeConnection(conn *quic.Conn, code quic.ApplicationErrorCode, reason string) {
	if err := conn.CloseWithError(code, reason); err != nil {
		b.log.Debug("Bulk connection close failed", "reason", reason, "err", err)
	}
}

func (b *BulkSidecar) dialConn(ctx context.Context, remote *enode.Node) (*quic.Conn, error) {
	endpoint, ok := remote.QUICEndpoint()
	if !ok {
		b.log.Debug("Bulk sidecar peer missing QUIC endpoint", "peer", remote.ID(), "node", remote.String(), "ip", remote.IPAddr(), "tcp", remote.TCP(), "udp", remote.UDP())
		return nil, errBulkSidecarNoQUIC
	}
	if b.srv.NetRestrict != nil && !b.srv.NetRestrict.ContainsAddr(endpoint.Addr()) {
		return nil, errNetRestrict
	}
	dialCtx, cancel := context.WithTimeout(ctx, bulkDialTimeout)
	defer cancel()

	// Outbound dials in flight are bounded by the session set (one dial per
	// session, one session per live RLPx peer), and the lease taken when the
	// caller commits the connection bounds the established connection, so no
	// separate pre-auth byte reservation is needed here.
	conn, err := b.transport.Dial(dialCtx, net.UDPAddrFromAddrPort(endpoint), newBulkSidecarVerifiedTLSConfig(), b.config)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		if err := conn.CloseWithError(bulkSidecarCloseErrorCode, "bulk dial cancelled"); err != nil {
			b.log.Debug("Bulk dial close failed", "err", err)
		}
	})
	defer stop()
	// initiateAuth completes the mutual proof and then reads the receiver's
	// admission result; it returns errBulkAdmissionRefused if the receiver, acting
	// as the primary authority, declined this (fallback) dial. The caller then
	// waits for the preferred inbound instead of exposing a connection the
	// receiver never committed.
	if err := b.initiateAuth(conn, remote); err != nil {
		return nil, errors.Join(err, conn.CloseWithError(bulkSidecarProtocolError, err.Error()))
	}
	return conn, nil
}

func (rw *bulkStreamMsgRW) ReadMsg() (Msg, error) {
	// Idle lanes may wait indefinitely, but a started header must finish within
	// one read timeout regardless of how many reads it takes.
	if err := rw.stream.SetReadDeadline(time.Time{}); err != nil {
		return Msg{}, err
	}
	var header [bulkFrameHeaderSize]byte
	if _, err := io.ReadFull(rw.stream, header[:1]); err != nil {
		return Msg{}, err
	}
	if err := rw.stream.SetReadDeadline(time.Now().Add(bulkMessageReadTimeout)); err != nil {
		return Msg{}, err
	}
	if _, err := io.ReadFull(rw.stream, header[1:]); err != nil {
		return Msg{}, err
	}
	size := binary.BigEndian.Uint32(header[8:])
	if size > bulkMaxMessageSize {
		return Msg{}, fmt.Errorf("bulk message too large: %d", size)
	}
	// Local buffer admission must not consume a network read timeout.
	if err := rw.stream.SetReadDeadline(time.Time{}); err != nil {
		return Msg{}, err
	}
	// RLPx stamps ReceivedAt in Peer.readLoop; a framed QUIC read has no such
	// hook, so stamp arrival here to keep msg.Time() meaningful on bulk lanes.
	msg := Msg{
		Code:       binary.BigEndian.Uint64(header[:8]),
		Size:       size,
		Payload:    io.LimitReader(&bulkPayloadReader{stream: rw.stream, size: size}, int64(size)),
		ReceivedAt: time.Now(),
	}
	if rw.conn != nil {
		payload, err := rw.admittedPayload(msg)
		if err != nil {
			return Msg{}, err
		}
		msg.Payload = payload
	}
	if rw.stats != nil {
		rw.stats.markChannelRead(rw.channel)
	}
	rw.log.Trace("Bulk sidecar read message", "code", msg.Code, "size", msg.Size)
	return msg, nil
}

func (rw *bulkStreamMsgRW) WriteMsg(msg Msg) error {
	small := rw.conn != nil && msg.Size <= bulkSmallFrameSize
	// A small frame can use RLPx immediately if an earlier QUIC write owns the
	// lane, including while a large frame waits for its admission response.
	if small {
		if !rw.write.TryLock() {
			return rw.refuseFrame()
		}
	} else {
		rw.write.Lock()
	}
	defer rw.write.Unlock()
	if rw.writeErr != nil {
		return rw.writeErr
	}
	if err := rw.admitWrite(msg, small); err != nil {
		if cause := rw.dataWriteError(); cause != nil {
			return rw.failFrameWrite(&bulkWriteError{err: cause})
		}
		if !errors.Is(err, errBulkFrameRefused) {
			rw.log.Debug("Bulk frame admission exchange failed", "err", err)
		}
		// The failed exchange sent no data and the lane can still deliver
		// its earlier frames. Keep it open for later writes.
		return errBulkFrameRefused
	}
	if err := rw.writeFrame(msg); err != nil {
		return rw.failFrameWrite(err)
	}
	// Record acceptance before releasing the write lock. A following writer
	// may observe a failure before the routed writer records this success.
	rw.sentFrame.Store(true)
	return nil
}

func (rw *bulkStreamMsgRW) admitWrite(msg Msg, small bool) error {
	switch {
	case small:
		if !rw.takeSmallCredit() {
			return errBulkFrameRefused
		}
	case rw.conn != nil && msg.Size <= bulkMaxMessageSize:
		// The control request could overtake an earlier small frame on the
		// data stream. Use RLPx until its credit has returned.
		if credit := rw.smallCredit.Load(); credit != 0 && credit&bulkSmallCreditReady == 0 {
			return errBulkFrameRefused
		}
		return rw.requestFrame(msg)
	}
	return nil
}

func (rw *bulkStreamMsgRW) refuseFrame() error {
	if err := rw.dataWriteError(); err != nil {
		return &bulkWriteError{err: err, committed: rw.sentFrame.Load()}
	}
	return errBulkFrameRefused
}

func (rw *bulkStreamMsgRW) dataWriteError() error {
	if err := context.Cause(rw.conn.Context()); err != nil {
		return err
	}
	return context.Cause(rw.stream.(interface{ Context() context.Context }).Context())
}

func (rw *bulkStreamMsgRW) failFrameWrite(err *bulkWriteError) error {
	err.committed = err.committed || rw.sentFrame.Load()
	rw.writeErr = err
	if closeErr := rw.Close(); closeErr != nil {
		rw.log.Debug("Bulk sidecar failed stream close", "err", closeErr)
	}
	return err
}

func (rw *bulkStreamMsgRW) writeFrame(msg Msg) *bulkWriteError {
	if msg.Size > bulkMaxMessageSize {
		return &bulkWriteError{err: fmt.Errorf("bulk message too large: %d", msg.Size)}
	}
	if err := rw.stream.SetWriteDeadline(time.Now().Add(bulkMessageWriteTimeout)); err != nil {
		return &bulkWriteError{err: err}
	}
	var header [bulkFrameHeaderSize]byte
	binary.BigEndian.PutUint64(header[:8], msg.Code)
	binary.BigEndian.PutUint32(header[8:], msg.Size)
	n, err := rw.stream.Write(header[:])
	if err != nil {
		return &bulkWriteError{err: err, committed: n > 0}
	}
	if n != len(header) {
		return &bulkWriteError{err: io.ErrShortWrite, committed: n > 0}
	}
	writer := &bulkPayloadWriter{stream: rw.stream, size: msg.Size}
	written, err := io.Copy(writer, io.LimitReader(msg.Payload, int64(msg.Size)))
	if err != nil {
		return &bulkWriteError{err: err, committed: true}
	}
	if written != int64(msg.Size) {
		return &bulkWriteError{err: io.ErrUnexpectedEOF, committed: true}
	}
	if rw.stats != nil {
		rw.stats.markChannelWrite(rw.channel)
	}
	rw.log.Trace("Bulk sidecar wrote message", "code", msg.Code, "size", msg.Size)
	return nil
}

func (rw *bulkStreamMsgRW) Close() error {
	rw.closeGrants()
	var err error
	if closer, ok := rw.stream.(interface{ Close() error }); ok {
		err = closer.Close()
	}
	if canceler, ok := rw.stream.(interface {
		CancelRead(quic.StreamErrorCode)
		CancelWrite(quic.StreamErrorCode)
	}); ok {
		code := quic.StreamErrorCode(bulkSidecarCloseErrorCode)
		canceler.CancelRead(code)
		canceler.CancelWrite(code)
	}
	return err
}

func writeBulkControl(stream bulkFrameStream, msg interface{}) error {
	payload, err := rlp.EncodeToBytes(msg)
	if err != nil {
		return err
	}
	if len(payload) > bulkAuthControlMaxSize {
		return errors.New("bulk control payload too large")
	}
	if err := stream.SetWriteDeadline(time.Now().Add(bulkAuthTimeout)); err != nil {
		return err
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(payload)))
	if _, err := stream.Write(size[:]); err != nil {
		return err
	}
	_, err = stream.Write(payload)
	return err
}

func configureBulkSidecarSocketBuffers(conn *net.UDPConn) BulkSidecarSocketBuffers {
	status := BulkSidecarSocketBuffers{
		ConfiguredReadBuffer:  bulkSocketReadBufferSize,
		ConfiguredWriteBuffer: bulkSocketWriteBufferSize,
	}
	if err := conn.SetReadBuffer(status.ConfiguredReadBuffer); err != nil {
		status.ConfiguredReadBuffer = 0
	}
	if err := conn.SetWriteBuffer(status.ConfiguredWriteBuffer); err != nil {
		status.ConfiguredWriteBuffer = 0
	}
	status.ActualReadBuffer = socketBufferSize(conn, syscall.SO_RCVBUF)
	status.ActualWriteBuffer = socketBufferSize(conn, syscall.SO_SNDBUF)
	return status
}

func socketBufferSize(conn *net.UDPConn, opt int) int {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return 0
	}
	value := 0
	controlErr := rawConn.Control(func(fd uintptr) {
		if size, sockErr := socketBufferValue(fd, opt); sockErr == nil {
			value = size
		}
	})
	if controlErr != nil {
		return 0
	}
	return value
}

func readBulkControl(stream bulkFrameStream, maxSize uint32, out interface{}) error {
	return readBulkControlWithTimeout(stream, maxSize, out, bulkAuthTimeout)
}

func readBulkControlWithTimeout(stream bulkFrameStream, maxSize uint32, out interface{}, timeout time.Duration) error {
	if err := stream.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	var size [4]byte
	if _, err := io.ReadFull(stream, size[:]); err != nil {
		return err
	}
	length := binary.BigEndian.Uint32(size[:])
	if length == 0 || length > maxSize {
		return fmt.Errorf("bulk control payload invalid size %d", length)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(stream, payload); err != nil {
		return err
	}
	return rlp.DecodeBytes(payload, out)
}
