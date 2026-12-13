package services

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"

	"navmesh-go/domains"
	"navmesh-go/utils"

	commonDomains "github.com/wfu-work/nav-common-go-lib/domains"
	"github.com/wfu-work/nav-common-go-lib/global"
	commonServices "github.com/wfu-work/nav-common-go-lib/services"
	commonUtils "github.com/wfu-work/nav-common-go-lib/utils"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type DeviceService struct {
	commonServices.CrudService[domains.Device]
}

func (s DeviceService) WithDB(db *gorm.DB) DeviceService {
	s.CrudService = *s.CrudService.WithDB(db)
	return s
}

type RegisterDeviceRequest struct {
	Token             string  `json:"token"`
	Guid              string  `json:"guid"`
	SnCode            string  `json:"sncode"`
	DeviceType        string  `json:"type"`
	Alias             string  `json:"alias"`
	Remark            string  `json:"remark"`
	Hostname          string  `json:"hostname"`
	HostIP            string  `json:"hostIp"`
	WanIP             string  `json:"wanIp"`
	ClientVersion     string  `json:"clientVersion"`
	OS                string  `json:"os"`
	OSVersion         string  `json:"osVersion"`
	Kernel            string  `json:"kernel"`
	Arch              string  `json:"arch"`
	MemoryTotal       int64   `json:"memoryTotal"`
	MemoryUsed        int64   `json:"memoryUsed"`
	MemoryFree        int64   `json:"memoryFree"`
	DiskTotal         int64   `json:"diskTotal"`
	DiskUsed          int64   `json:"diskUsed"`
	DiskFree          int64   `json:"diskFree"`
	DiskUsedPct       float64 `json:"diskUsedPct"`
	NetworkType       string  `json:"networkType"`
	NetworkIface      string  `json:"networkIface"`
	SignalDBM         int     `json:"signalDbm"`
	SignalPct         int     `json:"signalPct"`
	CellularRSRP      int     `json:"cellularRsrp"`
	CellularRSRQ      int     `json:"cellularRsrq"`
	CellularSINR      int     `json:"cellularSinr"`
	WifiSSID          string  `json:"wifiSsid"`
	WifiRSSI          int     `json:"wifiRssi"`
	PingTarget        string  `json:"pingTarget"`
	PingLatencyMs     int64   `json:"pingLatencyMs"`
	PingLossPct       float64 `json:"pingLossPct"`
	RXRateBps         int64   `json:"rxRateBps"`
	TXRateBps         int64   `json:"txRateBps"`
	TrafficIface      string  `json:"trafficIface"`
	TrafficRXBytes    int64   `json:"trafficRxBytes"`
	TrafficTXBytes    int64   `json:"trafficTxBytes"`
	TrafficSampleTime int64   `json:"trafficSampleTime"`
	TrafficBootID     string  `json:"trafficBootId"`
	SSHPort           int     `json:"sshPort"`
	WebPort           int     `json:"webPort"`
	WebDomain         string  `json:"webDomain"`
	GroupGuid         string  `json:"groupGuid"`
	Tags              string  `json:"tags"`
}

type HeartbeatRequest struct {
	Token             string  `json:"token"`
	SnCode            string  `json:"sncode"`
	Guid              string  `json:"guid"`
	HostIP            string  `json:"hostIp"`
	WanIP             string  `json:"wanIp"`
	Hostname          string  `json:"hostname"`
	ClientVersion     string  `json:"clientVersion"`
	OS                string  `json:"os"`
	OSVersion         string  `json:"osVersion"`
	Kernel            string  `json:"kernel"`
	Arch              string  `json:"arch"`
	MemoryTotal       int64   `json:"memoryTotal"`
	MemoryUsed        int64   `json:"memoryUsed"`
	MemoryFree        int64   `json:"memoryFree"`
	DiskTotal         int64   `json:"diskTotal"`
	DiskUsed          int64   `json:"diskUsed"`
	DiskFree          int64   `json:"diskFree"`
	DiskUsedPct       float64 `json:"diskUsedPct"`
	NetworkType       string  `json:"networkType"`
	NetworkIface      string  `json:"networkIface"`
	SignalDBM         int     `json:"signalDbm"`
	SignalPct         int     `json:"signalPct"`
	CellularRSRP      int     `json:"cellularRsrp"`
	CellularRSRQ      int     `json:"cellularRsrq"`
	CellularSINR      int     `json:"cellularSinr"`
	WifiSSID          string  `json:"wifiSsid"`
	WifiRSSI          int     `json:"wifiRssi"`
	PingTarget        string  `json:"pingTarget"`
	PingLatencyMs     int64   `json:"pingLatencyMs"`
	PingLossPct       float64 `json:"pingLossPct"`
	RXRateBps         int64   `json:"rxRateBps"`
	TXRateBps         int64   `json:"txRateBps"`
	TrafficIface      string  `json:"trafficIface"`
	TrafficRXBytes    int64   `json:"trafficRxBytes"`
	TrafficTXBytes    int64   `json:"trafficTxBytes"`
	TrafficSampleTime int64   `json:"trafficSampleTime"`
	TrafficBootID     string  `json:"trafficBootId"`
}

type UpdateDeviceProfileRequest struct {
	SnCode     string `json:"sncode"`
	DeviceType string `json:"type"`
	Alias      string `json:"alias"`
	Remark     string `json:"remark"`
}

type DeviceStats struct {
	Total      int64 `json:"total"`
	Registered int64 `json:"registered"`
	Online     int64 `json:"online"`
	Offline    int64 `json:"offline"`
	Disabled   int64 `json:"disabled"`
}

type DeviceVPNRestartCommand struct {
	RequestedAt int64  `json:"requestedAt"`
	Message     string `json:"message"`
}

type DeviceDetailDevice struct {
	domains.Device
	WebDomains []string `json:"webDomains"`
}

type DeviceDetailResult struct {
	Device DeviceDetailDevice    `json:"device"`
	Tokens []domains.DeviceToken `json:"tokens"`
}

type DeviceRegisterResult struct {
	Device      domains.Device        `json:"device"`
	TypeDefault domains.DeviceGroup   `json:"typeDefault"`
	PublicHost  string                `json:"publicHost"`
	DeviceToken *DeviceTokenResult    `json:"deviceToken,omitempty"`
	SSH         *DeviceSSHAliasResult `json:"ssh,omitempty"`
}

func (s DeviceService) Register(req RegisterDeviceRequest, sourceIP string) (*DeviceRegisterResult, error) {
	req = normalizeRegisterRequest(req)
	sourceIP = normalizeIP(sourceIP)
	if req.Token == "" {
		return nil, errors.New("token required")
	}
	now := domains.NowMilli()
	var device domains.Device
	query := s.DB().Unscoped()
	if req.Guid != "" {
		query = query.Where("guid = ?", req.Guid)
	} else if req.SnCode != "" {
		query = query.Where("sn_code = ?", req.SnCode)
	} else {
		return nil, errors.New("sncode or guid required")
	}
	err := query.First(&device).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	isNewDevice := errors.Is(err, gorm.ErrRecordNotFound)
	if isNewDevice && req.SnCode == "" {
		return nil, errors.New("sncode required")
	}
	deviceType := req.DeviceType
	if !isNewDevice && strings.TrimSpace(device.DeviceType) != "" {
		deviceType = device.DeviceType
	}
	if deviceType == "" {
		deviceType = "ssh"
	}
	typeDefault, err := ServiceGroupApp.GroupService.GetEnabled(deviceType)
	if err != nil {
		return nil, errors.New("unsupported device group")
	}
	req.DeviceType = typeDefault.Key
	req.GroupGuid = typeDefault.Key
	if isNewDevice && req.Token != registerToken() {
		return nil, errors.New("device not found")
	}
	isDeletedDevice := !isNewDevice && device.DeletedTime.Valid
	isBootstrapToken, err := s.validateRegisterToken(req.Token, req.SnCode, &device, isNewDevice)
	if err != nil {
		return nil, err
	}
	if isNewDevice || isDeletedDevice {
		if err := ensureAliasAvailable(req.Alias, ""); err != nil {
			return nil, err
		}
	}
	if isNewDevice {
		device = domains.Device{
			BaseDataEntity: commonDomains.BaseDataEntity{CreateTime: now},
			Sncode:         req.SnCode,
			Alias:          req.Alias,
			Remark:         req.Remark,
		}
	}

	if isNewDevice || isDeletedDevice || strings.TrimSpace(device.DeviceType) == "" {
		device.DeviceType = req.DeviceType
		device.GroupGuid = req.GroupGuid
	}
	if isNewDevice || isDeletedDevice {
		device.Sncode = req.SnCode
		device.Alias = req.Alias
		device.Remark = req.Remark
		device.DeletedTime.Valid = false
	}
	device.Hostname = req.Hostname
	device.HostIP = req.HostIP
	if wanIP := resolveDeviceWanIP(req.WanIP, sourceIP); wanIP != "" || normalizeIPv4(device.WanIP) == "" {
		device.WanIP = wanIP
		if wanIP == "" {
			device.Location = ""
		}
	}
	if location := resolveDeviceLocation(device.WanIP); location != "" {
		device.Location = location
	}
	device.ClientVersion = req.ClientVersion
	device.OS = req.OS
	device.OSVersion = req.OSVersion
	device.Kernel = req.Kernel
	device.Arch = req.Arch
	device.MemoryTotal = req.MemoryTotal
	device.MemoryUsed = req.MemoryUsed
	device.MemoryFree = req.MemoryFree
	device.DiskTotal = req.DiskTotal
	device.DiskUsed = req.DiskUsed
	device.DiskFree = req.DiskFree
	device.DiskUsedPct = req.DiskUsedPct
	applyNetworkSnapshotToDevice(&device, networkSnapshotFromRegister(req))
	if hasRegisterMetrics(req) {
		device.LastMetricAt = now
	}
	device.SourceIP = sourceIP
	device.SSHPort = req.SSHPort
	device.WebPort = req.WebPort
	device.WebDomain = req.WebDomain
	device.Tags = normalizeTags(req.Tags)
	if isBootstrapToken && (isNewDevice || isDeletedDevice || !s.tokenService().HasEnabled(device.Guid)) {
		device.Status = domains.DeviceStatusRegistered
	} else if !isBootstrapToken {
		device.Status = domains.DeviceStatusOnline
		device.LastSeenTime = now
	}
	device.UpdateTime = now

	if err := s.DB().Save(&device).Error; err != nil {
		return nil, err
	}
	sshAlias, err := ServiceGroupApp.SSHService.EnsureDeviceAlias(device)
	if err != nil {
		return nil, err
	}
	var issuedToken *DeviceTokenResult
	if isBootstrapToken {
		if device.Status != domains.DeviceStatusRegistered {
			issuedToken, _ = s.tokenService().EnabledTokenResult(device.Guid)
		}
	}
	if !isBootstrapToken {
		if err := s.recordHeartbeat(device.Guid, sourceIP, req.HostIP, device.WanIP, device.Location, networkSnapshotFromRegister(req), now); err != nil {
			return nil, err
		}
		if err := ServiceGroupApp.DeviceTrafficService.WithDB(s.DB()).RecordHeartbeatSample(device.Guid, HeartbeatRequest{
			TrafficIface:      req.TrafficIface,
			TrafficRXBytes:    req.TrafficRXBytes,
			TrafficTXBytes:    req.TrafficTXBytes,
			TrafficSampleTime: req.TrafficSampleTime,
			TrafficBootID:     req.TrafficBootID,
		}, now); err != nil {
			global.NAV_LOG.Warn("record device traffic register sample failed", zap.String("deviceGuid", device.Guid), zap.Error(err))
		}
	}

	return &DeviceRegisterResult{
		Device:      device,
		TypeDefault: *typeDefault,
		PublicHost:  publicHost(req.SnCode, req.WebDomain),
		DeviceToken: issuedToken,
		SSH:         sshAlias,
	}, nil
}

func (s DeviceService) Heartbeat(req HeartbeatRequest, sourceIP string) (*domains.Device, error) {
	sourceIP = normalizeIP(sourceIP)
	req.SnCode = strings.TrimSpace(req.SnCode)
	req.Guid = strings.TrimSpace(req.Guid)
	token := strings.TrimSpace(utils.FirstNonEmpty(req.Token, ""))
	if token == "" {
		return nil, errors.New("token required")
	}
	var device domains.Device
	query := s.DB()
	if req.Guid != "" {
		query = query.Where("guid = ?", req.Guid)
	} else if req.SnCode != "" {
		query = query.Where("sn_code = ?", req.SnCode)
	} else {
		return nil, errors.New("guid or sncode required")
	}
	if err := query.First(&device).Error; err != nil {
		return nil, errors.New("device not found")
	}
	if err := s.tokenService().Validate(device.Guid, token); err != nil {
		return nil, err
	}
	if err := ensureDeviceGroupEnabled(device.DeviceType); err != nil {
		return nil, err
	}
	if device.Status == domains.DeviceStatusRegistered {
		return nil, errors.New("device not activated")
	}
	if device.Status == domains.DeviceStatusDisabled {
		return nil, errors.New("device disabled")
	}
	now := domains.NowMilli()
	previousStatus := device.Status
	DefaultLivenessRegistry.Touch(device.Guid, now)
	updates := map[string]any{
		"status":         domains.DeviceStatusOnline,
		"last_seen_time": now,
		"source_ip":      sourceIP,
		"update_time":    now,
	}
	wanIP := resolveDeviceWanIP(req.WanIP, sourceIP)
	location := ""
	if wanIP != "" {
		updates["wan_ip"] = wanIP
		if wanIP == strings.TrimSpace(device.WanIP) && strings.TrimSpace(device.Location) != "" {
			location = strings.TrimSpace(device.Location)
		} else {
			location = resolveDeviceLocation(wanIP)
			if location != "" {
				updates["location"] = location
			}
		}
	} else if strings.TrimSpace(device.WanIP) != "" && normalizeIPv4(device.WanIP) == "" {
		updates["wan_ip"] = ""
		updates["location"] = ""
	}
	if strings.TrimSpace(req.HostIP) != "" {
		updates["host_ip"] = strings.TrimSpace(req.HostIP)
	}
	if strings.TrimSpace(req.Hostname) != "" {
		updates["hostname"] = strings.TrimSpace(req.Hostname)
	}
	if strings.TrimSpace(req.ClientVersion) != "" {
		updates["client_version"] = strings.TrimSpace(req.ClientVersion)
	}
	if strings.TrimSpace(req.OS) != "" {
		updates["os"] = strings.TrimSpace(req.OS)
	}
	if strings.TrimSpace(req.OSVersion) != "" {
		updates["os_version"] = strings.TrimSpace(req.OSVersion)
	}
	if strings.TrimSpace(req.Kernel) != "" {
		updates["kernel"] = strings.TrimSpace(req.Kernel)
	}
	if strings.TrimSpace(req.Arch) != "" {
		updates["arch"] = strings.TrimSpace(req.Arch)
	}
	if req.MemoryTotal > 0 {
		updates["memory_total"] = req.MemoryTotal
	}
	if req.MemoryUsed > 0 {
		updates["memory_used"] = req.MemoryUsed
	}
	if req.MemoryFree > 0 {
		updates["memory_free"] = req.MemoryFree
	}
	if req.DiskTotal > 0 {
		updates["disk_total"] = req.DiskTotal
	}
	if req.DiskUsed > 0 {
		updates["disk_used"] = req.DiskUsed
	}
	if req.DiskFree > 0 {
		updates["disk_free"] = req.DiskFree
	}
	if req.DiskUsedPct > 0 {
		updates["disk_used_pct"] = req.DiskUsedPct
	}
	networkSnapshot := reconcileNetworkSnapshotWithLocation(networkSnapshotFromHeartbeat(req), location)
	addNetworkSnapshotUpdates(updates, networkSnapshot)
	hasTelemetry := hasHeartbeatMetrics(req, networkSnapshot)
	sampleTelemetry := hasTelemetry && DefaultTelemetrySampler.ShouldPersist(device.Guid, now, telemetrySampleInterval())
	persistHeartbeat := previousStatus != domains.DeviceStatusOnline || sampleTelemetry
	if hasTelemetry {
		updates["last_metric_at"] = now
	}
	applyHeartbeatResultToDevice(&device, req, sourceIP, wanIP, location, networkSnapshot, now)
	if persistHeartbeat {
		if err := s.DB().Model(&domains.Device{}).Where("guid = ?", device.Guid).Updates(updates).Error; err != nil {
			if sampleTelemetry {
				DefaultTelemetrySampler.Forget(device.Guid, now)
			}
			return nil, err
		}
		s.closeOpenDeviceOfflineEvents(device.Guid, now)
		if sampleTelemetry {
			if err := s.recordHeartbeat(device.Guid, sourceIP, strings.TrimSpace(req.HostIP), wanIP, location, networkSnapshot, now); err != nil {
				DefaultTelemetrySampler.Forget(device.Guid, now)
				return nil, err
			}
			s.recordDailyDiskUsageEvent(device.Guid, req, now)
			if err := ServiceGroupApp.DeviceTrafficService.WithDB(s.DB()).RecordHeartbeatSample(device.Guid, req, now); err != nil {
				global.NAV_LOG.Warn("record device traffic sample failed", zap.String("deviceGuid", device.Guid), zap.Error(err))
			}
			DefaultTelemetrySampler.MarkPersisted(device.Guid, now)
		}
		DefaultLivenessRegistry.MarkPersisted(device.Guid, now)
	}
	return &device, nil
}

func applyHeartbeatResultToDevice(device *domains.Device, req HeartbeatRequest, sourceIP, wanIP, location string, network heartbeatNetworkSnapshot, now int64) {
	if device == nil {
		return
	}
	device.Status = domains.DeviceStatusOnline
	device.LastSeenTime = now
	device.SourceIP = sourceIP
	device.UpdateTime = now
	if wanIP != "" || (strings.TrimSpace(device.WanIP) != "" && normalizeIPv4(device.WanIP) == "") {
		device.WanIP = wanIP
	}
	if location != "" || wanIP == "" {
		device.Location = location
	}
	if value := strings.TrimSpace(req.HostIP); value != "" {
		device.HostIP = value
	}
	if value := strings.TrimSpace(req.Hostname); value != "" {
		device.Hostname = value
	}
	if value := strings.TrimSpace(req.ClientVersion); value != "" {
		device.ClientVersion = value
	}
	if value := strings.TrimSpace(req.OS); value != "" {
		device.OS = value
	}
	if value := strings.TrimSpace(req.OSVersion); value != "" {
		device.OSVersion = value
	}
	if value := strings.TrimSpace(req.Kernel); value != "" {
		device.Kernel = value
	}
	if value := strings.TrimSpace(req.Arch); value != "" {
		device.Arch = value
	}
	if req.MemoryTotal > 0 {
		device.MemoryTotal = req.MemoryTotal
	}
	if req.MemoryUsed > 0 {
		device.MemoryUsed = req.MemoryUsed
	}
	if req.MemoryFree > 0 {
		device.MemoryFree = req.MemoryFree
	}
	if req.DiskTotal > 0 {
		device.DiskTotal = req.DiskTotal
	}
	if req.DiskUsed > 0 {
		device.DiskUsed = req.DiskUsed
	}
	if req.DiskFree > 0 {
		device.DiskFree = req.DiskFree
	}
	if req.DiskUsedPct > 0 {
		device.DiskUsedPct = req.DiskUsedPct
	}
	applyNetworkSnapshotToDevice(device, network)
	if hasHeartbeatMetrics(req, network) {
		device.LastMetricAt = now
	}
}

func (s DeviceService) UpdateProfile(guid string, req UpdateDeviceProfileRequest) (*domains.Device, error) {
	guid = strings.TrimSpace(guid)
	req.SnCode = strings.TrimSpace(req.SnCode)
	req.DeviceType = strings.TrimSpace(req.DeviceType)
	req.Alias = strings.TrimSpace(req.Alias)
	req.Remark = strings.TrimSpace(req.Remark)
	if guid == "" {
		return nil, errors.New("guid required")
	}
	updates := map[string]any{"update_time": domains.NowMilli()}
	if req.SnCode != "" {
		if err := ensureSncodeAvailable(req.SnCode, guid); err != nil {
			return nil, err
		}
		updates["sn_code"] = req.SnCode
	}
	if req.DeviceType != "" {
		group, err := ServiceGroupApp.GroupService.GetEnabled(req.DeviceType)
		if err != nil {
			return nil, err
		}
		updates["device_type"] = group.Key
		updates["group_guid"] = group.Key
	}
	if req.Alias != "" {
		if err := ensureAliasAvailable(req.Alias, guid); err != nil {
			return nil, err
		}
		updates["alias"] = req.Alias
	}
	if req.Remark != "" {
		updates["remark"] = req.Remark
	}
	if err := s.DB().Model(&domains.Device{}).Where("guid = ?", guid).Updates(updates).Error; err != nil {
		return nil, err
	}
	var device domains.Device
	if err := s.DB().Where("guid = ?", guid).First(&device).Error; err != nil {
		return nil, err
	}
	if req.SnCode != "" {
		if _, err := ServiceGroupApp.SSHService.EnsureDeviceAlias(device); err != nil {
			global.NAV_LOG.Warn("refresh ssh alias after sncode update failed", zap.String("deviceGuid", guid), zap.Error(err))
		}
	}
	triggerHTTPRouteReload()
	return &device, nil
}

func (s DeviceService) List(params map[string]string) ([]domains.Device, int64, error) {
	pageInfo := commonUtils.ToPageInfo(params)
	if pageInfo.Page <= 0 {
		pageInfo.Page = 1
	}
	if pageInfo.Size <= 0 {
		pageInfo.Size = 20
	}
	if pageInfo.Size > DefaultMaxPageSize {
		pageInfo.Size = DefaultMaxPageSize
	}
	db := s.deviceListQuery(params, true)
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []domains.Device
	err := db.Order("update_time DESC, id DESC").Limit(pageInfo.Size).Offset((pageInfo.Page - 1) * pageInfo.Size).Find(&items).Error
	return items, total, err
}

func (s DeviceService) Stats(params map[string]string) (*DeviceStats, error) {
	stats := &DeviceStats{}
	if err := s.deviceListQuery(params, true).Select(`
		COUNT(*) AS total,
		COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS registered,
		COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS online,
		COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS offline,
		COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS disabled
	`, domains.DeviceStatusRegistered, domains.DeviceStatusOnline, domains.DeviceStatusOffline, domains.DeviceStatusDisabled).Scan(stats).Error; err != nil {
		return nil, err
	}
	return stats, nil
}

func (s DeviceService) RequestVPNRestart(guid string) (*DeviceVPNRestartCommand, error) {
	guid = strings.TrimSpace(guid)
	if guid == "" {
		return nil, errors.New("guid required")
	}
	var device domains.Device
	if err := s.DB().Where("guid = ?", guid).First(&device).Error; err != nil {
		return nil, errors.New("device not found")
	}
	if device.Status != domains.DeviceStatusOnline {
		return nil, errors.New("device is not online")
	}
	now := domains.NowMilli()
	if err := s.DB().Model(&domains.Device{}).Where("guid = ?", guid).Updates(map[string]any{
		"vpn_restart_requested_at": now,
		"update_time":              now,
	}).Error; err != nil {
		return nil, err
	}
	return &DeviceVPNRestartCommand{RequestedAt: now, Message: "restart vpn tunnel"}, nil
}

func (s DeviceService) TakeVPNRestartCommand(guid string) (*DeviceVPNRestartCommand, error) {
	guid = strings.TrimSpace(guid)
	if guid == "" {
		return nil, nil
	}
	var device domains.Device
	if err := s.DB().Select("guid", "vpn_restart_requested_at", "vpn_restart_delivered_at").Where("guid = ?", guid).First(&device).Error; err != nil {
		return nil, err
	}
	if device.VPNRestartRequestedAt <= 0 || device.VPNRestartRequestedAt <= device.VPNRestartDeliveredAt {
		return nil, nil
	}
	now := domains.NowMilli()
	if err := s.DB().Model(&domains.Device{}).Where("guid = ?", guid).Updates(map[string]any{
		"vpn_restart_delivered_at": now,
		"update_time":              now,
	}).Error; err != nil {
		return nil, err
	}
	return &DeviceVPNRestartCommand{RequestedAt: device.VPNRestartRequestedAt, Message: "restart vpn tunnel"}, nil
}

func (s DeviceService) deviceListQuery(params map[string]string, includeStatus bool) *gorm.DB {
	db := s.DB().Model(&domains.Device{})
	keyword := strings.TrimSpace(utils.FirstNonEmpty(params["keyword"], params["content"]))
	if keyword != "" {
		like := "%" + keyword + "%"
		db = db.Where("sn_code LIKE ? OR alias LIKE ? OR remark LIKE ?", like, like, like)
	}
	if includeStatus {
		if status := utils.Str2Int(params["status"]); status > 0 {
			db = db.Where("status = ?", status)
		}
	}
	if deviceType := strings.TrimSpace(params["type"]); deviceType != "" {
		db = db.Where("device_type = ?", deviceType)
	}
	if groupGuid := strings.TrimSpace(params["groupGuid"]); groupGuid != "" {
		db = db.Where("group_guid = ?", groupGuid)
	}
	if tag := strings.TrimSpace(params["tag"]); tag != "" {
		db = db.Where("tags = ? OR tags LIKE ? OR tags LIKE ? OR tags LIKE ?", tag, tag+",%", "%,"+tag, "%,"+tag+",%")
	}
	return db
}

func (s DeviceService) Get(guid string) (*DeviceDetailResult, error) {
	var device domains.Device
	if err := s.DB().Where("guid = ?", strings.TrimSpace(guid)).First(&device).Error; err != nil {
		return nil, errors.New("device not found")
	}
	s.hydrateDeviceDetail(&device)
	var tokens []domains.DeviceToken
	tokens, _ = s.tokenService().ListByDevice(device.Guid)
	return &DeviceDetailResult{
		Device: DeviceDetailDevice{
			Device:     device,
			WebDomains: splitDeviceWebDomains(device.WebDomain),
		},
		Tokens: tokens,
	}, nil
}

func (s DeviceService) Delete(guid string) error {
	guid = strings.TrimSpace(guid)
	if guid == "" {
		return errors.New("guid required")
	}
	closeRuntimeDeviceConnection(guid, "device deleted")
	s.closeDeviceRuntimeSessions(guid)
	err := s.DB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Unscoped().Where("device_guid = ?", guid).Delete(&domains.DeviceToken{}).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Where("device_guid = ?", guid).Delete(&domains.DeviceTrafficState{}).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Where("device_guid = ?", guid).Delete(&domains.DeviceTrafficDaily{}).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Where("device_guid = ?", guid).Delete(&domains.SSHAlias{}).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Where("device_guid = ?", guid).Delete(&domains.PortMapping{}).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Where("device_guid = ?", guid).Delete(&domains.TCPMapping{}).Error; err != nil {
			return err
		}
		if err := tx.Model(&domains.SSHEntrypoint{}).Where("device_guid = ?", guid).Updates(map[string]any{
			"device_guid": "",
			"update_time": domains.NowMilli(),
		}).Error; err != nil {
			return err
		}
		return tx.Unscoped().Where("guid = ?", guid).Delete(&domains.Device{}).Error
	})
	if err == nil {
		invalidateDeviceTokenValidationCache(s.DB(), guid)
		DefaultTelemetrySampler.ForgetDevice(guid)
		DefaultLivenessRegistry.ForgetDevice(guid)
		triggerHTTPRouteReload()
	}
	return err
}

func (s DeviceService) Disable(guid string) error {
	guid = strings.TrimSpace(guid)
	if guid == "" {
		return errors.New("guid required")
	}
	now := domains.NowMilli()
	err := s.DB().Model(&domains.Device{}).Where("guid = ?", guid).Updates(map[string]any{
		"status":      domains.DeviceStatusDisabled,
		"update_time": now,
	}).Error
	if err == nil {
		triggerHTTPRouteReload()
	}
	return err
}

func (s DeviceService) Enable(guid string) error {
	guid = strings.TrimSpace(guid)
	if guid == "" {
		return errors.New("guid required")
	}
	now := domains.NowMilli()
	var device domains.Device
	if err := s.DB().Where("guid = ?", guid).First(&device).Error; err != nil {
		return errors.New("device not found")
	}
	if device.Status == domains.DeviceStatusRegistered || device.Status == domains.DeviceStatusDisabled {
		if _, err := s.tokenService().CreateToken(device.Guid, CreateDeviceTokenRequest{Name: device.Sncode}); err != nil {
			return err
		}
	}
	err := s.DB().Model(&domains.Device{}).
		Where("guid = ? AND status IN ?", guid, []int{domains.DeviceStatusRegistered, domains.DeviceStatusDisabled}).
		Updates(map[string]any{
			"status":      domains.DeviceStatusOffline,
			"update_time": now,
		}).Error
	if err == nil {
		triggerHTTPRouteReload()
	}
	return err
}

func (s DeviceService) TypeDefaults() []domains.DeviceGroup {
	items, _, _ := ServiceGroupApp.GroupService.List(map[string]string{"all": "true", "status": "1"})
	return items
}

func (s DeviceService) hydrateDeviceDetail(device *domains.Device) {
	if device == nil || strings.TrimSpace(device.Guid) == "" {
		return
	}
	if webDomain := s.deviceWebMappingDomain(*device); webDomain != "" {
		device.WebDomain = webDomain
	}
	if device.LastMetricAt <= 0 {
		device.LastMetricAt = s.lastMetricAt(device.Guid)
	}
}

func (s DeviceService) deviceWebMappingDomain(device domains.Device) string {
	var mappings []domains.PortMapping
	if err := s.DB().
		Where("device_guid = ? AND status = ?", device.Guid, int(domains.StatusEnabled)).
		Order("update_time DESC, id DESC").
		Find(&mappings).Error; err != nil {
		return firstDeviceText(publicHost(device.Sncode, device.WebDomain), device.WebDomain)
	}
	hosts := make([]string, 0, len(mappings))
	seen := map[string]struct{}{}
	for _, mapping := range mappings {
		host := strings.TrimSpace(mapping.PublicHost)
		if host == "" {
			continue
		}
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		hosts = append(hosts, host)
	}
	if len(hosts) > 0 {
		return strings.Join(hosts, ", ")
	}
	return firstDeviceText(publicHost(device.Sncode, device.WebDomain), device.WebDomain)
}

func (s DeviceService) lastMetricAt(deviceGuid string) int64 {
	var lastHeartbeat domains.DeviceHeartbeat
	last := int64(0)
	if err := s.DB().
		Where("device_guid = ?", deviceGuid).
		Order("create_time DESC").
		Limit(1).
		First(&lastHeartbeat).Error; err == nil && lastHeartbeat.CreateTime > last {
		last = lastHeartbeat.CreateTime
	}
	var trafficState domains.DeviceTrafficState
	if err := s.DB().
		Where("device_guid = ?", deviceGuid).
		Order("sample_time DESC, update_time DESC").
		Limit(1).
		First(&trafficState).Error; err == nil {
		if trafficState.SampleTime > last {
			last = trafficState.SampleTime
		}
		if trafficState.UpdateTime > last {
			last = trafficState.UpdateTime
		}
	}
	return last
}

func splitDeviceWebDomains(value string) []string {
	parts := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == '，' || r == '\n' || r == '\t'
	})
	result := make([]string, 0, len(parts))
	seen := map[string]struct{}{}
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
	}
	return result
}

func firstDeviceText(values ...string) string {
	for _, value := range values {
		if text := strings.TrimSpace(value); text != "" {
			return text
		}
	}
	return ""
}

func (s DeviceService) Authenticate(token, guid, sncode, sourceIP, hostIP, wanIP, hostname, clientVersion string) (*domains.Device, error) {
	req := HeartbeatRequest{
		Token:         strings.TrimSpace(token),
		Guid:          strings.TrimSpace(guid),
		SnCode:        strings.TrimSpace(sncode),
		HostIP:        strings.TrimSpace(hostIP),
		WanIP:         strings.TrimSpace(wanIP),
		Hostname:      strings.TrimSpace(hostname),
		ClientVersion: strings.TrimSpace(clientVersion),
	}
	return s.Heartbeat(req, sourceIP)
}
func normalizeRegisterRequest(req RegisterDeviceRequest) RegisterDeviceRequest {
	req.Token = strings.TrimSpace(req.Token)
	req.Guid = strings.TrimSpace(req.Guid)
	req.SnCode = strings.TrimSpace(req.SnCode)
	req.DeviceType = strings.TrimSpace(req.DeviceType)
	req.Alias = strings.TrimSpace(req.Alias)
	req.Remark = strings.TrimSpace(req.Remark)
	req.Hostname = strings.TrimSpace(req.Hostname)
	req.HostIP = strings.TrimSpace(req.HostIP)
	req.WanIP = normalizeIPv4(req.WanIP)
	req.ClientVersion = strings.TrimSpace(req.ClientVersion)
	req.OS = strings.TrimSpace(req.OS)
	req.OSVersion = strings.TrimSpace(req.OSVersion)
	req.Kernel = strings.TrimSpace(req.Kernel)
	req.Arch = strings.TrimSpace(req.Arch)
	req.WebDomain = strings.TrimSpace(req.WebDomain)
	req.GroupGuid = strings.TrimSpace(req.GroupGuid)
	req.Tags = normalizeTags(req.Tags)
	if req.Alias == "" {
		req.Alias = req.SnCode
	}
	if req.SSHPort <= 0 {
		req.SSHPort = 22
	}
	if def, err := ServiceGroupApp.GroupService.GetEnabled(req.DeviceType); err == nil {
		req.DeviceType = def.Key
		req.GroupGuid = def.Key
		if req.WebPort <= 0 {
			req.WebPort = def.DefaultWebPort
		}
		if req.WebDomain == "" {
			req.WebDomain = def.DefaultDomain
		}
	}
	return req
}
func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "nmt_" + hex.EncodeToString(buf), nil
}

func ensureAliasAvailable(alias, currentGuid string) error {
	if alias == "" {
		return errors.New("alias required")
	}
	var existing domains.Device
	err := ServiceGroupApp.DeviceService.DB().Where("alias = ?", alias).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if existing.Guid != currentGuid {
		return errors.New("alias already exists")
	}
	return nil
}

func ensureSncodeAvailable(sncode, currentGuid string) error {
	if sncode == "" {
		return errors.New("sncode required")
	}
	var existing domains.Device
	err := ServiceGroupApp.DeviceService.DB().Where("sn_code = ?", sncode).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if existing.Guid != currentGuid {
		return errors.New("sncode already exists")
	}
	return nil
}

func ensureDeviceGroupEnabled(deviceType string) error {
	if _, err := ServiceGroupApp.GroupService.GetEnabled(strings.TrimSpace(deviceType)); err != nil {
		return errors.New("unsupported device group")
	}
	return nil
}

func (s DeviceService) validateRegisterToken(token, sncode string, device *domains.Device, isNewDevice bool) (bool, error) {
	bootstrap := registerToken()
	if token == bootstrap {
		if isNewDevice {
			return true, nil
		}
		if !s.tokenService().HasEnabled(device.Guid) {
			device.Status = domains.DeviceStatusRegistered
			return true, nil
		}
		return true, nil
	}
	if isNewDevice {
		return false, errors.New("invalid register token")
	}
	return false, s.tokenService().Validate(device.Guid, token)
}

func (s DeviceService) tokenService() DeviceTokenService {
	return ServiceGroupApp.DeviceTokenService.WithDB(s.DB())
}
func DefaultDeviceRegisterToken() string {
	if value, ok := configuredDeviceRegisterToken(); ok {
		return value
	}
	return "navfirst@2020"
}

func registerToken() string {
	if value, ok := configuredDeviceRegisterToken(); ok {
		return value
	}
	return getSettingValue("device_register_token", "navfirst@2020")
}

func configuredDeviceRegisterToken() (string, bool) {
	if global.NAV_VIPER != nil {
		if value := strings.TrimSpace(global.NAV_VIPER.GetString("navmesh.device-register-token")); value != "" {
			return value, true
		}
		if value := strings.TrimSpace(global.NAV_VIPER.GetString("navmesh.device_register_token")); value != "" {
			return value, true
		}
	}
	return "", false
}

func publicHost(sncode, domain string) string {
	sncode = strings.TrimSpace(sncode)
	domain = strings.TrimSpace(domain)
	if sncode == "" || domain == "" {
		return ""
	}
	return sncode + "." + domain
}
