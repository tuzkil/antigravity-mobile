# 部署模板说明（`deploy/`）

本目录提供一套**已脱敏、开箱即用**的自建公网 `mgy hub` 与内网工作站 `mgy node` 部署模板，所有域名、密钥与路径均为通用占位符，请复制后按需替换。

## 文件清单

| 模板文件 | 用途 |
| :--- | :--- |
| [`hub.env.example`](hub.env.example) | 公网无头 Hub 环境变量模板（复制到 `/etc/mgy-hub/hub.env` 并 `chmod 600`） |
| [`node.env.example`](node.env.example) | 工作站节点环境变量模板（复制到 `~/.multigravity/node.env` 并 `chmod 600`） |
| [`hub_nodes.example.json`](hub_nodes.example.json) | 节点只读（`read_only`）与路径黑名单（`deny_paths`）策略示例 |
| [`nginx/mgy-hub.conf`](nginx/mgy-hub.conf) | Nginx HTTPS + WebSocket 反向代理模板（含 256MB 上传与 3600s 长超时） |
| [`caddy/Caddyfile`](caddy/Caddyfile) | Caddy 自动 HTTPS 反代极简模板 |
| [`systemd/mgy-hub.service`](systemd/mgy-hub.service) | Linux（Debian / Ubuntu 等）`systemd` 后台常驻与安全沙盒服务模板 |
| [`launchd/com.multigravity.mgy-node.plist`](launchd/com.multigravity.mgy-node.plist) | macOS 工作站开机自启 `launchd` 服务模板 |
| [`docker/Dockerfile`](docker/Dockerfile) & [`docker/docker-compose.yml`](docker/docker-compose.yml) | Docker 一键运行无头 Hub 容器模板 |

## 关键安全提醒

1. 请务必用 `openssl rand -hex 32` 生成高强度随机串填充 `MGY_HUB_SECRET` 与 `MULTIGRAVITY_ADMIN_TOKEN`，切勿提交真实 `.env` 文件到 Git 仓库。
2. 环境变量文件与数据目录请锁定权限（`chmod 600 /etc/mgy-hub/hub.env`）。
3. 完整步骤与排错见 [docs/mgy-hub-tunnel.md](../docs/mgy-hub-tunnel.md)（English: [docs/mgy-hub-tunnel_en.md](../docs/mgy-hub-tunnel_en.md)）。
