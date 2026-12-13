package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	releaseTypeNavmesh              = "navmesh"
	releaseTypeRain                 = "rain"
	releaseTypeHipnames             = "hipnames"
	defaultRainInstallDir           = "/mnt/navfirst/nav-rain-go"
	defaultRainServiceName          = "raind"
	defaultHipnamesInstallDir       = "/mnt/navfirst/nav-hipnames"
	defaultHipnamesServiceName      = "hipnames"
	upgradeDownloadMaxAttempts      = 6
	upgradeDownloadIdleTimeout      = 2 * time.Minute
	upgradeDownloadRetryInitialWait = 1 * time.Second
	upgradeDownloadRetryMaxWait     = 30 * time.Second
	upgradeDownloadRetryCycleWait   = 1 * time.Minute
)

type clientUpgradeCommand struct {
	TaskGuid    string `json:"taskGuid"`
	ReleaseType string `json:"releaseType"`
	DeviceType  string `json:"deviceType"`
	Version     string `json:"version"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	FileName    string `json:"fileName"`
	DownloadURL string `json:"downloadUrl"`
	Sha256      string `json:"sha256"`
	Size        int64  `json:"size"`
}

var upgradeState = struct {
	sync.Mutex
	taskGuid string
}{}
var errUpgradeDownloadRetryable = errors.New("upgrade download temporarily unavailable")

type clientUpgradeReporter struct {
	cfg            clientConfig
	upgrade        clientUpgradeCommand
	progress       int
	downloadedSize int64
}

type upgradeProgressReader struct {
	reader io.Reader
	onRead func(int64)
}

func startClientUpgrade(cfg clientConfig, upgrade clientUpgradeCommand) {
	upgrade.TaskGuid = strings.TrimSpace(upgrade.TaskGuid)
	upgrade.DownloadURL = strings.TrimSpace(upgrade.DownloadURL)
	if upgrade.TaskGuid == "" || upgrade.DownloadURL == "" {
		return
	}
	upgradeState.Lock()
	if upgradeState.taskGuid != "" {
		upgradeState.Unlock()
		return
	}
	upgradeState.taskGuid = upgrade.TaskGuid
	upgradeState.Unlock()
	go func() {
		defer func() {
			upgradeState.Lock()
			upgradeState.taskGuid = ""
			upgradeState.Unlock()
		}()
		reporter := newClientUpgradeReporter(cfg, upgrade)
		for {
			err := performClientUpgrade(cfg, upgrade, reporter)
			if err == nil {
				break
			}
			log.Printf("client upgrade failed task=%s version=%s err=%v", upgrade.TaskGuid, upgrade.Version, err)
			if !errors.Is(err, errUpgradeDownloadRetryable) {
				reporter.Failed(err.Error())
				break
			}
			reporter.Retrying(err.Error())
			time.Sleep(upgradeDownloadRetryCycleWait)
		}
	}()
}

func newClientUpgradeReporter(cfg clientConfig, upgrade clientUpgradeCommand) *clientUpgradeReporter {
	return &clientUpgradeReporter{cfg: cfg, upgrade: upgrade}
}

func (r *clientUpgradeReporter) Running(message string, progress int, downloadedSize int64) {
	r.report("running", message, "", progress, downloadedSize)
}

func (r *clientUpgradeReporter) Success(message string) {
	r.report("success", message, "", 100, r.downloadedSize)
}

func (r *clientUpgradeReporter) Failed(detail string) {
	r.report("failed", "客户端升级失败", detail, r.progress, r.downloadedSize)
}

func (r *clientUpgradeReporter) Retrying(detail string) {
	r.report("running", "下载中断，保留已下载内容等待重试", detail, r.progress, r.downloadedSize)
}

func (r *clientUpgradeReporter) report(status string, message string, detail string, progress int, downloadedSize int64) {
	if r == nil {
		return
	}
	if downloadedSize >= 0 {
		r.downloadedSize = maxInt64(r.downloadedSize, downloadedSize)
	}
	r.progress = clampClientProgress(progress, 0, 100)
	if err := reportClientUpgrade(context.Background(), r.cfg, r.upgrade, status, message, detail, r.progress, r.downloadedSize); err != nil {
		log.Printf("client upgrade report failed task=%s status=%s progress=%d err=%v", r.upgrade.TaskGuid, status, r.progress, err)
	}
}

func (r *upgradeProgressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 && r.onRead != nil {
		r.onRead(int64(n))
	}
	return n, err
}

func performClientUpgrade(cfg clientConfig, upgrade clientUpgradeCommand, reporter *clientUpgradeReporter) error {
	upgrade.ReleaseType = normalizeUpgradeReleaseType(upgrade.ReleaseType)
	log.Printf("upgrade started task=%s type=%s version=%s url=%s", upgrade.TaskGuid, upgrade.ReleaseType, upgrade.Version, upgrade.DownloadURL)
	prepareProgress := 3
	if reporter != nil && reporter.progress > prepareProgress {
		prepareProgress = reporter.progress
	}
	if reporter != nil {
		reporter.Running("准备升级", prepareProgress, reporter.downloadedSize)
	}
	if err := validateUpgradePlatform(upgrade); err != nil {
		return err
	}
	if upgrade.ReleaseType == releaseTypeRain {
		return performRainUpgrade(cfg, upgrade, reporter)
	}
	if upgrade.ReleaseType == releaseTypeHipnames {
		return performHipnamesUpgrade(cfg, upgrade, reporter)
	}
	return performNavmeshClientUpgrade(cfg, upgrade, reporter)
}

func performNavmeshClientUpgrade(cfg clientConfig, upgrade clientUpgradeCommand, reporter *clientUpgradeReporter) error {
	currentPath, err := currentExecutablePath()
	if err != nil {
		return err
	}
	tmpPath := currentPath + ".new"
	backupPath := currentPath + ".bak"
	reporter.Running("正在下载客户端二进制", 8, 0)
	if err := downloadUpgradeBinary(cfg, upgrade, tmpPath, reporter); err != nil {
		return err
	}
	reporter.Running("正在设置客户端文件权限", 90, reporter.downloadedSize)
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return err
	}
	reporter.Running("正在备份当前客户端", 92, reporter.downloadedSize)
	_ = os.Remove(backupPath)
	if err := os.Rename(currentPath, backupPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	reporter.Running("正在替换客户端二进制", 96, reporter.downloadedSize)
	if err := os.Rename(tmpPath, currentPath); err != nil {
		_ = os.Rename(backupPath, currentPath)
		return err
	}
	reporter.Success("客户端二进制已替换，准备重启服务")
	log.Printf("client upgrade installed task=%s current=%s backup=%s", upgrade.TaskGuid, currentPath, backupPath)
	restartClientService(cfg)
	return nil
}

func performRainUpgrade(cfg clientConfig, upgrade clientUpgradeCommand, reporter *clientUpgradeReporter) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("rain upgrade only supports linux hosts")
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("systemctl not found: %w", err)
	}
	tmpDir, err := os.MkdirTemp("", "navmesh-rain-upgrade-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	packagePath, err := persistentUpgradePackagePath(cfg, upgrade, "rain-package")
	if err != nil {
		return err
	}
	extractDir := filepath.Join(tmpDir, "extract")
	reporter.Running("正在下载北斗降雨应用", 8, 0)
	if err := downloadUpgradeBinary(cfg, upgrade, packagePath, reporter); err != nil {
		return err
	}
	reporter.Running("正在解压北斗降雨应用", 84, reporter.downloadedSize)
	appPath, err := extractRainPackage(packagePath, extractDir)
	if err != nil {
		return err
	}
	reporter.Running("正在停止 raind 服务", 90, reporter.downloadedSize)
	stopSystemdService(defaultRainServiceName)
	reporter.Running("正在安装北斗降雨应用", 94, reporter.downloadedSize)
	if err := copyDirContents(filepath.Dir(appPath), defaultRainInstallDir); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Join(defaultRainInstallDir, "navRainApp"), 0o755); err != nil {
		return err
	}
	if err := writeRainSystemdService(defaultRainServiceName, defaultRainInstallDir, "navRainApp"); err != nil {
		return err
	}
	if err := enableSystemdService(defaultRainServiceName); err != nil {
		return err
	}
	reporter.Running("正在重启 raind 服务", 98, reporter.downloadedSize)
	if err := restartSystemdService(defaultRainServiceName); err != nil {
		return err
	}
	_ = os.Remove(packagePath)
	reporter.Success("北斗降雨应用已升级并重启")
	log.Printf("rain upgrade installed task=%s installDir=%s service=%s", upgrade.TaskGuid, defaultRainInstallDir, defaultRainServiceName)
	return nil
}

func performHipnamesUpgrade(cfg clientConfig, upgrade clientUpgradeCommand, reporter *clientUpgradeReporter) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("hipnames upgrade only supports linux hosts")
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("systemctl not found: %w", err)
	}
	tmpDir, err := os.MkdirTemp("", "navmesh-hipnames-upgrade-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	packagePath, err := persistentUpgradePackagePath(cfg, upgrade, "hipnames-package")
	if err != nil {
		return err
	}
	extractDir := filepath.Join(tmpDir, "extract")
	reporter.Running("正在下载单机版解算应用", 8, 0)
	if err := downloadUpgradeBinary(cfg, upgrade, packagePath, reporter); err != nil {
		return err
	}
	reporter.Running("正在解压单机版解算应用", 84, reporter.downloadedSize)
	appPath, err := extractHipnamesPackage(packagePath, extractDir)
	if err != nil {
		return err
	}
	appName := filepath.Base(appPath)
	reporter.Running("正在停止 hipnames 服务", 90, reporter.downloadedSize)
	stopSystemdService(defaultHipnamesServiceName)
	reporter.Running("正在安装单机版解算应用", 94, reporter.downloadedSize)
	if err := copyDirContents(filepath.Dir(appPath), defaultHipnamesInstallDir); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Join(defaultHipnamesInstallDir, appName), 0o755); err != nil {
		return err
	}
	if err := writeSimpleSystemdService(defaultHipnamesServiceName, "NavFirst Hipnames", defaultHipnamesInstallDir, appName); err != nil {
		return err
	}
	if err := enableSystemdService(defaultHipnamesServiceName); err != nil {
		return err
	}
	reporter.Running("正在重启 hipnames 服务", 98, reporter.downloadedSize)
	if err := restartSystemdService(defaultHipnamesServiceName); err != nil {
		return err
	}
	_ = os.Remove(packagePath)
	reporter.Success("单机版解算应用已升级并重启")
	log.Printf("hipnames upgrade installed task=%s installDir=%s service=%s app=%s", upgrade.TaskGuid, defaultHipnamesInstallDir, defaultHipnamesServiceName, appName)
	return nil
}

func downloadUpgradeBinary(cfg clientConfig, upgrade clientUpgradeCommand, targetPath string, reporter *clientUpgradeReporter) error {
	if strings.TrimSpace(targetPath) == "" {
		return errors.New("upgrade target path required")
	}
	url := upgrade.DownloadURL
	if strings.HasPrefix(url, "/") {
		url = strings.TrimRight(cfg.API, "/") + url
	}
	partPath := upgradePartialPath(targetPath, upgrade)
	// A process can terminate after promotion but before extraction/install;
	// move that completed target back into the resumable slot on the next run.
	if _, statErr := os.Stat(partPath); errors.Is(statErr, os.ErrNotExist) {
		if _, targetErr := os.Stat(targetPath); targetErr == nil {
			if renameErr := os.Rename(targetPath, partPath); renameErr != nil {
				return fmt.Errorf("prepare upgrade partial file: %w", renameErr)
			}
		}
	}
	partSize, hash, err := loadUpgradePartial(partPath)
	if err != nil {
		return err
	}
	if upgrade.Size > 0 && partSize > upgrade.Size {
		if err := os.Remove(partPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove oversized upgrade partial file: %w", err)
		}
		partSize = 0
		hash = sha256.New()
	}
	totalSize := upgrade.Size
	if reporter != nil {
		reporter.Running(upgradeDownloadMessage(upgrade), downloadProgress(partSize, totalSize), partSize)
	}
	downloadedSize := partSize
	lastProgress := downloadProgress(downloadedSize, totalSize)
	lastReportAt := time.Now()
	var lastErr error
	lastFailureRetryable := false
	for attempt := 0; attempt < upgradeDownloadMaxAttempts; attempt++ {
		lastErr = nil
		lastFailureRetryable = false
		attemptCtx, cancel := context.WithCancel(context.Background())
		stopIdleWatch, touchIdle := startUpgradeDownloadIdleWatch(cancel)
		req, requestErr := http.NewRequestWithContext(attemptCtx, http.MethodGet, url, nil)
		if requestErr != nil {
			stopIdleWatch()
			cancel()
			return requestErr
		}
		if downloadedSize > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", downloadedSize))
		}
		resp, requestErr := http.DefaultClient.Do(req)
		if requestErr != nil {
			stopIdleWatch()
			cancel()
			lastErr = requestErr
			lastFailureRetryable = true
			if !retryUpgradeDownload(attempt, lastErr) {
				break
			}
			continue
		}
		responseTotal := totalSize
		if parsedTotal, ok := parseUpgradeContentRangeTotal(resp.Header.Get("Content-Range")); ok {
			responseTotal = parsedTotal
		}
		if responseTotal <= 0 && resp.ContentLength > 0 {
			if resp.StatusCode == http.StatusPartialContent {
				responseTotal = downloadedSize + resp.ContentLength
			} else {
				responseTotal = resp.ContentLength
			}
		}
		if responseTotal > 0 {
			totalSize = responseTotal
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && totalSize > 0 && downloadedSize == totalSize {
			_ = resp.Body.Close()
			stopIdleWatch()
			cancel()
			break
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			_ = resp.Body.Close()
			stopIdleWatch()
			cancel()
			lastErr = fmt.Errorf("server rejected resume range at %d bytes", downloadedSize)
			lastFailureRetryable = true
			if err := os.Remove(partPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("reset rejected upgrade partial file: %w", err)
			}
			downloadedSize = 0
			hash = sha256.New()
			if !retryUpgradeDownload(attempt, lastErr) {
				break
			}
			continue
		}
		if resp.StatusCode >= 300 {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			stopIdleWatch()
			cancel()
			lastErr = fmt.Errorf("download status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
			lastFailureRetryable = isRetryableUpgradeDownloadStatus(resp.StatusCode)
			if !retryUpgradeDownloadStatus(attempt, resp.StatusCode) {
				break
			}
			continue
		}
		appendMode := downloadedSize > 0 && resp.StatusCode == http.StatusPartialContent
		if downloadedSize > 0 && !appendMode {
			downloadedSize = 0
			hash = sha256.New()
		}
		flags := os.O_CREATE | os.O_WRONLY
		if appendMode {
			flags |= os.O_APPEND
		} else {
			flags |= os.O_TRUNC
		}
		out, openErr := os.OpenFile(partPath, flags, 0o755)
		if openErr != nil {
			_ = resp.Body.Close()
			stopIdleWatch()
			cancel()
			return openErr
		}
		reader := io.Reader(&upgradeProgressReader{
			reader: resp.Body,
			onRead: func(n int64) {
				touchIdle()
				downloadedSize += n
				if reporter == nil {
					return
				}
				progress := downloadProgress(downloadedSize, totalSize)
				now := time.Now()
				if progress >= lastProgress+5 || now.Sub(lastReportAt) >= 2*time.Second {
					reporter.Running(upgradeDownloadMessage(upgrade), progress, downloadedSize)
					lastProgress = progress
					lastReportAt = now
				}
			},
		})
		_, copyErr := io.Copy(io.MultiWriter(out, hash), reader)
		syncErr := out.Sync()
		closeErr := out.Close()
		_ = resp.Body.Close()
		stopIdleWatch()
		cancel()
		currentSize, statErr := fileSize(partPath)
		if statErr != nil {
			return statErr
		}
		downloadedSize = currentSize
		if copyErr != nil {
			lastErr = copyErr
			lastFailureRetryable = true
		} else if syncErr != nil {
			lastErr = syncErr
			lastFailureRetryable = true
		} else if closeErr != nil {
			lastErr = closeErr
			lastFailureRetryable = true
		} else if totalSize > 0 {
			if currentSize < totalSize {
				lastErr = io.ErrUnexpectedEOF
				lastFailureRetryable = true
			} else if currentSize > totalSize {
				lastErr = fmt.Errorf("download size exceeded expected size: want=%d got=%d", totalSize, currentSize)
				lastFailureRetryable = true
			}
		}
		if lastErr == nil {
			break
		}
		if !retryUpgradeDownload(attempt, lastErr) {
			break
		}
	}
	if lastErr != nil {
		if lastFailureRetryable {
			return fmt.Errorf("%w: after %d attempts (partial=%d bytes): %v", errUpgradeDownloadRetryable, upgradeDownloadMaxAttempts, downloadedSize, lastErr)
		}
		return fmt.Errorf("download upgrade package after %d attempts (partial=%d bytes): %w", upgradeDownloadMaxAttempts, downloadedSize, lastErr)
	}
	size, err := fileSize(partPath)
	if err != nil {
		return err
	}
	if reporter != nil {
		reporter.Running(upgradeVerifyMessage(upgrade), 84, size)
	}
	if upgrade.Size > 0 && size != upgrade.Size {
		return fmt.Errorf("download size mismatch want=%d got=%d", upgrade.Size, size)
	}
	if upgrade.Sha256 != "" {
		got := hex.EncodeToString(hash.Sum(nil))
		if !strings.EqualFold(got, upgrade.Sha256) {
			_ = os.Remove(partPath)
			return fmt.Errorf("sha256 mismatch want=%s got=%s", upgrade.Sha256, got)
		}
	}
	if reporter != nil {
		reporter.Running(upgradeVerifiedMessage(upgrade), 88, size)
	}
	if err := os.Rename(partPath, targetPath); err != nil {
		return fmt.Errorf("promote downloaded upgrade package: %w", err)
	}
	return nil
}

// startUpgradeDownloadIdleWatch cancels a request only when no bytes have
// arrived for the idle timeout. There is deliberately no total download
// deadline: a slow but healthy link may take as long as it needs.
func startUpgradeDownloadIdleWatch(cancel context.CancelFunc) (func(), func()) {
	stop := make(chan struct{})
	activity := make(chan struct{}, 1)
	var once sync.Once
	stopWatch := func() { once.Do(func() { close(stop) }) }
	touch := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}
	go func() {
		timer := time.NewTimer(upgradeDownloadIdleTimeout)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				cancel()
				return
			case <-activity:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(upgradeDownloadIdleTimeout)
			case <-stop:
				return
			}
		}
	}()
	return stopWatch, touch
}

func loadUpgradePartial(path string) (int64, hash.Hash, error) {
	hasher := sha256.New()
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, hasher, nil
	}
	if err != nil {
		return 0, nil, err
	}
	defer file.Close()
	size, err := io.Copy(hasher, file)
	if err != nil {
		return 0, nil, err
	}
	return size, hasher, nil
}

func fileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func parseUpgradeContentRangeTotal(value string) (int64, bool) {
	value = strings.TrimSpace(value)
	slash := strings.LastIndexByte(value, '/')
	if slash < 0 || slash+1 >= len(value) {
		return 0, false
	}
	total, err := strconv.ParseInt(strings.TrimSpace(value[slash+1:]), 10, 64)
	return total, err == nil && total > 0
}

func retryUpgradeDownload(attempt int, err error) bool {
	if attempt >= upgradeDownloadMaxAttempts-1 {
		return false
	}
	shift := attempt
	if shift > 5 {
		shift = 5
	}
	wait := upgradeDownloadRetryInitialWait * time.Duration(1<<shift)
	if wait > upgradeDownloadRetryMaxWait {
		wait = upgradeDownloadRetryMaxWait
	}
	log.Printf("upgrade download interrupted attempt=%d/%d retryIn=%s err=%v", attempt+1, upgradeDownloadMaxAttempts, wait, err)
	time.Sleep(wait)
	return true
}

func retryUpgradeDownloadStatus(attempt int, status int) bool {
	if !isRetryableUpgradeDownloadStatus(status) {
		return false
	}
	return retryUpgradeDownload(attempt, fmt.Errorf("download status %d", status))
}

func isRetryableUpgradeDownloadStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooEarly || status == http.StatusTooManyRequests || (status >= 500 && status <= 599)
}

func persistentUpgradePackagePath(cfg clientConfig, upgrade clientUpgradeCommand, label string) (string, error) {
	stateFile := strings.TrimSpace(cfg.StateFile)
	if stateFile == "" {
		stateFile = defaultStateFile()
	}
	directory := filepath.Join(filepath.Dir(stateFile), ".navmesh-upgrades")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", fmt.Errorf("create upgrade cache directory: %w", err)
	}
	name := upgradeCacheIdentity(upgrade)
	if name == "" {
		name = "package"
	}
	label = sanitizeUpgradeCacheName(label)
	if label == "" {
		label = "package"
	}
	return filepath.Join(directory, name+"-"+label), nil
}

func upgradePartialPath(targetPath string, upgrade clientUpgradeCommand) string {
	identity := upgradeCacheIdentity(upgrade)
	if identity == "" {
		return targetPath + ".part"
	}
	return targetPath + "." + identity + ".part"
}

func upgradeCacheIdentity(upgrade clientUpgradeCommand) string {
	if value := sanitizeUpgradeCacheName(upgrade.Sha256); value != "" {
		return value
	}
	version := sanitizeUpgradeCacheName(upgrade.Version)
	if version == "" || upgrade.Size <= 0 {
		return ""
	}
	return version + "-" + strconv.FormatInt(upgrade.Size, 10)
}

func sanitizeUpgradeCacheName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	var builder strings.Builder
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '-' || char == '_' || char == '.' {
			builder.WriteRune(char)
		}
	}
	return builder.String()
}

func upgradeDownloadMessage(upgrade clientUpgradeCommand) string {
	switch normalizeUpgradeReleaseType(upgrade.ReleaseType) {
	case releaseTypeRain:
		return "正在下载北斗降雨应用"
	case releaseTypeHipnames:
		return "正在下载单机版解算应用"
	}
	return "正在下载客户端二进制"
}

func upgradeVerifyMessage(upgrade clientUpgradeCommand) string {
	switch normalizeUpgradeReleaseType(upgrade.ReleaseType) {
	case releaseTypeRain:
		return "正在校验北斗降雨应用"
	case releaseTypeHipnames:
		return "正在校验单机版解算应用"
	}
	return "正在校验客户端二进制"
}

func upgradeVerifiedMessage(upgrade clientUpgradeCommand) string {
	switch normalizeUpgradeReleaseType(upgrade.ReleaseType) {
	case releaseTypeRain:
		return "北斗降雨应用校验完成"
	case releaseTypeHipnames:
		return "单机版解算应用校验完成"
	}
	return "客户端二进制校验完成"
}

func downloadProgress(downloadedSize int64, totalSize int64) int {
	if totalSize <= 0 {
		return 10
	}
	progress := 10 + int(downloadedSize*70/totalSize)
	return clampClientProgress(progress, 10, 80)
}

func clampClientProgress(value int, minValue int, maxValue int) int {
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func maxInt64(a int64, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func reportClientUpgrade(ctx context.Context, cfg clientConfig, upgrade clientUpgradeCommand, status, message, detail string, progress int, downloadedSize int64) error {
	body := map[string]any{
		"token":          cfg.authToken(),
		"taskGuid":       upgrade.TaskGuid,
		"deviceGuid":     cfg.DeviceGuid,
		"sncode":         cfg.Sncode,
		"status":         status,
		"progress":       progress,
		"downloadedSize": downloadedSize,
		"message":        message,
		"errorMessage":   detail,
	}
	if normalizeUpgradeReleaseType(upgrade.ReleaseType) == releaseTypeNavmesh && status == "success" {
		body["clientVersion"] = firstNonEmpty(upgrade.Version, clientVersion)
	} else {
		body["clientVersion"] = clientVersion
	}
	data, _ := json.Marshal(body)
	reqCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.API+"/api/device/upgrade/report", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("upgrade report status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var result struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if result.Code != 0 && result.Code != 200 {
		return fmt.Errorf("upgrade report code %d: %s", result.Code, result.Msg)
	}
	return nil
}
