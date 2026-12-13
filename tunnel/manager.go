package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"navmesh-go/domains"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/quic-go/quic-go"
	"github.com/wfu-work/nav-common-go-lib/global"
	"go.uber.org/zap"
)

type DeviceConnectionInfo struct {
	DeviceGuid     string `json:"deviceGuid"`
	SnCode         string `json:"sncode"`
	Alias          string `json:"alias"`
	Transport      string `json:"transport,omitempty"`
	RemoteAddr     string `json:"remoteAddr"`
	ConnectedTime  int64  `json:"connectedTime"`
	LastActiveTime int64  `json:"lastActiveTime"`
}

type DeviceConnection struct {
	info       DeviceConnectionInfo
	control    *quic.Conn
	data       *quic.Conn
	tcpControl net.Conn
	tcpData    chan net.Conn
	tcpMux     *yamux.Session
}

type Manager struct {
	mu          sync.RWMutex
	connections map[string]*DeviceConnection
	activity    ActivitySink
}

type ActivitySink interface {
	Touch(deviceGuid string, at int64)
}

var (
	DefaultManager             = NewManager()
	ErrTCPDataChannelExhausted = errors.New("tcp data channel exhausted")
)

func NewManager() *Manager {
	return &Manager{connections: make(map[string]*DeviceConnection)}
}

func (m *Manager) SetActivitySink(sink ActivitySink) {
	m.mu.Lock()
	m.activity = sink
	m.mu.Unlock()
}

func (m *Manager) Register(device domains.Device, conn *quic.Conn) {
	m.RegisterQUIC(device, conn, RoleLegacy)
}

func (m *Manager) RegisterQUIC(device domains.Device, conn *quic.Conn, role string) {
	now := domains.NowMilli()
	info := DeviceConnectionInfo{
		DeviceGuid:     device.Guid,
		SnCode:         device.Sncode,
		Alias:          device.Alias,
		Transport:      TransportQUIC,
		RemoteAddr:     conn.RemoteAddr().String(),
		ConnectedTime:  now,
		LastActiveTime: now,
	}
	var replaced *DeviceConnection
	var replacedData *quic.Conn
	m.mu.Lock()
	item := m.connections[device.Guid]
	if role == RoleData {
		if item == nil {
			item = &DeviceConnection{tcpData: make(chan net.Conn, 64)}
			m.connections[device.Guid] = item
		}
		item.info = info
		if item.data != nil && item.data != conn && item.data != item.control {
			replacedData = item.data
		}
		item.data = conn
	} else {
		replaced = item
		item = &DeviceConnection{info: info, control: conn, tcpData: make(chan net.Conn, 64)}
		m.connections[device.Guid] = item
		if role == RoleLegacy {
			item.data = conn
		}
	}
	m.mu.Unlock()
	if role == RoleData {
		if replacedData != nil {
			_ = replacedData.CloseWithError(0, "device data channel replaced")
		}
		return
	}
	closeDeviceItem(replaced, "device connection replaced")
	markDeviceConnectionsClosed(device.Guid, now)
	recordDeviceConnection(device.Guid, TransportQUIC, info.RemoteAddr, now)
}

func (m *Manager) RegisterTCP(device domains.Device, conn net.Conn, role string) {
	now := domains.NowMilli()
	info := DeviceConnectionInfo{
		DeviceGuid:     device.Guid,
		SnCode:         device.Sncode,
		Alias:          device.Alias,
		Transport:      TransportTCP,
		RemoteAddr:     conn.RemoteAddr().String(),
		ConnectedTime:  now,
		LastActiveTime: now,
	}
	var replaced *DeviceConnection
	m.mu.Lock()
	item := m.connections[device.Guid]
	if role == RoleData {
		if item == nil {
			item = &DeviceConnection{tcpData: make(chan net.Conn, 64)}
			m.connections[device.Guid] = item
		}
		item.info = info
		select {
		case item.tcpData <- conn:
		default:
			_ = conn.Close()
		}
		m.mu.Unlock()
		return
	}
	replaced = item
	item = &DeviceConnection{info: info, tcpControl: conn, tcpData: make(chan net.Conn, 64)}
	m.connections[device.Guid] = item
	m.mu.Unlock()
	closeDeviceItem(replaced, "device connection replaced")
	markDeviceConnectionsClosed(device.Guid, now)
	recordDeviceConnection(device.Guid, TransportTCP, info.RemoteAddr, now)
}

func (m *Manager) RegisterTCPMux(device domains.Device, session *yamux.Session, remoteAddr string) {
	if session == nil {
		return
	}
	now := domains.NowMilli()
	info := DeviceConnectionInfo{
		DeviceGuid:     device.Guid,
		SnCode:         device.Sncode,
		Alias:          device.Alias,
		Transport:      TransportTCPMux,
		RemoteAddr:     strings.TrimSpace(remoteAddr),
		ConnectedTime:  now,
		LastActiveTime: now,
	}
	m.mu.Lock()
	replaced := m.connections[device.Guid]
	m.connections[device.Guid] = &DeviceConnection{
		info:   info,
		tcpMux: session,
	}
	m.mu.Unlock()
	closeDeviceItem(replaced, "device connection replaced")
	markDeviceConnectionsClosed(device.Guid, now)
	recordDeviceConnection(device.Guid, TransportTCPMux, info.RemoteAddr, now)
}

func (m *Manager) UnregisterTCPMux(deviceGuid string, session *yamux.Session) bool {
	if strings.TrimSpace(deviceGuid) == "" || session == nil {
		return false
	}
	m.mu.Lock()
	item := m.connections[deviceGuid]
	if item == nil || item.tcpMux != session {
		m.mu.Unlock()
		return false
	}
	delete(m.connections, deviceGuid)
	m.mu.Unlock()
	closeDeviceItem(item, "device unregister")
	markDeviceConnectionsClosed(deviceGuid, domains.NowMilli())
	return true
}

func (m *Manager) Unregister(deviceGuid string) {
	m.mu.Lock()
	item := m.connections[deviceGuid]
	delete(m.connections, deviceGuid)
	m.mu.Unlock()
	closeDeviceItem(item, "device unregister")
	markDeviceConnectionsClosed(deviceGuid, domains.NowMilli())
}

func (m *Manager) UnregisterQUICControl(deviceGuid string, conn *quic.Conn) bool {
	if strings.TrimSpace(deviceGuid) == "" || conn == nil {
		return false
	}
	m.mu.Lock()
	item := m.connections[deviceGuid]
	if item == nil || item.control != conn {
		m.mu.Unlock()
		return false
	}
	delete(m.connections, deviceGuid)
	m.mu.Unlock()
	closeDeviceItem(item, "device unregister")
	markDeviceConnectionsClosed(deviceGuid, domains.NowMilli())
	return true
}

func (m *Manager) UnregisterTCPControl(deviceGuid string, conn net.Conn) bool {
	if strings.TrimSpace(deviceGuid) == "" || conn == nil {
		return false
	}
	m.mu.Lock()
	item := m.connections[deviceGuid]
	if item == nil || item.tcpControl != conn {
		m.mu.Unlock()
		return false
	}
	delete(m.connections, deviceGuid)
	m.mu.Unlock()
	closeDeviceItem(item, "device unregister")
	markDeviceConnectionsClosed(deviceGuid, domains.NowMilli())
	return true
}

func (m *Manager) UnregisterQUICData(deviceGuid string, conn *quic.Conn) {
	deviceGuid = strings.TrimSpace(deviceGuid)
	if deviceGuid == "" || conn == nil {
		return
	}
	m.mu.Lock()
	if item := m.connections[deviceGuid]; item != nil && item.data == conn {
		item.data = nil
		if item.control == nil && item.tcpControl == nil {
			delete(m.connections, deviceGuid)
		}
	}
	m.mu.Unlock()
}

func (m *Manager) Touch(deviceGuid string) {
	now := domains.NowMilli()
	m.mu.Lock()
	if item := m.connections[deviceGuid]; item != nil {
		item.info.LastActiveTime = now
	}
	sink := m.activity
	m.mu.Unlock()
	if sink != nil {
		sink.Touch(deviceGuid, now)
	}
}

func (m *Manager) List() []DeviceConnectionInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	items := make([]DeviceConnectionInfo, 0, len(m.connections))
	for _, item := range m.connections {
		items = append(items, item.info)
	}
	return items
}

func (m *Manager) IsOnline(deviceGuid string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.connections[deviceGuid] != nil
}

func (m *Manager) CloseDevice(deviceGuid string, reason string) bool {
	deviceGuid = strings.TrimSpace(deviceGuid)
	if deviceGuid == "" {
		return false
	}
	if reason == "" {
		reason = "device connection closed"
	}
	m.mu.Lock()
	item := m.connections[deviceGuid]
	delete(m.connections, deviceGuid)
	m.mu.Unlock()
	if item == nil {
		return false
	}
	closeDeviceItem(item, reason)
	markDeviceConnectionsClosed(deviceGuid, domains.NowMilli())
	return true
}

func (m *Manager) CloseDeviceIfCurrent(deviceGuid string, expected *DeviceConnection, reason string) bool {
	deviceGuid = strings.TrimSpace(deviceGuid)
	if deviceGuid == "" || expected == nil {
		return false
	}
	if reason == "" {
		reason = "device connection closed"
	}
	m.mu.Lock()
	item := m.connections[deviceGuid]
	if item != expected {
		m.mu.Unlock()
		return false
	}
	delete(m.connections, deviceGuid)
	m.mu.Unlock()
	closeDeviceItem(item, reason)
	markDeviceConnectionsClosed(deviceGuid, domains.NowMilli())
	return true
}

func (m *Manager) OpenTCPStream(ctx context.Context, deviceGuid, targetHost string, targetPort int) (io.ReadWriteCloser, error) {
	m.mu.RLock()
	item := m.connections[deviceGuid]
	var data *quic.Conn
	var tcpControl net.Conn
	var tcpData chan net.Conn
	var tcpMux *yamux.Session
	if item != nil {
		data = item.data
		tcpControl = item.tcpControl
		tcpData = item.tcpData
		tcpMux = item.tcpMux
	}
	m.mu.RUnlock()
	if item == nil {
		return nil, errors.New("device tunnel offline")
	}
	if tcpMux != nil {
		stream, err := m.openTCPOverYamux(ctx, tcpMux, targetHost, targetPort)
		if err == nil {
			m.Touch(deviceGuid)
			return stream, nil
		}
		if shouldCloseTunnelAfterYamuxError(tcpMux, err) {
			m.CloseDeviceIfCurrent(deviceGuid, item, "open tcp over tcp-mux failed: "+err.Error())
		}
		return nil, err
	}
	dataConn, dataErr := m.openTCPOverDataConn(ctx, tcpControl, tcpData, targetHost, targetPort)
	if dataErr == nil {
		m.Touch(deviceGuid)
		return dataConn, nil
	}
	if data != nil {
		stream, err := m.openTCPOverQUICConn(ctx, data, targetHost, targetPort)
		if err == nil {
			m.Touch(deviceGuid)
			return stream, nil
		}
		_ = shouldCloseTunnelAfterOpenTCPError(err) && m.CloseDeviceIfCurrent(deviceGuid, item, "open tcp over quic failed: "+err.Error())
		return nil, err
	}
	if tcpControl != nil {
		_ = isTCPDataChannelUnavailable(dataErr) && m.CloseDeviceIfCurrent(deviceGuid, item, "open tcp data channel unavailable: "+dataErr.Error())
		return nil, dataErr
	}
	m.CloseDeviceIfCurrent(deviceGuid, item, "device tunnel data channel unavailable")
	return nil, errors.New("device tunnel data channel unavailable")
}

func (m *Manager) OpenServiceLogStream(ctx context.Context, deviceGuid, serviceName string, tail int) (io.ReadWriteCloser, error) {
	m.mu.RLock()
	item := m.connections[deviceGuid]
	var data *quic.Conn
	var tcpControl net.Conn
	var tcpData chan net.Conn
	var tcpMux *yamux.Session
	if item != nil {
		data = item.data
		tcpControl = item.tcpControl
		tcpData = item.tcpData
		tcpMux = item.tcpMux
	}
	m.mu.RUnlock()
	if item == nil {
		return nil, errors.New("device tunnel offline")
	}
	if tcpMux != nil {
		stream, err := m.openServiceLogOverYamux(ctx, tcpMux, serviceName, tail)
		if err == nil {
			m.Touch(deviceGuid)
			return stream, nil
		}
		if shouldCloseTunnelAfterYamuxError(tcpMux, err) {
			m.CloseDeviceIfCurrent(deviceGuid, item, "open service log over tcp-mux failed: "+err.Error())
		}
		return nil, err
	}
	dataConn, dataErr := m.openServiceLogOverDataConn(ctx, tcpControl, tcpData, serviceName, tail)
	if dataErr == nil {
		m.Touch(deviceGuid)
		return dataConn, nil
	}
	if data != nil {
		stream, err := m.openServiceLogOverQUICConn(ctx, data, serviceName, tail)
		if err == nil {
			m.Touch(deviceGuid)
			return stream, nil
		}
		_ = shouldCloseTunnelAfterOpenTCPError(err) && m.CloseDeviceIfCurrent(deviceGuid, item, "open service log over quic failed: "+err.Error())
		return nil, err
	}
	if tcpControl != nil {
		_ = isTCPDataChannelUnavailable(dataErr) && m.CloseDeviceIfCurrent(deviceGuid, item, "open tcp data channel unavailable: "+dataErr.Error())
		return nil, dataErr
	}
	m.CloseDeviceIfCurrent(deviceGuid, item, "device tunnel data channel unavailable")
	return nil, errors.New("device tunnel data channel unavailable")
}

func (m *Manager) openTCPOverYamux(ctx context.Context, session *yamux.Session, targetHost string, targetPort int) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := session.OpenStream()
	if err != nil {
		return nil, err
	}
	clearDeadline := applyContextDeadline(stream, ctx)
	defer clearDeadline()
	frame := Frame{Type: FrameTypeOpenTCP, RequestID: uuid.NewString(), TargetHost: targetHost, TargetPort: targetPort}
	payload, err := EncodeFrame(frame)
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if _, err := stream.Write(payload); err != nil {
		_ = stream.Close()
		return nil, err
	}
	ack, wrapped, err := ReadFrameAndWrap(stream)
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if ack.Type == FrameTypeError || !ack.OK {
		_ = wrapped.Close()
		if ack.Message == "" {
			ack.Message = "open tcp rejected"
		}
		return nil, errors.New(ack.Message)
	}
	if ack.Type != FrameTypeOpenTCPAck {
		_ = wrapped.Close()
		return nil, errors.New("invalid open tcp ack")
	}
	return wrapped, nil
}

func (m *Manager) openServiceLogOverYamux(ctx context.Context, session *yamux.Session, serviceName string, tail int) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := session.OpenStream()
	if err != nil {
		return nil, err
	}
	clearDeadline := applyContextDeadline(stream, ctx)
	defer clearDeadline()
	if err := writeOpenServiceLogFrame(stream, serviceName, tail); err != nil {
		_ = stream.Close()
		return nil, err
	}
	ack, wrapped, err := ReadFrameAndWrap(stream)
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if err := validateOpenServiceLogAck(ack); err != nil {
		_ = wrapped.Close()
		return nil, err
	}
	return wrapped, nil
}

func shouldCloseTunnelAfterYamuxError(session *yamux.Session, err error) bool {
	if session != nil && session.IsClosed() {
		return true
	}
	if err == nil {
		return false
	}
	return errors.Is(err, yamux.ErrSessionShutdown) ||
		errors.Is(err, yamux.ErrKeepAliveTimeout) ||
		errors.Is(err, yamux.ErrConnectionWriteTimeout) ||
		shouldCloseTunnelAfterOpenTCPError(err)
}

func (m *Manager) openTCPOverQUICConn(ctx context.Context, conn *quic.Conn, targetHost string, targetPort int) (io.ReadWriteCloser, error) {
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	clearDeadline := applyContextDeadline(stream, ctx)
	defer clearDeadline()
	frame := Frame{Type: FrameTypeOpenTCP, RequestID: uuid.NewString(), TargetHost: targetHost, TargetPort: targetPort}
	payload, err := EncodeFrame(frame)
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if _, err := stream.Write(payload); err != nil {
		_ = stream.Close()
		return nil, err
	}
	ack, wrapped, err := ReadFrameAndWrap(stream)
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if ack.Type == FrameTypeError || !ack.OK {
		_ = wrapped.Close()
		if ack.Message == "" {
			ack.Message = "open tcp rejected"
		}
		return nil, errors.New(ack.Message)
	}
	if ack.Type != FrameTypeOpenTCPAck {
		_ = wrapped.Close()
		return nil, errors.New("invalid open tcp ack")
	}
	return wrapped, nil
}

func (m *Manager) openServiceLogOverQUICConn(ctx context.Context, conn *quic.Conn, serviceName string, tail int) (io.ReadWriteCloser, error) {
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	clearDeadline := applyContextDeadline(stream, ctx)
	defer clearDeadline()
	if err := writeOpenServiceLogFrame(stream, serviceName, tail); err != nil {
		_ = stream.Close()
		return nil, err
	}
	ack, wrapped, err := ReadFrameAndWrap(stream)
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if err := validateOpenServiceLogAck(ack); err != nil {
		_ = wrapped.Close()
		return nil, err
	}
	return wrapped, nil
}

func (m *Manager) openTCPOverDataConn(ctx context.Context, tcpControl net.Conn, tcpData <-chan net.Conn, targetHost string, targetPort int) (io.ReadWriteCloser, error) {
	if tcpData == nil {
		return nil, errors.New("tcp data channel unavailable")
	}
	if tcpControl == nil && len(tcpData) == 0 {
		return nil, errors.New("tcp data channel unavailable")
	}
	select {
	case conn := <-tcpData:
		clearDeadline := applyContextDeadline(conn, ctx)
		defer clearDeadline()
		frame := Frame{Type: FrameTypeOpenTCP, RequestID: uuid.NewString(), TargetHost: targetHost, TargetPort: targetPort}
		payload, err := EncodeFrame(frame)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if _, err := conn.Write(payload); err != nil {
			_ = conn.Close()
			return nil, err
		}
		ack, wrapped, err := ReadFrameAndWrap(conn)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if ack.Type == FrameTypeError || !ack.OK {
			_ = wrapped.Close()
			if ack.Message == "" {
				ack.Message = "open tcp rejected"
			}
			return nil, errors.New(ack.Message)
		}
		if ack.Type != FrameTypeOpenTCPAck {
			_ = wrapped.Close()
			return nil, errors.New("invalid open tcp ack")
		}
		return wrapped, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", ErrTCPDataChannelExhausted, ctx.Err())
	}
}

func (m *Manager) openServiceLogOverDataConn(ctx context.Context, tcpControl net.Conn, tcpData <-chan net.Conn, serviceName string, tail int) (io.ReadWriteCloser, error) {
	if tcpData == nil {
		return nil, errors.New("tcp data channel unavailable")
	}
	if tcpControl == nil && len(tcpData) == 0 {
		return nil, errors.New("tcp data channel unavailable")
	}
	select {
	case conn := <-tcpData:
		clearDeadline := applyContextDeadline(conn, ctx)
		defer clearDeadline()
		if err := writeOpenServiceLogFrame(conn, serviceName, tail); err != nil {
			_ = conn.Close()
			return nil, err
		}
		ack, wrapped, err := ReadFrameAndWrap(conn)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if err := validateOpenServiceLogAck(ack); err != nil {
			_ = wrapped.Close()
			return nil, err
		}
		return wrapped, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", ErrTCPDataChannelExhausted, ctx.Err())
	}
}

func writeOpenServiceLogFrame(w io.Writer, serviceName string, tail int) error {
	frame := Frame{Type: FrameTypeOpenLog, RequestID: uuid.NewString(), ServiceName: serviceName, Tail: tail}
	payload, err := EncodeFrame(frame)
	if err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}

func validateOpenServiceLogAck(ack Frame) error {
	if ack.Type == FrameTypeError || !ack.OK {
		if ack.Message == "" {
			ack.Message = "open service log rejected"
		}
		return errors.New(ack.Message)
	}
	if ack.Type != FrameTypeOpenLogAck {
		return errors.New("invalid service log ack")
	}
	return nil
}

func (m *Manager) CloseAll() {
	m.mu.Lock()
	connections := m.connections
	m.connections = make(map[string]*DeviceConnection)
	m.mu.Unlock()
	for guid, item := range connections {
		closeDeviceItem(item, "server shutting down")
		if global.NAV_LOG != nil {
			global.NAV_LOG.Debug("close tunnel connection", zap.String("deviceGuid", guid))
		}
	}
}

func closeDeviceItem(item *DeviceConnection, reason string) {
	if item == nil {
		return
	}
	if item.control != nil {
		_ = item.control.CloseWithError(0, reason)
	}
	if item.data != nil && item.data != item.control {
		_ = item.data.CloseWithError(0, reason)
	}
	if item.tcpControl != nil {
		_ = item.tcpControl.Close()
	}
	if item.tcpMux != nil {
		_ = item.tcpMux.Close()
	}
	if item.tcpData != nil {
		for {
			select {
			case conn := <-item.tcpData:
				_ = conn.Close()
			default:
				return
			}
		}
	}
}

func recordDeviceConnection(deviceGuid, protocol, remoteAddr string, now int64) {
	deviceGuid = strings.TrimSpace(deviceGuid)
	if deviceGuid == "" || global.NAV_DB == nil {
		return
	}
	_ = global.NAV_DB.Create(&domains.DeviceConnection{
		DeviceGuid:     deviceGuid,
		ConnectionID:   uuid.NewString(),
		Protocol:       protocol,
		RemoteAddr:     remoteAddr,
		Status:         int(domains.StatusEnabled),
		ConnectedTime:  now,
		LastActiveTime: now,
		CreateTime:     now,
		UpdateTime:     now,
	}).Error
}

func markDeviceConnectionsClosed(deviceGuid string, now int64) {
	deviceGuid = strings.TrimSpace(deviceGuid)
	if deviceGuid == "" || global.NAV_DB == nil {
		return
	}
	_ = global.NAV_DB.Model(&domains.DeviceConnection{}).
		Where("device_guid = ? AND status = ?", deviceGuid, int(domains.StatusEnabled)).
		Updates(map[string]any{"status": int(domains.StatusDisabled), "update_time": now}).Error
}

func applyContextDeadline(value any, ctx context.Context) func() {
	if ctx == nil {
		return func() {}
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return func() {}
	}
	if setter, ok := value.(interface{ SetDeadline(time.Time) error }); ok {
		_ = setter.SetDeadline(deadline)
		return func() {
			_ = setter.SetDeadline(time.Time{})
		}
	}
	return func() {}
}

func isQUICIdleTimeout(err error) bool {
	if err == nil {
		return false
	}
	var idleTimeout *quic.IdleTimeoutError
	if errors.As(err, &idleTimeout) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "no recent network activity")
}

func shouldCloseTunnelAfterOpenTCPError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrTCPDataChannelExhausted) {
		return false
	}
	if isQUICIdleTimeout(err) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(err.Error()), "deadline exceeded")
}

func isTCPDataChannelUnavailable(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "tcp data channel unavailable")
}

func contextWithTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return context.WithTimeout(parent, timeout)
}
