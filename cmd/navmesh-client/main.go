package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"navmesh-go/tunnel"
)

const (
	clientVersion          = "v0.0.8"
	clientTransportAuto    = "auto"
	defaultTCPDataChannels = 8
)

type clientConfig struct {
	Server         string
	Port           int
	API            string
	Token          string
	DeviceToken    string
	StateFile      string
	DeviceGuid     string
	Sncode         string
	DeviceType     string
	Alias          string
	Remark         string
	SSHPort        int
	WebPort        int
	WebDomain      string
	Hostname       string
	HostIP         string
	WanIP          string
	LocalHost      string
	SkipRegister   bool
	InsecureQUIC   bool
	TCPTLS         bool
	TCPMux         bool
	TLSCA          string
	TLSCertPin     string
	TLSServerName  string
	Transport      string
	DataChannels   int
	ReconnectWait  time.Duration
	ReconnectMax   time.Duration
	Heartbeat      time.Duration
	Telemetry      time.Duration
	HeartbeatFail  int
	RequestTimeout time.Duration
	ServiceName    string
	TrafficIface   string
}

type registerResponse struct {
	Code int `json:"code"`
	Data struct {
		Device struct {
			Guid       string `json:"guid"`
			Sncode     string `json:"sncode"`
			DeviceType string `json:"deviceType"`
			Alias      string `json:"alias"`
			Remark     string `json:"remark"`
		} `json:"device"`
		DeviceToken struct {
			Token string `json:"token"`
			Item  struct {
				Guid string `json:"guid"`
			} `json:"item"`
		} `json:"deviceToken"`
		SSH struct {
			Alias struct {
				Domain       string `json:"domain"`
				EntrypointIP string `json:"entrypointIp"`
			} `json:"alias"`
			EntrypointIP string `json:"entrypointIp"`
			Ready        bool   `json:"ready"`
		} `json:"ssh"`
	} `json:"data"`
	Msg string `json:"msg"`
}

type apiResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Guid       string                   `json:"guid"`
		Sncode     string                   `json:"sncode"`
		DeviceType string                   `json:"deviceType"`
		Alias      string                   `json:"alias"`
		Remark     string                   `json:"remark"`
		Upgrade    *clientUpgradeCommand    `json:"upgrade"`
		VPNRestart *clientVPNRestartCommand `json:"vpnRestart"`
	} `json:"data"`
}
type clientVPNRestartCommand struct {
	RequestedAt int64  `json:"requestedAt"`
	Message     string `json:"message"`
}

type clientState struct {
	Sncode      string `json:"sncode"`
	DeviceType  string `json:"deviceType"`
	DeviceGuid  string `json:"deviceGuid"`
	DeviceToken string `json:"deviceToken"`
	TokenGuid   string `json:"tokenGuid"`
	Alias       string `json:"alias"`
	Remark      string `json:"remark"`
	UpdateTime  int64  `json:"updateTime"`
}

func main() {
	cfg := parseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil {
		log.Fatalf("navmesh-client stopped: %v", err)
	}
}

func parseFlags() clientConfig {
	hostname, _ := os.Hostname()
	cfg := clientConfig{}
	showVersion := false
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		_, _ = fmt.Fprintf(out, "NavMesh 设备侧客户端 %s\n\n", clientVersion)
		_, _ = fmt.Fprintln(out, "用法:")
		_, _ = fmt.Fprintln(out, "  navmesh-client [参数]")
		_, _ = fmt.Fprintln(out)
		_, _ = fmt.Fprintln(out, "参数:")
		flag.PrintDefaults()
		_, _ = fmt.Fprintln(out)
		_, _ = fmt.Fprintln(out, "示例:")
		_, _ = fmt.Fprintln(out, "  navmesh-client -server tunnel.navfirst.com -port 3008 -token navfirst@2020")
	}
	flag.StringVar(&cfg.Server, "server", "navmesh.navfirst.com", "NavMesh 隧道服务器地址")
	flag.IntVar(&cfg.Port, "port", 3008, "NavMesh 隧道服务器 UDP 端口")
	flag.StringVar(&cfg.API, "api", "https://navmesh.navfirst.com", "NavMesh 管理 API 基础地址，默认 http://<server>:3007")
	flag.StringVar(&cfg.Token, "token", "navfirst@2020", "首次注册令牌；注册成功后客户端会保存并改用设备独立 Token")
	flag.StringVar(&cfg.DeviceToken, "deviceToken", "", "设备独立 Token；状态文件丢失时可由管理端重新生成后填入")
	flag.StringVar(&cfg.StateFile, "stateFile", "", "客户端状态文件路径，默认 navmesh-client 同级目录 navmesh-client.json")
	flag.StringVar(&cfg.Sncode, "sncode", "", "设备 SN 编码，全局唯一")
	flag.StringVar(&cfg.DeviceType, "type", "ssh", "设备类型，默认 ssh；注册后可在管理端修改")
	flag.StringVar(&cfg.Alias, "alias", "", "设备别名，默认由服务端使用 sncode")
	flag.StringVar(&cfg.Remark, "remark", "", "设备备注")
	flag.IntVar(&cfg.SSHPort, "sshPort", 22, "本机 SSH 服务端口")
	flag.IntVar(&cfg.WebPort, "webPort", 0, "本机 Web 服务端口，0 表示不启用")
	flag.StringVar(&cfg.WebDomain, "webDomain", "", "外部 Web 映射域名")
	flag.StringVar(&cfg.Hostname, "hostname", hostname, "上报的主机名")
	flag.StringVar(&cfg.HostIP, "hostIp", "", "上报的主机IP，默认自动探测")
	flag.StringVar(&cfg.WanIP, "wanIp", "", "上报的外网IP，默认自动探测")
	flag.StringVar(&cfg.LocalHost, "localHost", "127.0.0.1", "服务端请求回环目标时使用的本机地址")
	flag.StringVar(&cfg.TrafficIface, "trafficIface", "auto", "4G流量统计网卡：auto 自动识别，none 禁用，也可指定 ppp0/wwan0")
	flag.BoolVar(&cfg.SkipRegister, "skipRegister", false, "跳过HTTP设备注册，直接建立隧道")
	flag.BoolVar(&cfg.InsecureQUIC, "insecure", true, "跳过隧道服务端证书校验（未配置 -tlsCA 或 -tlsCertPin 时生效）")
	flag.BoolVar(&cfg.TCPTLS, "tcpTLS", true, "TCP 降级隧道启用 TLS 加密")
	flag.BoolVar(&cfg.TCPMux, "tcpMux", true, "TCP 降级隧道启用单连接流多路复用（旧服务端自动回退连接池）")
	flag.StringVar(&cfg.TLSCA, "tlsCA", "", "隧道服务端自定义 CA 证书路径（PEM）")
	flag.StringVar(&cfg.TLSCertPin, "tlsCertPin", "", "隧道服务端证书 SHA-256 指纹（启用证书固定校验）")
	flag.StringVar(&cfg.TLSServerName, "tlsServerName", "", "隧道 TLS SNI/校验主机名，默认使用 -server")
	flag.StringVar(&cfg.Transport, "transport", clientTransportAuto, "隧道传输协议：auto、quic 或 tcp")
	flag.IntVar(&cfg.DataChannels, "dataChannels", defaultTCPDataChannels, "TCP 隧道数据连接池大小")
	flag.BoolVar(&showVersion, "v", false, "查看当前客户端版本")
	flag.DurationVar(&cfg.ReconnectWait, "reconnectWait", 5*time.Second, "首次重连等待时间")
	flag.DurationVar(&cfg.ReconnectMax, "reconnectMax", 60*time.Second, "指数退避最大重连等待时间")
	flag.DurationVar(&cfg.Heartbeat, "heartbeat", 30*time.Second, "QUIC 和 HTTP 心跳间隔")
	flag.DurationVar(&cfg.Telemetry, "telemetry", defaultHeartbeatTelemetryInterval, "系统、网络和流量指标采集间隔")
	flag.IntVar(&cfg.HeartbeatFail, "heartbeatFail", 3, "连续心跳失败多少次后主动断开并重连")
	flag.DurationVar(&cfg.RequestTimeout, "requestTimeout", 10*time.Second, "HTTP 请求和本地端口连接超时时间")
	flag.StringVar(&cfg.ServiceName, "serviceName", "navmesh-client", "systemd 服务名称，用于客户端在线升级后重启")
	flag.Parse()
	if showVersion {
		_, _ = fmt.Fprintln(flag.CommandLine.Output(), clientVersion)
		os.Exit(0)
	}

	cfg.Server = strings.TrimSpace(cfg.Server)
	cfg.API = strings.TrimRight(strings.TrimSpace(cfg.API), "/")
	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.DeviceToken = strings.TrimSpace(cfg.DeviceToken)
	cfg.TrafficIface = strings.TrimSpace(cfg.TrafficIface)
	cfg.TLSCA = strings.TrimSpace(cfg.TLSCA)
	cfg.TLSCertPin = tunnel.NormalizeCertPin(cfg.TLSCertPin)
	cfg.TLSServerName = strings.TrimSpace(cfg.TLSServerName)
	if cfg.TLSServerName == "" {
		cfg.TLSServerName = cfg.Server
	}
	if cfg.API == "" {
		cfg.API = "http://" + net.JoinHostPort(cfg.Server, "3007")
	}
	if cfg.StateFile == "" {
		cfg.StateFile = defaultStateFile()
	}
	if cfg.HostIP == "" {
		cfg.HostIP = detectOutboundIP()
	}
	cfg.WanIP = normalizeIPv4(cfg.WanIP)
	if cfg.WanIP == "" {
		cfg.WanIP = detectPublicIP(3 * time.Second)
	}
	if cfg.ReconnectWait <= 0 {
		cfg.ReconnectWait = 5 * time.Second
	}
	if cfg.ReconnectMax < cfg.ReconnectWait {
		cfg.ReconnectMax = cfg.ReconnectWait
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = 30 * time.Second
	}
	if cfg.Telemetry <= 0 {
		cfg.Telemetry = defaultHeartbeatTelemetryInterval
	}
	if cfg.HeartbeatFail <= 0 {
		cfg.HeartbeatFail = 3
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 10 * time.Second
	}
	cfg.Transport = normalizeTransport(cfg.Transport)
	if cfg.DataChannels <= 0 {
		cfg.DataChannels = defaultTCPDataChannels
	}
	return cfg
}

func normalizeTransport(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", clientTransportAuto:
		return clientTransportAuto
	case tunnel.TransportQUIC:
		return tunnel.TransportQUIC
	case tunnel.TransportTCP:
		return tunnel.TransportTCP
	default:
		return clientTransportAuto
	}
}

func run(ctx context.Context, cfg clientConfig) error {
	if cfg.Token == "" {
		return fmt.Errorf("token required")
	}
	state, err := loadClientState(cfg.StateFile)
	if err != nil {
		log.Printf("load client state failed path=%s err=%v", cfg.StateFile, err)
	}
	if cfg.Sncode == "" {
		cfg.Sncode = strings.TrimSpace(state.Sncode)
	}
	if cfg.Sncode == "" {
		cfg.Sncode = generateSncode(cfg.Hostname)
	}
	if cfg.DeviceType == "" {
		cfg.DeviceType = strings.TrimSpace(state.DeviceType)
	}
	if cfg.DeviceType == "" {
		cfg.DeviceType = "ssh"
	}
	if cfg.DeviceGuid == "" {
		cfg.DeviceGuid = strings.TrimSpace(state.DeviceGuid)
	}
	if cfg.DeviceToken == "" && state.DeviceToken != "" {
		cfg.DeviceToken = state.DeviceToken
		log.Printf("loaded device token state path=%s sncode=%s", cfg.StateFile, cfg.Sncode)
	} else if cfg.DeviceToken != "" {
		log.Printf("using device token from command line sncode=%s stateFile=%s", cfg.Sncode, cfg.StateFile)
	}
	if cfg.Alias == "" && strings.TrimSpace(state.Alias) != "" {
		cfg.Alias = strings.TrimSpace(state.Alias)
	}
	if cfg.Remark == "" && strings.TrimSpace(state.Remark) != "" {
		cfg.Remark = strings.TrimSpace(state.Remark)
	}
	if strings.TrimSpace(state.Sncode) == "" {
		_ = saveClientState(cfg.StateFile, clientState{
			Sncode:      cfg.Sncode,
			DeviceType:  cfg.DeviceType,
			DeviceGuid:  cfg.DeviceGuid,
			DeviceToken: cfg.DeviceToken,
			Alias:       cfg.Alias,
			Remark:      cfg.Remark,
			UpdateTime:  time.Now().UnixMilli(),
		})
	}
	snapshot := collectSystemSnapshot()
	log.Printf(
		"navmesh-client starting version=%s sncode=%s type=%s guid=%s server=%s port=%d api=%s hostname=%s hostIp=%s wanIp=%s os=%s osVersion=%s kernel=%s arch=%s memoryTotal=%d diskTotal=%d sshPort=%d webPort=%d heartbeat=%s transport=%s dataChannels=%d stateFile=%s skipRegister=%t",
		clientVersion,
		cfg.Sncode,
		cfg.DeviceType,
		cfg.DeviceGuid,
		cfg.Server,
		cfg.Port,
		cfg.API,
		cfg.Hostname,
		cfg.HostIP,
		cfg.WanIP,
		snapshot.OS,
		snapshot.OSVersion,
		snapshot.Kernel,
		snapshot.Arch,
		snapshot.MemoryTotal,
		snapshot.DiskTotal,
		cfg.SSHPort,
		cfg.WebPort,
		cfg.Heartbeat,
		cfg.Transport,
		cfg.DataChannels,
		cfg.StateFile,
		cfg.SkipRegister,
	)
	failures := 0
	for {
		if !cfg.SkipRegister {
			nextCfg, err := registerDevice(ctx, cfg)
			if err != nil {
				if shouldRetryWithRegisterToken(err, cfg) {
					log.Printf("device token rejected, retrying register with default token: %v", err)
					cfg.DeviceToken = ""
					_ = saveClientState(cfg.StateFile, clientState{
						Sncode:     cfg.Sncode,
						DeviceType: cfg.DeviceType,
						DeviceGuid: cfg.DeviceGuid,
						Alias:      cfg.Alias,
						Remark:     cfg.Remark,
						UpdateTime: time.Now().UnixMilli(),
					})
					continue
				}
				log.Printf("register device failed: %v", err)
				failures++
				if err := waitReconnect(ctx, cfg, failures); err != nil {
					return err
				}
				continue
			}
			cfg = nextCfg
		}
		if strings.TrimSpace(cfg.DeviceToken) == "" {
			log.Printf("device registered and waiting for activation sncode=%s", cfg.Sncode)
			if err := waitActivationPoll(ctx, cfg); err != nil {
				return err
			}
			continue
		}
		failures = 0
		if err := connectAndServe(ctx, cfg); err != nil {
			log.Printf("tunnel disconnected: %v", err)
			if errors.Is(err, errVPNRestartRequested) {
				failures = 0
				continue
			}
		}
		failures++
		if err := waitReconnect(ctx, cfg, failures); err != nil {
			return err
		}
	}
}

func shouldRetryWithRegisterToken(err error, cfg clientConfig) bool {
	if err == nil || strings.TrimSpace(cfg.DeviceToken) == "" {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "invalid register token") ||
		strings.Contains(msg, "invalid device token") ||
		strings.Contains(msg, "device not found")
}

func waitActivationPoll(ctx context.Context, cfg clientConfig) error {
	delay := cfg.ReconnectWait
	if delay <= 0 || delay > 5*time.Second {
		delay = 5 * time.Second
	}
	log.Printf("activation poll scheduled in %s sncode=%s", delay, cfg.Sncode)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func waitReconnect(ctx context.Context, cfg clientConfig, failures int) error {
	delay := backoffDelay(cfg, failures)
	log.Printf("reconnect scheduled in %s failures=%d", delay, failures)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func backoffDelay(cfg clientConfig, failures int) time.Duration {
	if failures <= 1 {
		return cfg.ReconnectWait
	}
	delay := cfg.ReconnectWait
	for i := 1; i < failures; i++ {
		delay *= 2
		if delay >= cfg.ReconnectMax {
			return cfg.ReconnectMax
		}
	}
	return delay
}

func registerDevice(ctx context.Context, cfg clientConfig) (clientConfig, error) {
	snapshot := collectSystemSnapshot()
	traffic := collectTrafficSnapshot(cfg.TrafficIface)
	network := collectNetworkSnapshot(ctx, cfg, traffic)
	log.Printf(
		"registering device api=%s sncode=%s type=%s alias=%s hostname=%s hostIp=%s wanIp=%s os=%s kernel=%s memoryUsed=%d diskUsed=%d sshPort=%d webPort=%d auth=%s traffic=%s network=%s",
		cfg.API,
		cfg.Sncode,
		cfg.DeviceType,
		cfg.Alias,
		cfg.Hostname,
		cfg.HostIP,
		cfg.WanIP,
		snapshot.OS,
		snapshot.Kernel,
		snapshot.MemoryUsed,
		snapshot.DiskUsed,
		cfg.SSHPort,
		cfg.WebPort,
		cfg.authMode(),
		traffic.logFields(),
		network.logFields(),
	)
	body := map[string]any{
		"token":         cfg.authToken(),
		"guid":          cfg.DeviceGuid,
		"sncode":        cfg.Sncode,
		"type":          cfg.DeviceType,
		"alias":         cfg.Alias,
		"remark":        cfg.Remark,
		"hostname":      cfg.Hostname,
		"hostIp":        cfg.HostIP,
		"wanIp":         cfg.WanIP,
		"clientVersion": clientVersion,
		"sshPort":       cfg.SSHPort,
		"webPort":       cfg.WebPort,
		"webDomain":     cfg.WebDomain,
	}
	snapshot.addTo(body)
	traffic.addTo(body)
	network.addTo(body)
	data, _ := json.Marshal(body)
	reqCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.API+"/api/device/register", bytes.NewReader(data))
	if err != nil {
		return cfg, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return cfg, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return cfg, fmt.Errorf("register status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var result registerResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return cfg, err
	}
	if result.Code != 200 {
		return cfg, fmt.Errorf("%s", result.Msg)
	}
	if result.Data.DeviceToken.Token != "" {
		cfg.DeviceToken = result.Data.DeviceToken.Token
	}
	if result.Data.Device.Guid != "" {
		cfg.DeviceGuid = result.Data.Device.Guid
	}
	if result.Data.Device.Sncode != "" {
		cfg.Sncode = result.Data.Device.Sncode
	}
	if result.Data.Device.DeviceType != "" {
		cfg.DeviceType = result.Data.Device.DeviceType
	}
	if result.Data.Device.Alias != "" {
		cfg.Alias = result.Data.Device.Alias
	}
	cfg.Remark = result.Data.Device.Remark
	state := clientState{
		Sncode:      cfg.Sncode,
		DeviceType:  cfg.DeviceType,
		DeviceGuid:  cfg.DeviceGuid,
		DeviceToken: cfg.DeviceToken,
		TokenGuid:   result.Data.DeviceToken.Item.Guid,
		Alias:       cfg.Alias,
		Remark:      cfg.Remark,
		UpdateTime:  time.Now().UnixMilli(),
	}
	if err := saveClientState(cfg.StateFile, state); err != nil {
		log.Printf("save client state failed path=%s err=%v", cfg.StateFile, err)
	} else {
		log.Printf("saved device state path=%s sncode=%s alias=%s", cfg.StateFile, cfg.Sncode, cfg.Alias)
	}
	if result.Data.SSH.Alias.Domain != "" {
		log.Printf("registered device sncode=%s guid=%s ssh=%s ready=%t entrypoint=%s", cfg.Sncode, result.Data.Device.Guid, result.Data.SSH.Alias.Domain, result.Data.SSH.Ready, result.Data.SSH.EntrypointIP)
	} else {
		log.Printf("registered device sncode=%s guid=%s", cfg.Sncode, result.Data.Device.Guid)
	}
	return cfg, nil
}
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (cfg clientConfig) authToken() string {
	if strings.TrimSpace(cfg.DeviceToken) != "" {
		return strings.TrimSpace(cfg.DeviceToken)
	}
	return strings.TrimSpace(cfg.Token)
}

func (cfg clientConfig) authMode() string {
	if strings.TrimSpace(cfg.DeviceToken) != "" {
		return "device-token"
	}
	return "register-token"
}
func detectOutboundIP() string {
	conn, err := net.DialTimeout("udp", "8.8.8.8:80", time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return addr.IP.String()
	}
	return ""
}

func detectPublicIP(timeout time.Duration) string {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp4", address)
	}
	defer transport.CloseIdleConnections()
	client := http.Client{Timeout: timeout, Transport: transport}
	for _, endpoint := range []string{
		"https://api4.ipify.org",
		"https://ifconfig.me/ip",
		"https://ipv4.icanhazip.com",
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 128))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode >= 300 {
			continue
		}
		if ip := normalizeIPv4(string(data)); isPublicIPv4(ip) {
			return ip
		}
	}
	return ""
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

func isPublicIPv4(value string) bool {
	ip := net.ParseIP(strings.TrimSpace(value))
	return ip != nil && ip.To4() != nil && isPublicIP(value)
}

func isPublicIP(value string) bool {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil {
		return false
	}
	return ip.IsGlobalUnicast() &&
		!ip.IsPrivate() &&
		!ip.IsLoopback() &&
		!ip.IsUnspecified() &&
		!ip.IsLinkLocalUnicast() &&
		!ip.IsLinkLocalMulticast() &&
		!ip.IsMulticast()
}

func defaultStateFile() string {
	dir, err := executableDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "navmesh-client.json")
}

func executableDir() (string, error) {
	execPath, err := os.Executable()
	if err == nil {
		if resolvedPath, resolveErr := filepath.EvalSymlinks(execPath); resolveErr == nil {
			execPath = resolvedPath
		}
		return filepath.Dir(execPath), nil
	}
	return os.Getwd()
}

func generateSncode(hostname string) string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return "nmc-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	prefix := strings.ToLower(strings.TrimSpace(hostname))
	prefix = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, prefix)
	prefix = strings.Trim(prefix, "-")
	if prefix == "" {
		prefix = "device"
	}
	if len(prefix) > 24 {
		prefix = prefix[:24]
	}
	return "nmc-" + prefix + "-" + hex.EncodeToString(buf)
}

func loadClientState(path string) (clientState, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return clientState{}, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return clientState{}, nil
	}
	if err != nil {
		return clientState{}, err
	}
	var state clientState
	if err := json.Unmarshal(data, &state); err != nil {
		return clientState{}, err
	}
	return state, nil
}

func saveClientState(path string, state clientState) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}
