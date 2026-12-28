package enode

import (
	"net/netip"
	"testing"
)

func TestValidEndpointReport(t *testing.T) {
	for _, tc := range []struct {
		sender, report string
		want           bool
	}{
		{"8.8.8.8", "1.1.1.1:30303", true},
		{"8.8.8.8", "[2606:4700:4700::1111]:30303", false},
		{"2606:4700:4700::1111", "8.8.8.8:30303", false},
		{"::ffff:8.8.8.8", "1.1.1.1:30303", true},
		{"8.8.8.8", "[::ffff:127.0.0.1]:30303", false},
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

func TestLocalNodeEndpointScope(t *testing.T) {
	ln, db := newLocalNodeForTesting()
	defer db.Close()
	before := ln.Node().Seq()
	for i := range iptrackMinStatements {
		from := netip.AddrPortFrom(netip.AddrFrom4([4]byte{8, 8, 8, byte(i + 1)}), 30303)
		ln.UDPEndpointStatement(from, netip.MustParseAddrPort("192.168.1.1:30303"))
	}
	if ln.Node().Seq() != before {
		t.Fatal("out-of-scope reports changed the local record")
	}
}
