package tcpgateway

import (
	"net"
	"testing"

	"navmesh-go/domains"
)

func TestPublicEndpointFormatting(t *testing.T) {
	if got := publicEndpoint(domains.TCPMapping{PublicHost: "tcpd.navfirst.com", PublicPort: 20001}); got != "tcpd.navfirst.com:20001" {
		t.Fatalf("publicEndpoint with host = %q", got)
	}
	if got := publicEndpoint(domains.TCPMapping{PublicPort: 20002}); got != ":20002" {
		t.Fatalf("publicEndpoint without host = %q", got)
	}
}

func TestRemoteAddrIPNormalization(t *testing.T) {
	addr := &net.TCPAddr{IP: net.ParseIP("192.168.10.5"), Port: 54321}
	if got := remoteAddrIP(addr); got != "192.168.10.5" {
		t.Fatalf("remoteAddrIP = %q, want 192.168.10.5", got)
	}
}

func TestPortListenerSnapshot(t *testing.T) {
	listener := &portListener{port: 20010}
	m := domains.TCPMapping{Name: "mqtt", PublicPort: 20010, TargetHost: "127.0.0.1", TargetPort: 1883}
	listener.setMapping(m)
	got := listener.snapshot()
	if got.Name != "mqtt" || got.TargetPort != 1883 {
		t.Fatalf("unexpected snapshot: %+v", got)
	}
}
