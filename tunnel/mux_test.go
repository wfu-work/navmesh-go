package tunnel

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"navmesh-go/domains"

	"github.com/hashicorp/yamux"
)

type recordingActivitySink struct {
	touches atomic.Int64
}

func (s *recordingActivitySink) Touch(deviceGuid string, at int64) {
	if deviceGuid != "" && at > 0 {
		s.touches.Add(1)
	}
}

func TestNewYamuxConfigValid(t *testing.T) {
	cfgDefault := NewYamuxConfig(0)
	if err := yamux.VerifyConfig(cfgDefault); err != nil {
		t.Fatalf("NewYamuxConfig(0) invalid: %v", err)
	}
	if cfgDefault.KeepAliveInterval != defaultYamuxKeepAlive {
		t.Fatalf("default KeepAliveInterval = %v, want %v", cfgDefault.KeepAliveInterval, defaultYamuxKeepAlive)
	}
	if cfgDefault.AcceptBacklog != defaultYamuxAcceptBacklog {
		t.Fatalf("AcceptBacklog = %d, want %d", cfgDefault.AcceptBacklog, defaultYamuxAcceptBacklog)
	}

	cfgCustom := NewYamuxConfig(12 * time.Second)
	if err := yamux.VerifyConfig(cfgCustom); err != nil {
		t.Fatalf("NewYamuxConfig(12s) invalid: %v", err)
	}
	if cfgCustom.KeepAliveInterval != 12*time.Second {
		t.Fatalf("custom KeepAliveInterval = %v, want 12s", cfgCustom.KeepAliveInterval)
	}
}

func newTLSLoopbackPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	cert, fp, err := LoadOrCreateServerCertificate(TLSOptions{})
	if err != nil {
		t.Fatalf("LoadOrCreateServerCertificate: %v", err)
	}
	_, serverTLS := BuildServerTLSConfigs(cert)
	clientTLS, err := BuildClientTLSConfig(ClientTLSOptions{
		ServerName: "navmesh-tunnel",
		CertPin:    fp,
		NextProtos: []string{ALPNTunnelTCP},
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("BuildClientTLSConfig: %v", err)
	}
	rawClient, rawServer := newLoopbackTCPPair(t)
	tlsClient := tls.Client(rawClient, clientTLS)
	tlsServer := tls.Server(rawServer, serverTLS)

	errCh := make(chan error, 1)
	go func() {
		errCh <- tlsServer.Handshake()
	}()
	if err := tlsClient.Handshake(); err != nil {
		t.Fatalf("client TLS handshake: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("server TLS handshake: %v", err)
	}
	return tlsClient, tlsServer
}

func TestTCPMuxConcurrentStreamsOverSingleTLSConnection(t *testing.T) {
	tlsClient, tlsServer := newTLSLoopbackPair(t)
	mgr := NewManager()
	sink := &recordingActivitySink{}
	mgr.SetActivitySink(sink)
	srv := NewServerWithOptions(":0", mgr, ServerOptions{AllowPlaintextTCP: false})

	device := domains.Device{Sncode: "SN-MUX-1", Alias: "mux-edge"}
	device.Guid = "dev-mux-1"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		srv.serveTCPMuxConnection(ctx, device, tlsServer, tlsServer.RemoteAddr().String())
	}()

	ack, wrapped, err := ReadFrameAndWrap(tlsClient)
	if err != nil {
		t.Fatalf("read hello_ack: %v", err)
	}
	if ack.Type != FrameTypeHelloAck || !ack.OK || ack.Role != RoleMux {
		t.Fatalf("unexpected hello_ack: %+v", ack)
	}

	clientSession, err := yamux.Client(wrapped, NewYamuxConfig(10*time.Second))
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	defer clientSession.Close()

	// Client stream acceptor handling open_tcp (echo) and open_service_log.
	var clientWG sync.WaitGroup
	go func() {
		for {
			stream, acceptErr := clientSession.AcceptStream()
			if acceptErr != nil {
				return
			}
			clientWG.Add(1)
			go func(st *yamux.Stream) {
				defer clientWG.Done()
				frame, rw, readErr := ReadFrameAndWrap(st)
				if readErr != nil {
					_ = st.Close()
					return
				}
				defer rw.Close()
				switch frame.Type {
				case FrameTypeOpenTCP:
					if err := WriteFrame(rw, Frame{Type: FrameTypeOpenTCPAck, RequestID: frame.RequestID, OK: true}); err != nil {
						return
					}
					_, _ = io.Copy(rw, rw)
				case FrameTypeOpenLog:
					if err := WriteFrame(rw, Frame{Type: FrameTypeOpenLogAck, RequestID: frame.RequestID, OK: true}); err != nil {
						return
					}
					_, _ = fmt.Fprintf(rw, "log:%s:%d\n", frame.ServiceName, frame.Tail)
				default:
					_ = WriteFrame(rw, Frame{Type: FrameTypeError, RequestID: frame.RequestID, Message: "unsupported"})
				}
			}(stream)
		}
	}()

	// Wait briefly for server registration.
	deadline := time.Now().Add(2 * time.Second)
	for !mgr.IsOnline(device.Guid) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !mgr.IsOnline(device.Guid) {
		t.Fatalf("expected device %s to be online", device.Guid)
	}
	items := mgr.List()
	if len(items) != 1 || items[0].Transport != TransportTCPMux {
		t.Fatalf("mgr.List() = %+v, want 1 entry with transport=%s", items, TransportTCPMux)
	}

	// Verify client->server heartbeat over yamux updates ActivitySink.
	hbStream, err := clientSession.OpenStream()
	if err != nil {
		t.Fatalf("clientSession.OpenStream heartbeat: %v", err)
	}
	if err := WriteFrame(hbStream, Frame{Type: FrameTypeHeartbeat, SnCode: device.Sncode, RequestID: "hb-1"}); err != nil {
		t.Fatalf("write heartbeat: %v", err)
	}
	pong, err := ReadFrame(hbStream)
	_ = hbStream.Close()
	if err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if pong.Type != FrameTypePong || !pong.OK || pong.RequestID != "hb-1" {
		t.Fatalf("unexpected pong: %+v", pong)
	}
	if sink.touches.Load() == 0 {
		t.Fatalf("expected ActivitySink.Touch to be called on heartbeat")
	}

	// Open 64 concurrent TCP streams simultaneously over the single TLS-TCP connection.
	const concurrency = 64
	var wg sync.WaitGroup
	errCh := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			streamCtx, streamCancel := context.WithTimeout(ctx, 10*time.Second)
			defer streamCancel()
			stream, openErr := mgr.OpenTCPStream(streamCtx, device.Guid, "127.0.0.1", 9000+idx)
			if openErr != nil {
				errCh <- fmt.Errorf("stream %d open: %w", idx, openErr)
				return
			}
			payload := bytes.Repeat([]byte(fmt.Sprintf("stream-%02d-", idx)), 256)
			writeDone := make(chan error, 1)
			go func() {
				_, wErr := stream.Write(payload)
				if wErr == nil {
					wErr = stream.Close()
				}
				writeDone <- wErr
			}()
			got, rErr := io.ReadAll(stream)
			wErr := <-writeDone
			if wErr != nil {
				errCh <- fmt.Errorf("stream %d write/close: %w", idx, wErr)
				return
			}
			if rErr != nil {
				errCh <- fmt.Errorf("stream %d read: %w", idx, rErr)
				return
			}
			if !bytes.Equal(got, payload) {
				errCh <- fmt.Errorf("stream %d echo mismatch: got %d bytes want %d", idx, len(got), len(payload))
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Error(e)
	}

	// Verify OpenServiceLogStream over the same yamux session.
	logStream, err := mgr.OpenServiceLogStream(ctx, device.Guid, "navmesh-client.service", 50)
	if err != nil {
		t.Fatalf("OpenServiceLogStream: %v", err)
	}
	logOut, err := io.ReadAll(logStream)
	_ = logStream.Close()
	if err != nil {
		t.Fatalf("read log stream: %v", err)
	}
	if got := string(logOut); got != "log:navmesh-client.service:50\n" {
		t.Fatalf("log output = %q, want %q", got, "log:navmesh-client.service:50\n")
	}

	cancel()
	_ = clientSession.Close()
	<-serverDone
	clientWG.Wait()
	srv.wg.Wait()
	if mgr.IsOnline(device.Guid) {
		t.Fatalf("expected device %s to be offline after mux close", device.Guid)
	}
}

func TestUnregisterTCPMuxIgnoresStaleSession(t *testing.T) {
	c1, s1 := newLoopbackTCPPair(t)
	c2, s2 := newLoopbackTCPPair(t)

	sess1, err := yamux.Server(s1, NewYamuxConfig(10*time.Second))
	if err != nil {
		t.Fatalf("yamux.Server 1: %v", err)
	}
	defer sess1.Close()
	cli1, err := yamux.Client(c1, NewYamuxConfig(10*time.Second))
	if err != nil {
		t.Fatalf("yamux.Client 1: %v", err)
	}
	defer cli1.Close()

	sess2, err := yamux.Server(s2, NewYamuxConfig(10*time.Second))
	if err != nil {
		t.Fatalf("yamux.Server 2: %v", err)
	}
	defer sess2.Close()
	cli2, err := yamux.Client(c2, NewYamuxConfig(10*time.Second))
	if err != nil {
		t.Fatalf("yamux.Client 2: %v", err)
	}
	defer cli2.Close()

	mgr := NewManager()
	dev := domains.Device{Sncode: "SN-STALE"}
	dev.Guid = "dev-stale"
	mgr.RegisterTCPMux(dev, sess1, "127.0.0.1:1001")
	mgr.RegisterTCPMux(dev, sess2, "127.0.0.1:1002")

	if mgr.UnregisterTCPMux(dev.Guid, sess1) {
		t.Fatalf("stale session1 should not unregister active session2")
	}
	if !mgr.IsOnline(dev.Guid) {
		t.Fatalf("device should remain online after stale unregister")
	}
	if !mgr.UnregisterTCPMux(dev.Guid, sess2) {
		t.Fatalf("active session2 should unregister cleanly")
	}
	if mgr.IsOnline(dev.Guid) {
		t.Fatalf("device should be offline after active session2 unregister")
	}
}

func TestTCPMuxStreamRejectDoesNotCloseTunnel(t *testing.T) {
	c, s := newLoopbackTCPPair(t)
	serverSess, err := yamux.Server(s, NewYamuxConfig(10*time.Second))
	if err != nil {
		t.Fatalf("yamux.Server: %v", err)
	}
	defer serverSess.Close()
	clientSess, err := yamux.Client(c, NewYamuxConfig(10*time.Second))
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	defer clientSess.Close()

	go func() {
		for {
			st, acceptErr := clientSess.AcceptStream()
			if acceptErr != nil {
				return
			}
			go func(stream *yamux.Stream) {
				defer stream.Close()
				frame, rw, err := ReadFrameAndWrap(stream)
				if err != nil {
					return
				}
				if frame.TargetPort == 9999 {
					_ = WriteFrame(rw, Frame{Type: FrameTypeError, RequestID: frame.RequestID, OK: false, Message: "connection refused"})
					return
				}
				_ = WriteFrame(rw, Frame{Type: FrameTypeOpenTCPAck, RequestID: frame.RequestID, OK: true})
				_, _ = io.WriteString(rw, "ok")
			}(st)
		}
	}()

	mgr := NewManager()
	dev := domains.Device{Sncode: "SN-REJECT"}
	dev.Guid = "dev-reject"
	mgr.RegisterTCPMux(dev, serverSess, "127.0.0.1:2000")

	ctx := context.Background()
	_, err = mgr.OpenTCPStream(ctx, dev.Guid, "127.0.0.1", 9999)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected connection refused error, got: %v", err)
	}
	if !mgr.IsOnline(dev.Guid) {
		t.Fatalf("tunnel must stay online after per-stream target rejection")
	}

	st, err := mgr.OpenTCPStream(ctx, dev.Guid, "127.0.0.1", 22)
	if err != nil {
		t.Fatalf("subsequent OpenTCPStream failed: %v", err)
	}
	data, err := io.ReadAll(st)
	_ = st.Close()
	if err != nil {
		t.Fatalf("read subsequent stream: %v", err)
	}
	if string(data) != "ok" {
		t.Fatalf("got %q, want ok", string(data))
	}
}

func setupYamuxEchoBenchmark(b *testing.B) (*Manager, string, func()) {
	b.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen: %v", err)
	}
	serverCh := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			serverCh <- conn
		}
		close(serverCh)
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		b.Fatalf("dial: %v", err)
	}
	s := <-serverCh
	_ = ln.Close()
	if s == nil {
		_ = c.Close()
		b.Fatalf("accept failed")
	}

	serverSess, err := yamux.Server(s, NewYamuxConfig(30*time.Second))
	if err != nil {
		b.Fatalf("yamux.Server: %v", err)
	}
	clientSess, err := yamux.Client(c, NewYamuxConfig(30*time.Second))
	if err != nil {
		b.Fatalf("yamux.Client: %v", err)
	}

	go func() {
		for {
			st, acceptErr := clientSess.AcceptStream()
			if acceptErr != nil {
				return
			}
			go func(stream *yamux.Stream) {
				frame, rw, readErr := ReadFrameAndWrap(stream)
				if readErr != nil {
					_ = stream.Close()
					return
				}
				defer rw.Close()
				if err := WriteFrame(rw, Frame{Type: FrameTypeOpenTCPAck, RequestID: frame.RequestID, OK: true}); err != nil {
					return
				}
				_, _ = io.Copy(rw, rw)
			}(st)
		}
	}()

	mgr := NewManager()
	dev := domains.Device{Sncode: "SN-BENCH"}
	dev.Guid = "dev-bench"
	mgr.RegisterTCPMux(dev, serverSess, "127.0.0.1:3000")

	cleanup := func() {
		mgr.CloseAll()
		_ = clientSess.Close()
		_ = serverSess.Close()
		_ = c.Close()
		_ = s.Close()
	}
	return mgr, dev.Guid, cleanup
}

func BenchmarkOpenTCPStreamOverYamux(b *testing.B) {
	mgr, guid, cleanup := setupYamuxEchoBenchmark(b)
	defer cleanup()
	payload := []byte("ping-over-yamux")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st, err := mgr.OpenTCPStream(ctx, guid, "127.0.0.1", 8080)
		if err != nil {
			b.Fatalf("OpenTCPStream: %v", err)
		}
		if _, err := st.Write(payload); err != nil {
			b.Fatalf("write: %v", err)
		}
		var buf [32]byte
		n, err := io.ReadFull(st, buf[:len(payload)])
		_ = st.Close()
		if err != nil || n != len(payload) {
			b.Fatalf("read echo: n=%d err=%v", n, err)
		}
	}
}

func BenchmarkOpenTCPStreamOverYamuxParallel(b *testing.B) {
	mgr, guid, cleanup := setupYamuxEchoBenchmark(b)
	defer cleanup()
	payload := []byte("parallel-yamux-stream-payload")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var buf [64]byte
		for pb.Next() {
			st, err := mgr.OpenTCPStream(ctx, guid, "127.0.0.1", 8080)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				b.Errorf("OpenTCPStream: %v", err)
				return
			}
			if _, err := st.Write(payload); err != nil {
				_ = st.Close()
				b.Errorf("write: %v", err)
				return
			}
			if _, err := io.ReadFull(st, buf[:len(payload)]); err != nil {
				_ = st.Close()
				b.Errorf("read: %v", err)
				return
			}
			_ = st.Close()
		}
	})
}
