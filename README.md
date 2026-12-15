# Colab Console

个人使用的中文 Colab 控制台。服务器运行 Go 网关、内嵌网页和 Google Colab CLI，模型在你手动选择的 Colab 实例里运行。可以在网页里切换账号、查看 CU 余额、启动模型、对话、生成图片和释放实例。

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

## 在启动 GPU 前管理 Google Drive

「Drive 缓存」提供两种入口。**服务器直连**通过 Drive API 查看账号容量、管理已有文件、上传工作流和检查缓存，全程无需申请 Colab 实例。**实例挂载**让正在运行的 Colab 直接读写权重，首次挂载或更换实例时，Google 可能提示再次授权。等待挂载期间，已申请的实例仍会计费。

1. 在「账号管理」添加 Google 账号。直连页会先尝试使用官方 CLI 的 `drive.file` 权限查询容量。要管理实例挂载时写入的文件，需要为自己的 Google Cloud 项目启用 Google Drive API。
2. 在 Google Auth Platform 配置受众、同意屏幕和 `https://www.googleapis.com/auth/drive` 范围。若使用外部测试模式，将自己的邮箱添加为测试用户。创建 **Web 应用** OAuth 客户端，把「Drive 缓存 → 服务器直连」显示的完整地址填入已获授权的重定向 URI，格式为 `https://你的控制台域名/api/drive/cloud/callback`。
3. 下载客户端 JSON，在直连页导入，点击「连接 Google Drive」，用与当前 Colab 账号相同的邮箱授权。Google 授予整个 Drive 的读写权限，控制台将文件管理限定在自己拥有的 `我的云端硬盘/ColabStudio` 目录。客户端和分账号的授权凭据存入加密凭据库。断开直连会清除服务器保存的该账号直连凭据。
4. 在部署模板的「模型来源」点击「检查 Drive 缓存」。检查会选择页面显示的部署账号，按版本、分片和文件大小核对模型，双方都有 SHA-256 时还会比较校验值。勾选「缓存模型到 Google Drive」可在实例内恢复或写入缓存。指定已有模型时，路径相对于 `ColabStudio/models/`，例如 `my-model.gguf`。

服务器直连清理文件时会将其移入 Google Drive 回收站。清空回收站后才会释放相应容量。遇到重名目录或文件时，请在 Drive 中先为它们设置不同的名称。

## 私人访问

| 入口 | 默认监听地址 | 验证方式 |
| --- | --- | --- |
| 管理网页 | `127.0.0.1:4780` | 管理应用的 Access JWT 和指定邮箱 |
| 模型 API | `127.0.0.1:4781` | 控制台签发的 Bearer 密钥 |
| ComfyUI | `127.0.0.1:4782` | 独立应用的 Access JWT 和指定邮箱 |

直接在本机使用时可留空全部 Access 变量。此时管理网页和 ComfyUI 仅接受直接的回环访问。MCP 默认关闭。远程使用时请配置 HTTPS 反代，保留原始 Host 和 WebSocket 升级头。请遵守 [Colab 使用限制](https://research.google.com/colaboratory/faq.html)，仅供本人交互计算。

网页对话与图片工作台可直接使用。需要在其他客户端调用时，在「API 密钥」页创建对应权限的密钥，将其保存到本地环境变量 `CC_KEY`。把 `CC_API` 设为模型 API 的源地址。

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
