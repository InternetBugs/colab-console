# Colab Console

个人使用的中文 Colab 控制台。服务器运行 Go 网关、内嵌网页和 Google Colab CLI，模型在 Colab 实例里运行。可以通过网页或面板 API 切换账号、查看 CU 余额、启动模型和释放实例，通过工作台或推理 API 对话和生成图片。

## 首次使用

1. 在 Linux 服务器安装 Docker Compose 版，或直接运行 Linux 二进制。准备好访问域名、Cloudflare Access 应用和允许登录的个人邮箱。安装、反代、数据目录和回滚步骤见[部署说明](deploy/README.md)。
2. 在「设置」查看 Colab CLI 和 SSH 密钥状态，按需生成 SSH 密钥。打开「账号管理」，点击添加账号，用自己的 Google 账号授权，再将授权码填回控制台。
3. 查看账号可用的 GPU、余额和费率。在「设置」核对闲置时间与预算。进入「模型市场」，选择模板，确认模型来源、GPU 和账号，点击「开始部署」。
4. 在「运行实例」查看下载和加载进度。就绪后打开「对话」或「图片工作台」。用完在实例页释放 GPU，关闭网页后实例仍可能继续计费。

## 模型与额度

- 语言模型模板包括 Gemma 4 12B、Qwen3.8 27B 和 Qwen4 35B A3B 的两种量化。Qwen4 模板使用分片和磁盘延迟加载。网页显示整套文件的下载量，显存按驻留权重和上下文估算。
- 图片模板包括 FLUX 3 Image Klein、Qwen-Image-2.1-Turbo 和 Ideogram 4.6 Dev。部分仓库需要先接受授权条款，并在「账号管理」保存有读取权限的 Hugging Face 令牌。实际显存峰值和可用 GPU 取决于当次分配。
- 可以复制模板后编辑仓库、版本、文件、启动参数或 ComfyUI 工作流。图片工作流使用 API 格式的 JSON，参数映射填写 `节点编号.输入名`。自定义插件和节点会运行代码，请使用可信来源。
- 默认把权重下载到当前实例。选择 Drive 缓存后，按提示授权该实例所属的 Google 账号。权重存入 `MyDrive/ColabStudio/models/`，手动导出的图片存入 `MyDrive/ColabStudio/outputs/`。
- 一次运行一个模型。切换时优先复用兼容实例。调用推理接口只会使用已经就绪的模型。默认闲置 30 分钟后自动释放，运行两小时、单次消耗 20 CU、余额降至 30 CU 时提醒。可在设置中配置 Telegram 和 Webhook。
- 新实例默认预算 **10 CU**，填 `0` 关闭这项限制。申请时固定预算，按账号余额下降和费率累计两者中的较大值估算。其他会话也可能影响余额，轮询和停机需要时间，实际扣费可能超出预算。请以 Google 的用量记录为准。

## 私人访问

| 入口 | 默认监听地址 | 验证方式 |
| --- | --- | --- |
| 管理网页 | `127.0.0.1:4780` | 管理应用的 Access JWT 和指定邮箱 |
| 面板 API 和模型 API | `127.0.0.1:4781` | 按用途签发的 Bearer 密钥 |
| ComfyUI | `127.0.0.1:4782` | 独立应用的 Access JWT 和指定邮箱 |

直接在本机使用时可留空全部 Access 变量。此时管理网页和 ComfyUI 仅接受直接的回环访问。MCP 默认关闭。远程使用时请配置 HTTPS 反代，保留原始 Host 和 WebSocket 升级头。请遵守 [Colab 使用限制](https://research.google.com/colaboratory/faq.html)，仅供本人交互计算。

## 面板 API

在网页的「API 密钥」页选择「面板只读」或「面板管理」，生成密钥并保存到环境变量 `CC_PANEL_KEY`。复制页面显示的面板 API 地址作为 `CC_PANEL`，地址已包含 `/v1/console`。脚本只需发送 `Authorization: Bearer` 请求头。Google 账号首次授权、密钥签发和撤销在网页中完成。

```bash
export CC_PANEL=http://127.0.0.1:4781/v1/console
curl -sS -H "Authorization: Bearer $CC_PANEL_KEY" "$CC_PANEL/state"
```

两种面板密钥都支持以下查询。`/state` 返回最近一次同步的结果，余额在 `accounts[].usage.balance` 中，尚未获取用量的账号可能缺少 `usage`。

| 请求 | 返回内容 |
| --- | --- |
| `GET /state` | 当前账号、实例、部署任务、提醒、预算和最近同步时间 |
| `GET /accounts` | 账号列表、可用设备和 CU 用量 |
| `GET /sessions` | 实例列表，含 `name`、`accountId`、`endpoint` 和显存 |
| `GET /templates` | 内置和自定义模板列表，含 `id`、`alias`、`gpu` 和 `gated` |
| `GET /runs/{id}` | 根据 `runId` 查询任务的 `state`、`stage` 和 `progress` |
| `GET /stats` | 历史用量、部署记录和通知 |

以下操作需要「面板管理」密钥。申请实例和部署模型可能消耗 CU。部署时会尝试复用兼容实例，指定 `sessionName` 可以限定使用某个现有实例。请求超时后先检查 `/state`，避免重复提交。模型的 `state` 变为 `ready` 后即可使用推理密钥调用。

```bash
curl -sS -X POST -H "Authorization: Bearer $CC_PANEL_KEY" "$CC_PANEL/sync"
curl -sS -H "Authorization: Bearer $CC_PANEL_KEY" "$CC_PANEL/templates"
curl -sS -H "Authorization: Bearer $CC_PANEL_KEY" -H 'Content-Type: application/json' \
  -d '{"templateId":"gemma-4-12b-it-qat-q4-0"}' "$CC_PANEL/deploy"
```

| 请求 | JSON 请求体或作用 |
| --- | --- |
| `POST /sync` | 刷新账号、余额和实例，返回新状态 |
| `POST /accounts/{id}/use` | 切换到已授权的账号 |
| `POST /deploy` | `{"templateId":"模板 ID"}`，可指定 `accountId` 和 `sessionName`，返回 `runId` 等任务信息 |
| `POST /runs/{id}/cancel` | 取消部署或停止模型。停止就绪模型后可继续复用实例 |
| `POST /sessions` | `{"accelerator":"T4","name":"demo"}`，可指定 `accountId`、`highMem`、`minVramMib`、`maxAttempts`、`autoStopMinutes` 和 `idleStopMinutes` |
| `POST /sessions/{name}/cancel-provision` | 取消正在进行的实例申请 |
| `POST /sessions/reattach` | `{"sessionName":"demo"}` 重连指定实例，`{}` 重连全部 |
| `POST /sessions/stop` | `{"sessionName":"demo"}` 释放实例。建议同时传入实例列表中的 `accountId` 和 `endpoint` 以校验目标 |

密钥无效、过期、被撤销或权限不匹配时返回 HTTP 401。面板密钥和推理密钥分别授权，「全部推理」仅覆盖模型接口。

## 模型 API

网页对话与图片工作台可直接使用。需要在其他客户端调用时，在「API 密钥」页创建对应推理权限的密钥，将其保存到本地环境变量 `CC_KEY`。把 `CC_API` 设为模型 API 的源地址。

```bash
export CC_API=http://127.0.0.1:4781
curl -H "Authorization: Bearer $CC_KEY" "$CC_API/v1/models"
curl -N "$CC_API/v1/chat/completions" \
  -H "Authorization: Bearer $CC_KEY" -H 'Content-Type: application/json' \
  -d '{"stream":true,"messages":[{"role":"user","content":"你好"}]}'
```

`GET /v1/models` 返回当前就绪模型。聊天支持 SSE，工具调用、图片输入和结构化输出取决于部署的模型与推理引擎。图片接口支持 `POST /v1/images/generations`、`POST /v1/images/edits` 和异步 `POST /v1/images/jobs`。通过 `GET /v1/images/jobs/{id}` 查看进度，`POST /v1/images/jobs/{id}/cancel` 取消任务。

默认优先使用 SSH 实时连接，连接建立失败时，部分非流式请求可以改用 CLI 任务。流式对话和 ComfyUI 网页需要实时连接。

## 本地开发

使用 Go 1.26、Node.js 22 和 pnpm 10。运行 Colab 任务还需要 Python、`google-colab-cli` 和 OpenSSH。仓库已包含编译后的网页。修改前端后运行 `make web` 更新嵌入资源，再用 `make dev` 启动服务。开发网页可另开终端运行 `pnpm --dir web dev`。

`make linux` 生成 Linux amd64 和 arm64 二进制。正式发布与宿主机升级机制见[部署说明](deploy/README.md)。

## 来源

本项目基于 [echohuhu/colab-studio](https://github.com/echohuhu/colab-studio) 开发，保留上游历史和 [MIT 许可证](LICENSE)。
