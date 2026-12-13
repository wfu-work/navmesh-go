package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"navmesh-go/domains"
	"navmesh-go/tunnel"

	"github.com/hashicorp/yamux"
)

func newClientLoopbackPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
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
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	s := <-serverCh
	if s == nil {
		_ = c.Close()
		t.Fatalf("accept failed")
	}
	t.Cleanup(func() {
		_ = c.Close()
		_ = s.Close()
	})
	return c, s
}

func TestSendTCPMuxHelloNegotiatesMuxAndDetectsLegacyServer(t *testing.T) {
	baseCfg := clientConfig{
		Token:          "tok",
		Sncode:         "SN-CLIENT-MUX",
		RequestTimeout: 2 * time.Second,
	}

	t.Run("mux-capable server", func(t *testing.T) {
		c, s := newClientLoopbackPair(t)
		go func() {
			frame, _, err := tunnel.ReadFrameAndWrap(s)
			if err != nil {
				return
			}
			if frame.Role != tunnel.RoleMux {
				_ = tunnel.WriteFrame(s, tunnel.Frame{Type: tunnel.FrameTypeError, Message: "expected mux role"})
				return
			}
			_ = tunnel.WriteFrame(s, tunnel.Frame{Type: tunnel.FrameTypeHelloAck, Role: tunnel.RoleMux, OK: true})
		}()

		rw, supported, err := sendTCPMuxHello(c, baseCfg)
		if err != nil {
			t.Fatalf("sendTCPMuxHello: %v", err)
		}
		if !supported {
			t.Fatalf("expected supported=true")
		}
		_ = rw.Close()
	})

	t.Run("legacy server without RoleMux ack triggers fallback", func(t *testing.T) {
		c, s := newClientLoopbackPair(t)
		go func() {
			_, _, err := tunnel.ReadFrameAndWrap(s)
			if err != nil {
				return
			}
			// Older navmesh-server replies HelloAck with empty Role.
			_ = tunnel.WriteFrame(s, tunnel.Frame{Type: tunnel.FrameTypeHelloAck, OK: true})
		}()

		rw, supported, err := sendTCPMuxHello(c, baseCfg)
		if err != nil {
			t.Fatalf("sendTCPMuxHello: %v", err)
		}
		if supported {
			t.Fatalf("expected supported=false for legacy server ack")
		}
		_ = rw.Close()
	})

	t.Run("rejected auth returns error without fallback", func(t *testing.T) {
		c, s := newClientLoopbackPair(t)
		go func() {
			_, _, _ = tunnel.ReadFrameAndWrap(s)
			_ = tunnel.WriteFrame(s, tunnel.Frame{Type: tunnel.FrameTypeError, OK: false, Message: "invalid token"})
		}()

		_, supported, err := sendTCPMuxHello(c, baseCfg)
		if err == nil || !strings.Contains(err.Error(), "invalid token") {
			t.Fatalf("expected invalid token error, got err=%v supported=%t", err, supported)
		}
		if supported {
			t.Fatalf("expected supported=false on error")
		}
	})
}

func TestConnectAndServeTCPFallsBackToLegacyPoolOnOldServer(t *testing.T) {
	cert, fp, err := tunnel.LoadOrCreateServerCertificate(tunnel.TLSOptions{})
	if err != nil {
		t.Fatalf("LoadOrCreateServerCertificate: %v", err)
	}
	_, serverTLS := tunnel.BuildServerTLSConfigs(cert)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	var (
		muxProbes    atomic.Int32
		controlConns atomic.Int32
		dataConns    atomic.Int32
		readyOnce    sync.Once
		readyCh      = make(chan struct{})
	)
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				frame, _, readErr := tunnel.ReadFrameAndWrap(c)
				if readErr != nil || frame.Type != tunnel.FrameTypeHello {
					return
				}
				switch frame.Role {
				case tunnel.RoleMux:
					muxProbes.Add(1)
					// Simulate legacy server: HelloAck OK=true with empty Role.
					_ = tunnel.WriteFrame(c, tunnel.Frame{Type: tunnel.FrameTypeHelloAck, OK: true})
				case tunnel.RoleControl:
					controlConns.Add(1)
					_ = tunnel.WriteFrame(c, tunnel.Frame{Type: tunnel.FrameTypeHelloAck, OK: true})
				case tunnel.RoleData:
					dataConns.Add(1)
					_ = tunnel.WriteFrame(c, tunnel.Frame{Type: tunnel.FrameTypeHelloAck, OK: true})
				}
				if controlConns.Load() >= 1 && dataConns.Load() >= 2 {
					readyOnce.Do(func() { close(readyCh) })
				}
				// Hold connection open until client closes.
				_, _ = io.Copy(io.Discard, c)
			}(conn)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := clientConfig{
		Server:         host,
		Port:           port,
		Token:          "tok",
		Sncode:         "SN-FALLBACK",
		LocalHost:      "127.0.0.1",
		TCPTLS:         true,
		TCPMux:         true,
		TLSCertPin:     fp,
		TLSServerName:  "navmesh-tunnel",
		DataChannels:   2,
		Heartbeat:      10 * time.Second,
		HeartbeatFail:  3,
		RequestTimeout: 2 * time.Second,
	}

	done := make(chan error, 1)
	go func() {
		done <- connectAndServeTCP(ctx, cfg)
	}()

	select {
	case <-readyCh:
	case err := <-done:
		t.Fatalf("connectAndServeTCP exited early before fallback established: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for legacy fallback (mux=%d control=%d data=%d)", muxProbes.Load(), controlConns.Load(), dataConns.Load())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("connectAndServeTCP did not stop promptly on cancel")
	}

	if muxProbes.Load() < 1 {
		t.Fatalf("expected at least 1 mux probe before fallback")
	}
	if controlConns.Load() < 1 || dataConns.Load() < 2 {
		t.Fatalf("unexpected fallback counts: control=%d data=%d", controlConns.Load(), dataConns.Load())
	}
}

func TestConnectAndServeTCPMuxEndToEndWithLocalEcho(t *testing.T) {
	// 1. Local target echo service simulating SSH/HTTP backend on edge device.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, acceptErr := echoLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	_, echoPortStr, _ := net.SplitHostPort(echoLn.Addr().String())
	echoPort, _ := strconv.Atoi(echoPortStr)

	// 2. Stub HTTP API server for postHeartbeat.
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{}}`)
	}))
	defer apiSrv.Close()

	// 3. Mock TLS-TCP mux server backed by tunnel.Manager + yamux.Server.
	cert, fp, err := tunnel.LoadOrCreateServerCertificate(tunnel.TLSOptions{})
	if err != nil {
		t.Fatalf("LoadOrCreateServerCertificate: %v", err)
	}
	_, serverTLS := tunnel.BuildServerTLSConfigs(cert)
	tunnelLn, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer tunnelLn.Close()

	mgr := tunnel.NewManager()
	defer mgr.CloseAll()
	device := domains.Device{Sncode: "SN-E2E-MUX"}
	device.Guid = "dev-e2e-mux"
	var heartbeats atomic.Int32

	go func() {
		conn, acceptErr := tunnelLn.Accept()
		if acceptErr != nil {
			return
		}
		frame, wrapped, readErr := tunnel.ReadFrameAndWrap(conn)
		if readErr != nil || frame.Type != tunnel.FrameTypeHello || frame.Role != tunnel.RoleMux {
			_ = conn.Close()
			return
		}
		if err := tunnel.WriteFrame(wrapped, tunnel.Frame{
			Type:       tunnel.FrameTypeHelloAck,
			Role:       tunnel.RoleMux,
			Transport:  tunnel.TransportTCP,
			OK:         true,
			DeviceGuid: device.Guid,
			SnCode:     device.Sncode,
		}); err != nil {
			_ = wrapped.Close()
			return
		}
		session, muxErr := yamux.Server(wrapped, tunnel.NewYamuxConfig(5*time.Second))
		if muxErr != nil {
			_ = wrapped.Close()
			return
		}
		mgr.RegisterTCPMux(device, session, conn.RemoteAddr().String())
		defer mgr.UnregisterTCPMux(device.Guid, session)
		for {
			st, stErr := session.AcceptStream()
			if stErr != nil {
				return
			}
			go func(stream *yamux.Stream) {
				defer stream.Close()
				hb, err := tunnel.ReadFrame(stream)
				if err != nil {
					return
				}
				if hb.Type == tunnel.FrameTypeHeartbeat || hb.Type == tunnel.FrameTypePing {
					heartbeats.Add(1)
					_ = tunnel.WriteFrame(stream, tunnel.Frame{Type: tunnel.FrameTypePong, OK: true, RequestID: hb.RequestID})
				}
			}(st)
		}
	}()

	host, portStr, _ := net.SplitHostPort(tunnelLn.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := clientConfig{
		Server:         host,
		Port:           port,
		API:            apiSrv.URL,
		Token:          "tok",
		DeviceGuid:     device.Guid,
		Sncode:         device.Sncode,
		LocalHost:      "127.0.0.1",
		TCPTLS:         true,
		TCPMux:         true,
		TLSCertPin:     fp,
		TLSServerName:  "navmesh-tunnel",
		Heartbeat:      200 * time.Millisecond,
		HeartbeatFail:  3,
		RequestTimeout: 3 * time.Second,
		Telemetry:      time.Minute,
		TrafficIface:   "none",
	}

	clientDone := make(chan error, 1)
	go func() {
		clientDone <- connectAndServeTCP(ctx, cfg)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !mgr.IsOnline(device.Guid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !mgr.IsOnline(device.Guid) {
		t.Fatalf("client did not register tcp-mux tunnel in time")
	}

	// Open 16 concurrent proxied echo streams through real navmesh-client.
	const streams = 16
	var wg sync.WaitGroup
	errCh := make(chan error, streams)
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			st, openErr := mgr.OpenTCPStream(ctx, device.Guid, "127.0.0.1", echoPort)
			if openErr != nil {
				errCh <- fmt.Errorf("stream %d open: %w", idx, openErr)
				return
			}
			msg := []byte(fmt.Sprintf("hello-client-mux-%02d", idx))
			writeErrCh := make(chan error, 1)
			go func() {
				_, wErr := st.Write(msg)
				if wErr == nil {
					wErr = st.Close()
				}
				writeErrCh <- wErr
			}()
			got, rErr := io.ReadAll(st)
			wErr := <-writeErrCh
			if wErr != nil {
				errCh <- fmt.Errorf("stream %d write: %w", idx, wErr)
				return
			}
			if rErr != nil {
				errCh <- fmt.Errorf("stream %d read: %w", idx, rErr)
				return
			}
			if !bytes.Equal(got, msg) {
				errCh <- fmt.Errorf("stream %d got %q want %q", idx, string(got), string(msg))
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Error(e)
	}

	// Wait for at least one yamux heartbeat round-trip.
	hbDeadline := time.Now().Add(2 * time.Second)
	for heartbeats.Load() == 0 && time.Now().Before(hbDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if heartbeats.Load() == 0 {
		t.Fatalf("expected at least 1 tcp-mux heartbeat round-trip")
	}

	cancel()
	select {
	case <-clientDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("connectAndServeTCP did not exit cleanly after cancel")
	}
}
