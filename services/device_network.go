package services

import (
	"net"
	"strings"

	"navmesh-go/domains"

	"github.com/wfu-work/nav-common-go-lib/utils/ip2geo"
)

func resolveDeviceWanIP(wanIP, sourceIP string) string {
	if ip := normalizeIPv4(wanIP); ip != "" {
		return ip
	}
	return normalizeIPv4(sourceIP)
}

func normalizeIPv4(value string) string {
	ip := net.ParseIP(normalizeIP(value))
	if ip == nil {
		return ""
	}
	if ipv4 := ip.To4(); ipv4 != nil {
		return ipv4.String()
	}
	return ""
}

func normalizeIP(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	value = strings.Trim(value, "[]")
	ip := net.ParseIP(value)
	if ip == nil {
		return ""
	}
	return ip.String()
}

func resolveDeviceLocation(ip string) string {
	ip = normalizeIP(ip)
	if ip == "" {
		return ""
	}
	domestic, province, globalLocation, err := ip2geo.GetIpLocation(ip)
	if err != nil {
		return ""
	}
	parts := make([]string, 0, 3)
	for _, value := range []string{globalLocation, province, domestic} {
		value = strings.TrimSpace(value)
		if value == "" || value == "0" || value == "未知" {
			continue
		}
		if len(parts) == 0 || parts[len(parts)-1] != value {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " ")
}

type heartbeatNetworkSnapshot struct {
	NetworkType   string
	NetworkIface  string
	SignalDBM     int
	SignalPct     int
	CellularRSRP  int
	CellularRSRQ  int
	CellularSINR  int
	WifiSSID      string
	WifiRSSI      int
	PingTarget    string
	PingLatencyMs int64
	PingLossPct   float64
	RXRateBps     int64
	TXRateBps     int64
}

func networkSnapshotFromRegister(req RegisterDeviceRequest) heartbeatNetworkSnapshot {
	return normalizeHeartbeatNetworkSnapshot(heartbeatNetworkSnapshot{
		NetworkType:   req.NetworkType,
		NetworkIface:  req.NetworkIface,
		SignalDBM:     req.SignalDBM,
		SignalPct:     req.SignalPct,
		CellularRSRP:  req.CellularRSRP,
		CellularRSRQ:  req.CellularRSRQ,
		CellularSINR:  req.CellularSINR,
		WifiSSID:      req.WifiSSID,
		WifiRSSI:      req.WifiRSSI,
		PingTarget:    req.PingTarget,
		PingLatencyMs: req.PingLatencyMs,
		PingLossPct:   req.PingLossPct,
		RXRateBps:     req.RXRateBps,
		TXRateBps:     req.TXRateBps,
	})
}

func networkSnapshotFromHeartbeat(req HeartbeatRequest) heartbeatNetworkSnapshot {
	return normalizeHeartbeatNetworkSnapshot(heartbeatNetworkSnapshot{
		NetworkType:   req.NetworkType,
		NetworkIface:  req.NetworkIface,
		SignalDBM:     req.SignalDBM,
		SignalPct:     req.SignalPct,
		CellularRSRP:  req.CellularRSRP,
		CellularRSRQ:  req.CellularRSRQ,
		CellularSINR:  req.CellularSINR,
		WifiSSID:      req.WifiSSID,
		WifiRSSI:      req.WifiRSSI,
		PingTarget:    req.PingTarget,
		PingLatencyMs: req.PingLatencyMs,
		PingLossPct:   req.PingLossPct,
		RXRateBps:     req.RXRateBps,
		TXRateBps:     req.TXRateBps,
	})
}

func normalizeHeartbeatNetworkSnapshot(snapshot heartbeatNetworkSnapshot) heartbeatNetworkSnapshot {
	snapshot.NetworkType = normalizeNetworkType(snapshot.NetworkType)
	snapshot.NetworkIface = truncateString(strings.TrimSpace(snapshot.NetworkIface), 64)
	snapshot.WifiSSID = truncateString(strings.TrimSpace(snapshot.WifiSSID), 128)
	snapshot.PingTarget = truncateString(strings.TrimSpace(snapshot.PingTarget), 255)
	if snapshot.SignalPct < 0 {
		snapshot.SignalPct = 0
	}
	if snapshot.SignalPct > 100 {
		snapshot.SignalPct = 100
	}
	if snapshot.SignalPct == 0 {
		snapshot.SignalPct = signalPercentFromDBM(firstNonZeroInt(snapshot.SignalDBM, snapshot.CellularRSRP, snapshot.WifiRSSI))
	}
	if snapshot.SignalDBM == 0 {
		snapshot.SignalDBM = firstNonZeroInt(snapshot.WifiRSSI, snapshot.CellularRSRP)
	}
	if snapshot.PingLatencyMs < 0 {
		snapshot.PingLatencyMs = 0
	}
	if snapshot.PingLossPct < 0 {
		snapshot.PingLossPct = 0
	}
	if snapshot.PingLossPct > 100 {
		snapshot.PingLossPct = 100
	}
	if snapshot.RXRateBps < 0 {
		snapshot.RXRateBps = 0
	}
	if snapshot.TXRateBps < 0 {
		snapshot.TXRateBps = 0
	}
	return snapshot
}

func reconcileNetworkSnapshotWithLocation(snapshot heartbeatNetworkSnapshot, location string) heartbeatNetworkSnapshot {
	if shouldTreatWifiSnapshotAsCellular(snapshot, location) {
		snapshot.NetworkType = "cellular"
	}
	return snapshot
}

func shouldTreatWifiSnapshotAsCellular(snapshot heartbeatNetworkSnapshot, location string) bool {
	if snapshot.NetworkType != "wifi" {
		return false
	}
	if !isWifiInterfaceName(snapshot.NetworkIface) {
		return false
	}
	if strings.TrimSpace(snapshot.WifiSSID) != "" || snapshot.WifiRSSI != 0 {
		return false
	}
	if snapshot.CellularRSRP != 0 || snapshot.CellularRSRQ != 0 || snapshot.CellularSINR != 0 {
		return true
	}
	return isMobileCarrierLocation(location)
}

func isWifiInterfaceName(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(value, "wl") || strings.HasPrefix(value, "wlan") || strings.Contains(value, "wifi")
}

func isMobileCarrierLocation(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, marker := range []string{"移动", "联通", "电信", "铁塔", "广电", "cmcc", "china mobile", "unicom", "telecom"} {
		if strings.Contains(value, marker) {
			return true
		}
	}
	return false
}

func signalPercentFromDBM(dbm int) int {
	if dbm == 0 {
		return 0
	}
	switch {
	case dbm <= -110:
		return 0
	case dbm >= -50:
		return 100
	default:
		return (dbm + 110) * 100 / 60
	}
}

func firstNonZeroInt(values ...int) int {
	for _, value := range values {
		if value != 0 {
			return value
		}
	}
	return 0
}

func normalizeNetworkType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "cell", "cellular", "4g", "5g", "lte", "wwan", "mobile":
		return "cellular"
	case "wifi", "wi-fi", "wlan", "wireless":
		return "wifi"
	case "ethernet", "eth", "lan", "wired":
		return "ethernet"
	case "unknown":
		return "unknown"
	default:
		return ""
	}
}

func truncateString(value string, max int) string {
	value = strings.TrimSpace(value)
	if max > 0 && len(value) > max {
		return value[:max]
	}
	return value
}

func applyNetworkSnapshotToDevice(device *domains.Device, snapshot heartbeatNetworkSnapshot) {
	if device == nil {
		return
	}
	device.NetworkType = snapshot.NetworkType
	device.NetworkIface = snapshot.NetworkIface
	device.SignalDBM = snapshot.SignalDBM
	device.SignalPct = snapshot.SignalPct
	device.CellularRSRP = snapshot.CellularRSRP
	device.CellularRSRQ = snapshot.CellularRSRQ
	device.CellularSINR = snapshot.CellularSINR
	device.WifiSSID = snapshot.WifiSSID
	device.WifiRSSI = snapshot.WifiRSSI
	device.PingTarget = snapshot.PingTarget
	device.PingLatencyMs = snapshot.PingLatencyMs
	device.PingLossPct = snapshot.PingLossPct
	device.RXRateBps = snapshot.RXRateBps
	device.TXRateBps = snapshot.TXRateBps
}

func addNetworkSnapshotUpdates(updates map[string]any, snapshot heartbeatNetworkSnapshot) {
	hasSnapshot := hasHeartbeatNetworkSnapshot(snapshot)
	if snapshot.NetworkType != "" {
		updates["network_type"] = snapshot.NetworkType
	}
	if snapshot.NetworkIface != "" {
		updates["network_iface"] = snapshot.NetworkIface
	}
	if snapshot.SignalDBM != 0 {
		updates["signal_dbm"] = snapshot.SignalDBM
	}
	if snapshot.SignalPct > 0 {
		updates["signal_pct"] = snapshot.SignalPct
	}
	if snapshot.CellularRSRP != 0 {
		updates["cellular_rsrp"] = snapshot.CellularRSRP
	}
	if snapshot.CellularRSRQ != 0 {
		updates["cellular_rsrq"] = snapshot.CellularRSRQ
	}
	if snapshot.CellularSINR != 0 {
		updates["cellular_sinr"] = snapshot.CellularSINR
	}
	if snapshot.WifiSSID != "" {
		updates["wifi_ssid"] = snapshot.WifiSSID
	}
	if snapshot.WifiRSSI != 0 {
		updates["wifi_rssi"] = snapshot.WifiRSSI
	}
	if snapshot.PingTarget != "" {
		updates["ping_target"] = snapshot.PingTarget
	}
	if hasSnapshot {
		updates["ping_latency_ms"] = snapshot.PingLatencyMs
		updates["ping_loss_pct"] = snapshot.PingLossPct
		updates["rx_rate_bps"] = snapshot.RXRateBps
		updates["tx_rate_bps"] = snapshot.TXRateBps
	}
}

func hasHeartbeatNetworkSnapshot(snapshot heartbeatNetworkSnapshot) bool {
	return snapshot.NetworkType != "" ||
		snapshot.NetworkIface != "" ||
		snapshot.SignalDBM != 0 ||
		snapshot.SignalPct != 0 ||
		snapshot.CellularRSRP != 0 ||
		snapshot.CellularRSRQ != 0 ||
		snapshot.CellularSINR != 0 ||
		snapshot.WifiSSID != "" ||
		snapshot.WifiRSSI != 0 ||
		snapshot.PingTarget != "" ||
		snapshot.PingLatencyMs != 0 ||
		snapshot.PingLossPct != 0 ||
		snapshot.RXRateBps != 0 ||
		snapshot.TXRateBps != 0
}

func hasRegisterMetrics(req RegisterDeviceRequest) bool {
	return req.MemoryTotal > 0 ||
		req.MemoryUsed > 0 ||
		req.MemoryFree > 0 ||
		req.DiskTotal > 0 ||
		req.DiskUsed > 0 ||
		req.DiskFree > 0 ||
		req.DiskUsedPct > 0 ||
		req.TrafficRXBytes > 0 ||
		req.TrafficTXBytes > 0 ||
		req.TrafficSampleTime > 0 ||
		hasHeartbeatNetworkSnapshot(networkSnapshotFromRegister(req))
}

func hasHeartbeatMetrics(req HeartbeatRequest, snapshot heartbeatNetworkSnapshot) bool {
	return req.MemoryTotal > 0 ||
		req.MemoryUsed > 0 ||
		req.MemoryFree > 0 ||
		req.DiskTotal > 0 ||
		req.DiskUsed > 0 ||
		req.DiskFree > 0 ||
		req.DiskUsedPct > 0 ||
		req.TrafficRXBytes > 0 ||
		req.TrafficTXBytes > 0 ||
		req.TrafficSampleTime > 0 ||
		hasHeartbeatNetworkSnapshot(snapshot)
}

func (s DeviceService) recordHeartbeat(deviceGuid, sourceIP, hostIP, wanIP, location string, network heartbeatNetworkSnapshot, now int64) error {
	return s.DB().Create(&domains.DeviceHeartbeat{
		DeviceGuid:    deviceGuid,
		SourceIP:      sourceIP,
		HostIP:        hostIP,
		WanIP:         wanIP,
		Location:      location,
		NetworkType:   network.NetworkType,
		NetworkIface:  network.NetworkIface,
		SignalDBM:     network.SignalDBM,
		SignalPct:     network.SignalPct,
		CellularRSRP:  network.CellularRSRP,
		CellularRSRQ:  network.CellularRSRQ,
		CellularSINR:  network.CellularSINR,
		WifiSSID:      network.WifiSSID,
		WifiRSSI:      network.WifiRSSI,
		PingTarget:    network.PingTarget,
		PingLatencyMs: network.PingLatencyMs,
		PingLossPct:   network.PingLossPct,
		RXRateBps:     network.RXRateBps,
		TXRateBps:     network.TXRateBps,
		CreateTime:    now,
	}).Error
}
