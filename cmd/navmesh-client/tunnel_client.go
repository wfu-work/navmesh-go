package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"navmesh-go/tunnel"

	"github.com/hashicorp/yamux"
	"github.com/quic-go/quic-go"
)

var serviceLogNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.@-]+\.service$`)
var vpnRestartState = struct {
	sync.Mutex
	lastRequestedAt int64
	ch              chan clientVPNRestartCommand
}{ch: make(chan clientVPNRestartCommand, 1)}

var errVPNRestartRequested = errors.New("vpn restart requested")

func connectAndServe(ctx context.Context, cfg clientConfig) error {
	switch cfg.Transport {
	case tunnel.TransportTCP:
		return connectAndServeTCP(ctx, cfg)
	case tunnel.TransportQUIC:
		return connectAndServeQUIC(ctx, cfg)
	default:
		return connectAndServeAuto(ctx, cfg)
	}
}

func connectAndServeAuto(ctx context.Context, cfg clientConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	quicErr := connectAndServeQUIC(ctx, cfg)
	if err := ctx.Err(); err != nil {
		return err
	}
	if quicErr == nil {
		return nil
	}
	log.Printf("quic tunnel unavailable, falling back to tcp: %v", quicErr)
	tcpErr := connectAndServeTCP(ctx, cfg)
	if err := ctx.Err(); err != nil {
		return err
	}
	if tcpErr == nil {
		return nil
	}
	return fmt.Errorf("auto tunnel failed: quic=%v tcp=%w", quicErr, tcpErr)
}

func clientTunnelTLSConfig(cfg clientConfig, nextProto string, minVersion uint16) (*tls.Config, error) {
	serverName := strings.TrimSpace(cfg.TLSServerName)
	if serverName == "" {
		serverName = strings.TrimSpace(cfg.Server)
	}
	return tunnel.BuildClientTLSConfig(tunnel.ClientTLSOptions{
		ServerName:         serverName,
		CAFile:             cfg.TLSCA,
		CertPin:            cfg.TLSCertPin,
		InsecureSkipVerify: cfg.InsecureQUIC,
		NextProtos:         []string{nextProto},
		MinVersion:         minVersion,
	})
}

func dialTCPTunnel(ctx context.Context, cfg clientConfig, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: cfg.RequestTimeout, KeepAlive: cfg.Heartbeat}
	if !cfg.TCPTLS {
		return dialer.DialContext(ctx, "tcp", addr)
	}
	tlsCfg, err := clientTunnelTLSConfig(cfg, tunnel.ALPNTunnelTCP, tls.VersionTLS12)
	if err != nil {
		return nil, err
	}
	tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
	return tlsDialer.DialContext(ctx, "tcp", addr)
}

func connectAndServeQUIC(ctx context.Context, cfg clientConfig) error {
	addr := net.JoinHostPort(cfg.Server, strconv.Itoa(cfg.Port))
	tlsCfg, err := clientTunnelTLSConfig(cfg, tunnel.ALPNTunnelQUIC, tls.VersionTLS13)
	if err != nil {
		return err
	}
	if tlsCfg.InsecureSkipVerify && cfg.TLSCertPin == "" {
		log.Printf("warning: connecting quic tunnel without certificate verification; configure -tlsCertPin or -tlsCA in production")
	}
	log.Printf("connecting tunnel server=%s sncode=%s insecure=%t pinned=%t heartbeat=%s", addr, cfg.Sncode, tlsCfg.InsecureSkipVerify, cfg.TLSCertPin != "", cfg.Heartbeat)
	controlConn, err := quic.DialAddr(ctx, addr, tlsCfg.Clone(), tunnel.NewQUICConfig(cfg.Heartbeat))
	if err != nil {
		return err
	}
	defer controlConn.CloseWithError(0, "client reconnecting")

	if err := sendHello(ctx, controlConn, cfg, tunnel.RoleControl); err != nil {
		return err
	}
	dataConn, err := quic.DialAddr(ctx, addr, tlsCfg.Clone(), tunnel.NewQUICConfig(cfg.Heartbeat))
	if err != nil {
		return err
	}
	defer dataConn.CloseWithError(0, "client reconnecting")
	if err := sendHello(ctx, dataConn, cfg, tunnel.RoleData); err != nil {
		return err
	}
	snapshot := collectSystemSnapshot()
	log.Printf("tunnel connected server=%s sncode=%s hostname=%s hostIp=%s wanIp=%s %s", addr, cfg.Sncode, cfg.Hostname, cfg.HostIP, cfg.WanIP, snapshot.logFields())

	heartbeatCtx, cancelHeartbeat := context.WithCancel(ctx)
	defer cancelHeartbeat()
	heartbeatErr := make(chan error, 2)
	go heartbeatLoop(heartbeatCtx, controlConn, cfg, heartbeatErr)

	var wg sync.WaitGroup
	defer wg.Wait()
	acceptErr := make(chan error, 1)
	go func() {
		for {
			stream, err := dataConn.AcceptStream(ctx)
			if err != nil {
				acceptErr <- err
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				handleStream(ctx, cfg, stream)
			}()
		}
	}()

	for {
		select {
		case err := <-acceptErr:
			return err
		case err := <-heartbeatErr:
			_ = controlConn.CloseWithError(2, "heartbeat failed")
			_ = dataConn.CloseWithError(2, "heartbeat failed")
			return err
		case <-ctx.Done():
			_ = controlConn.CloseWithError(0, "client stopping")
			_ = dataConn.CloseWithError(0, "client stopping")
			return ctx.Err()
		}
	}
}

func sendHello(ctx context.Context, conn *quic.Conn, cfg clientConfig, role string) error {
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	defer stream.Close()
	frame := tunnel.Frame{
		Type:          tunnel.FrameTypeHello,
		Role:          role,
		Transport:     tunnel.TransportQUIC,
		Token:         cfg.authToken(),
		DeviceGuid:    cfg.DeviceGuid,
		SnCode:        cfg.Sncode,
		HostIP:        cfg.HostIP,
		WanIP:         cfg.WanIP,
		Hostname:      cfg.Hostname,
		ClientVersion: clientVersion,
	}
	if err := writeFrame(stream, frame); err != nil {
		return err
	}
	ack, err := readFrame(stream)
	if err != nil {
		return err
	}
	if ack.Type != tunnel.FrameTypeHelloAck || !ack.OK {
		return fmt.Errorf("hello rejected: %s", ack.Message)
	}
	log.Printf("hello accepted sncode=%s message=%s", cfg.Sncode, ack.Message)
	return nil
}

func connectAndServeTCP(ctx context.Context, cfg clientConfig) error {
	if !cfg.TCPTLS {
		log.Printf("warning: tcp tunnel TLS disabled (-tcpTLS=false); credentials and traffic will be sent in plaintext")
	}
	if cfg.TCPMux {
		fallback, err := connectAndServeTCPMux(ctx, cfg)
		if !fallback {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("server does not advertise tcp mux support; falling back to legacy tcp data channel pool (dataChannels=%d)", cfg.DataChannels)
	}
	return connectAndServeTCPLegacyPool(ctx, cfg)
}

func connectAndServeTCPMux(ctx context.Context, cfg clientConfig) (bool, error) {
	addr := net.JoinHostPort(cfg.Server, strconv.Itoa(cfg.Port))
	log.Printf("connecting tcp-mux tunnel server=%s sncode=%s tls=%t pinned=%t heartbeat=%s", addr, cfg.Sncode, cfg.TCPTLS, cfg.TLSCertPin != "", cfg.Heartbeat)
	conn, err := dialTCPTunnel(ctx, cfg, addr)
	if err != nil {
		return false, err
	}
	wrapped, supported, err := sendTCPMuxHello(conn, cfg)
	if err != nil {
		_ = conn.Close()
		return false, err
	}
	if !supported {
		_ = wrapped.Close()
		return true, nil
	}
	session, err := yamux.Client(wrapped, tunnel.NewYamuxConfig(cfg.Heartbeat))
	if err != nil {
		_ = wrapped.Close()
		return false, err
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	defer session.Close()

	streamCtx, cancelStreams := context.WithCancel(ctx)
	defer cancelStreams()
	heartbeatCtx, cancelHeartbeat := context.WithCancel(ctx)
	defer cancelHeartbeat()

	heartbeatErr := make(chan error, 1)
	go tcpMuxHeartbeatLoop(heartbeatCtx, session, cfg, heartbeatErr)

	acceptErr := make(chan error, 1)
	go func() {
		for {
			stream, err := session.AcceptStream()
			if err != nil {
				select {
				case acceptErr <- err:
				default:
				}
				return
			}
			wg.Add(1)
			go func(st *yamux.Stream) {
				defer wg.Done()
				if err := handleTCPMuxStream(streamCtx, cfg, st); err != nil && streamCtx.Err() == nil {
					log.Printf("tcp-mux stream closed with error: %v", err)
				}
			}(stream)
		}
	}()

	snapshot := collectSystemSnapshot()
	log.Printf("tcp-mux tunnel connected server=%s sncode=%s hostname=%s hostIp=%s wanIp=%s %s", addr, cfg.Sncode, cfg.Hostname, cfg.HostIP, cfg.WanIP, snapshot.logFields())

	select {
	case err := <-acceptErr:
		cancelStreams()
		_ = session.Close()
		return false, err
	case err := <-heartbeatErr:
		cancelStreams()
		_ = session.Close()
		return false, err
	case <-ctx.Done():
		cancelStreams()
		_ = session.Close()
		return false, ctx.Err()
	}
}

func sendTCPMuxHello(conn net.Conn, cfg clientConfig) (io.ReadWriteCloser, bool, error) {
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	frame := tunnel.Frame{
		Type:          tunnel.FrameTypeHello,
		Role:          tunnel.RoleMux,
		Transport:     tunnel.TransportTCP,
		Token:         cfg.authToken(),
		DeviceGuid:    cfg.DeviceGuid,
		SnCode:        cfg.Sncode,
		HostIP:        cfg.HostIP,
		WanIP:         cfg.WanIP,
		Hostname:      cfg.Hostname,
		ClientVersion: clientVersion,
	}
	if err := writeFrame(conn, frame); err != nil {
		return nil, false, err
	}
	ack, wrapped, err := tunnel.ReadFrameAndWrap(conn)
	if err != nil {
		return nil, false, err
	}
	if ack.Type != tunnel.FrameTypeHelloAck || !ack.OK {
		return nil, false, fmt.Errorf("hello rejected: %s", ack.Message)
	}
	_ = conn.SetDeadline(time.Time{})
	if ack.Role != tunnel.RoleMux {
		return wrapped, false, nil
	}
	return wrapped, true, nil
}

func handleTCPMuxStream(ctx context.Context, cfg clientConfig, stream *yamux.Stream) error {
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	_ = stream.SetReadDeadline(time.Now().Add(timeout))
	frame, wrapped, err := tunnel.ReadFrameAndWrap(stream)
	if err != nil {
		_ = stream.Close()
		return err
	}
	_ = stream.SetReadDeadline(time.Time{})
	defer wrapped.Close()
	switch frame.Type {
	case tunnel.FrameTypeOpenTCP:
		return handleOpenTCPFrame(ctx, cfg, wrapped, frame)
	case tunnel.FrameTypeOpenLog:
		return handleOpenServiceLogFrame(ctx, wrapped, frame)
	default:
		_ = writeFrame(wrapped, tunnel.Frame{Type: tunnel.FrameTypeError, RequestID: frame.RequestID, Message: "unsupported frame type"})
		return errors.New("unsupported frame type")
	}
}

func connectAndServeTCPLegacyPool(ctx context.Context, cfg clientConfig) error {
	addr := net.JoinHostPort(cfg.Server, strconv.Itoa(cfg.Port))
	log.Printf("connecting tcp tunnel server=%s sncode=%s tls=%t pinned=%t heartbeat=%s dataChannels=%d", addr, cfg.Sncode, cfg.TCPTLS, cfg.TLSCertPin != "", cfg.Heartbeat, cfg.DataChannels)
	control, err := dialTCPTunnel(ctx, cfg, addr)
	if err != nil {
		return err
	}
	defer control.Close()
	controlReader := bufio.NewReader(control)
	if err := sendTCPHello(control, controlReader, cfg, tunnel.RoleControl); err != nil {
		return err
	}
	dataCtx, cancelData := context.WithCancel(ctx)
	defer cancelData()
	dataErr := make(chan error, cfg.DataChannels)
	for i := 0; i < cfg.DataChannels; i++ {
		go tcpDataLoop(dataCtx, cfg, i, dataErr)
	}
	heartbeatCtx, cancelHeartbeat := context.WithCancel(ctx)
	defer cancelHeartbeat()
	heartbeatErr := make(chan error, 1)
	go tcpHeartbeatLoop(heartbeatCtx, control, controlReader, cfg, heartbeatErr)
	snapshot := collectSystemSnapshot()
	log.Printf("tcp tunnel connected server=%s sncode=%s hostname=%s hostIp=%s wanIp=%s %s", addr, cfg.Sncode, cfg.Hostname, cfg.HostIP, cfg.WanIP, snapshot.logFields())
	for {
		select {
		case err := <-heartbeatErr:
			return err
		case err := <-dataErr:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("tcp data channel exited: %v", err)
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func sendTCPHello(conn net.Conn, reader io.Reader, cfg clientConfig, role string) error {
	_ = conn.SetDeadline(time.Now().Add(cfg.RequestTimeout))
	frame := tunnel.Frame{
		Type:          tunnel.FrameTypeHello,
		Role:          role,
		Transport:     tunnel.TransportTCP,
		Token:         cfg.authToken(),
		DeviceGuid:    cfg.DeviceGuid,
		SnCode:        cfg.Sncode,
		HostIP:        cfg.HostIP,
		WanIP:         cfg.WanIP,
		Hostname:      cfg.Hostname,
		ClientVersion: clientVersion,
	}
	if err := writeFrame(conn, frame); err != nil {
		return err
	}
	ack, err := readFrame(reader)
	if err != nil {
		return err
	}
	if ack.Type != tunnel.FrameTypeHelloAck || !ack.OK {
		return fmt.Errorf("hello rejected: %s", ack.Message)
	}
	_ = conn.SetDeadline(time.Time{})
	return nil
}

func tcpDataLoop(ctx context.Context, cfg clientConfig, index int, errCh chan<- error) {
	addr := net.JoinHostPort(cfg.Server, strconv.Itoa(cfg.Port))
	for {
		if ctx.Err() != nil {
			return
		}
		conn, err := dialTCPTunnel(ctx, cfg, addr)
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
			return
		}
		dataConn, err := sendTCPHelloAndWrap(conn, cfg, tunnel.RoleData)
		if err != nil {
			_ = conn.Close()
			select {
			case errCh <- err:
			default:
			}
			return
		}
		log.Printf("tcp data channel ready index=%d sncode=%s", index, cfg.Sncode)
		if err := handleTCPDataConnection(ctx, cfg, dataConn); err != nil && ctx.Err() == nil {
			log.Printf("tcp data channel recycled index=%d err=%v", index, err)
		}
	}
}

func sendTCPHelloAndWrap(conn net.Conn, cfg clientConfig, role string) (io.ReadWriteCloser, error) {
	_ = conn.SetDeadline(time.Now().Add(cfg.RequestTimeout))
	frame := tunnel.Frame{
		Type:          tunnel.FrameTypeHello,
		Role:          role,
		Transport:     tunnel.TransportTCP,
		Token:         cfg.authToken(),
		DeviceGuid:    cfg.DeviceGuid,
		SnCode:        cfg.Sncode,
		HostIP:        cfg.HostIP,
		WanIP:         cfg.WanIP,
		Hostname:      cfg.Hostname,
		ClientVersion: clientVersion,
	}
	if err := writeFrame(conn, frame); err != nil {
		return nil, err
	}
	ack, wrapped, err := tunnel.ReadFrameAndWrap(conn)
	if err != nil {
		return nil, err
	}
	if ack.Type != tunnel.FrameTypeHelloAck || !ack.OK {
		return nil, fmt.Errorf("hello rejected: %s", ack.Message)
	}
	_ = conn.SetDeadline(time.Time{})
	return wrapped, nil
}

func handleTCPDataConnection(ctx context.Context, cfg clientConfig, conn io.ReadWriteCloser) error {
	frame, wrapped, err := tunnel.ReadFrameAndWrap(conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer wrapped.Close()
	switch frame.Type {
	case tunnel.FrameTypeOpenTCP:
		return handleOpenTCPFrame(ctx, cfg, wrapped, frame)
	case tunnel.FrameTypeOpenLog:
		return handleOpenServiceLogFrame(ctx, wrapped, frame)
	default:
		_ = writeFrame(wrapped, tunnel.Frame{Type: tunnel.FrameTypeError, RequestID: frame.RequestID, Message: "unsupported frame type"})
		return errors.New("unsupported frame type")
	}
}

func handleOpenTCPFrame(ctx context.Context, cfg clientConfig, conn io.ReadWriteCloser, frame tunnel.Frame) error {
	targetHost := normalizeTargetHost(cfg, frame.TargetHost)
	targetPort := frame.TargetPort
	log.Printf("open tcp request requestId=%s target=%s:%d sncode=%s", frame.RequestID, targetHost, targetPort, cfg.Sncode)
	if targetPort <= 0 {
		_ = writeFrame(conn, tunnel.Frame{Type: tunnel.FrameTypeError, RequestID: frame.RequestID, Message: "invalid target port"})
		return errors.New("invalid target port")
	}
	dialCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer cancel()
	local, err := (&net.Dialer{Timeout: cfg.RequestTimeout}).DialContext(dialCtx, "tcp", net.JoinHostPort(targetHost, strconv.Itoa(targetPort)))
	if err != nil {
		_ = writeFrame(conn, tunnel.Frame{Type: tunnel.FrameTypeError, RequestID: frame.RequestID, OK: false, Message: err.Error()})
		return err
	}
	defer local.Close()
	if err := writeFrame(conn, tunnel.Frame{Type: tunnel.FrameTypeOpenTCPAck, RequestID: frame.RequestID, OK: true}); err != nil {
		return err
	}
	bridge(local, conn)
	log.Printf("open tcp closed requestId=%s target=%s:%d", frame.RequestID, targetHost, targetPort)
	return nil
}

func handleOpenServiceLogFrame(ctx context.Context, conn io.ReadWriteCloser, frame tunnel.Frame) error {
	serviceName, tail, err := normalizeServiceLogRequest(frame.ServiceName, frame.Tail)
	if err != nil {
		_ = writeFrame(conn, tunnel.Frame{Type: tunnel.FrameTypeError, RequestID: frame.RequestID, OK: false, Message: err.Error()})
		return err
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		_ = writeFrame(conn, tunnel.Frame{Type: tunnel.FrameTypeError, RequestID: frame.RequestID, OK: false, Message: "journalctl not found"})
		return err
	}
	if err := writeFrame(conn, tunnel.Frame{Type: tunnel.FrameTypeOpenLogAck, RequestID: frame.RequestID, OK: true}); err != nil {
		return err
	}
	log.Printf("service log opened requestId=%s service=%s tail=%d", frame.RequestID, serviceName, tail)
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		cancel()
		close(done)
	}()
	cmd := exec.CommandContext(cmdCtx, "journalctl", "-u", serviceName, "-n", strconv.Itoa(tail), "-f", "-o", "short-iso", "--no-pager")
	cmd.Stdout = conn
	cmd.Stderr = conn
	err = cmd.Run()
	cancel()
	_ = conn.Close()
	waitForServiceLogDrain(done)
	if err != nil && ctx.Err() == nil && cmdCtx.Err() == nil {
		log.Printf("service log closed with error service=%s err=%v", serviceName, err)
		return err
	}
	log.Printf("service log closed service=%s", serviceName)
	return nil
}

func waitForServiceLogDrain(done <-chan struct{}) {
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func tcpMuxHeartbeatLoop(ctx context.Context, session *yamux.Session, cfg clientConfig, errCh chan<- error) {
	ticker := time.NewTicker(cfg.Heartbeat)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case cmd := <-vpnRestartState.ch:
			select {
			case errCh <- fmt.Errorf("%w requestedAt=%d message=%s", errVPNRestartRequested, cmd.RequestedAt, cmd.Message):
			default:
			}
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			muxErr := sendTCPMuxHeartbeat(session, cfg)
			httpErr := postHeartbeat(ctx, cfg)
			if heartbeatFailed(muxErr, httpErr) {
				failures++
				log.Printf("tcp-mux heartbeat failed failures=%d muxErr=%v httpErr=%v", failures, muxErr, httpErr)
			} else {
				if httpErr != nil {
					log.Printf("http heartbeat failed but tcp-mux tunnel heartbeat ok err=%v", httpErr)
				}
				failures = 0
				log.Printf("heartbeat ok sncode=%s hostname=%s hostIp=%s wanIp=%s interval=%s", cfg.Sncode, cfg.Hostname, cfg.HostIP, cfg.WanIP, cfg.Heartbeat)
			}
			if failures >= cfg.HeartbeatFail {
				select {
				case errCh <- fmt.Errorf("heartbeat failed %d times", failures):
				default:
				}
				return
			}
		}
	}
}

func sendTCPMuxHeartbeat(session *yamux.Session, cfg clientConfig) error {
	timeout := heartbeatRoundTripTimeout(cfg)
	stream, err := session.OpenStream()
	if err != nil {
		return err
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(timeout))

	requestID := strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := writeFrame(stream, tunnel.Frame{Type: tunnel.FrameTypeHeartbeat, SnCode: cfg.Sncode, RequestID: requestID}); err != nil {
		return err
	}
	ack, err := readFrame(stream)
	if err != nil {
		return err
	}
	if ack.Type != tunnel.FrameTypePong || !ack.OK {
		return fmt.Errorf("heartbeat rejected: type=%s ok=%t message=%s", ack.Type, ack.OK, ack.Message)
	}
	if ack.RequestID != "" && ack.RequestID != requestID {
		return fmt.Errorf("heartbeat response request mismatch: want=%s got=%s", requestID, ack.RequestID)
	}
	return nil
}

func tcpHeartbeatLoop(ctx context.Context, conn net.Conn, reader io.Reader, cfg clientConfig, errCh chan<- error) {
	ticker := time.NewTicker(cfg.Heartbeat)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case cmd := <-vpnRestartState.ch:
			select {
			case errCh <- fmt.Errorf("%w requestedAt=%d message=%s", errVPNRestartRequested, cmd.RequestedAt, cmd.Message):
			default:
			}
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			tcpErr := sendTCPHeartbeat(conn, reader, cfg)
			httpErr := postHeartbeat(ctx, cfg)
			if heartbeatFailed(tcpErr, httpErr) {
				failures++
				log.Printf("tcp heartbeat failed failures=%d tcpErr=%v httpErr=%v", failures, tcpErr, httpErr)
			} else {
				if httpErr != nil {
					log.Printf("http heartbeat failed but tcp tunnel heartbeat ok err=%v", httpErr)
				}
				failures = 0
				log.Printf("heartbeat ok sncode=%s hostname=%s hostIp=%s wanIp=%s interval=%s", cfg.Sncode, cfg.Hostname, cfg.HostIP, cfg.WanIP, cfg.Heartbeat)
			}
			if failures >= cfg.HeartbeatFail {
				select {
				case errCh <- fmt.Errorf("heartbeat failed %d times", failures):
				default:
				}
				return
			}
		}
	}
}

func sendTCPHeartbeat(conn net.Conn, reader io.Reader, cfg clientConfig) error {
	timeout := heartbeatRoundTripTimeout(cfg)
	_ = conn.SetDeadline(time.Now().Add(timeout))
	defer conn.SetDeadline(time.Time{})
	requestID := strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := writeFrame(conn, tunnel.Frame{Type: tunnel.FrameTypeHeartbeat, SnCode: cfg.Sncode, RequestID: requestID}); err != nil {
		return err
	}
	ack, err := readFrame(reader)
	if err != nil {
		return err
	}
	if ack.Type != tunnel.FrameTypePong || !ack.OK {
		return fmt.Errorf("heartbeat rejected: type=%s ok=%t message=%s", ack.Type, ack.OK, ack.Message)
	}
	return nil
}

func heartbeatLoop(ctx context.Context, conn *quic.Conn, cfg clientConfig, errCh chan<- error) {
	ticker := time.NewTicker(cfg.Heartbeat)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case cmd := <-vpnRestartState.ch:
			select {
			case errCh <- fmt.Errorf("%w requestedAt=%d message=%s", errVPNRestartRequested, cmd.RequestedAt, cmd.Message):
			default:
			}
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			quicErr := sendHeartbeat(ctx, conn, cfg)
			httpErr := postHeartbeat(ctx, cfg)
			if heartbeatFailed(quicErr, httpErr) {
				failures++
				log.Printf("heartbeat failed failures=%d quicErr=%v httpErr=%v", failures, quicErr, httpErr)
			} else {
				if httpErr != nil {
					log.Printf("http heartbeat failed but tunnel heartbeat ok err=%v", httpErr)
				}
				failures = 0
				log.Printf("heartbeat ok sncode=%s hostname=%s hostIp=%s wanIp=%s interval=%s", cfg.Sncode, cfg.Hostname, cfg.HostIP, cfg.WanIP, cfg.Heartbeat)
			}
			if failures >= cfg.HeartbeatFail {
				select {
				case errCh <- fmt.Errorf("heartbeat failed %d times", failures):
				default:
				}
				return
			}
		}
	}
}

func quicTunnelHeartbeatLoop(ctx context.Context, conn *quic.Conn, cfg clientConfig, name string, errCh chan<- error) {
	ticker := time.NewTicker(cfg.Heartbeat)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := sendHeartbeat(ctx, conn, cfg)
			if err != nil {
				failures++
				log.Printf("%s tunnel heartbeat failed failures=%d err=%v", name, failures, err)
			} else {
				failures = 0
			}
			if failures >= cfg.HeartbeatFail {
				select {
				case errCh <- fmt.Errorf("%s tunnel heartbeat failed %d times: %w", name, failures, err):
				default:
				}
				return
			}
		}
	}
}

func heartbeatFailed(quicErr error, httpErr error) bool {
	return quicErr != nil
}

func sendHeartbeat(ctx context.Context, conn *quic.Conn, cfg clientConfig) error {
	timeout := heartbeatRoundTripTimeout(cfg)
	hbCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stream, err := conn.OpenStreamSync(hbCtx)
	if err != nil {
		return err
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(timeout))

	requestID := strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := writeFrame(stream, tunnel.Frame{Type: tunnel.FrameTypeHeartbeat, SnCode: cfg.Sncode, RequestID: requestID}); err != nil {
		return err
	}
	ack, err := readFrame(stream)
	if err != nil {
		return err
	}
	if ack.Type != tunnel.FrameTypePong || !ack.OK {
		return fmt.Errorf("heartbeat rejected: type=%s ok=%t message=%s", ack.Type, ack.OK, ack.Message)
	}
	if ack.RequestID != "" && ack.RequestID != requestID {
		return fmt.Errorf("heartbeat response request mismatch: want=%s got=%s", requestID, ack.RequestID)
	}
	return nil
}

func heartbeatRoundTripTimeout(cfg clientConfig) time.Duration {
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if cfg.Heartbeat > 0 {
		limit := cfg.Heartbeat / 2
		if limit <= 0 {
			limit = cfg.Heartbeat
		}
		if timeout > limit {
			timeout = limit
		}
	}
	if timeout < time.Second {
		timeout = time.Second
	}
	return timeout
}

func postHeartbeat(ctx context.Context, cfg clientConfig) error {
	body := map[string]any{
		"token":         cfg.authToken(),
		"guid":          cfg.DeviceGuid,
		"sncode":        cfg.Sncode,
		"hostIp":        cfg.HostIP,
		"wanIp":         cfg.WanIP,
		"hostname":      cfg.Hostname,
		"clientVersion": clientVersion,
	}
	telemetry := collectHeartbeatTelemetry(ctx, cfg, time.Now())
	telemetry.system.addTo(body)
	telemetry.traffic.addTo(body)
	telemetry.network.addTo(body)
	data, _ := json.Marshal(body)
	reqCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.API+"/api/device/heartbeat", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	startedAt := time.Now()
	resp, err := http.DefaultClient.Do(req)
	duration := time.Since(startedAt)
	recordHeartbeatRequestQuality(cfg, duration, err)
	if err == nil && duration >= time.Second {
		log.Printf("heartbeat http request slow sncode=%s duration=%s", cfg.Sncode, duration.Round(time.Millisecond))
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("heartbeat status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var result apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if result.Code != 0 && result.Code != 200 {
		return fmt.Errorf("heartbeat code %d: %s", result.Code, result.Msg)
	}
	if result.Data.Guid != "" || result.Data.Sncode != "" || result.Data.DeviceType != "" || result.Data.Alias != "" || result.Data.Remark != "" {
		state := clientState{
			Sncode:      firstNonEmpty(result.Data.Sncode, cfg.Sncode),
			DeviceType:  firstNonEmpty(result.Data.DeviceType, cfg.DeviceType),
			DeviceGuid:  firstNonEmpty(result.Data.Guid, cfg.DeviceGuid),
			DeviceToken: cfg.DeviceToken,
			Alias:       firstNonEmpty(result.Data.Alias, cfg.Alias),
			Remark:      firstNonEmpty(result.Data.Remark, cfg.Remark),
			UpdateTime:  time.Now().UnixMilli(),
		}
		if err := saveClientState(cfg.StateFile, state); err != nil {
			log.Printf("save heartbeat state failed path=%s err=%v", cfg.StateFile, err)
		}
	}
	if result.Data.Upgrade != nil {
		startClientUpgrade(cfg, *result.Data.Upgrade)
	}
	if result.Data.VPNRestart != nil {
		signalVPNRestart(*result.Data.VPNRestart)
	}
	return nil
}

// collectHeartbeatTelemetry limits expensive host, network and external-command
// probes to the telemetry interval. Heartbeats continue to be sent frequently,
// but reuse the latest immutable snapshot between samples.
func collectHeartbeatTelemetry(ctx context.Context, cfg clientConfig, now time.Time) heartbeatTelemetry {
	key := strings.TrimSpace(cfg.API) + "|" + strings.TrimSpace(cfg.TrafficIface)
	interval := cfg.Telemetry
	if interval <= 0 {
		interval = defaultHeartbeatTelemetryInterval
	}

	heartbeatTelemetryState.Lock()
	defer heartbeatTelemetryState.Unlock()
	if heartbeatTelemetryState.item.key == key &&
		!heartbeatTelemetryState.item.sampledAt.IsZero() &&
		now.Sub(heartbeatTelemetryState.item.sampledAt) < interval {
		return heartbeatTelemetryState.item
	}

	traffic := collectTrafficSnapshot(cfg.TrafficIface)
	network := collectNetworkSnapshot(ctx, cfg, traffic)
	if heartbeatTelemetryState.item.key == key {
		network.PingLatencyMs = heartbeatTelemetryState.item.network.PingLatencyMs
		network.PingLossPct = heartbeatTelemetryState.item.network.PingLossPct
	}
	item := heartbeatTelemetry{
		key:       key,
		sampledAt: now,
		system:    collectSystemSnapshot(),
		traffic:   traffic,
		network:   network,
	}
	heartbeatTelemetryState.item = item
	return item
}

func recordHeartbeatRequestQuality(cfg clientConfig, duration time.Duration, requestErr error) {
	key := strings.TrimSpace(cfg.API) + "|" + strings.TrimSpace(cfg.TrafficIface)
	heartbeatTelemetryState.Lock()
	defer heartbeatTelemetryState.Unlock()
	if heartbeatTelemetryState.item.key != key {
		return
	}
	heartbeatTelemetryState.item.network.PingTarget = heartbeatProbeTarget(cfg)
	if requestErr != nil {
		heartbeatTelemetryState.item.network.PingLatencyMs = 0
		heartbeatTelemetryState.item.network.PingLossPct = 100
		return
	}
	heartbeatTelemetryState.item.network.PingLatencyMs = duration.Milliseconds()
	heartbeatTelemetryState.item.network.PingLossPct = 0
}

func signalVPNRestart(command clientVPNRestartCommand) {
	if command.RequestedAt <= 0 {
		command.RequestedAt = time.Now().UnixMilli()
	}
	vpnRestartState.Lock()
	if command.RequestedAt <= vpnRestartState.lastRequestedAt {
		vpnRestartState.Unlock()
		return
	}
	vpnRestartState.lastRequestedAt = command.RequestedAt
	vpnRestartState.Unlock()
	if command.Message == "" {
		command.Message = "restart vpn tunnel"
	}
	select {
	case vpnRestartState.ch <- command:
		log.Printf("vpn restart requested requestedAt=%d message=%s", command.RequestedAt, command.Message)
	default:
		select {
		case <-vpnRestartState.ch:
		default:
		}
		select {
		case vpnRestartState.ch <- command:
			log.Printf("vpn restart requested requestedAt=%d message=%s", command.RequestedAt, command.Message)
		default:
		}
	}
}
func handleStream(ctx context.Context, cfg clientConfig, stream *quic.Stream) {
	frame, wrapped, err := tunnel.ReadFrameAndWrap(stream)
	if err != nil {
		_ = stream.Close()
		log.Printf("read stream frame failed: %v", err)
		return
	}
	defer wrapped.Close()
	switch frame.Type {
	case tunnel.FrameTypeOpenTCP:
		if err := handleOpenTCPFrame(ctx, cfg, wrapped, frame); err != nil {
			log.Printf("handle open tcp failed requestId=%s err=%v", frame.RequestID, err)
		}
	case tunnel.FrameTypeOpenLog:
		if err := handleOpenServiceLogFrame(ctx, wrapped, frame); err != nil {
			log.Printf("handle service log failed requestId=%s err=%v", frame.RequestID, err)
		}
	default:
		_ = writeFrame(wrapped, tunnel.Frame{Type: tunnel.FrameTypeError, RequestID: frame.RequestID, Message: "unsupported frame type"})
		return
	}
}

func normalizeServiceLogRequest(serviceName string, tail int) (string, int, error) {
	serviceName = strings.TrimSpace(serviceName)
	if !serviceLogNamePattern.MatchString(serviceName) {
		return "", 0, errors.New("invalid service name")
	}
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}
	return serviceName, tail, nil
}

func normalizeTargetHost(cfg clientConfig, targetHost string) string {
	targetHost = strings.TrimSpace(targetHost)
	if targetHost == "" || targetHost == "localhost" || targetHost == "127.0.0.1" || targetHost == "::1" {
		return cfg.LocalHost
	}
	return targetHost
}

var clientBridgeBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 32*1024)
		return &buf
	},
}

func readFrame(r io.Reader) (tunnel.Frame, error) {
	return tunnel.ReadFrame(r)
}

func writeFrame(w io.Writer, frame tunnel.Frame) error {
	return tunnel.WriteFrame(w, frame)
}

func bridge(a io.ReadWriteCloser, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	go func() {
		bufPtr := clientBridgeBufPool.Get().(*[]byte)
		_, _ = io.CopyBuffer(a, b, *bufPtr)
		clientBridgeBufPool.Put(bufPtr)
		closeWrite(a)
		closeRead(b)
		done <- struct{}{}
	}()
	go func() {
		bufPtr := clientBridgeBufPool.Get().(*[]byte)
		_, _ = io.CopyBuffer(b, a, *bufPtr)
		clientBridgeBufPool.Put(bufPtr)
		closeWrite(b)
		closeRead(a)
		done <- struct{}{}
	}()
	<-done
	<-done
	_ = a.Close()
	_ = b.Close()
}

func closeWrite(conn io.Closer) {
	if conn == nil {
		return
	}
	if closer, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
		return
	}
	_ = conn.Close()
}

func closeRead(conn io.Closer) {
	if conn == nil {
		return
	}
	if closer, ok := conn.(interface{ CloseRead() error }); ok {
		_ = closer.CloseRead()
		return
	}
	if closer, ok := conn.(interface{ CancelRead(quic.StreamErrorCode) }); ok {
		closer.CancelRead(0)
	}
}
