package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var systemdServiceDir = "/etc/systemd/system"

func validateUpgradePlatform(upgrade clientUpgradeCommand) error {
	if upgrade.OS = strings.ToLower(strings.TrimSpace(upgrade.OS)); upgrade.OS != "" && upgrade.OS != runtime.GOOS {
		return fmt.Errorf("upgrade os mismatch want=%s current=%s", upgrade.OS, runtime.GOOS)
	}
	if upgrade.Arch = strings.ToLower(strings.TrimSpace(upgrade.Arch)); upgrade.Arch != "" && upgrade.Arch != runtime.GOARCH {
		return fmt.Errorf("upgrade arch mismatch want=%s current=%s", upgrade.Arch, runtime.GOARCH)
	}
	return nil
}

func normalizeUpgradeReleaseType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "navmesh_client":
		return releaseTypeNavmesh
	case releaseTypeRain, "device_software":
		return releaseTypeRain
	case releaseTypeHipnames, "standalone":
		return releaseTypeHipnames
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func extractRainPackage(packagePath string, extractDir string) (string, error) {
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return "", err
	}
	if err := unzipFile(packagePath, extractDir); err == nil {
		return findRainApp(extractDir)
	}
	if err := untarGzipFile(packagePath, extractDir); err == nil {
		return findRainApp(extractDir)
	}
	target := filepath.Join(extractDir, "navRainApp")
	if err := copyFile(packagePath, target, 0o755); err != nil {
		return "", err
	}
	return target, nil
}

func extractHipnamesPackage(packagePath string, extractDir string) (string, error) {
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return "", err
	}
	if err := unzipFile(packagePath, extractDir); err == nil {
		return findHipnamesApp(extractDir)
	}
	if err := untarGzipFile(packagePath, extractDir); err == nil {
		return findHipnamesApp(extractDir)
	}
	target := filepath.Join(extractDir, "hipnames")
	if err := copyFile(packagePath, target, 0o755); err != nil {
		return "", err
	}
	return target, nil
}

func findRainApp(root string) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if found != "" || entry.IsDir() || entry.Name() != "navRainApp" {
			return nil
		}
		found = path
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", errors.New("navRainApp not found in package")
	}
	return found, nil
}

func findHipnamesApp(root string) (string, error) {
	for _, name := range []string{"navHipnames", "nav-hipnames", "hipnames", "hipnamesApp", "navHipnamesApp"} {
		if found, err := findFileByName(root, name); err != nil {
			return "", err
		} else if found != "" {
			return found, nil
		}
	}
	if found, err := findFirstExecutable(root); err != nil {
		return "", err
	} else if found != "" {
		return found, nil
	}
	return "", errors.New("hipnames executable not found in package")
}

func findFileByName(root string, name string) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if found != "" || entry.IsDir() || entry.Name() != name {
			return nil
		}
		found = path
		return nil
	})
	return found, err
}

func findFirstExecutable(root string) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if found != "" || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&0o111 != 0 {
			found = path
		}
		return nil
	})
	return found, err
}

func unzipFile(src string, dst string) error {
	reader, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer reader.Close()
	for _, file := range reader.File {
		target, err := safeJoin(dst, file.Name)
		if err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		srcFile, err := file.Open()
		if err != nil {
			return err
		}
		mode := file.FileInfo().Mode()
		if mode == 0 {
			mode = 0o644
		}
		err = writeReaderToFile(srcFile, target, mode)
		closeErr := srcFile.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

func untarGzipFile(src string, dst string) error {
	file, err := os.Open(src)
	if err != nil {
		return err
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := safeJoin(dst, header.Name)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(header.Mode)
			if mode == 0 {
				mode = 0o644
			}
			if err := writeReaderToFile(tarReader, target, mode); err != nil {
				return err
			}
		}
	}
}

func copyDirContents(srcDir string, dstDir string) error {
	return filepath.WalkDir(srcDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return err
		}
		target, err := safeJoin(dstDir, rel)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		return copyFile(path, target, info.Mode())
	})
}

func copyFile(src string, dst string, mode os.FileMode) error {
	file, err := os.Open(src)
	if err != nil {
		return err
	}
	defer file.Close()
	if mode == 0 {
		mode = 0o644
	}
	return writeReaderToFile(file, dst, mode)
}

func writeReaderToFile(reader io.Reader, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, reader)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func safeJoin(root string, name string) (string, error) {
	cleanRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(cleanRoot, filepath.Clean(name))
	rel, err := filepath.Rel(cleanRoot, target)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("unsafe package path: %s", name)
	}
	return target, nil
}

func stopSystemdService(serviceName string) {
	cmd := exec.Command("systemctl", "stop", serviceName)
	_ = cmd.Run()
}

func restartSystemdService(serviceName string) error {
	if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
		return err
	}
	if err := exec.Command("systemctl", "restart", serviceName).Run(); err != nil {
		return err
	}
	return nil
}

func enableSystemdService(serviceName string) error {
	if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
		return err
	}
	if err := exec.Command("systemctl", "enable", serviceName).Run(); err != nil {
		return err
	}
	return nil
}

func writeSimpleSystemdService(serviceName string, description string, workDir string, execName string) error {
	serviceName = strings.TrimSpace(serviceName)
	execName = strings.TrimSpace(execName)
	if serviceName == "" || execName == "" {
		return errors.New("service name and executable name are required")
	}
	if !serviceLogNamePattern.MatchString(serviceName + ".service") {
		return fmt.Errorf("invalid service name: %s", serviceName)
	}
	servicePath := filepath.Join(systemdServiceDir, serviceName+".service")
	if _, err := os.Stat(servicePath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := fmt.Sprintf(`[Unit]
Description=%s
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=%s
Restart=always
RestartSec=5
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
`, description, workDir, filepath.Join(workDir, execName))
	return os.WriteFile(servicePath, []byte(content), 0o644)
}

func writeRainSystemdService(serviceName string, workDir string, execName string) error {
	serviceName = strings.TrimSpace(serviceName)
	execName = strings.TrimSpace(execName)
	if serviceName == "" || execName == "" {
		return errors.New("service name and executable name are required")
	}
	if !serviceLogNamePattern.MatchString(serviceName + ".service") {
		return fmt.Errorf("invalid service name: %s", serviceName)
	}
	servicePath := filepath.Join(systemdServiceDir, serviceName+".service")
	if _, err := os.Stat(servicePath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := fmt.Sprintf(`[Unit]
Description=navfirst rain predict for go
After=network.target

[Service]
Type=idle
TimeoutStartSec=infinity
ExecStartPre=/bin/sleep 5
ExecStart=%s
WorkingDirectory=%s
Restart=always
RestartSec=10s

[Install]
WantedBy=multi-user.target
`, filepath.Join(workDir, execName), workDir)
	return os.WriteFile(servicePath, []byte(content), 0o644)
}

func restartClientService(cfg clientConfig) {
	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName != "" && runtime.GOOS == "linux" {
		if _, err := exec.LookPath("systemctl"); err == nil {
			cmd := exec.Command("systemctl", "restart", serviceName)
			if err := cmd.Start(); err == nil {
				return
			}
		}
	}
	log.Printf("client upgrade completed, exiting for supervisor restart")
	os.Exit(0)
}

func currentExecutablePath() (string, error) {
	execPath, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolvedPath, err := filepath.EvalSymlinks(execPath); err == nil {
		execPath = resolvedPath
	}
	return execPath, nil
}
