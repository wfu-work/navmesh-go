package services

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"navmesh-go/domains"

	"github.com/wfu-work/nav-common-go-lib/global"
	"go.uber.org/zap"
)

const (
	diskUsageHighEventType              = "disk_usage_high"
	diskUsageHighThreshold              = 90.0
	deviceOfflineEventType              = "device_offline"
	deviceOfflineEventSuppressionWindow = 6 * time.Hour
	deviceOnlineTouchMinInterval        = 15 * time.Second
	defaultTelemetrySampleInterval      = 5 * time.Minute
)

var telemetryIntervalState struct {
	sync.Mutex
	loadedAt time.Time
	value    time.Duration
}

func (s DeviceService) TouchOnline(guid string) {
	guid = strings.TrimSpace(guid)
	if guid == "" || s.DB() == nil {
		return
	}
	now := domains.NowMilli()
	cutoff := now - deviceOnlineTouchMinInterval.Milliseconds()
	_ = s.DB().Model(&domains.Device{}).
		Where("guid = ? AND status <> ?", guid, domains.DeviceStatusDisabled).
		Where("status <> ? OR last_seen_time = 0 OR last_seen_time < ?", domains.DeviceStatusOnline, cutoff).
		Updates(map[string]any{
			"status":         domains.DeviceStatusOnline,
			"last_seen_time": now,
			"update_time":    now,
		}).Error
	s.closeOpenDeviceOfflineEvents(guid, now)
}

func (s DeviceService) MarkOnlineDevicesOffline() (int64, error) {
	now := domains.NowMilli()
	result := s.DB().Model(&domains.Device{}).
		Where("status = ?", domains.DeviceStatusOnline).
		Updates(map[string]any{"status": domains.DeviceStatusOffline, "update_time": now})
	if result.Error != nil {
		return result.RowsAffected, result.Error
	}
	if err := s.closeActiveDeviceConnections(now); err != nil {
		return result.RowsAffected, err
	}
	return result.RowsAffected, result.Error
}

func (s DeviceService) MarkStaleOnlineDevicesOffline(timeout time.Duration) (int64, error) {
	if timeout <= 0 {
		timeout = deviceHeartbeatTimeout()
	}
	now := domains.NowMilli()
	cutoff := now - timeout.Milliseconds()
	result := s.DB().Model(&domains.Device{}).
		Where("status = ?", domains.DeviceStatusOnline).
		Where("last_seen_time = 0 OR last_seen_time < ?", cutoff).
		Updates(map[string]any{"status": domains.DeviceStatusOffline, "update_time": now})
	if result.Error != nil || result.RowsAffected == 0 {
		return result.RowsAffected, result.Error
	}
	if err := s.closeStaleDeviceConnections(cutoff, now); err != nil {
		return result.RowsAffected, err
	}
	return result.RowsAffected, result.Error
}

func telemetrySampleInterval() time.Duration {
	if global.NAV_VIPER != nil {
		if value := strings.TrimSpace(global.NAV_VIPER.GetString("navmesh.telemetry-sample-interval")); value != "" {
			if interval, err := time.ParseDuration(value); err == nil && interval > 0 {
				return interval
			}
		}
	}
	telemetryIntervalState.Lock()
	defer telemetryIntervalState.Unlock()
	if !telemetryIntervalState.loadedAt.IsZero() && time.Since(telemetryIntervalState.loadedAt) < 5*time.Second {
		return telemetryIntervalState.value
	}
	telemetryIntervalState.value = deviceSettingDuration("telemetry_sample_interval", defaultTelemetrySampleInterval)
	telemetryIntervalState.loadedAt = time.Now()
	return telemetryIntervalState.value
}

func invalidateTelemetrySampleInterval() {
	telemetryIntervalState.Lock()
	telemetryIntervalState.loadedAt = time.Time{}
	telemetryIntervalState.Unlock()
}

func (s DeviceService) RecordStaleOfflineEvents(timeout time.Duration) (int64, error) {
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	now := domains.NowMilli()
	cutoff := now - timeout.Milliseconds()
	var devices []domains.Device
	if err := s.DB().
		Where("status = ?", domains.DeviceStatusOffline).
		Where("last_seen_time = 0 OR last_seen_time < ?", cutoff).
		Where("NOT EXISTS (SELECT 1 FROM navmesh_events e WHERE e.device_guid = navmesh_devices.guid AND e.event_type = ? AND e.create_time >= navmesh_devices.last_seen_time AND e.deleted_time IS NULL)", deviceOfflineEventType).
		Limit(500).
		Find(&devices).Error; err != nil {
		return 0, err
	}
	var created int64
	for _, device := range devices {
		if strings.TrimSpace(device.Guid) == "" {
			continue
		}
		if DefaultLivenessRegistry.LastSeen(device.Guid) > cutoff {
			continue
		}
		message := "设备心跳超过 600 秒未更新，请检查设备网络或 navmesh-client 运行状态。"
		if timeout != 600*time.Second {
			message = fmt.Sprintf("设备心跳超过 %s 未更新，请检查设备网络或 navmesh-client 运行状态。", timeout)
		}
		ServiceGroupApp.EventService.WithDB(s.DB()).RecordAt(EventInput{
			DeviceGuid: device.Guid,
			EventType:  deviceOfflineEventType,
			Level:      "warn",
			Title:      "device heartbeat offline",
			Message:    message,
		}, now)
		created++
		deviceCopy := device
		DefaultNotificationRunner.Submit(func(context.Context) {
			ServiceGroupApp.EmailService.NotifyDeviceOffline(&deviceCopy, message, now)
		})
	}
	return created, nil
}

func (s DeviceService) StartOfflineCleaner(ctx context.Context) {
	timeout := deviceHeartbeatTimeout()
	eventDelay := deviceOfflineEventDelay()
	interval := deviceOfflineCheckInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := DefaultLivenessRegistry.Flush(); err != nil {
				global.NAV_LOG.Warn("flush device liveness before offline scan failed", zap.Error(err))
				continue
			}
			affected, err := s.MarkStaleOnlineDevicesOffline(timeout)
			if err != nil {
				global.NAV_LOG.Warn("mark stale online devices offline failed", zap.Error(err))
				continue
			}
			if affected > 0 {
				global.NAV_LOG.Info("mark stale online devices offline", zap.Int64("affected", affected), zap.Duration("timeout", timeout))
			}
			created, err := s.RecordStaleOfflineEvents(eventDelay)
			if err != nil {
				global.NAV_LOG.Warn("record stale offline device events failed", zap.Error(err))
				continue
			}
			if created > 0 {
				global.NAV_LOG.Info("record stale offline device events", zap.Int64("created", created), zap.Duration("delay", eventDelay))
			}
		}
	}
}
func (s DeviceService) recordDailyDiskUsageEvent(deviceGuid string, req HeartbeatRequest, now int64) {
	if strings.TrimSpace(deviceGuid) == "" || req.DiskUsedPct < diskUsageHighThreshold {
		return
	}
	start, end := localDayRangeMillis(now)
	var count int64
	if err := s.DB().Model(&domains.Event{}).
		Where("device_guid = ? AND event_type = ? AND create_time >= ? AND create_time < ?", deviceGuid, diskUsageHighEventType, start, end).
		Count(&count).Error; err != nil || count > 0 {
		return
	}
	message := fmt.Sprintf("磁盘使用率 %.1f%%，已达到 %.0f%% 告警阈值", req.DiskUsedPct, diskUsageHighThreshold)
	if req.DiskTotal > 0 && req.DiskFree >= 0 {
		message = fmt.Sprintf("%s，剩余 %s / 总量 %s", message, formatStorageSize(req.DiskFree), formatStorageSize(req.DiskTotal))
	}
	ServiceGroupApp.EventService.WithDB(s.DB()).RecordAt(EventInput{
		DeviceGuid: deviceGuid,
		EventType:  diskUsageHighEventType,
		Level:      "warn",
		Title:      "磁盘空间不足",
		Message:    message,
	}, now)
	var device domains.Device
	if err := s.DB().Where("guid = ?", deviceGuid).First(&device).Error; err != nil {
		return
	}
	DefaultNotificationRunner.Submit(func(context.Context) {
		ServiceGroupApp.EmailService.NotifyDiskUsageHigh(&device, req, message, now)
	})
}

func (s DeviceService) hasDeviceOfflineEventSinceLastSeen(deviceGuid string, lastSeenTime int64) bool {
	var count int64
	if err := s.DB().Model(&domains.Event{}).
		Where("device_guid = ? AND event_type = ? AND create_time >= ?", deviceGuid, deviceOfflineEventType, lastSeenTime).
		Count(&count).Error; err != nil {
		return true
	}
	return count > 0
}

func (s DeviceService) staleOfflineDeviceForEvent(deviceGuid string, cutoff int64) (domains.Device, bool) {
	var device domains.Device
	if strings.TrimSpace(deviceGuid) == "" {
		return device, false
	}
	if err := s.DB().
		Where("guid = ? AND status = ?", deviceGuid, domains.DeviceStatusOffline).
		Where("last_seen_time = 0 OR last_seen_time < ?", cutoff).
		First(&device).Error; err != nil {
		return device, false
	}
	return device, true
}

func (s DeviceService) closeOpenDeviceOfflineEvents(deviceGuid string, now int64) int64 {
	deviceGuid = strings.TrimSpace(deviceGuid)
	if deviceGuid == "" || s.DB() == nil {
		return 0
	}
	if now <= 0 {
		now = domains.NowMilli()
	}
	result := s.DB().Model(&domains.Event{}).
		Where("device_guid = ? AND event_type = ? AND status = ?", deviceGuid, deviceOfflineEventType, int(domains.StatusEnabled)).
		Updates(map[string]any{
			"status":      int(domains.StatusDisabled),
			"update_time": now,
		})
	if result.Error != nil {
		return 0
	}
	return result.RowsAffected
}

func localDayRangeMillis(now int64) (int64, int64) {
	t := time.UnixMilli(now).In(time.Local)
	start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return start.UnixMilli(), start.Add(24 * time.Hour).UnixMilli()
}

func formatStorageSize(value int64) string {
	if value < 0 {
		value = 0
	}
	const unit = 1024
	if value < unit {
		return fmt.Sprintf("%d B", value)
	}
	size := float64(value)
	for _, suffix := range []string{"KB", "MB", "GB", "TB", "PB"} {
		size = size / unit
		if size < unit {
			return fmt.Sprintf("%.1f %s", size, suffix)
		}
	}
	return fmt.Sprintf("%.1f EB", size/unit)
}

func (s DeviceService) closeActiveDeviceConnections(now int64) error {
	return s.DB().Model(&domains.DeviceConnection{}).
		Where("status = ?", int(domains.StatusEnabled)).
		Updates(map[string]any{"status": int(domains.StatusDisabled), "update_time": now}).Error
}

func (s DeviceService) closeStaleDeviceConnections(cutoff, now int64) error {
	return s.DB().Model(&domains.DeviceConnection{}).
		Where("status = ? AND last_active_time < ?", int(domains.StatusEnabled), cutoff).
		Updates(map[string]any{"status": int(domains.StatusDisabled), "update_time": now}).Error
}

func (s DeviceService) closeDeviceRuntimeSessions(deviceGuid string) {
	var sessions []domains.TunnelSession
	if err := s.DB().
		Where("device_guid = ? AND status = ?", deviceGuid, int(domains.StatusEnabled)).
		Find(&sessions).Error; err != nil {
		return
	}
	now := domains.NowMilli()
	for _, session := range sessions {
		DefaultSessionRegistry.CloseSession(session.Guid)
	}
	_ = s.DB().Model(&domains.TunnelSession{}).
		Where("device_guid = ? AND status = ?", deviceGuid, int(domains.StatusEnabled)).
		Updates(map[string]any{
			"status":            int(domains.StatusDisabled),
			"force_closed":      true,
			"disconnect_reason": "device_deleted",
			"end_time":          now,
			"update_time":       now,
		}).Error
}

func getSettingValue(key, def string) string {
	var row domains.Setting
	if err := global.NAV_DB.Where("key = ?", key).First(&row).Error; err == nil && strings.TrimSpace(row.Value) != "" {
		return strings.TrimSpace(row.Value)
	}
	return def
}

func deviceSettingDuration(key string, def time.Duration) time.Duration {
	value := strings.TrimSpace(getSettingValue(key, ""))
	if value == "" {
		return def
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return def
	}
	return duration
}

func deviceHeartbeatTimeout() time.Duration {
	if global.NAV_VIPER != nil {
		if value := strings.TrimSpace(global.NAV_VIPER.GetString("navmesh.heartbeat-timeout")); value != "" {
			if duration, err := time.ParseDuration(value); err == nil && duration > 0 {
				return duration
			}
		}
		if value := strings.TrimSpace(global.NAV_VIPER.GetString("navmesh.heartbeat_timeout")); value != "" {
			if duration, err := time.ParseDuration(value); err == nil && duration > 0 {
				return duration
			}
		}
	}
	return deviceSettingDuration("device_heartbeat_timeout", 180*time.Second)
}

func deviceOfflineCheckInterval() time.Duration {
	return deviceSettingDuration("device_offline_check_interval", 30*time.Second)
}

func deviceOfflineEventDelay() time.Duration {
	return deviceSettingDuration("device_offline_event_delay", 600*time.Second)
}
