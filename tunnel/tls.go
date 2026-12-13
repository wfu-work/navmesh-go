package tunnel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	ALPNTunnelQUIC = "navmesh-quic"
	ALPNTunnelTCP  = "navmesh-tcp"

	defaultTunnelCertFileName = "tunnel-cert.pem"
	defaultTunnelKeyFileName  = "tunnel-key.pem"
	tunnelCertRenewWindow     = 30 * 24 * time.Hour
	tunnelCertValidity        = 10 * 365 * 24 * time.Hour
)

type TLSOptions struct {
	CertFile string
	KeyFile  string
	DataDir  string
	DNSNames []string
}

type ClientTLSOptions struct {
	ServerName         string
	CAFile             string
	CertPin            string
	InsecureSkipVerify bool
	NextProtos         []string
	MinVersion         uint16
}

var currentCertFingerprint struct {
	mu    sync.RWMutex
	value string
}

// CurrentCertFingerprint returns the active server tunnel certificate SHA-256 fingerprint.
func CurrentCertFingerprint() string {
	currentCertFingerprint.mu.RLock()
	defer currentCertFingerprint.mu.RUnlock()
	return currentCertFingerprint.value
}

func setCurrentCertFingerprint(fp string) {
	currentCertFingerprint.mu.Lock()
	currentCertFingerprint.value = strings.TrimSpace(fp)
	currentCertFingerprint.mu.Unlock()
}

// LoadOrCreateServerCertificate loads an explicit certificate pair, reuses a
// persisted self-signed certificate under opts.DataDir, or generates an
// ephemeral self-signed certificate if no storage directory is configured.
func LoadOrCreateServerCertificate(opts TLSOptions) (tls.Certificate, string, error) {
	certFile := strings.TrimSpace(opts.CertFile)
	keyFile := strings.TrimSpace(opts.KeyFile)
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return tls.Certificate{}, "", errors.New("both tunnel certFile and keyFile are required")
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return tls.Certificate{}, "", fmt.Errorf("load tunnel tls key pair: %w", err)
		}
		fp, err := certificateFingerprint(cert)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		return cert, fp, nil
	}

	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir != "" {
		persistedCert := filepath.Join(dataDir, defaultTunnelCertFileName)
		persistedKey := filepath.Join(dataDir, defaultTunnelKeyFileName)
		if cert, fp, ok := loadValidPersistedCert(persistedCert, persistedKey); ok {
			return cert, fp, nil
		}
		certPEM, keyPEM, err := generateSelfSignedPEM(opts.DNSNames)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		if err := persistCertFiles(dataDir, persistedCert, persistedKey, certPEM, keyPEM); err != nil {
			return tls.Certificate{}, "", err
		}
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		fp, err := certificateFingerprint(cert)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		return cert, fp, nil
	}

	certPEM, keyPEM, err := generateSelfSignedPEM(opts.DNSNames)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	fp, err := certificateFingerprint(cert)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return cert, fp, nil
}

// BuildServerTLSConfigs derives QUIC (TLS 1.3) and TCP (TLS 1.2+) server configs
// from a shared certificate.
func BuildServerTLSConfigs(cert tls.Certificate) (*tls.Config, *tls.Config) {
	quicCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{ALPNTunnelQUIC},
		MinVersion:   tls.VersionTLS13,
	}
	tcpCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{ALPNTunnelTCP},
		MinVersion:   tls.VersionTLS12,
	}
	return quicCfg, tcpCfg
}

// BuildClientTLSConfig constructs a client tls.Config supporting optional custom
// CA bundles and SHA-256 leaf certificate pinning.
func BuildClientTLSConfig(opts ClientTLSOptions) (*tls.Config, error) {
	minVersion := opts.MinVersion
	if minVersion == 0 {
		minVersion = tls.VersionTLS12
	}
	cfg := &tls.Config{
		ServerName: strings.TrimSpace(opts.ServerName),
		NextProtos: opts.NextProtos,
		MinVersion: minVersion,
	}

	caFile := strings.TrimSpace(opts.CAFile)
	if caFile != "" {
		pemData, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read tls CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("parse tls CA file %s: no certificates found", caFile)
		}
		cfg.RootCAs = pool
	}

	pin := NormalizeCertPin(opts.CertPin)
	if pin != "" {
		if !isValidSHA256Hex(pin) {
			return nil, errors.New("invalid tls cert pin: expected 64 hex characters (SHA-256)")
		}
		// When pinning without an explicit CA, bypass system CA chain lookup and
		// rely strictly on constant-time SHA-256 fingerprint verification.
		if cfg.RootCAs == nil {
			cfg.InsecureSkipVerify = true
		}
		cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return VerifyCertPin(rawCerts, pin)
		}
		return cfg, nil
	}

	if cfg.RootCAs != nil {
		cfg.InsecureSkipVerify = false
		return cfg, nil
	}

	cfg.InsecureSkipVerify = opts.InsecureSkipVerify
	return cfg, nil
}

// CertFingerprintSHA256 returns the lowercase hex SHA-256 digest of a raw DER certificate.
func CertFingerprintSHA256(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// NormalizeCertPin normalizes SHA-256 certificate fingerprints (stripping optional
// "sha256:" prefixes, colons, hyphens, and whitespace).
func NormalizeCertPin(pin string) string {
	value := strings.ToLower(strings.TrimSpace(pin))
	value = strings.TrimPrefix(value, "sha256:")
	value = strings.TrimPrefix(value, "sha-256:")
	value = strings.NewReplacer(":", "", "-", "", " ", "").Replace(value)
	return value
}

// VerifyCertPin checks that the peer's leaf certificate matches expectedPin.
func VerifyCertPin(rawCerts [][]byte, expectedPin string) error {
	expected := NormalizeCertPin(expectedPin)
	if !isValidSHA256Hex(expected) {
		return errors.New("invalid tls cert pin")
	}
	if len(rawCerts) == 0 || len(rawCerts[0]) == 0 {
		return errors.New("server presented no certificate")
	}
	actual := CertFingerprintSHA256(rawCerts[0])
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return fmt.Errorf("tls certificate pin mismatch: got %s", actual)
	}
	return nil
}

func isValidSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func certificateFingerprint(cert tls.Certificate) (string, error) {
	if len(cert.Certificate) == 0 {
		return "", errors.New("empty tls certificate chain")
	}
	return CertFingerprintSHA256(cert.Certificate[0]), nil
}

func loadValidPersistedCert(certPath, keyPath string) (tls.Certificate, string, bool) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil || len(cert.Certificate) == 0 {
		return tls.Certificate{}, "", false
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return tls.Certificate{}, "", false
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || now.Add(tunnelCertRenewWindow).After(leaf.NotAfter) {
		return tls.Certificate{}, "", false
	}
	return cert, CertFingerprintSHA256(cert.Certificate[0]), true
}

func persistCertFiles(dir, certPath, keyPath string, certPEM, keyPEM []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create tunnel tls dir: %w", err)
	}
	if err := writeAtomicFile(keyPath, keyPEM, 0o600); err != nil {
		return fmt.Errorf("persist tunnel tls key: %w", err)
	}
	if err := writeAtomicFile(certPath, certPEM, 0o644); err != nil {
		return fmt.Errorf("persist tunnel tls cert: %w", err)
	}
	return nil
}

func writeAtomicFile(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func generateSelfSignedPEM(extraDNSNames []string) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, err
	}
	dnsNames := []string{"navmesh-tunnel", "localhost"}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	seenDNS := map[string]struct{}{"navmesh-tunnel": {}, "localhost": {}}
	for _, raw := range extraDNSNames {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if ip := net.ParseIP(name); ip != nil {
			ips = append(ips, ip)
			continue
		}
		if _, ok := seenDNS[name]; !ok {
			seenDNS[name] = struct{}{}
			dnsNames = append(dnsNames, name)
		}
	}
	now := time.Now()
	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName:   "navmesh-tunnel",
			Organization: []string{"NavMesh"},
		},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(tunnelCertValidity),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}
