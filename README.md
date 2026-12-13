# NavMesh Go

[![Go](https://img.shields.io/badge/Go-1.24+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Build](https://github.com/wfu-work/navmesh-go/actions/workflows/build-navmesh.yml/badge.svg)](https://github.com/wfu-work/navmesh-go/actions/workflows/build-navmesh.yml)

NavMesh Go 是一个面向边缘设备的轻量远程接入网关。它适用于处在 NAT、内网、4G/5G 路由器或客户现场网络后的设备，让运维人员可以通过统一公网入口访问设备本机 SSH 或 Web 服务。

项目提供反向隧道客户端、SSH 网关、HTTP 映射网关、设备注册、Token 管理、访问策略、事件和审计日志等能力。核心目标是：不直接暴露设备端口，也能稳定访问私有网络中的边缘设备。

```bash
ssh root@test01.navfirst.com
```

```text
https://test01.qx.navfirst.com -> 边缘设备 127.0.0.1:7090
```

## 功能特性

- 支持没有公网 IP 的设备通过反向隧道接入（QUIC 优先，支持加密 TCP TLS + 单连接 `yamux` 流多路复用自动降级与证书指纹固定）。
- 支持 Linux 客户端一键安装及 `navmesh-client` / `rain` / `hipnames` 多组件分批 OTA 在线升级。
- 支持通过中心 SSH 网关（HTTP CONNECT 代理模式）访问设备本机 SSHD。
- 支持按 Host 路由的 HTTP/HTTPS 设备本地服务映射与自定义域名校验。
- 支持按公网端口动态监听的 TCP 端口映射网关（支持热重载）。
- 支持通过反向隧道实时流式查看设备 `systemd`（`journalctl`）服务日志。
- 支持设备 4G/5G 信号、WiFi、延迟丢包与日流量遥测采集及 VPN 远程重启指令。
- 支持全局注册 Token 首次接入与每台设备独立 Token 激活、轮换、禁用（敏感凭证支持静态 AES-256-GCM 加密）。
- 支持设备分组、动态设备类型默认值及 SSH/HTTP/TCP 访问策略控制。
- 支持 WebSocket 实时事件推送（一次性票据鉴权 + Origin 校验）及 SMTP 邮件告警通知中心。
- 支持连接会话、事件、审计日志、慢查询指标监控和定时保留策略清理。
- 默认使用 SQLite（WAL 模式 + 内存合并写 + 异步批量访问日志），适合轻量私有化部署。
- GitHub Release 自动构建多平台服务端和客户端裸二进制。

## 工作原理

```text
用户
  |
  | SSH (HTTP CONNECT) / HTTP / TCP / Web Console
  v
+--------------------------+
| NavMesh Server           |
| - 管理 API / WebSocket    |
| - SSH Gateway (CONNECT)  |
| - HTTP Mapping Gateway   |
| - TCP Mapping Gateway    |
| - QUIC / TLS-TCP Tunnel  |
+------------+-------------+
             |
             | 反向隧道 (QUIC TLS 1.3 / TCP TLS 1.2+ yamux)
             v
+--------------------------+       本地 TCP       +----------------------+
| navmesh-client           | -------------------> | SSHD / Web / TCP 服务 |
| 边缘设备侧                |                      | 127.0.0.1:22 / 7090  |
+--------------------------+                      +----------------------+
```

设备始终主动连接中心服务。用户侧不需要安装本地代理客户端。

## 组件

| 组件 | 说明 |
| --- | --- |
| `navmesh-server` | 管理 API、QUIC/TCP-TLS 隧道服务、SSH 网关、HTTP/TCP 映射网关、事件 WebSocket 与邮件通知 |
| `navmesh-client` | 设备侧客户端，负责反向隧道、实时日志流、系统/4G 遥测与 OTA 升级 |
| SQLite | 默认本地数据库，保存设备、会话、映射、流量、事件、通知和审计日志 |
| Caddy | 可选 HTTPS 前置网关，用于 HTTP 映射域名接入 |

## 快速开始

### 启动服务端

```bash
git clone https://github.com/wfu-work/navmesh-go.git
cd navmesh-go
go mod tidy
make run
```

默认服务端口：

| 服务 | 默认值 |
| --- | --- |
| 管理 API | `http://127.0.0.1:3007/api` |
| 设备隧道 | `:3008/udp` 和 `:3008/tcp` |
| SSH 网关 | 由 `ssh_listen` 配置 |
| HTTP 映射网关 | 由 `http_listen` 配置 |

健康检查：

```bash
curl http://127.0.0.1:3007/api/health
```

### 安装客户端

Linux 设备可使用最新 Release 一键安装：

```bash
curl -fsSL https://github.com/wfu-work/navmesh-go/releases/latest/download/install-client.sh | sudo sh -s -- \
  --server navmesh.navfirst.com \
  --api https://navmesh.navfirst.com \
  --port 3008 \
  --token xxxxxx
```

默认安装路径：

```text
/opt/navmesh/navmesh-client
/opt/navmesh/navmesh-client.json
/usr/local/bin/navmesh-client
/etc/systemd/system/navmesh-client.service
```

如果设备无法稳定访问 GitHub，可以把 `install-client.sh` 和对应平台二进制，例如 `navmesh-client-linux-arm64`，同步到自己的下载域名：

```bash
curl -fsSL https://navmesh.navfirst.com/api/downloads/install-client.sh | sudo sh -s -- \
  --download-base https://navmesh.navfirst.com/api/downloads \
  --server navmesh.navfirst.com \
  --api https://navmesh.navfirst.com \
  --port 3008 \
  --token xxxxxx
```

### 手动启动客户端

```bash
./navmesh-client \
  -server navmesh.navfirst.com \
  -api https://navmesh.navfirst.com \
  -port 3008 \
  -token xxxxxx \
  -sshPort 22
```

客户端可以不传 `sncode`、`alias`、`remark` 和 `type`。首次启动时会自动生成稳定的本地 `sncode`，并把设备状态保存到程序同级目录的 `navmesh-client.json`。

客户端默认使用 `-transport auto`：优先尝试 QUIC（TLS 1.3），遇到 UDP/QUIC 不稳定的网络会自动降级到 **TLS 加密的 TCP 隧道**（`-tcpTLS=true`），并默认启用单连接 `yamux` 流多路复用（`-tcpMux=true`），只需 1 条 TCP-TLS 长连接即可并发承载多路 HTTP/SSH/日志流且不会受连接池耗尽限制；若对端为旧版服务端，会自动回退至 `-dataChannels 8` 兼容数据连接池（也可显式指定 `-tcpMux=false`）。若设备所在网络会拦截 UDP，可显式追加 `-transport tcp`。

生产环境建议固定服务端隧道证书指纹（服务端启动日志及 `/api/tunnel/runtime-stats` 均会输出 `tlsFingerprint`）或配置私有 CA：

```bash
./navmesh-client \
  -server navmesh.navfirst.com \
  -api https://navmesh.navfirst.com \
  -port 3008 \
  -token xxxxxx \
  -tlsCertPin <服务端输出的64位SHA-256指纹>
```

## 设备激活流程

NavMesh 将“首次注册”和“激活接入”分开处理。

1. 新设备使用全局注册 Token 接入。
2. 服务端创建或更新设备记录，并自动创建 SSH 映射。
3. 仅使用全局 Token 的设备保持未激活状态。
4. 管理员为设备生成专属 Token。
5. 设备使用专属 Token 重新接入后变为激活在线状态。

如果设备本地状态文件丢失，客户端可以再次使用全局 Token 注册。服务端会重置该设备 Token，并把设备重新置为未激活状态。

## 客户端在线升级

NavMesh 支持由管理端上传 `navmesh-client` 二进制，并通过设备心跳下发升级任务。

基本流程：

1. 管理端上传客户端二进制，例如 `navmesh-client-linux-arm64`。
2. 服务端保存文件、计算 SHA256，并生成可下载地址。
3. 管理端为指定设备创建升级任务。
4. 设备心跳返回升级命令。
5. 客户端下载二进制、校验 SHA256、备份旧文件并替换当前程序。
6. 客户端上报升级结果，并通过 systemd 重启 `navmesh-client` 服务。

如果设备无法访问 GitHub，可以把安装脚本的 `--download-base` 指向 NavMesh 后端下载接口：

```bash
curl -fsSL https://navmesh.navfirst.com/api/downloads/install-client.sh | sudo sh -s -- \
  --download-base https://navmesh.navfirst.com/api/downloads \
  --server navmesh.navfirst.com \
  --api https://navmesh.navfirst.com \
  --port 3008 \
  --token xxxxxx
```

后台上传的版本安装包默认保存在 `local.oss-path/releases` 下。运行期配置 `client_download_base` 可指定公开下载域名，例如：

```text
https://navmesh.navfirst.com/api/downloads
```

上传接口示例：

```bash
curl -F file=@navmesh-client-linux-arm64 \
  -F version=v0.0.2 \
  -F os=linux \
  -F arch=arm64 \
  https://navmesh.navfirst.com/api/releases/upload
```

## 构建

构建服务端：

```bash
make build
```

构建客户端：

```bash
make client
```

构建全部：

```bash
make all
```

运行测试：

```bash
go test ./...
```

## GitHub Release

工作流 [build-navmesh.yml](.github/workflows/build-navmesh.yml) 会在以下场景触发：

- 推送 `v*` tag
- 手动执行 `workflow_dispatch`

Release 产物直接上传裸二进制，不再打压缩包：

```text
navmesh-server-linux-amd64
navmesh-client-linux-amd64
navmesh-server-linux-arm64
navmesh-client-linux-arm64
navmesh-server-darwin-arm64
navmesh-client-darwin-arm64
navmesh-server-windows-amd64.exe
navmesh-client-windows-amd64.exe
install-client.sh
```

## 配置

`config.yaml` 只保存服务启动必需配置，例如 API 端口、SQLite 路径、JWT、日志和设备首次注册 Token。

```yaml
system:
  app-name: "navmesh"
  addr: 3007
  db-type: sqlite
  router-prefix: /api

jwt:
  issuer: navmesh
  signing-key: "navmesh"

sqlite:
  db-name: navmesh
  path: ./data/

navmesh:
  data-dir: ./data/navmesh
  heartbeat-timeout: 180s
  device-register-token: "xxxxxx"
```

运行期配置，例如网关监听地址、域名、保留策略和限流参数，会保存到数据库中，并可通过 API 管理。

常用运行期配置：

| Key | 默认值 | 说明 |
| --- | --- | --- |
| `tunnel_listen` | `:3008` | QUIC / TCP-TLS 隧道监听地址 |
| `tunnel_tcp_allow_plaintext` | `false` | 是否允许未加密的旧版 TCP 隧道客户端接入（仅迁移过渡期按需开启） |
| `ssh_enabled` | `true` | 是否启用 SSH 网关 |
| `ssh_listen` | `:3010` | SSH 网关监听地址（HTTP CONNECT 模式） |
| `http_mapping_enabled` | `true` | 是否启用 HTTP 映射网关 |
| `http_listen` | `:3009` | HTTP 映射网关监听地址 |
| `tcp_mapping_enabled` | `true` | 是否启用 TCP 端口映射网关 |
| `tcp_public_port_min` / `max` | `20000` / `29999` | TCP 映射允许监听的公网端口范围 |
| `device_register_token` | 随机生成 | 设备首次注册 Token |
| `device_heartbeat_timeout` | `180s` | 设备离线判定超时时间 |
| `device_offline_event_delay` | `600s` | 设备离线后生成离线提醒事件的延迟 |
| `client_upgrade_enabled` | `true` | 是否允许心跳下发客户端升级任务 |
| `client_download_base` | 空 | 客户端二进制公开下载地址前缀 |

可选安全配置项（`config.yaml` 中 `navmesh:` 节点）：

- `secret-key`：静态凭证加密主密钥（用于加密存储设备 Token 与 SMTP 密码；未配置时自动在 `<data-dir>/.secret.key` 生成持久化密钥）。
- `tunnel-cert-file` / `tunnel-key-file`：自定义隧道 TLS 证书和私钥路径（未配置时自动在 `<data-dir>/tls/` 生成持久化自签证书）。
- `ws-allowed-origins`：逗号分隔的 WebSocket 额外允许 Origin 白名单（默认仅放行同源与本地回环开发代理）。

生产环境请务必修改默认 JWT 密钥和设备注册 Token。

## API 概览

默认 API 前缀：`/api`

| 接口 | 说明 |
| --- | --- |
| `POST /api/device/register` | 设备首次注册 |
| `POST /api/device/heartbeat` | 设备心跳 |
| `GET /api/devices/list` | 设备列表 |
| `POST /api/devices/:guid/tokens` | 创建设备 Token |
| `GET /api/device-groups/list` | 设备分组/类型列表 |
| `GET /api/ssh-entrypoints/list` | SSH 入口地址列表 |
| `GET /api/ssh-aliases/list` | SSH 别名列表 |
| `GET /api/port-mappings/list` | HTTP 映射列表 |
| `GET /api/tcp-mappings/list` | TCP 端口映射列表 |
| `GET /api/custom-domains/list` | 自定义域名列表 |
| `GET /api/devices/:guid/service-logs/stream` | 流式查看设备 `systemd` 服务日志 |
| `POST /api/devices/:guid/vpn/restart` | 下发设备 VPN 重启指令 |
| `GET /api/tunnel/connections` | 在线隧道连接 |
| `GET /api/tunnel/runtime-stats` | 隧道、路由缓存、访问日志队列与数据库运行态诊断 |
| `GET /api/tunnel-sessions/list` | SSH/HTTP/TCP 会话列表 |
| `POST /api/events/ws-ticket` | 签发一次性 WebSocket 鉴权票据 |
| `GET /api/events/ws` | WebSocket 实时事件流 |
| `GET /api/events/list` | 事件列表 |
| `GET /api/messages/*` | SMTP 配置、消息模板、接收人与发送记录管理 |
| `GET /api/audit-logs/list` | 审计日志 |
| `GET /api/settings/list` | 运行期配置 |
| `GET /api/releases/list` | 客户端二进制列表 |
| `POST /api/releases/upload` | 上传客户端二进制 |
| `GET /api/downloads/releases/latest?releaseType=navmesh&os=linux&arch=arm64` | 下载最新匹配的客户端二进制 |
| `GET /api/downloads/releases/:guid` | 按版本 ID 下载安装包 |
| `GET /api/downloads/:fileName` | 按文件名下载最新启用安装包 |
| `GET /api/devices/:guid/upgrades` | 设备升级任务列表 |
| `POST /api/devices/:guid/upgrades` | 创建设备升级任务 |
| `POST /api/device/upgrade/report` | 客户端上报升级结果 |

管理端认证由 `nav-common-go-lib` 提供。

## SSH 路由说明

SSH 协议本身不包含类似 HTTP `Host` 或 TLS SNI 的目标域名信息。当前 SSH 网关采用 **HTTP CONNECT 代理模式**（监听 `ssh_listen`，默认 `:3010`），仅允许连接到目标端口 `22`，并根据 `CONNECT <alias-or-domain>:22` 中的目标主机名查找已启用的 `SSHAlias` 路由到对应设备本机 SSHD。

运维侧可通过 OpenSSH `ProxyCommand` 透明直连（例如使用 `nc` / `ncat` / `connect`）：

```bash
ssh -o "ProxyCommand=nc -X connect -x sshd.navfirst.com:3010 %h %p" root@test01.sshd.navfirst.com
```

也可写入 `~/.ssh/config` 简化日常访问：

```sshconfig
Host *.sshd.navfirst.com
  ProxyCommand nc -X connect -x sshd.navfirst.com:3010 %h %p
```

配置完成后即可直接使用：

```bash
ssh root@test01.sshd.navfirst.com
```

HTTP 映射无需 `ProxyCommand`，由 HTTP 网关直接按请求 `Host` 头路由；TCP 映射通过 `tcpgateway` 为每条规则动态监听独立公网端口。

## HTTP 映射

HTTP 映射把公网域名路由到设备本机 TCP 服务：

```text
test01.qx.navfirst.com -> test01 -> 127.0.0.1:7090
```

生产环境建议使用 Caddy 或其他 HTTPS 前置网关负责 TLS，再反向代理到 NavMesh HTTP 映射网关。

部署示例：

- [deploy/Caddyfile.example](deploy/Caddyfile.example)
- [deploy/dns-records.example.txt](deploy/dns-records.example.txt)
- [deploy/navmesh.service.example](deploy/navmesh.service.example)
- [deploy/navmesh-client.service.example](deploy/navmesh-client.service.example)

## 目录结构

```text
.
├── apis/                 # HTTP API 处理器
├── cmd/navmesh-client/   # 设备侧客户端（CLI/隧道/遥测/信号探测/OTA升级）
├── deploy/               # 部署示例与安装脚本（navmesh-client / rain / hipnames）
├── domains/              # 数据模型
├── httpgateway/          # HTTP 映射网关（无锁路由缓存 + 异步批量访问日志）
├── inits/                # 应用初始化与后台任务编排
├── internal/streambridge/# 双向流转发与空闲超时桥接
├── routers/              # API 路由与鉴权中间件
├── services/             # 业务服务（设备/Token/升级/通知/事件/策略/监控）
├── sshgateway/           # SSH HTTP CONNECT 网关
├── tcpgateway/           # 动态公网端口 TCP 映射网关
├── tunnel/               # QUIC / TLS-TCP(yamux) 反向隧道协议与持久化 TLS 管理
├── utils/                # 配置、通用工具与静态凭证加密
├── webs/                 # 内嵌静态 Web 资源
├── config.yaml
├── makefile
└── README.md
```

## 安全建议

- 生产环境请修改 `navmesh.device-register-token` 与 `jwt.signing-key`（首次自动生成配置时已默认随机化）。
- 为客户端配置 `-tlsCertPin`（服务端证书 SHA-256 指纹）或 `-tlsCA`，避免跳过证书校验。
- 保持 `tunnel_tcp_allow_plaintext=false`，确保降级到 TCP 时仍强制使用 TLS 加密。
- 妥善保管 `navmesh.secret-key` 或 `<data-dir>/.secret.key`，数据库中的设备 Token 与 SMTP 密码均依赖其加解密。
- 不要在缺少认证和网络限制的情况下暴露管理 API；跨域部署前端时显式配置 `navmesh.ws-allowed-origins`。
- SSH 认证由目标设备 SSHD 透明处理，NavMesh 不保存目标设备 SSH 密码。
- 对外暴露 HTTP 映射时请使用 HTTPS。

## 贡献

欢迎提交 Issue 和 Pull Request。

较大改动建议先提交 Issue 讨论设计和兼容性影响。

推荐本地检查：

```bash
go test ./...
make all
```

## 许可证

NavMesh Go 基于 [MIT License](LICENSE) 开源。
