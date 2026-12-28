package discover

import (
	"net"
	"net/netip"
	"testing"

	"github.com/ethereum/go-ethereum/p2p/discover/v5wire"
	"github.com/ethereum/go-ethereum/p2p/enr"
)

func TestValidEndpointReport(t *testing.T) {
	for _, tc := range []struct {
		sender, report string
		want           bool
	}{
		{"8.8.8.8", "1.1.1.1:30303", true},
		{"8.8.8.8", "1.1.1.1:0", false},
		{"8.8.8.8", "0.0.0.0:30303", false},
		{"8.8.8.8", "127.0.0.1:30303", false},
		{"8.8.8.8", "192.168.1.1:30303", false},
		{"192.168.1.2", "192.168.1.1:30303", true},
		{"2606:4700:4700::1111", "[::1]:30303", false},
		{"2606:4700:4700::1111", "[2001:4860:4860::8888]:30303", true},
	} {
		if got := validEndpointReport(netip.MustParseAddr(tc.sender), netip.MustParseAddrPort(tc.report)); got != tc.want {
			t.Errorf("%s reporting %s: got %t, want %t", tc.sender, tc.report, got, tc.want)
		}
	}
	if validEndpointReport(netip.MustParseAddr("8.8.8.8"), netip.AddrPortFrom(netip.Addr{}, 30303)) {
		t.Fatal("accepted invalid address")
	}
}

func TestUDPv5EndpointReports(t *testing.T) {
	test := newUDPV5Test(t)
	defer test.close()
	reported := netip.MustParseAddr("2606:4700:4700::1111")
	for i := byte(1); i <= 11; i++ {
		addr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{8, 8, 8, i}), 30303)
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
