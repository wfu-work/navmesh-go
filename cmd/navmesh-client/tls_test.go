package main

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"navmesh-go/tunnel"
)

func TestClientTunnelTLSConfigPinningAndServerName(t *testing.T) {
	cert, fp, err := tunnel.LoadOrCreateServerCertificate(tunnel.TLSOptions{})
	if err != nil {
		t.Fatalf("LoadOrCreateServerCertificate: %v", err)
	}
	_, tcpTLS := tunnel.BuildServerTLSConfigs(cert)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", tcpTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.WriteString(c, "ok")
			}(conn)
		}
	}()

	cfg := clientConfig{
		Server:         "navmesh-tunnel",
		TCPTLS:         true,
		TLSCertPin:     fp,
		RequestTimeout: 2 * time.Second,
		Heartbeat:      5 * time.Second,
	}
	conn, err := dialTCPTunnel(context.Background(), cfg, ln.Addr().String())
	if err != nil {
		t.Fatalf("dialTCPTunnel with valid pin: %v", err)
	}
	data, _ := io.ReadAll(conn)
	_ = conn.Close()
	if string(data) != "ok" {
		t.Fatalf("payload = %q, want ok", string(data))
	}

	// Wrong pin must fail TLS handshake.
	badCfg := cfg
	badCfg.TLSCertPin = strings.Repeat("a", 64)
	if conn, err := dialTCPTunnel(context.Background(), badCfg, ln.Addr().String()); err == nil {
		_ = conn.Close()
		t.Fatalf("expected dialTCPTunnel to reject mismatched certificate pin")
	}

	// Invalid pin format must fail before dialing.
	malformedCfg := cfg
	malformedCfg.TLSCertPin = "invalid-pin"
	if _, err := clientTunnelTLSConfig(malformedCfg, tunnel.ALPNTunnelQUIC, tls.VersionTLS13); err == nil {
		t.Fatalf("expected error on invalid tlsCertPin format")
	}
}
