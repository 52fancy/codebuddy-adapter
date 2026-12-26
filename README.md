# codebuddy-adapter

`codebuddy-adapter` 是一个用 Go 编写的 API 转接层：对外提供 **Anthropic Messages API**，对内调用 CodeBuddy 的 OpenAI 兼容 Chat Completions 接口，让 Claude Code 等 Anthropic 客户端可以使用 CodeBuddy 的模型。

- 纯 Go 标准库实现，单个静态二进制，运行时不需要本机安装 CodeBuddy 扩展或 CLI。
- 支持 HTTP 与 HTTPS（PEM 证书）。
- 支持流式 SSE 与非流式响应、工具调用、图片/文档输入、思考过程（thinking）与 usage 统计。

## 工作原理

```
Claude Code / Anthropic 客户端
        │  POST /v1/messages  (Anthropic Messages API)
        ▼
  codebuddy-adapter
        │  POST <base-url>/chat/completions  (OpenAI Chat Completions API, stream=true)
        ▼
  copilot.tencent.com/v2
```

对外接口：

| 路径 | 方法 | 说明 |
| --- | --- | --- |
| `/v1/messages` | POST | 核心接口，支持流式 SSE 与非流式 |
| `/v1/messages/count_tokens` | POST | 粗略估算 `input_tokens` |
| `/v1/models` | GET | 请求上游 `/v3/config` 返回当前账号可用的最新模型列表（含 `credits` 与 `promotions` 价格/促销配置）；上游失败时直接返回错误 |
| `/healthz` | GET | 健康检查 |

### 1. 请求流程

1. 客户端请求 `POST /v1/messages`，转接层按配置校验客户端口令（`-proxy-api-key`）。
2. 解析 Anthropic 请求（`system`、`messages`、`tools`、`tool_choice`、`max_tokens`、`temperature`、`top_p`、`stop_sequences` 等），转换为 OpenAI Chat Completions 请求，并解析上游模型 ID。
3. 添加上游请求头（`Authorization`、`X-User-Id`、`X-Domain`、`X-IDE-Type`、`X-Product` 等），发送到 `<base-url>/chat/completions`。
4. 上游只接受流式请求，因此转接层始终附带 `stream: true` 与 `stream_options.include_usage: true` 调用上游，得到 OpenAI SSE 流。
5. 客户端请求流式时，转接层把上游分片实时转换为 Anthropic SSE 事件；客户端请求非流式时，转接层聚合上游流后返回一个完整的 Anthropic JSON 响应。

### 2. 认证与凭据

- `-login` 执行 CodeBuddy 的浏览器登录流程：向 `/plugin/auth/state` 申请登录状态并打印登录链接，轮询 `/plugin/auth/token` 获取 access token / refresh token，再通过 `/plugin/accounts` 获取 uid，保存到 `-creds-file`（默认 `~/.config/codebuddy-adapter/credentials.json`，权限 0600）。
- 访问上游时凭据按以下优先级获取：`-token` 参数 > 凭据文件 > 客户端请求头（`ANTHROPIC_AUTH_TOKEN` / `ANTHROPIC_API_KEY`，仅当未设置 `-proxy-api-key` 时可用）。`-token` 是静态令牌，不会自动刷新。
- access token 过期时自动用 refresh token 调用 `/plugin/auth/token/refresh` 刷新并回写凭据文件。
- 运行期间会按随机间隔（5–30 分钟）在后台主动用 refresh token 刷新一次 token，尽量保持会话有效；也会自动重新加载被外部更新的凭据文件（例如重新执行 `-login` 或其它实例刷新 token 后）。
- 设置了 `-proxy-api-key` 后，客户端口令只用于转接层的访问校验，不会发往上游；上游凭据必须来自 `-token` 或凭据文件。
- `-proxy-api-key` 对所有 `/v1/*` 接口（`/v1/messages`、`/v1/messages/count_tokens`、`/v1/models`）生效；`/healthz` 无需口令。

### 3. 协议转换

#### 请求（Anthropic → OpenAI）

| Anthropic | 转成 |
| --- | --- |
| `system`（字符串或文本块数组） | 队列开头的 `system` 消息（同时做客户端特征清理，见下文） |
| `user` 文本块 | 文本内容（多个文本块合并） |
| `user` 图片块（base64 / url） | `image_url`（base64 转成 data URL） |
| `user` 文档块（`text/plain` base64） | 解码为文本；其他文档（如 PDF）转为 `[document: <media_type>]` 占位 |
| `assistant` 文本块 | `content` |
| `tool_use` | `assistant.tool_calls`（`input` 序列化为 JSON 字符串） |
| `tool_result` | 紧随其后的 `role: "tool"` 消息（`tool_call_id` 对应）；带图片时用 `[image]` 占位 |
| 对话中途的 `role: "system"` 消息 | 转为 `user` 并与相邻 `user` 消息合并（兼容只允许开头有 system 的聊天模板） |
| `tools` | `function` 工具；缺少 `input_schema` 的 Anthropic 服务端工具会被跳过 |
| `tool_choice` | `auto` → `auto`；`any` → `required`；`none` → `none`；`tool` → 指定函数 |
| `max_tokens` / `temperature` / `top_p` / `stop_sequences` | `max_tokens` / `temperature` / `top_p` / `stop` |
| `stream` | 上游固定 `stream: true` + `stream_options.include_usage: true`，见上文请求流程 |

#### 响应与流式（OpenAI → Anthropic）

- `reasoning_content`（或 `reasoning`）→ `thinking` 内容块（流式 `thinking_delta`）；只要上游返回就会转发，与客户端是否发送 `thinking` 参数无关。
- `content` → `text` 内容块。
- `tool_calls` → `tool_use` 内容块；缺失或重复的调用 ID 会自动重新生成，参数不是合法 JSON 时回落为 `{}`。
- `finish_reason` → `stop_reason`：`length` → `max_tokens`；有工具调用（或 `tool_calls` / `function_call`）→ `tool_use`；其余 → `end_turn`。
- `usage`：`prompt_tokens - cached` → `input_tokens`，`cached`（`prompt_tokens_details.cached_tokens` 或 `prompt_cache_hit_tokens`）→ `cache_read_input_tokens`，`completion_tokens` → `output_tokens`。
- 流式事件顺序：`message_start` → `content_block_start` / `content_block_delta` / `content_block_stop`… → `message_delta`（`stop_reason` + `usage`）→ `message_stop`；上游流内错误输出 `event: error`。
- 上游非 2xx 响应：透传状态码，包装为 Anthropic 错误 JSON（`invalid_request_error`、`authentication_error`、`rate_limit_error`、`api_error` 等）。

### 4. 与上游的适配处理

- **客户端特征清理**：`system` 中会删除 `x-anthropic-billing-header:` 行，并把旧版 `You are Claude Code, Anthropic's official CLI for Claude.` 身份句替换为中性描述，避免触发上游的渠道校验（错误码 11128）。两者都不含业务内容。
- **流式工具调用**：流式响应中的工具调用参数在上游流结束时一次性发出（完整 JSON）。
- **忽略的字段**：`cache_control`、prompt caching、`betas`、`top_k`、`context_management` 等 Anthropic 专有参数会被忽略；`usage` 中仍回报上游的缓存命中 token。
- **限制**：图片/文档能否被理解取决于所选模型的多模态能力；`count_tokens` 为字符数估算，不是精确 tokenizer。

## 构建

需要 Go 1.22+。静态编译并裁剪符号/调试信息以减小体积：

```bash
cd /root/codebuddy-adapter
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o codebuddy-adapter .
```

- `CGO_ENABLED=0`：生成不依赖 libc 的静态链接二进制，可直接复制到其他同架构 Linux 机器运行。
- `-trimpath`：去掉构建机器的路径信息。
- `-ldflags "-s -w"`：去掉符号表和 DWARF 调试信息，体积更小。

## 使用方法

### 1. 登录 CodeBuddy

```bash
./codebuddy-adapter -login
```

终端会打印登录链接，浏览器打开并用 CodeBuddy 账号登录后，程序自动保存凭据并退出：

```
Open this URL in a browser to log in to CodeBuddy:

  https://copilot.tencent.com/login?platform=VSCode&state=...

Waiting for login...
Login successful (uid=...). Credentials saved to /root/.config/codebuddy-adapter/credentials.json
```

- 只需登录一次；凭据过期时自动刷新。
- 用 `-creds-file` 可修改保存路径（登录和启动时使用同一个值）。
- 如果账号在别的环境（如企业域名），用 `-base-url` 指定。

### 2. 启动转接层

```bash
# 使用已保存的凭据，并设置客户端访问口令
./codebuddy-adapter -proxy-api-key my-secret

# 指定模型和端口
./codebuddy-adapter -addr 127.0.0.1:9000 -model deepseek-v4.1-flash -proxy-api-key my-secret

# 启用 HTTPS
./codebuddy-adapter -proxy-api-key my-secret -tls-cert cert.pem -tls-key key.pem
```

默认监听 `127.0.0.1:8787`（HTTP），转发到 `https://copilot.tencent.com/v2/chat/completions`；传入 `-tls-cert` 与 `-tls-key` 后改为 HTTPS。

### 3. 让 Claude Code 接入

通过环境变量（或 `~/.claude/settings.json` 的 `env`）指定转接层地址和访问口令：

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:8787
export ANTHROPIC_AUTH_TOKEN=my-secret      # 与启动时的 -proxy-api-key 一致
claude
```

或写入 `~/.claude/settings.json`：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:8787",
    "ANTHROPIC_AUTH_TOKEN": "my-secret"
  }
}
```

- `ANTHROPIC_AUTH_TOKEN` 也可以用 `ANTHROPIC_API_KEY`：转接层同时接受 `Authorization: Bearer <key>` 和 `x-api-key: <key>`。
- 若 `settings.json` 的 `env` 中已配置 `ANTHROPIC_BASE_URL` / `ANTHROPIC_AUTH_TOKEN`，其优先级高于 shell 环境变量，请确保两处一致。
- 使用普通 Anthropic SDK 时，将 `base_url` 设为 `http://127.0.0.1:8787`，`api_key` 设为 `-proxy-api-key` 的值即可。

### 4. 启用 HTTPS

同时传入 `-tls-cert` 和 `-tls-key`（PEM 格式）即启用 HTTPS；都不传则为 HTTP；只传一个会报错退出。

```bash
./codebuddy-adapter -proxy-api-key my-secret \
  -tls-cert /root/codebuddy-adapter/cert.pem \
  -tls-key /root/codebuddy-adapter/key.pem
```

本地测试可以生成自签证书（包含 `localhost` 和 `127.0.0.1` 的 SAN）：

```bash
openssl req -x509 -newkey rsa:2048 -nodes -days 365 \
  -keyout key.pem -out cert.pem \
  -subj "/CN=localhost" \
  -addext "subjectAltName=DNS:localhost,IP:127.0.0.1"
```

启用 HTTPS 后客户端地址改为 `https://127.0.0.1:8787`。自签证书需要让客户端信任：

```bash
# Node 客户端（如 Claude Code）
export NODE_EXTRA_CA_CERTS=/root/codebuddy-adapter/cert.pem
# curl
curl --cacert /root/codebuddy-adapter/cert.pem https://127.0.0.1:8787/healthz
```

其他客户端请按其支持的方式信任证书，或改用受信任 CA 签发的正式证书。

### 5. 本地验证

```bash
# 非流式
curl -s http://127.0.0.1:8787/v1/messages \
  -H "Authorization: Bearer my-secret" \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}'

# 流式
curl -N -s http://127.0.0.1:8787/v1/messages \
  -H "Authorization: Bearer my-secret" \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-opus-5-5","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hello"}]}'
```

启用 HTTPS 后把 `http://` 换成 `https://`，并让 curl 信任证书（`--cacert cert.pem` 或 `-k`）。

### 6. 后台运行（systemd）

```ini
# /etc/systemd/system/codebuddy-adapter.service
[Unit]
Description=codebuddy-adapter
After=network-online.target

[Service]
ExecStart=/root/codebuddy-adapter/codebuddy-adapter -proxy-api-key my-secret
Restart=on-failure
RestartSec=3

[Install]
WantedBy=multi-user.target
```

```bash
chmod 600 /etc/systemd/system/codebuddy-adapter.service   # 文件里有口令，限制权限
systemctl daemon-reload
systemctl enable --now codebuddy-adapter
journalctl -u codebuddy-adapter -f
```

凭据文件对运行服务的用户必须可读；默认路径为 `/root/.config/codebuddy-adapter/credentials.json`。

## 命令行参数

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-addr` | `127.0.0.1:8787` | 监听地址。仅本机使用保持默认；需要局域网/容器访问时设 `0.0.0.0:8787`（务必同时设置 `-proxy-api-key`） |
| `-base-url` | `https://copilot.tencent.com/v2` | CodeBuddy API 前缀，聊天请求发往 `<base-url>/chat/completions`；模型列表由其中的 `/v2` 替换为 `/v3/config` |
| `-model` | 自动（当前免费模型） | 固定使用的上游模型 ID；不传时启动时从上游 `/v3/config` 自动选择当前免费模型（多个时选免费活动开始时间最新的；失败时回退 `hy4.1-flash`）；传 `Null`（如 `-model Null`）则原样透传请求里的 `model` |
| `-proxy-api-key` | 空 | 客户端访问口令。设置后要求请求的 `Authorization: Bearer` 或 `x-api-key` 与之一致 |
| `-login` | `false` | 浏览器登录 CodeBuddy，保存凭据后退出 |
| `-creds-file` | `~/.config/codebuddy-adapter/credentials.json` | `-login` 写入、启动时读取的凭据文件路径 |
| `-tls-cert` | 空 | HTTPS 证书文件（PEM）。与 `-tls-key` 同时提供才启用 HTTPS |
| `-tls-key` | 空 | HTTPS 私钥文件（PEM）。与 `-tls-cert` 配合使用 |
| `-token` | 空 | 直接指定 CodeBuddy access token（静态令牌，不会自动刷新），优先级高于凭据文件；用了 `-login` 就无需设置 |
| `-user-id` | 空 | 发往上游的 `X-User-Id`；`-login` 保存的凭据里已带 uid，会自动携带 |
| `-enterprise-id` | 空 | 企业账号 ID，同时发送 `X-Enterprise-Id` / `X-Tenant-Id` |
| `-domain` | 空 | 发送 `X-Domain`；不设置时默认使用 `-login` 保存的账号域名（无凭据文件时用 `-base-url` 的主机名） |
| `-device-token` | 空 | 发送 `X-Device-Token`（Turing Shield 风控 token，上游强制要求时使用） |
| `-reasoning-effort` | 空 | 设置后每个上游请求附带 `reasoning_effort`（取值取决于模型，例如 `high`） |

`./codebuddy-adapter -h` 可查看完整帮助。

## 模型

- 默认模型：启动时从上游 `/v3/config` 自动选择当前免费模型（多个免费模型时选免费活动开始时间最新的；当前为 `hy4.1-flash`）；上游目录不可用时回退 `hy4.1-flash`。
- 可用模型 ID 示例：`hy4.1-flash`、`hy4.1-flash-paid`、`hy4std`、`deepseek-v4.1-flash`、`deepseek-v4-pro`、`glm-5.4`、`glm-5.3-flash`、`kimi-k3.2-flash`、`minimax-m4`、`mimo-v2.6-pro`（实际可用范围以账号权限为准）。
- 切换模型：启动时改 `-model`，例如 `./codebuddy-adapter -model deepseek-v4.1-flash -proxy-api-key my-secret`。
- 按请求中的 `model` 透传：`-model Null`。此时由客户端传入 CodeBuddy 认识的模型 ID（Claude Code 可通过 `ANTHROPIC_MODEL` / `--model` 指定）。
- `GET /v1/models` 会向上游 `/v3/config` 拉取当前账号可用的模型列表，并在 `display_name`、`credits`、`promotions` 中带上价格与促销配置（如基础积分倍率、限时免费/折扣活动及有效期）；上游不可用时直接返回错误。

## 常见问题

| 现象 | 原因 / 处理 |
| --- | --- |
| `401 no CodeBuddy credentials` | 没有可用的上游凭据：执行 `./codebuddy-adapter -login`，或启动时加 `-token`，或（未设 `-proxy-api-key` 时）让客户端直接携带 CodeBuddy token |
| `401 invalid proxy api key` | 客户端的 `ANTHROPIC_AUTH_TOKEN` / `ANTHROPIC_API_KEY` 与启动参数 `-proxy-api-key` 不一致 |
| `401 CodeBuddy upstream returned ...`，日志有 `CodeBuddy token refresh failed` | 上游 token 失效且自动刷新失败：重新执行 `./codebuddy-adapter -login`；企业账号或上游要求风控头时补充 `-enterprise-id` / `-device-token` |
| 客户端没有请求到转接层 | 确认 base URL 为 `http(s)://127.0.0.1:8787`；使用 Claude Code 时检查 `~/.claude/settings.json` 的 `env` 是否覆盖了 `ANTHROPIC_BASE_URL` / `ANTHROPIC_AUTH_TOKEN` |
| 上游报模型不存在 / 无权限 | 检查 `-model` 是否在该账号可用范围内，或先用 `-model Null` 透传请求中的模型 ID |
| `400 ... 11128 Illegal API invocation from an unapproved channel` | 上游渠道校验拒绝了请求中的客户端特征文本。转接层会清理已知的 billing header 行与旧版 Claude Code 身份句；若仍出现，说明 `system` 中还包含其他被上游判定为未授权客户端的文本 |
| 端口被占用 | 用 `-addr 127.0.0.1:<其他端口>` 换一个端口 |
| 启动报 `-tls-cert and -tls-key must be provided together` | 启用 HTTPS 需要同时提供证书和私钥两个 PEM 文件 |
| HTTPS 客户端报证书不受信任（如 `self-signed certificate` / `x509: certificate signed by unknown authority`） | 自签证书需要客户端信任：Node 客户端设置 `NODE_EXTRA_CA_CERTS=/path/cert.pem`，curl 加 `--cacert cert.pem`，或改用受信任 CA 签发的证书 |

## 目录结构

| 文件 | 说明 |
| --- | --- |
| `main.go` | 程序入口、命令行参数解析、`Config`、HTTP/HTTPS 服务启动 |
| `server.go` | `Server` 类型、路由注册、客户端鉴权、上游凭据解析与请求、通用 HTTP/JSON/ID 辅助函数 |
| `upstream.go` | CodeBuddy 上游 OpenAI 兼容 Chat Completions 接口的数据结构（请求体、流式分片、usage、错误） |
| `catalog.go` | 模型目录（`/v3/config`）解析、默认免费模型选择与 `/v1/models` |
| `anthropic.go` | Anthropic Messages API 类型、请求转换与处理器（`/v1/messages`、`count_tokens`） |
| `stream.go` | 上游 SSE 解析、Anthropic 流式 SSE 事件转换与非流式聚合 |
| `auth.go` | `-login` 登录流程、凭据文件读写、token 过期按需刷新与后台主动刷新 |
| `README.md` | 本文件 |
