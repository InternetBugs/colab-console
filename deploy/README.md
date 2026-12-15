# Colab Console 云端安装

支持 Linux amd64 和 arm64。两种安装方式都使用宿主机的 systemd 管理更新任务。建议先准备三个域名、两套 Cloudflare Access 应用和一个允许登录的邮箱。

| 入口示例 | 宿主机 HTTP 地址 | 访问控制 |
| --- | --- | --- |
| `console.example.com` | `127.0.0.1:4780` | 管理应用的 Access AUD 和允许邮箱 |
| `api.example.com` | `127.0.0.1:4781` | 使用控制台签发的 API 密钥 |
| `comfy.example.com` | `127.0.0.1:4782` | ComfyUI 应用的独立 Access AUD 和同一邮箱 |

在 Cloudflare Zero Trust 中分别为管理域名和 ComfyUI 域名创建自托管应用，两条允许策略都填同一个邮箱。复制两个应用各自的 AUD。团队域名形如 `my-team.cloudflareaccess.com`，只填主机名。管理端和 ComfyUI 的请求需要经过对应的 Access 应用。MCP 默认关闭。

## 安装

需要 `bash`、`curl`、`sha256sum`、`python3`（宿主机脚本建议 3.9 以上）、`systemctl` 和常用 GNU 工具。安装前确认本机 4780、4781、4782 端口空闲。

- **Docker Compose** 需要 Docker Engine 和 Compose v2，使用 Linux host 网络。容器以 UID/GID 10001 运行，宿主机需留出此 UID。镜像内置 Python 3.12、venv 和 OpenSSH 客户端。
- **systemd** 需要 Python 3.12 以上、对应的 venv 模块、`openssh-client` 和 `useradd`。例如在 Ubuntu 24.04 执行 `sudo apt install python3-venv openssh-client curl`。安装器创建专用系统用户 `colab-console`。

两个模式都使用独立虚拟环境，安装 `google-colab-cli==0.8.1`、`cryptography` 和 `keyring`，并启用 `COLAB_CONSOLE_KEYRING=1`。

先保存以下六项配置，替换示例值。文件按 `KEY=value` 编写，每行一项，值直接填写。

```bash
sudo install -d -m 0700 /etc/colab-console
sudoedit /etc/colab-console/console.env
```

```dotenv
CC_ACCESS_TEAM=your-team.cloudflareaccess.com
CC_ACCESS_AUD=replace-with-admin-application-aud
CC_COMFY_AUD=replace-with-comfy-application-aud
CC_ACCESS_EMAIL=owner@example.com
CC_COMFY_URL=https://comfy.example.com
CC_API_URL=https://api.example.com
```

下载正式版安装器并执行。默认采用 Docker Compose。选择原生服务时，将最后一行的 `docker` 换成 `systemd`。也可在模式后追加具体的 `vX.Y.Z` 正式版本。

```bash
curl -fL https://github.com/InternetBugs/colab-console/releases/latest/download/install.sh -o install.sh
sudo bash install.sh docker
```

安装器从公开 Release 获取并核对 SHA-256，Docker 模式按发布清单中的镜像摘要拉取。安装器还支持直接从进程环境读取上述六项变量并写入首次配置。已有配置文件优先。安装成功后，通过管理域名打开控制台，登录指定的邮箱。

## HTTPS 与反向代理

已有 Nginx、Caddy 或 Cloudflare Tunnel 时，按上表配置三个独立的源站。反代使用原始 `Host`，转发 `Cf-Access-Jwt-Assertion`、`Authorization`、`Origin` 和 WebSocket 升级头，关闭流式响应缓冲。反代应运行在宿主机或共享其网络。公网入口使用 HTTPS，源站的三个 HTTP 端口只监听本机。

可选的 Caddy 模板安装在 `/etc/colab-console/Caddyfile`。在已装好 Caddy 的新主机上，将三个占位符替换为实际域名并写入单独的文件。

```bash
sudo sed -e 's/{$CC_ADMIN_HOST}/console.example.com/g' \
  -e 's/{$CC_API_HOST}/api.example.com/g' \
  -e 's/{$CC_COMFY_HOST}/comfy.example.com/g' \
  /etc/colab-console/Caddyfile | sudo tee /etc/caddy/colab-console.caddy >/dev/null
```

在 `/etc/caddy/Caddyfile` 顶层加入 `import /etc/caddy/colab-console.caddy`，确认域名解析和证书签发条件后执行以下命令。通过 Cloudflare 代理时选用严格的源站 TLS 校验。

```bash
sudo caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

## 更新、备份与回滚

控制台启动后每六小时检查 GitHub 正式版，也可在设置页手动检查。升级和回滚均需确认目标版本。升级前请预留整个私有目录的备份空间，并安排短暂停机。页面会自动重连。

1. 控制台仅向 `/var/lib/colab-console/requests/request` 写入一条固定格式的请求。容器以普通用户运行，宿主机保管 Docker 与 systemd 权限。
2. `colab-console-update.path` 触发宿主机一次性任务。它独立核对版本、GitHub 最新正式版和校验和，并预先下载二进制或按摘要拉取镜像。
3. 服务停稳后，宿主机把整个 `home`、`console.env` 和旧程序或镜像摘要备份到 `/var/lib/colab-console/backups/`。`HOME` 为 `/var/lib/colab-console/home`，`COLAB_STUDIO_DATA_DIR` 为其下的 `data`，包含 `console.db` 和 SQLite 日志。SSH 密钥、账号凭据和配置一起备份，备份目录仅 root 可读。
4. 新版本需在 30 次检查内打开三个本机监听端口。启动失败时自动恢复旧程序、配置和数据。手动回滚限上次成功升级前的版本，也会先保存当前数据。回滚后，升级以来的变更只保存在宿主机备份中。

定期检查磁盘空间，备份含私密信息。`state/status.json` 中的 `backup` 指向当前可回滚的备份。保留对应目录和本地旧镜像。更新任务只替换程序或镜像，宿主机的服务单元和安装脚本由管理员维护。

```bash
sudo systemctl status colab-console-update.path
sudo journalctl -u colab-console-update.service -n 80
sudo cat /var/lib/colab-console/state/status.json
# Docker Compose
sudo docker compose --project-directory /etc/colab-console logs --tail 80 console
# systemd
sudo journalctl -u colab-console.service -n 80
```

## 发布者

在 `InternetBugs/colab-console` 推送 `v主版本.次版本.补丁号` 格式的正式标签后，GitHub Actions 构建嵌入式网页、Linux amd64/arm64 二进制和 GHCR 多架构镜像，发布 `SHA256SUMS`、`image-digest.txt`、安装器和部署文件。仓库需要允许 Actions 写入 Releases 和 Packages。首次发布后将 GHCR 包 `ghcr.io/internetbugs/colab-console` 的可见性设为公开，供新主机匿名拉取。
