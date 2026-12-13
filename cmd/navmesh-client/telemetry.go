package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	gopsnet "github.com/shirou/gopsutil/v4/net"
)

const (
	defaultHeartbeatTelemetryInterval = 5 * time.Minute
)

type systemSnapshot struct {
	OS          string
	OSVersion   string
	Kernel      string
	Arch        string
	MemoryTotal int64
	MemoryUsed  int64
	MemoryFree  int64
	DiskTotal   int64
	DiskUsed    int64
	DiskFree    int64
	DiskUsedPct float64
}

type trafficSnapshot struct {
	Interface  string
	RXBytes    int64
	TXBytes    int64
	BootID     string
	SampleTime int64
}

type networkSnapshot struct {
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

type trafficRateState struct {
	Interface  string
	RXBytes    int64
	TXBytes    int64
	SampleTime int64
	BootID     string
}

var networkQualityState = struct {
	sync.Mutex
	traffic trafficRateState
}{}

type heartbeatTelemetry struct {
	key       string
	sampledAt time.Time
	system    systemSnapshot
	traffic   trafficSnapshot
	network   networkSnapshot
}

var heartbeatTelemetryState struct {
	sync.Mutex
	item heartbeatTelemetry
}

func collectSystemSnapshot() systemSnapshot {
	snapshot := systemSnapshot{
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
	}
	if info, err := host.Info(); err == nil && info != nil {
		snapshot.OS = firstNonEmpty(info.Platform, info.OS, snapshot.OS)
		snapshot.OSVersion = firstNonEmpty(info.PlatformVersion, info.PlatformFamily)
		snapshot.Kernel = strings.TrimSpace(info.KernelVersion)
	}
	if vm, err := mem.VirtualMemory(); err == nil && vm != nil {
		snapshot.MemoryTotal = int64(vm.Total)
		snapshot.MemoryUsed = int64(vm.Used)
		snapshot.MemoryFree = int64(vm.Available)
	}
	if usage, err := disk.Usage(rootDiskPath()); err == nil && usage != nil {
		snapshot.DiskTotal = int64(usage.Total)
		snapshot.DiskUsed = int64(usage.Used)
		snapshot.DiskFree = int64(usage.Free)
		snapshot.DiskUsedPct = usage.UsedPercent
	}
	return snapshot
}

func (snapshot systemSnapshot) addTo(body map[string]any) {
	body["os"] = snapshot.OS
	body["osVersion"] = snapshot.OSVersion
	body["kernel"] = snapshot.Kernel
	body["arch"] = snapshot.Arch
	body["memoryTotal"] = snapshot.MemoryTotal
	body["memoryUsed"] = snapshot.MemoryUsed
	body["memoryFree"] = snapshot.MemoryFree
	body["diskTotal"] = snapshot.DiskTotal
	body["diskUsed"] = snapshot.DiskUsed
	body["diskFree"] = snapshot.DiskFree
	body["diskUsedPct"] = snapshot.DiskUsedPct
}

func (snapshot systemSnapshot) logFields() string {
	return fmt.Sprintf(
		"os=%s osVersion=%s kernel=%s arch=%s memory=%s/%s freeMemory=%s disk=%s/%s freeDisk=%s diskUsedPct=%.1f%%",
		valueOrDash(snapshot.OS),
		valueOrDash(snapshot.OSVersion),
		valueOrDash(snapshot.Kernel),
		valueOrDash(snapshot.Arch),
		formatBytes(snapshot.MemoryUsed),
		formatBytes(snapshot.MemoryTotal),
		formatBytes(snapshot.MemoryFree),
		formatBytes(snapshot.DiskUsed),
		formatBytes(snapshot.DiskTotal),
		formatBytes(snapshot.DiskFree),
		snapshot.DiskUsedPct,
	)
}

func collectTrafficSnapshot(preferredIface string) trafficSnapshot {
	iface := selectTrafficInterface(preferredIface)
	if iface == "" {
		return trafficSnapshot{}
	}
	return collectInterfaceTrafficSnapshot(iface)
}

func collectInterfaceTrafficSnapshot(iface string) trafficSnapshot {
	iface = strings.TrimSpace(iface)
	if iface == "" {
		return trafficSnapshot{}
	}
	counters, err := gopsnet.IOCounters(true)
	if err != nil {
		return trafficSnapshot{}
	}
	for _, item := range counters {
		if item.Name != iface {
			continue
		}
		return trafficSnapshot{
			Interface:  item.Name,
			RXBytes:    int64(item.BytesRecv),
			TXBytes:    int64(item.BytesSent),
			BootID:     detectBootID(),
			SampleTime: time.Now().UnixMilli(),
		}
	}
	return trafficSnapshot{}
}

func (snapshot trafficSnapshot) addTo(body map[string]any) {
	if strings.TrimSpace(snapshot.Interface) == "" {
		return
	}
	body["trafficIface"] = snapshot.Interface
	body["trafficRxBytes"] = snapshot.RXBytes
	body["trafficTxBytes"] = snapshot.TXBytes
	body["trafficSampleTime"] = snapshot.SampleTime
	body["trafficBootId"] = snapshot.BootID
}

func (snapshot trafficSnapshot) logFields() string {
	if strings.TrimSpace(snapshot.Interface) == "" {
		return "disabled"
	}
	return fmt.Sprintf(
		"iface=%s rx=%s tx=%s",
		snapshot.Interface,
		formatBytes(snapshot.RXBytes),
		formatBytes(snapshot.TXBytes),
	)
}
func detectOutboundInterface(api string) string {
	target := outboundRouteTarget(api)
	if target == "" {
		return ""
	}
	conn, err := net.DialTimeout("udp", target, time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr.IP == nil {
		return ""
	}
	return interfaceNameForIP(addr.IP)
}

func outboundRouteTarget(api string) string {
	api = strings.TrimSpace(api)
	if api == "" {
		return ""
	}
	parsed, err := url.Parse(api)
	if err != nil || parsed.Host == "" {
		return ""
	}
	host := parsed.Hostname()
	if host == "" {
		return ""
	}
	port := parsed.Port()
	if port == "" {
		switch strings.ToLower(parsed.Scheme) {
		case "https", "wss":
			port = "443"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

func interfaceNameForIP(ip net.IP) string {
	if ip == nil {
		return ""
	}
	items, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, item := range items {
		if item.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := item.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if interfaceAddrIP(addr).Equal(ip) {
				return item.Name
			}
		}
	}
	return ""
}

func interfaceAddrIP(addr net.Addr) net.IP {
	switch value := addr.(type) {
	case *net.IPNet:
		return value.IP
	case *net.IPAddr:
		return value.IP
	default:
		return nil
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

func selectTrafficInterface(preferredIface string) string {
	preferredIface = strings.TrimSpace(preferredIface)
	if isTrafficCollectionDisabled(preferredIface) {
		return ""
	}
	counters, err := gopsnet.IOCounters(true)
	if err != nil {
		return ""
	}
	if preferredIface != "" && !strings.EqualFold(preferredIface, "auto") {
		for _, item := range counters {
			if item.Name == preferredIface {
				return item.Name
			}
		}
		return preferredIface
	}
	return selectTrafficInterfaceFromCounters(counters, activeInterfaceNames())
}

func selectTrafficInterfaceFromCounters(counters []gopsnet.IOCountersStat, active map[string]bool) string {
	for _, item := range counters {
		if !active[item.Name] || isExcludedTrafficInterface(item.Name) {
			continue
		}
		if isCellularTrafficInterface(item.Name) {
			return item.Name
		}
	}
	physical := make([]string, 0, len(counters))
	physicalWithTraffic := make([]string, 0, len(counters))
	for _, item := range counters {
		if !active[item.Name] || isExcludedTrafficInterface(item.Name) || !isLikelyPhysicalInterface(item.Name) {
			continue
		}
		physical = append(physical, item.Name)
		if hasInterfaceTraffic(item) {
			physicalWithTraffic = append(physicalWithTraffic, item.Name)
		}
	}
	if len(physicalWithTraffic) == 1 {
		return physicalWithTraffic[0]
	}
	if len(physical) == 1 {
		return physical[0]
	}
	return ""
}

func hasInterfaceTraffic(item gopsnet.IOCountersStat) bool {
	return item.BytesRecv > 0 || item.BytesSent > 0
}

func isTrafficCollectionDisabled(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return value == "none" || value == "off" || value == "false" || value == "disabled"
}

func activeInterfaceNames() map[string]bool {
	result := map[string]bool{}
	items, err := net.Interfaces()
	if err != nil {
		return result
	}
	for _, item := range items {
		if item.Flags&net.FlagUp == 0 || item.Flags&net.FlagLoopback != 0 {
			continue
		}
		result[item.Name] = true
	}
	return result
}

func isCellularTrafficInterface(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{"wwan", "wwp", "ppp", "rmnet", "usb", "mbim", "qmi"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return strings.Contains(name, "cell") || strings.Contains(name, "modem")
}

func isLikelyPhysicalInterface(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{"eth", "en", "wl", "ww", "ppp", "usb"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func isExcludedTrafficInterface(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == "lo" {
		return true
	}
	for _, prefix := range []string{
		"tun", "tap", "wg", "utun", "docker", "br-", "veth", "vmnet", "virbr",
		"cni", "flannel", "kube", "tailscale", "zt", "awdl", "llw",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func detectBootID() string {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	if bootTime, err := host.BootTime(); err == nil && bootTime > 0 {
		return strconv.FormatUint(bootTime, 10)
	}
	return ""
}

func formatBytes(value int64) string {
	if value <= 0 {
		return "0B"
	}
	const unit = 1024
	if value < unit {
		return fmt.Sprintf("%dB", value)
	}
	if value < unit*unit {
		return fmt.Sprintf("%.1fKB", float64(value)/unit)
	}
	if value < unit*unit*unit {
		return fmt.Sprintf("%.1fMB", float64(value)/(unit*unit))
	}
	return fmt.Sprintf("%.1fGB", float64(value)/(unit*unit*unit))
}

func valueOrDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return strings.TrimSpace(value)
}

func rootDiskPath() string {
	if runtime.GOOS == "windows" {
		if volume := filepath.VolumeName(os.TempDir()); volume != "" {
			return volume + `\`
		}
		if drive := strings.TrimSpace(os.Getenv("SystemDrive")); drive != "" {
			return drive + `\`
		}
		return `C:\`
	}
	return "/"
}
