package discover

import (
	"net"
	"net/netip"
	"testing"

	"github.com/ethereum/go-ethereum/p2p/discover/v5wire"
	"github.com/ethereum/go-ethereum/p2p/enr"
)

func TestUDPv5EndpointReports(t *testing.T) {
	test := newUDPV5Test(t)
	defer test.close()
	reported := netip.MustParseAddr("2606:4700:4700::1111")
	for i := byte(1); i <= 11; i++ {
		ip := netip.MustParseAddr("2001:4860:4860::").As16()
		ip[15] = i
		addr := netip.AddrPortFrom(netip.AddrFrom16(ip), 30303)
		key := newkey()
		remote := test.getNode(key, addr).Node()
		done := make(chan error, 1)
		go func() { _, err := test.udp.ping(remote); done <- err }()
		test.waitPacketOut(func(p *v5wire.Ping, _ netip.AddrPort, _ v5wire.Nonce) {
			test.packetInFrom(key, addr, &v5wire.Pong{ReqID: p.ReqID, ToIP: reported.AsSlice(), ToPort: 30303})
		})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	var ip enr.IPv6
	if err := test.udp.localNode.Node().Load(&ip); err != nil || reported.String() != net.IP(ip).String() {
		t.Fatalf("reported IPv6 = %v, error %v", ip, err)
	}
}
