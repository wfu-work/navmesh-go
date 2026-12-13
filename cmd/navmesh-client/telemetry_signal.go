package main

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var interfaceHasWirelessCapabilities = defaultInterfaceHasWirelessCapabilities
var outboundInterfaceDetector = detectOutboundInterface
var networkSignalDetector = detectNetworkSignal

func collectNetworkSnapshot(ctx context.Context, cfg clientConfig, traffic trafficSnapshot) networkSnapshot {
	_ = ctx
	networkIface := outboundInterfaceDetector(cfg.API)
	if networkIface == "" {
		networkIface = strings.TrimSpace(traffic.Interface)
	}
	snapshot := networkSignalDetector(networkIface)
	if snapshot.NetworkIface == "" {
		snapshot.NetworkIface = networkIface
	}
	if snapshot.NetworkType == "" {
		snapshot.NetworkType = inferNetworkType(snapshot.NetworkIface)
	}
	rateTraffic := traffic
	if networkIface != "" && networkIface != strings.TrimSpace(traffic.Interface) {
		// Avoid a second full interface counter scan; omit rate metrics when the
		// configured traffic interface differs from the outbound interface.
		rateTraffic = trafficSnapshot{}
	}
	rxRate, txRate := updateTrafficRates(rateTraffic)
	snapshot.RXRateBps = rxRate
	snapshot.TXRateBps = txRate
	snapshot.PingTarget = heartbeatProbeTarget(cfg)
	return snapshot.normalized()
}

func detectNetworkSignal(iface string) networkSnapshot {
	return detectNetworkSignalWithCollectors(iface, collectCellularSignal, collectWifiSignal)
}

func detectNetworkSignalWithCollectors(
	iface string,
	collectCellular func(string) (networkSnapshot, bool),
	collectWifi func(string) (networkSnapshot, bool),
) networkSnapshot {
	iface = strings.TrimSpace(iface)
	if isCellularTrafficInterface(iface) {
		if snapshot, ok := collectCellular(iface); ok {
			return snapshot.normalized()
		}
		return networkSnapshot{NetworkType: "cellular", NetworkIface: iface}
	}
	if isWifiInterface(iface) {
		if !interfaceHasWirelessCapabilities(iface) {
			if snapshot, ok := collectCellular(iface); ok {
				return snapshot.normalized()
			}
			if snapshot, ok := collectWifi(iface); ok {
				return snapshot.normalized()
			}
			return networkSnapshot{NetworkType: "cellular", NetworkIface: iface}
		}
		if wifiSnapshot, hasWifi := collectWifi(iface); hasWifi {
			if hasWifiAssociationEvidence(wifiSnapshot) {
				return wifiSnapshot.normalized()
			}
			if cellularSnapshot, hasCellular := collectCellular(iface); hasCellular {
				return cellularSnapshot.normalized()
			}
			return wifiSnapshot.normalized()
		}
		if snapshot, ok := collectCellular(iface); ok {
			return snapshot.normalized()
		}
		return networkSnapshot{NetworkType: "wifi", NetworkIface: iface}
	}
	if iface != "" {
		if hasCellularInterfaceEvidence(iface) {
			if snapshot, ok := collectCellular(iface); ok {
				return snapshot.normalized()
			}
			return networkSnapshot{NetworkType: "cellular", NetworkIface: iface}
		}
		if wifiSnapshot, ok := collectWifi(iface); ok {
			return wifiSnapshot.normalized()
		}
		return networkSnapshot{NetworkType: inferNetworkType(iface), NetworkIface: iface}
	}
	if snapshot, ok := collectCellular(""); ok {
		return snapshot.normalized()
	}
	if snapshot, ok := collectWifi(""); ok {
		return snapshot.normalized()
	}
	return networkSnapshot{}
}

func collectCellularSignal(iface string) (networkSnapshot, bool) {
	for _, collector := range []func(string) (networkSnapshot, bool){
		collectCellularSignalMMCLI,
		collectCellularSignalQMICLI,
		collectCellularSignalUQMI,
	} {
		if snapshot, ok := collector(iface); ok {
			if snapshot.NetworkIface == "" {
				snapshot.NetworkIface = iface
			}
			snapshot.NetworkType = "cellular"
			return snapshot, true
		}
	}
	return networkSnapshot{}, false
}

func collectCellularSignalMMCLI(iface string) (networkSnapshot, bool) {
	if _, err := exec.LookPath("mmcli"); err != nil {
		return networkSnapshot{}, false
	}
	modems := []string{"0"}
	if out, err := runCommandOutput(1200*time.Millisecond, "mmcli", "-L"); err == nil {
		matches := regexp.MustCompile(`/Modem/([0-9]+)`).FindAllStringSubmatch(out, -1)
		if len(matches) > 0 {
			modems = modems[:0]
			for _, match := range matches {
				if len(match) > 1 && match[1] != "" {
					modems = append(modems, match[1])
				}
			}
		}
	}
	for _, modem := range modems {
		detailOut, detailErr := runCommandOutput(1500*time.Millisecond, "mmcli", "-m", modem)
		if detailErr != nil && strings.TrimSpace(detailOut) == "" {
			continue
		}
		if iface != "" && !mmcliReferencesInterface(detailOut, iface) {
			continue
		}
		signalOut, signalErr := runCommandOutput(1500*time.Millisecond, "mmcli", "-m", modem, "--signal-get")
		out := detailOut
		if strings.TrimSpace(signalOut) != "" {
			out += "\n" + signalOut
		}
		if signalErr != nil && strings.TrimSpace(out) == "" {
			continue
		}
		snapshot := networkSnapshot{NetworkType: "cellular", NetworkIface: iface}
		snapshot.SignalDBM = firstIntRegex(out, `(?i)(?:rssi)[^-\d]*(-?\d+)`)
		snapshot.CellularRSRP = firstIntRegex(out, `(?i)(?:rsrp)[^-\d]*(-?\d+)`)
		snapshot.CellularRSRQ = firstIntRegex(out, `(?i)(?:rsrq)[^-\d]*(-?\d+)`)
		snapshot.CellularSINR = firstIntRegex(out, `(?i)(?:sinr|snr)[^-\d]*(-?\d+)`)
		snapshot.SignalPct = firstIntRegex(out, `(?i)(?:signal quality|quality)[^0-9]+(\d+)\s*%`)
		if snapshot.SignalPct == 0 {
			snapshot.SignalPct = signalPercentFromDBM(firstNonZeroInt(snapshot.SignalDBM, snapshot.CellularRSRP))
		}
		return snapshot, snapshot.SignalDBM != 0 || snapshot.SignalPct != 0 || snapshot.CellularRSRP != 0 || hasCellularModemEvidence(out)
	}
	return networkSnapshot{}, false
}

func mmcliReferencesInterface(output, iface string) bool {
	iface = strings.ToLower(strings.TrimSpace(iface))
	if iface == "" {
		return true
	}
	return strings.Contains(strings.ToLower(output), iface)
}

func collectCellularSignalQMICLI(iface string) (networkSnapshot, bool) {
	if _, err := exec.LookPath("qmicli"); err != nil || iface == "" {
		return networkSnapshot{}, false
	}
	device := cellularDevicePath(iface)
	out, err := runCommandOutput(1500*time.Millisecond, "qmicli", "-d", device, "--nas-get-signal-strength")
	if err != nil {
		return networkSnapshot{}, false
	}
	snapshot := networkSnapshot{NetworkType: "cellular", NetworkIface: iface}
	snapshot.SignalDBM = firstIntRegex(out, `(?i)(?:rssi)[^-\d]*(-?\d+)`)
	snapshot.CellularRSRP = firstIntRegex(out, `(?i)(?:rsrp)[^-\d]*(-?\d+)`)
	snapshot.CellularRSRQ = firstIntRegex(out, `(?i)(?:rsrq)[^-\d]*(-?\d+)`)
	snapshot.CellularSINR = firstIntRegex(out, `(?i)(?:sinr|snr)[^-\d]*(-?\d+)`)
	snapshot.SignalPct = signalPercentFromDBM(firstNonZeroInt(snapshot.SignalDBM, snapshot.CellularRSRP))
	return snapshot, snapshot.SignalDBM != 0 || snapshot.CellularRSRP != 0
}

func collectCellularSignalUQMI(iface string) (networkSnapshot, bool) {
	if _, err := exec.LookPath("uqmi"); err != nil || iface == "" {
		return networkSnapshot{}, false
	}
	device := cellularDevicePath(iface)
	snapshot := networkSnapshot{NetworkType: "cellular", NetworkIface: iface}
	if out, err := runCommandOutput(1500*time.Millisecond, "uqmi", "-d", device, "--get-signal-info"); err == nil {
		snapshot.SignalDBM = firstIntRegex(out, `(?i)(?:rssi)[^-\d]*(-?\d+)`)
		snapshot.CellularRSRP = firstIntRegex(out, `(?i)(?:rsrp)[^-\d]*(-?\d+)`)
		snapshot.CellularRSRQ = firstIntRegex(out, `(?i)(?:rsrq)[^-\d]*(-?\d+)`)
		snapshot.CellularSINR = firstIntRegex(out, `(?i)(?:sinr|snr)[^-\d]*(-?\d+)`)
	}
	if snapshot.SignalDBM == 0 {
		if out, err := runCommandOutput(1500*time.Millisecond, "uqmi", "-d", device, "--get-signal-strength"); err == nil {
			snapshot.SignalDBM = firstIntRegex(out, `(-?\d+)`)
		}
	}
	snapshot.SignalPct = signalPercentFromDBM(firstNonZeroInt(snapshot.SignalDBM, snapshot.CellularRSRP))
	return snapshot, snapshot.SignalDBM != 0 || snapshot.CellularRSRP != 0
}

func collectWifiSignal(iface string) (networkSnapshot, bool) {
	var fallback networkSnapshot
	hasFallback := false
	for _, collector := range []func(string) (networkSnapshot, bool){
		collectWifiSignalIW,
		collectWifiSignalIWConfig,
		collectWifiSignalProc,
	} {
		snapshot, ok := collector(iface)
		if !ok {
			continue
		}
		if hasWifiAssociationEvidence(snapshot) {
			return snapshot, true
		}
		if !hasFallback || snapshot.SignalDBM != 0 || snapshot.SignalPct != 0 {
			fallback = snapshot
			hasFallback = true
		}
	}
	return fallback, hasFallback
}

func hasWifiAssociationEvidence(snapshot networkSnapshot) bool {
	return normalizeWifiSSID(snapshot.WifiSSID) != ""
}

func hasCellularInterfaceEvidence(iface string) bool {
	iface = strings.TrimSpace(iface)
	if iface == "" {
		return false
	}
	if isCellularTrafficInterface(iface) {
		return true
	}
	if runtime.GOOS != "linux" {
		return false
	}
	base := filepath.Join("/sys/class/net", iface)
	if _, err := os.Stat(filepath.Join(base, "device", "usbmisc")); err == nil {
		return true
	}
	for _, path := range []string{
		filepath.Join(base, "device", "uevent"),
		filepath.Join(base, "uevent"),
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lower := strings.ToLower(string(data))
		for _, marker := range []string{
			"qmi_wwan",
			"cdc_mbim",
			"cdc_ncm",
			"huawei_cdc_ncm",
			"rndis_host",
			"option",
			"qcserial",
			"usbnet",
			"mbim",
			"qmi",
			"modem",
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	return false
}

func normalizeWifiSSID(value string) string {
	value = strings.TrimSpace(value)
	switch strings.ToLower(value) {
	case "", "off/any", "any":
		return ""
	default:
		return value
	}
}

func hasCellularModemEvidence(value string) bool {
	value = strings.ToLower(value)
	for _, marker := range []string{
		"operator name",
		"operator id",
		"access tech",
		"access technology",
		"3gpp",
		"lte",
		"nr5g",
		"gsm",
		"umts",
		"imei",
		"equipment identifier",
		"sim path",
		"own numbers",
	} {
		if strings.Contains(value, marker) {
			return true
		}
	}
	if regexp.MustCompile(`(?:registration(?: state)?|state)\s*:\s*(?:home|roaming|registered|connected|enabled)`).MatchString(value) {
		return true
	}
	return false
}

func collectWifiSignalProc(iface string) (networkSnapshot, bool) {
	if runtime.GOOS != "linux" {
		return networkSnapshot{}, false
	}
	data, err := os.ReadFile("/proc/net/wireless")
	if err != nil {
		return networkSnapshot{}, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		name, rest, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if iface != "" && name != iface {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 3 {
			continue
		}
		level := parseFloat(strings.Trim(fields[2], "."))
		rssi := int(math.Round(level))
		if rssi > 0 {
			rssi -= 256
		}
		return networkSnapshot{
			NetworkType:  "wifi",
			NetworkIface: name,
			SignalDBM:    rssi,
			SignalPct:    signalPercentFromDBM(rssi),
			WifiRSSI:     rssi,
		}, true
	}
	return networkSnapshot{}, false
}

func collectWifiSignalIW(iface string) (networkSnapshot, bool) {
	if _, err := exec.LookPath("iw"); err != nil {
		return networkSnapshot{}, false
	}
	if iface == "" {
		if out, err := runCommandOutput(1200*time.Millisecond, "iw", "dev"); err == nil {
			if parsed := firstRegexSubmatch(out, `Interface\s+(\S+)`); parsed != "" {
				iface = parsed
			}
		}
	}
	if iface == "" {
		return networkSnapshot{}, false
	}
	snapshot := networkSnapshot{NetworkType: "wifi", NetworkIface: iface}
	if out, err := runCommandOutput(1200*time.Millisecond, "iw", "dev", iface, "link"); err == nil {
		snapshot.WifiSSID = normalizeWifiSSID(firstRegexSubmatch(out, `(?m)^\s*SSID:\s*(.+?)\s*$`))
		rssi := firstIntRegex(out, `(?i)signal:\s*(-?\d+)`)
		snapshot.SignalDBM = rssi
		snapshot.WifiRSSI = rssi
		snapshot.SignalPct = signalPercentFromDBM(rssi)
	}
	return snapshot, snapshot.SignalDBM != 0 || snapshot.WifiSSID != ""
}

func collectWifiSignalIWConfig(iface string) (networkSnapshot, bool) {
	if _, err := exec.LookPath("iwconfig"); err != nil {
		return networkSnapshot{}, false
	}
	args := []string{}
	if iface != "" {
		args = append(args, iface)
	}
	out, err := runCommandOutput(1200*time.Millisecond, "iwconfig", args...)
	if err != nil || strings.TrimSpace(out) == "" {
		return networkSnapshot{}, false
	}
	if iface == "" {
		iface = firstRegexSubmatch(out, `(?m)^(\S+)\s+IEEE`)
	}
	snapshot := networkSnapshot{NetworkType: "wifi", NetworkIface: iface}
	snapshot.WifiSSID = normalizeWifiSSID(firstRegexSubmatch(out, `ESSID:"([^"]*)"`))
	rssi := firstIntRegex(out, `(?i)Signal level[=:\s]+(-?\d+)`)
	if rssi != 0 {
		snapshot.SignalDBM = rssi
		snapshot.WifiRSSI = rssi
		snapshot.SignalPct = signalPercentFromDBM(rssi)
	}
	if snapshot.SignalPct == 0 {
		snapshot.SignalPct = firstIntRegex(out, `(?i)Link Quality[=:\s]+(\d+)\s*/\s*100`)
	}
	if snapshot.SignalPct == 0 {
		quality := firstIntRegex(out, `(?i)Link Quality[=:\s]+(\d+)\s*/\s*70`)
		if quality > 0 {
			snapshot.SignalPct = quality * 100 / 70
		}
	}
	return snapshot, snapshot.SignalDBM != 0 || snapshot.SignalPct != 0 || snapshot.WifiSSID != ""
}

func cellularDevicePath(iface string) string {
	if iface != "" {
		for _, candidate := range []string{"/dev/cdc-wdm" + trailingDigits(iface), "/dev/cdc-wdm0"} {
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	return "/dev/cdc-wdm0"
}

func trailingDigits(value string) string {
	i := len(value)
	for i > 0 && value[i-1] >= '0' && value[i-1] <= '9' {
		i--
	}
	if i == len(value) {
		return "0"
	}
	return value[i:]
}

func updateTrafficRates(traffic trafficSnapshot) (int64, int64) {
	if traffic.Interface == "" || traffic.SampleTime <= 0 {
		return 0, 0
	}
	networkQualityState.Lock()
	defer networkQualityState.Unlock()
	prev := networkQualityState.traffic
	networkQualityState.traffic = trafficRateState{
		Interface:  traffic.Interface,
		RXBytes:    traffic.RXBytes,
		TXBytes:    traffic.TXBytes,
		SampleTime: traffic.SampleTime,
		BootID:     traffic.BootID,
	}
	if prev.Interface != traffic.Interface || prev.SampleTime <= 0 {
		return 0, 0
	}
	if prev.BootID != "" && traffic.BootID != "" && prev.BootID != traffic.BootID {
		return 0, 0
	}
	elapsedMs := traffic.SampleTime - prev.SampleTime
	if elapsedMs <= 0 {
		return 0, 0
	}
	rxDelta := traffic.RXBytes - prev.RXBytes
	txDelta := traffic.TXBytes - prev.TXBytes
	if rxDelta < 0 || txDelta < 0 {
		return 0, 0
	}
	return bytesPerIntervalToBps(rxDelta, elapsedMs), bytesPerIntervalToBps(txDelta, elapsedMs)
}

func bytesPerIntervalToBps(bytesValue int64, elapsedMs int64) int64 {
	if bytesValue <= 0 || elapsedMs <= 0 {
		return 0
	}
	return bytesValue * 8 * 1000 / elapsedMs
}

func heartbeatProbeTarget(cfg clientConfig) string {
	base := strings.TrimSpace(cfg.API)
	if base == "" {
		return ""
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	parsed.Path = "/api/device/heartbeat"
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func (snapshot networkSnapshot) addTo(body map[string]any) {
	snapshot = snapshot.normalized()
	if snapshot.NetworkType != "" {
		body["networkType"] = snapshot.NetworkType
	}
	if snapshot.NetworkIface != "" {
		body["networkIface"] = snapshot.NetworkIface
	}
	if snapshot.SignalDBM != 0 {
		body["signalDbm"] = snapshot.SignalDBM
	}
	if snapshot.SignalPct > 0 {
		body["signalPct"] = snapshot.SignalPct
	}
	if snapshot.CellularRSRP != 0 {
		body["cellularRsrp"] = snapshot.CellularRSRP
	}
	if snapshot.CellularRSRQ != 0 {
		body["cellularRsrq"] = snapshot.CellularRSRQ
	}
	if snapshot.CellularSINR != 0 {
		body["cellularSinr"] = snapshot.CellularSINR
	}
	if snapshot.WifiSSID != "" {
		body["wifiSsid"] = snapshot.WifiSSID
	}
	if snapshot.WifiRSSI != 0 {
		body["wifiRssi"] = snapshot.WifiRSSI
	}
	if snapshot.PingTarget != "" {
		body["pingTarget"] = snapshot.PingTarget
	}
	if snapshot.PingLatencyMs > 0 {
		body["pingLatencyMs"] = snapshot.PingLatencyMs
	}
	if snapshot.PingLossPct > 0 {
		body["pingLossPct"] = snapshot.PingLossPct
	}
	if snapshot.RXRateBps > 0 {
		body["rxRateBps"] = snapshot.RXRateBps
	}
	if snapshot.TXRateBps > 0 {
		body["txRateBps"] = snapshot.TXRateBps
	}
}

func (snapshot networkSnapshot) logFields() string {
	snapshot = snapshot.normalized()
	if snapshot.NetworkType == "" && snapshot.NetworkIface == "" {
		return "unknown"
	}
	return fmt.Sprintf(
		"type=%s iface=%s signal=%ddBm/%d%% ping=%dms rxRate=%s/s txRate=%s/s",
		valueOrDash(snapshot.NetworkType),
		valueOrDash(snapshot.NetworkIface),
		snapshot.SignalDBM,
		snapshot.SignalPct,
		snapshot.PingLatencyMs,
		formatBytes(snapshot.RXRateBps/8),
		formatBytes(snapshot.TXRateBps/8),
	)
}

func (snapshot networkSnapshot) normalized() networkSnapshot {
	snapshot.NetworkType = normalizeNetworkType(snapshot.NetworkType)
	snapshot.NetworkIface = strings.TrimSpace(snapshot.NetworkIface)
	snapshot.WifiSSID = normalizeWifiSSID(snapshot.WifiSSID)
	snapshot.PingTarget = strings.TrimSpace(snapshot.PingTarget)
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

func inferNetworkType(iface string) string {
	iface = strings.ToLower(strings.TrimSpace(iface))
	switch {
	case iface == "":
		return ""
	case isCellularTrafficInterface(iface):
		return "cellular"
	case isWifiInterface(iface):
		return "wifi"
	case strings.HasPrefix(iface, "eth") || strings.HasPrefix(iface, "en"):
		return "ethernet"
	default:
		return "unknown"
	}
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

func isWifiInterface(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(name, "wl") || strings.HasPrefix(name, "wlan") || strings.Contains(name, "wifi")
}

func defaultInterfaceHasWirelessCapabilities(name string) bool {
	name = strings.TrimSpace(name)
	if runtime.GOOS != "linux" || name == "" {
		return true
	}
	base := filepath.Join("/sys/class/net", name)
	for _, path := range []string{filepath.Join(base, "wireless"), filepath.Join(base, "phy80211")} {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	if data, err := os.ReadFile(filepath.Join(base, "uevent")); err == nil {
		return strings.Contains(strings.ToLower(string(data)), "devtype=wlan")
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

func runCommandOutput(timeout time.Duration, name string, args ...string) (string, error) {
	if timeout <= 0 {
		timeout = time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func firstRegexSubmatch(value string, pattern string) string {
	matches := regexp.MustCompile(pattern).FindStringSubmatch(value)
	if len(matches) < 2 {
		return ""
	}
	return strings.TrimSpace(matches[1])
}

func firstIntRegex(value string, pattern string) int {
	match := firstRegexSubmatch(value, pattern)
	if match == "" {
		return 0
	}
	parsed, _ := strconv.Atoi(strings.TrimSpace(match))
	return parsed
}

func parseFloat(value string) float64 {
	parsed, _ := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return parsed
}
