#!/bin/sh
set -eu

REPO="wfu-work/navmesh-go"
VERSION="latest"
INSTALL_DIR="/opt/navmesh"
SERVICE_NAME="navmesh-client"
SERVER="navmesh.navfirst.com"
API="https://navmesh.navfirst.com"
PORT="3008"
TOKEN="navfirst@2020"
TLS_CERT_PIN=""
TLS_CA=""
TLS_SERVER_NAME=""
TCP_TLS="true"
TCP_MUX="true"
EXTRA_ARGS=""
DOWNLOAD_BASE=""

usage() {
  cat <<'EOF'
NavMesh client installer

Usage:
  sh install-client.sh [options]

Options:
  --repo OWNER/REPO          GitHub repository, default wfu-work/navmesh-go
  --version VERSION          Release tag, for example v0.0.8. Default latest
  --install-dir DIR          Install directory, default /opt/navmesh
  --service-name NAME        systemd service name, default navmesh-client
  --server HOST              NavMesh tunnel server, default navmesh.navfirst.com
  --api URL                  NavMesh API base URL, default https://navmesh.navfirst.com
  --port PORT                NavMesh tunnel UDP/TCP port, default 3008
  --token TOKEN              Bootstrap register token, default navfirst@2020
  --tls-cert-pin SHA256      Pinned SHA-256 fingerprint of server tunnel certificate
  --tls-ca PATH              Custom PEM CA certificate path for tunnel TLS verification
  --tls-server-name HOST     Override TLS SNI / verification hostname
  --tcp-tls true|false       Enable TLS for TCP fallback tunnel, default true
  --tcp-mux true|false       Enable single-connection yamux multiplexing for TCP tunnel, default true
  --extra-args "ARGS"        Extra navmesh-client arguments
  --download-base URL        NavMesh downloads API base URL, or custom binary mirror/CDN
  -h, --help                 Show help

Example:
  curl -fsSL https://github.com/wfu-work/navmesh-go/releases/latest/download/install-client.sh | sudo sh -s -- \
    --server navmesh.navfirst.com \
    --api https://navmesh.navfirst.com \
    --token navfirst@2020 \
    --tls-cert-pin <64-hex-sha256> \
    --extra-args "-transport auto"

  curl -fsSL https://navmesh.navfirst.com/api/downloads/install-client.sh | sudo sh -s -- \
    --download-base https://navmesh.navfirst.com/api/downloads \
    --server navmesh.navfirst.com \
    --api https://navmesh.navfirst.com \
    --token navfirst@2020 \
    --tls-cert-pin <64-hex-sha256>
EOF
}

log() {
  printf '%s\n' "==> $*"
}

die() {
  printf '%s\n' "ERROR: $*" >&2
  exit 1
}

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "missing command: $1"
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --repo)
      REPO="${2:-}"
      shift 2
      ;;
    --version)
      VERSION="${2:-}"
      shift 2
      ;;
    --install-dir)
      INSTALL_DIR="${2:-}"
      shift 2
      ;;
    --service-name)
      SERVICE_NAME="${2:-}"
      shift 2
      ;;
    --server)
      SERVER="${2:-}"
      shift 2
      ;;
    --api)
      API="${2:-}"
      shift 2
      ;;
    --port)
      PORT="${2:-}"
      shift 2
      ;;
    --token)
      TOKEN="${2:-}"
      shift 2
      ;;
    --tls-cert-pin)
      TLS_CERT_PIN="${2:-}"
      shift 2
      ;;
    --tls-ca)
      TLS_CA="${2:-}"
      shift 2
      ;;
    --tls-server-name)
      TLS_SERVER_NAME="${2:-}"
      shift 2
      ;;
    --tcp-tls)
      TCP_TLS="${2:-}"
      shift 2
      ;;
    --tcp-mux)
      TCP_MUX="${2:-}"
      shift 2
      ;;
    --extra-args)
      EXTRA_ARGS="${2:-}"
      shift 2
      ;;
    --download-base)
      DOWNLOAD_BASE="${2:-}"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown option: $1"
      ;;
  esac
done

[ "$(id -u)" -eq 0 ] || die "please run as root, for example: curl ... | sudo sh"
[ -n "$REPO" ] || die "--repo is required"
[ -n "$INSTALL_DIR" ] || die "--install-dir is required"
[ -n "$SERVICE_NAME" ] || die "--service-name is required"
[ -n "$SERVER" ] || die "--server is required"
[ -n "$API" ] || die "--api is required"
[ -n "$PORT" ] || die "--port is required"
[ -n "$TOKEN" ] || die "--token is required"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "$OS" in
  linux)
    GOOS="linux"
    ;;
  *)
    die "unsupported OS: $OS. This installer currently supports Linux systemd hosts."
    ;;
esac

case "$ARCH" in
  x86_64|amd64)
    GOARCH="amd64"
    ;;
  aarch64|arm64)
    GOARCH="arm64"
    ;;
  *)
    die "unsupported architecture: $ARCH"
    ;;
esac

need_cmd curl
need_cmd install
need_cmd systemctl

ASSET="navmesh-client-${GOOS}-${GOARCH}"
FALLBACK_DOWNLOAD_URL=""
if [ -n "$DOWNLOAD_BASE" ]; then
  DOWNLOAD_URL="${DOWNLOAD_BASE%/}/releases/latest?releaseType=navmesh&os=${GOOS}&arch=${GOARCH}"
  FALLBACK_DOWNLOAD_URL="${DOWNLOAD_BASE%/}/${ASSET}"
elif [ "$VERSION" = "latest" ]; then
  DOWNLOAD_URL="https://github.com/${REPO}/releases/latest/download/${ASSET}"
else
  DOWNLOAD_URL="https://github.com/${REPO}/releases/download/${VERSION}/${ASSET}"
fi

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT INT TERM

log "Downloading ${ASSET}"
if ! curl -fL --retry 3 --connect-timeout 15 -o "${TMP_DIR}/navmesh-client" "$DOWNLOAD_URL"; then
  if [ -n "$FALLBACK_DOWNLOAD_URL" ]; then
    log "Latest release API unavailable, falling back to ${ASSET}"
    curl -fL --retry 3 --connect-timeout 15 -o "${TMP_DIR}/navmesh-client" "$FALLBACK_DOWNLOAD_URL"
  else
    die "download failed: ${DOWNLOAD_URL}"
  fi
fi
[ -s "${TMP_DIR}/navmesh-client" ] || die "downloaded binary is empty"

log "Installing navmesh-client to ${INSTALL_DIR}/navmesh-client"
install -d -m 0755 "$INSTALL_DIR"
if systemctl is-active --quiet "$SERVICE_NAME" 2>/dev/null; then
  log "Stopping existing ${SERVICE_NAME} service"
  systemctl stop "$SERVICE_NAME"
fi
install -m 0755 "${TMP_DIR}/navmesh-client" "${INSTALL_DIR}/navmesh-client"
ln -sf "${INSTALL_DIR}/navmesh-client" /usr/local/bin/navmesh-client

TLS_ARGS=""
if [ -n "$TLS_CERT_PIN" ]; then
  TLS_ARGS="${TLS_ARGS} -tlsCertPin ${TLS_CERT_PIN}"
fi
if [ -n "$TLS_CA" ]; then
  TLS_ARGS="${TLS_ARGS} -tlsCA ${TLS_CA}"
fi
if [ -n "$TLS_SERVER_NAME" ]; then
  TLS_ARGS="${TLS_ARGS} -tlsServerName ${TLS_SERVER_NAME}"
fi
if [ "$TCP_TLS" = "false" ] || [ "$TCP_TLS" = "0" ]; then
  TLS_ARGS="${TLS_ARGS} -tcpTLS=false"
fi
if [ "$TCP_MUX" = "false" ] || [ "$TCP_MUX" = "0" ]; then
  TLS_ARGS="${TLS_ARGS} -tcpMux=false"
fi

SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"
log "Writing systemd service ${SERVICE_FILE}"
cat > "$SERVICE_FILE" <<EOF
[Unit]
Description=NavMesh Edge Client
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${INSTALL_DIR}
ExecStart=${INSTALL_DIR}/navmesh-client -server ${SERVER} -api ${API} -port ${PORT} -token ${TOKEN}${TLS_ARGS} ${EXTRA_ARGS}
Restart=always
RestartSec=5
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
EOF

log "Starting ${SERVICE_NAME} service"
systemctl daemon-reload
systemctl enable "$SERVICE_NAME"
systemctl restart "$SERVICE_NAME"

log "Installed successfully"
systemctl --no-pager --full status "$SERVICE_NAME" || true
