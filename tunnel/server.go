package tunnel

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"navmesh-go/domains"
	"navmesh-go/services"

	"github.com/hashicorp/yamux"
	"github.com/quic-go/quic-go"
	"github.com/wfu-work/nav-common-go-lib/global"
	"go.uber.org/zap"
)

type ServerOptions struct {
	TLS                   TLSOptions
	AllowPlaintextTCP     bool
	AllowPlaintextTCPFunc func() bool
}

type Server struct {
	addr            string
	manager         *Manager
	opts            ServerOptions
	quicTLSConfig   *tls.Config
	tcpTLSConfig    *tls.Config
	certFingerprint string
	listener        *quic.Listener
	tcpLn           net.Listener
	cancel          context.CancelFunc
	wg              sync.WaitGroup
}

func NewServer(addr string, manager *Manager) *Server {
	return NewServerWithOptions(addr, manager, ServerOptions{})
}

func NewServerWithOptions(addr string, manager *Manager, opts ServerOptions) *Server {
	if strings.TrimSpace(addr) == "" {
		addr = ":3008"
	}
	if manager == nil {
		manager = DefaultManager
	}
	return &Server{addr: addr, manager: manager, opts: opts}
}

func (s *Server) CertFingerprint() string {
	return s.certFingerprint
}

func (s *Server) Addr() string {
	if s.tcpLn != nil {
		return s.tcpLn.Addr().String()
	}
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.addr
}

func (s *Server) Start() error {
	cert, fp, err := LoadOrCreateServerCertificate(s.opts.TLS)
	if err != nil {
		return err
	}
	s.quicTLSConfig, s.tcpTLSConfig = BuildServerTLSConfigs(cert)
	s.certFingerprint = fp
	setCurrentCertFingerprint(fp)

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	listener, err := quic.ListenAddr(s.addr, s.quicTLSConfig, NewQUICConfig(30*time.Second))
	if err != nil {
		return err
	}
	s.listener = listener
	tcpLn, err := net.Listen("tcp", s.addr)
	if err != nil {
		_ = listener.Close()
		return err
	}
	s.tcpLn = tcpLn
	s.wg.Add(1)
	go s.acceptLoop(ctx)
	s.wg.Add(1)
	go s.acceptTCPLoop(ctx)
	if global.NAV_LOG != nil {
		global.NAV_LOG.Info(
			"navmesh tunnel server started",
			zap.String("addr", s.addr),
			zap.String("tlsFingerprint", fp),
			zap.Bool("allowPlaintextTCP", s.opts.AllowPlaintextTCP),
		)
	}
	return nil
}

func (s *Server) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.listener != nil {
		_ = s.listener.Close()
	}
	if s.tcpLn != nil {
		_ = s.tcpLn.Close()
	}
	s.manager.CloseAll()
	s.wg.Wait()
}

func (s *Server) acceptTCPLoop(ctx context.Context) {
	defer s.wg.Done()
	for {
		conn, err := s.tcpLn.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			global.NAV_LOG.Warn("accept tcp tunnel failed", zap.Error(err))
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleTCPConnection(ctx, conn)
		}()
	}
}

func (s *Server) acceptLoop(ctx context.Context) {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			global.NAV_LOG.Warn("accept quic tunnel failed", zap.Error(err))
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConnection(ctx, conn)
		}()
	}
}

func (s *Server) handleConnection(ctx context.Context, conn *quic.Conn) {
	authCtx, cancel := contextWithTimeout(ctx, 10*time.Second)
	defer cancel()
	stream, err := conn.AcceptStream(authCtx)
	if err != nil {
		_ = conn.CloseWithError(1, "hello timeout")
		return
	}
	frame, err := readFrame(stream)
	if err != nil || frame.Type != FrameTypeHello {
		_ = writeFrame(stream, Frame{Type: FrameTypeError, OK: false, Message: "hello required"})
		_ = conn.CloseWithError(1, "invalid hello")
		return
	}
	device, err := services.ServiceGroupApp.DeviceService.Authenticate(
		frame.Token,
		frame.DeviceGuid,
		frame.SnCode,
		conn.RemoteAddr().String(),
		frame.HostIP,
		frame.WanIP,
		frame.Hostname,
		frame.ClientVersion,
	)
	if err != nil {
		_ = writeFrame(stream, Frame{Type: FrameTypeError, OK: false, Message: err.Error()})
		_ = conn.CloseWithError(1, "auth failed")
		return
	}
	s.manager.RegisterQUIC(*device, conn, frame.Role)
	_ = writeFrame(stream, Frame{Type: FrameTypeHelloAck, OK: true, DeviceGuid: device.Guid, SnCode: device.Sncode})
	_ = stream.Close()
	if frame.Role == RoleData {
		defer s.manager.UnregisterQUICData(device.Guid, conn)
		for {
			next, err := conn.AcceptStream(ctx)
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handleStream(ctx, device.Guid, next)
			}()
		}
	}
	defer func() {
		if !s.manager.UnregisterQUICControl(device.Guid, conn) {
			return
		}
	}()

	for {
		next, err := conn.AcceptStream(ctx)
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleStream(ctx, device.Guid, next)
		}()
	}
}

func (s *Server) handleTCPConnection(ctx context.Context, rawConn net.Conn) {
	conn, err := s.negotiateTCPTransport(ctx, rawConn)
	if err != nil {
		_ = rawConn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	frame, wrapped, err := ReadFrameAndWrap(conn)
	if err != nil || frame.Type != FrameTypeHello {
		_ = writeFrameToWriter(conn, Frame{Type: FrameTypeError, OK: false, Message: "hello required"})
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	device, err := services.ServiceGroupApp.DeviceService.Authenticate(
		frame.Token,
		frame.DeviceGuid,
		frame.SnCode,
		conn.RemoteAddr().String(),
		frame.HostIP,
		frame.WanIP,
		frame.Hostname,
		frame.ClientVersion,
	)
	if err != nil {
		_ = writeFrameToWriter(wrapped, Frame{Type: FrameTypeError, OK: false, Message: err.Error()})
		_ = wrapped.Close()
		return
	}
	if frame.Role == RoleMux {
		s.serveTCPMuxConnection(ctx, *device, wrapped, conn.RemoteAddr().String())
		return
	}
	s.manager.RegisterTCP(*device, conn, frame.Role)
	_ = writeFrameToWriter(wrapped, Frame{Type: FrameTypeHelloAck, OK: true, DeviceGuid: device.Guid, SnCode: device.Sncode})
	if frame.Role == RoleData {
		return
	}
	defer func() {
		if !s.manager.UnregisterTCPControl(device.Guid, conn) {
			return
		}
	}()
	reader := bufio.NewReader(wrapped)
	for {
		next, err := readFrameFromReader(reader)
		if err != nil {
			return
		}
		s.manager.Touch(device.Guid)
		switch next.Type {
		case FrameTypeHeartbeat, FrameTypePing:
			_ = writeFrameToWriter(wrapped, Frame{Type: FrameTypePong, OK: true, RequestID: next.RequestID})
		default:
			_ = writeFrameToWriter(wrapped, Frame{Type: FrameTypeError, OK: false, RequestID: next.RequestID, Message: "unsupported frame type"})
		}
	}
}

func (s *Server) serveTCPMuxConnection(ctx context.Context, device domains.Device, conn io.ReadWriteCloser, remoteAddr string) {
	if err := writeFrameToWriter(conn, Frame{
		Type:       FrameTypeHelloAck,
		Role:       RoleMux,
		Transport:  TransportTCP,
		OK:         true,
		DeviceGuid: device.Guid,
		SnCode:     device.Sncode,
	}); err != nil {
		_ = conn.Close()
		return
	}
	session, err := yamux.Server(conn, NewYamuxConfig(30*time.Second))
	if err != nil {
		_ = conn.Close()
		return
	}
	s.manager.RegisterTCPMux(device, session, remoteAddr)
	defer s.manager.UnregisterTCPMux(device.Guid, session)

	stopClose := make(chan struct{})
	defer close(stopClose)
	go func() {
		select {
		case <-ctx.Done():
			_ = session.Close()
		case <-stopClose:
		}
	}()

	for {
		stream, err := session.AcceptStream()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(st *yamux.Stream) {
			defer s.wg.Done()
			s.handleMuxStream(device.Guid, st)
		}(stream)
	}
}

func (s *Server) handleMuxStream(deviceGuid string, stream *yamux.Stream) {
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(10 * time.Second))
	frame, err := ReadFrame(stream)
	if err != nil {
		return
	}
	s.manager.Touch(deviceGuid)
	switch frame.Type {
	case FrameTypeHeartbeat, FrameTypePing:
		_ = WriteFrame(stream, Frame{Type: FrameTypePong, OK: true, RequestID: frame.RequestID})
	default:
		_ = WriteFrame(stream, Frame{Type: FrameTypeError, OK: false, RequestID: frame.RequestID, Message: "unsupported frame type"})
	}
}

func (s *Server) negotiateTCPTransport(ctx context.Context, rawConn net.Conn) (net.Conn, error) {
	_ = rawConn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var peek [2]byte
	n, err := io.ReadFull(rawConn, peek[:])
	_ = rawConn.SetReadDeadline(time.Time{})
	if err != nil {
		return nil, err
	}
	prefixed := &prefixConn{Conn: rawConn, prefix: peek[:n]}
	if isTLSClientHello(peek[:n]) {
		if s.tcpTLSConfig == nil {
			return nil, errors.New("tcp tls not configured")
		}
		tlsConn := tls.Server(prefixed, s.tcpTLSConfig)
		hsCtx, cancel := contextWithTimeout(ctx, 10*time.Second)
		hsErr := tlsConn.HandshakeContext(hsCtx)
		cancel()
		if hsErr != nil {
			if global.NAV_LOG != nil {
				global.NAV_LOG.Warn("tcp tunnel tls handshake failed", zap.String("remoteAddr", rawConn.RemoteAddr().String()), zap.Error(hsErr))
			}
			_ = tlsConn.Close()
			return nil, hsErr
		}
		return tlsConn, nil
	}
	if !s.allowPlaintextTCP() {
		if global.NAV_LOG != nil {
			global.NAV_LOG.Warn("rejected plaintext tcp tunnel connection; upgrade client to TLS or set tunnel_tcp_allow_plaintext=true during migration", zap.String("remoteAddr", rawConn.RemoteAddr().String()))
		}
		_ = writeFrameToWriter(rawConn, Frame{Type: FrameTypeError, OK: false, Message: "tls required for tcp tunnel"})
		return nil, errors.New("plaintext tcp tunnel rejected")
	}
	if global.NAV_LOG != nil {
		global.NAV_LOG.Warn("accepted legacy plaintext tcp tunnel connection", zap.String("remoteAddr", rawConn.RemoteAddr().String()))
	}
	return prefixed, nil
}

func (s *Server) allowPlaintextTCP() bool {
	if s.opts.AllowPlaintextTCPFunc != nil {
		return s.opts.AllowPlaintextTCPFunc()
	}
	return s.opts.AllowPlaintextTCP
}

func isTLSClientHello(header []byte) bool {
	return len(header) >= 2 && header[0] == 0x16 && header[1] == 0x03
}

type prefixConn struct {
	net.Conn
	prefix []byte
}

func (c *prefixConn) Read(p []byte) (int, error) {
	if len(c.prefix) > 0 {
		n := copy(p, c.prefix)
		c.prefix = c.prefix[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}

func (s *Server) handleStream(ctx context.Context, deviceGuid string, stream *quic.Stream) {
	defer stream.Close()
	frame, err := readFrame(stream)
	if err != nil {
		global.NAV_LOG.Warn("read tunnel stream frame failed", zap.String("deviceGuid", deviceGuid), zap.Error(err))
		return
	}
	s.manager.Touch(deviceGuid)
	switch frame.Type {
	case FrameTypeHeartbeat, FrameTypePing:
		_ = writeFrame(stream, Frame{Type: FrameTypePong, OK: true, RequestID: frame.RequestID})
	case FrameTypeOpenTCPAck:
		_ = writeFrame(stream, Frame{Type: FrameTypeOpenTCPAck, OK: true, RequestID: frame.RequestID})
	default:
		_ = writeFrame(stream, Frame{Type: FrameTypeError, OK: false, RequestID: frame.RequestID, Message: "unsupported frame type"})
	}
}

func readFrame(stream *quic.Stream) (Frame, error) {
	return ReadFrame(stream)
}

func readFrameFromReader(r io.Reader) (Frame, error) {
	return ReadFrame(r)
}

func writeFrame(stream *quic.Stream, frame Frame) error {
	return WriteFrame(stream, frame)
}

func writeFrameToWriter(w io.Writer, frame Frame) error {
	return WriteFrame(w, frame)
}
