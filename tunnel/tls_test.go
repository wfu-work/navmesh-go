package tunnel

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"navmesh-go/domains"
)

func TestLoadOrCreateServerCertificatePersistsAcrossRestarts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	cert1, fp1, err := LoadOrCreateServerCertificate(TLSOptions{DataDir: dir})
	if err != nil {
		t.Fatalf("first LoadOrCreateServerCertificate: %v", err)
	}
	if len(fp1) != 64 {
		t.Fatalf("fingerprint length = %d, want 64", len(fp1))
	}
	keyInfo, err := os.Stat(filepath.Join(dir, defaultTunnelKeyFileName))
	if err != nil {
		t.Fatalf("stat persisted key: %v", err)
	}
	if perm := keyInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key permissions = %o, want 600", perm)
	}

	cert2, fp2, err := LoadOrCreateServerCertificate(TLSOptions{DataDir: dir})
	if err != nil {
		t.Fatalf("second LoadOrCreateServerCertificate: %v", err)
	}
	if fp1 != fp2 {
		t.Fatalf("persisted certificate changed across restarts: %s vs %s", fp1, fp2)
	}
	if len(cert1.Certificate) == 0 || len(cert2.Certificate) == 0 {
		t.Fatalf("expected non-empty certificate chains")
	}
}

func TestNormalizeAndVerifyCertPin(t *testing.T) {
	cert, fp, err := LoadOrCreateServerCertificate(TLSOptions{})
	if err != nil {
		t.Fatalf("LoadOrCreateServerCertificate: %v", err)
	}
	formatted := "SHA256:" + strings.ToUpper(fp[:8]) + ":" + fp[8:]
	if got := NormalizeCertPin(formatted); got != fp {
		t.Fatalf("NormalizeCertPin = %q, want %q", got, fp)
	}
	if err := VerifyCertPin(cert.Certificate, formatted); err != nil {
		t.Fatalf("VerifyCertPin valid: %v", err)
	}
	badPin := strings.Repeat("0", 64)
	if err := VerifyCertPin(cert.Certificate, badPin); err == nil {
		t.Fatalf("VerifyCertPin should reject mismatched pin")
	}
	if _, err := BuildClientTLSConfig(ClientTLSOptions{CertPin: "not-a-valid-pin"}); err == nil {
		t.Fatalf("BuildClientTLSConfig should reject malformed pin")
	}
}

func newLoopbackTCPPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback tcp: %v", err)
	}
	defer ln.Close()
	serverCh := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			serverCh <- conn
		}
		close(serverCh)
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial loopback tcp: %v", err)
	}
	server := <-serverCh
	if server == nil {
		_ = client.Close()
		t.Fatalf("accept loopback tcp failed")
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

func TestNegotiateTCPTransportTLSAndPlaintextPolicy(t *testing.T) {
	cert, fp, err := LoadOrCreateServerCertificate(TLSOptions{})
	if err != nil {
		t.Fatalf("LoadOrCreateServerCertificate: %v", err)
	}
	_, tcpTLS := BuildServerTLSConfigs(cert)

	t.Run("accepts TLS client with valid cert pin", func(t *testing.T) {
		srv := NewServerWithOptions(":0", NewManager(), ServerOptions{AllowPlaintextTCP: false})
		srv.tcpTLSConfig = tcpTLS

		clientRaw, serverRaw := newLoopbackTCPPair(t)

		serverDone := make(chan error, 1)
		go func() {
			conn, err := srv.negotiateTCPTransport(context.Background(), serverRaw)
			if err != nil {
				serverDone <- err
				return
			}
			defer conn.Close()
			frame, err := readFrameFromReader(bufio.NewReader(conn))
			if err != nil {
				serverDone <- err
				return
			}
			if frame.Type != FrameTypePing {
				serverDone <- io.ErrUnexpectedEOF
				return
			}
			serverDone <- writeFrameToWriter(conn, Frame{Type: FrameTypePong, OK: true})
		}()

		clientTLS, err := BuildClientTLSConfig(ClientTLSOptions{
			ServerName: "navmesh-tunnel",
			CertPin:    fp,
			NextProtos: []string{ALPNTunnelTCP},
			MinVersion: tls.VersionTLS12,
		})
		if err != nil {
			t.Fatalf("BuildClientTLSConfig: %v", err)
		}
		tlsClient := tls.Client(clientRaw, clientTLS)
		if err := tlsClient.Handshake(); err != nil {
			t.Fatalf("client TLS handshake failed: %v", err)
		}
		if err := writeFrameToWriter(tlsClient, Frame{Type: FrameTypePing}); err != nil {
			t.Fatalf("write ping: %v", err)
		}
		ack, err := readFrameFromReader(bufio.NewReader(tlsClient))
		if err != nil {
			t.Fatalf("read pong: %v", err)
		}
		if ack.Type != FrameTypePong || !ack.OK {
			t.Fatalf("unexpected ack: %+v", ack)
		}
		_ = tlsClient.Close()
		if err := <-serverDone; err != nil {
			t.Fatalf("server side error: %v", err)
		}
	})

	t.Run("rejects TLS client on wrong cert pin", func(t *testing.T) {
		srv := NewServerWithOptions(":0", NewManager(), ServerOptions{AllowPlaintextTCP: false})
		srv.tcpTLSConfig = tcpTLS

		clientRaw, serverRaw := newLoopbackTCPPair(t)

		go func() {
			_, _ = srv.negotiateTCPTransport(context.Background(), serverRaw)
			_ = serverRaw.Close()
		}()

		clientTLS, err := BuildClientTLSConfig(ClientTLSOptions{
			ServerName: "navmesh-tunnel",
			CertPin:    strings.Repeat("f", 64),
			NextProtos: []string{ALPNTunnelTCP},
		})
		if err != nil {
			t.Fatalf("BuildClientTLSConfig: %v", err)
		}
		tlsClient := tls.Client(clientRaw, clientTLS)
		if err := tlsClient.Handshake(); err == nil {
			t.Fatalf("expected TLS handshake to fail on mismatched pin")
		}
	})

	t.Run("rejects plaintext TCP by default", func(t *testing.T) {
		srv := NewServerWithOptions(":0", NewManager(), ServerOptions{AllowPlaintextTCP: false})
		srv.tcpTLSConfig = tcpTLS

		clientRaw, serverRaw := newLoopbackTCPPair(t)

		serverErr := make(chan error, 1)
		go func() {
			_, err := srv.negotiateTCPTransport(context.Background(), serverRaw)
			_ = serverRaw.Close()
			serverErr <- err
		}()

		if err := writeFrameToWriter(clientRaw, Frame{Type: FrameTypeHello}); err != nil {
			t.Fatalf("write plaintext hello: %v", err)
		}
		resp, err := readFrameFromReader(bufio.NewReader(clientRaw))
		if err != nil {
			t.Fatalf("read error frame: %v", err)
		}
		if resp.Type != FrameTypeError || !strings.Contains(resp.Message, "tls required") {
			t.Fatalf("unexpected plaintext error response: %+v", resp)
		}
		if err := <-serverErr; err == nil {
			t.Fatalf("expected server to reject plaintext TCP")
		}
	})

	t.Run("allows plaintext TCP when migration option enabled", func(t *testing.T) {
		srv := NewServerWithOptions(":0", NewManager(), ServerOptions{AllowPlaintextTCP: true})
		srv.tcpTLSConfig = tcpTLS

		clientRaw, serverRaw := newLoopbackTCPPair(t)

		done := make(chan Frame, 1)
		go func() {
			conn, err := srv.negotiateTCPTransport(context.Background(), serverRaw)
			if err != nil {
				close(done)
				return
			}
			defer conn.Close()
			frame, _ := readFrameFromReader(bufio.NewReader(conn))
			done <- frame
		}()

		if err := writeFrameToWriter(clientRaw, Frame{Type: FrameTypeHello, SnCode: "DEV-01"}); err != nil {
			t.Fatalf("write plaintext hello: %v", err)
		}
		got := <-done
		if got.Type != FrameTypeHello || got.SnCode != "DEV-01" {
			t.Fatalf("unexpected legacy plaintext frame: %+v", got)
		}
	})

	t.Run("dynamically toggles plaintext policy via AllowPlaintextTCPFunc", func(t *testing.T) {
		allow := false
		srv := NewServerWithOptions(":0", NewManager(), ServerOptions{
			AllowPlaintextTCPFunc: func() bool { return allow },
		})
		srv.tcpTLSConfig = tcpTLS

		// Rejected when callback returns false.
		client1, server1 := newLoopbackTCPPair(t)
		errCh := make(chan error, 1)
		go func() {
			_, err := srv.negotiateTCPTransport(context.Background(), server1)
			_ = server1.Close()
			errCh <- err
		}()
		_ = writeFrameToWriter(client1, Frame{Type: FrameTypeHello})
		if err := <-errCh; err == nil {
			t.Fatalf("expected plaintext rejected when callback is false")
		}

		// Accepted immediately after callback flips to true.
		allow = true
		client2, server2 := newLoopbackTCPPair(t)
		frameCh := make(chan Frame, 1)
		go func() {
			conn, err := srv.negotiateTCPTransport(context.Background(), server2)
			if err != nil {
				close(frameCh)
				return
			}
			defer conn.Close()
			f, _ := readFrameFromReader(bufio.NewReader(conn))
			frameCh <- f
		}()
		_ = writeFrameToWriter(client2, Frame{Type: FrameTypeHello, SnCode: "HOT-01"})
		if got := <-frameCh; got.SnCode != "HOT-01" {
			t.Fatalf("expected hot-toggled plaintext hello, got %+v", got)
		}
	})
}

type fakeActivitySink struct {
	touched []string
}

func (f *fakeActivitySink) Touch(deviceGuid string, _ int64) {
	f.touched = append(f.touched, deviceGuid)
}

func TestManagerTCPDataChannelOpenStreamAndLog(t *testing.T) {
	mgr := NewManager()
	sink := &fakeActivitySink{}
	mgr.SetActivitySink(sink)

	dev := domains.Device{Sncode: "SN-PIPE", Alias: "pipe-dev"}
	dev.Guid = "dev-pipe-1"

	ctrlClient, ctrlServer := newLoopbackTCPPair(t)
	_ = ctrlClient
	mgr.RegisterTCP(dev, ctrlServer, RoleControl)

	if !mgr.IsOnline(dev.Guid) {
		t.Fatalf("expected device online after RegisterTCP")
	}

	// Test OpenTCPStream over TCP data channel.
	dataClient, dataServer := newLoopbackTCPPair(t)
	mgr.RegisterTCP(dev, dataServer, RoleData)

	go func() {
		frame, err := readFrameFromReader(dataClient)
		if err != nil {
			return
		}
		if frame.Type == FrameTypeOpenTCP && frame.TargetPort == 8080 {
			_ = writeFrameToWriter(dataClient, Frame{Type: FrameTypeOpenTCPAck, RequestID: frame.RequestID, OK: true})
			_, _ = io.WriteString(dataClient, "hello-over-tunnel")
		}
		_ = dataClient.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream, err := mgr.OpenTCPStream(ctx, dev.Guid, "127.0.0.1", 8080)
	if err != nil {
		t.Fatalf("OpenTCPStream: %v", err)
	}
	payload, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil {
		t.Fatalf("read tunnel payload: %v", err)
	}
	if string(payload) != "hello-over-tunnel" {
		t.Fatalf("payload = %q, want hello-over-tunnel", string(payload))
	}
	if len(sink.touched) == 0 {
		t.Fatalf("expected ActivitySink.Touch to be called")
	}

	// Test OpenServiceLogStream over TCP data channel.
	logClient, logServer := newLoopbackTCPPair(t)
	mgr.RegisterTCP(dev, logServer, RoleData)
	go func() {
		frame, err := readFrameFromReader(logClient)
		if err != nil {
			return
		}
		if frame.Type == FrameTypeOpenLog && frame.ServiceName == "raind.service" {
			_ = writeFrameToWriter(logClient, Frame{Type: FrameTypeOpenLogAck, RequestID: frame.RequestID, OK: true})
			_, _ = io.WriteString(logClient, "log-line-1\n")
		}
		_ = logClient.Close()
	}()

	logStream, err := mgr.OpenServiceLogStream(ctx, dev.Guid, "raind.service", 50)
	if err != nil {
		t.Fatalf("OpenServiceLogStream: %v", err)
	}
	logBytes, err := io.ReadAll(logStream)
	_ = logStream.Close()
	if err != nil {
		t.Fatalf("read log stream: %v", err)
	}
	if string(logBytes) != "log-line-1\n" {
		t.Fatalf("log output = %q, want log-line-1\\n", string(logBytes))
	}

	mgr.CloseAll()
	if mgr.IsOnline(dev.Guid) {
		t.Fatalf("expected device offline after CloseAll")
	}
}
