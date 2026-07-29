# Aster Gateway

Aster Gateway 是一个由个人持续维护、独立实现的 AI 模型接口网关，用于通过统一的运维入口管理经过授权的模型服务商，并逐步提供兼容 OpenAI 接口格式的调用能力。

目前已完成 Go 服务和 React/TypeScript 前端工程，以及集中配置、结构化日志、SQLite 持久化、管理员认证、角色权限控制、下游 API 令牌、上游服务商渠道加密存储、OpenAI 官方模型发现、非流式与 SSE 流式 Chat Completions、Responses API 转发，以及经过独立转换测试的 Anthropic Messages 与 Gemini GenerateContent 内部适配器。Anthropic 和 Gemini 适配器尚未接入公开接口的生产选路；智能路由和额度管理将在后续能力设计完成后逐步实现。

## 项目结构

```text
cmd/server/       Go 服务进程入口
internal/app/     HTTP 应用与接口契约
internal/apitoken/ 下游 API 令牌生命周期
internal/config/  环境配置加载与校验
internal/credential/ 上游凭据认证加密
internal/logging/ JSON 结构化日志
internal/modelapi/ 供应商无关的模型请求规范化
internal/httpx/   HTTP JSON 响应工具
internal/identity/ 用户、密码、JWT 与认证服务
internal/provider/ 服务商渠道领域
internal/storage/ 数据库连接与迁移
internal/upstream/ 官方上游协议适配器
frontend/         React 和 TypeScript 前端应用
.github/          持续集成配置
```

各迭代的内部设计文档保存在 Git 仓库之外，不会提交到项目历史中。

## 环境要求

- Go 1.24 或更高版本
- Node.js 24 或更高版本
- npm 11 或更高版本

## 启动后端

```bash
go run ./cmd/server
```

服务默认监听 `127.0.0.1:8080`，可以通过下面的命令检查服务状态：

```bash
curl http://127.0.0.1:8080/healthz
curl http://127.0.0.1:8080/readyz
```

当前支持的环境变量：

| 环境变量 | 默认值 | 作用 |
| --- | --- | --- |
| `APP_NAME` | `aster-gateway` | 应用名称 |
| `APP_VERSION` | `dev` | 对外返回的应用版本 |
| `APP_ENV` | `development` | 运行环境：`development`、`test` 或 `production` |
| `HTTP_ADDR` | `127.0.0.1:8080` | HTTP 服务监听地址 |
| `HTTP_READ_HEADER_TIMEOUT` | `5s` | 请求头读取超时 |
| `HTTP_READ_TIMEOUT` | `30s` | 请求读取超时 |
| `HTTP_WRITE_TIMEOUT` | `30s` | 每次实际响应写入的超时；SSE 事件刷新后立即清除，事件间空闲不计入 |
| `HTTP_IDLE_TIMEOUT` | `90s` | 空闲连接超时 |
| `HTTP_SHUTDOWN_TIMEOUT` | `10s` | 优雅关闭超时 |
| `LOG_LEVEL` | `info` | 最低日志级别 |
| `DATABASE_DRIVER` | `sqlite` | 数据库驱动，当前仅支持 SQLite |
| `DATABASE_DSN` | `file:aster-gateway.db` | SQLite 数据库地址 |
| `DATABASE_MAX_OPEN_CONNS` | `1` | 最大打开连接数 |
| `DATABASE_MAX_IDLE_CONNS` | `1` | 最大空闲连接数 |
| `AUTH_ISSUER` | `aster-gateway` | JWT 签发者 |
| `AUTH_JWT_SECRET` | 开发环境专用值 | JWT 签名密钥，生产环境必须显式配置至少 32 字节 |
| `AUTH_ACCESS_TOKEN_TTL` | `1h` | 管理端访问令牌有效期 |
| `AUTH_BCRYPT_COST` | `12` | bcrypt 密码哈希成本，允许 10 到 14 |
| `AUTH_BOOTSTRAP_ADMIN_EMAIL` | 空 | 首位管理员邮箱，必须与密码同时配置 |
| `AUTH_BOOTSTRAP_ADMIN_PASSWORD` | 空 | 首位管理员密码，长度 12 到 72 字节 |
| `PROVIDER_CREDENTIAL_KEY` | 开发环境专用值 | 标准 Base64 编码的 32 字节上游凭据主密钥，生产环境必须显式配置 |
| `PROVIDER_REQUEST_TIMEOUT` | `15s` | 模型发现和非流式请求的总超时，也是流式连接、请求上传与响应头返回的完整打开时限；允许 1 秒到 2 分钟 |
| `PROVIDER_STREAM_IDLE_TIMEOUT` | `60s` | 两个完整 SSE 事件之间的最大等待时间，允许 1 秒到 5 分钟 |
| `PROVIDER_STREAM_MAX_DURATION` | `10m` | 单次 SSE 流的最大时长，允许 1 秒到 30 分钟且不得短于空闲超时 |

配置在服务启动前统一校验。可以复制 `.env.example` 查看完整示例；程序不会自动读取 `.env` 文件，需要由终端、容器或部署平台注入环境变量。

首次启动时可以临时注入管理员引导配置。数据库已有用户后，该配置不会重复创建用户：

```powershell
$env:AUTH_BOOTSTRAP_ADMIN_EMAIL = "admin@example.com"
$env:AUTH_BOOTSTRAP_ADMIN_PASSWORD = "replace-with-a-strong-password"
$env:AUTH_JWT_SECRET = "replace-with-at-least-32-random-characters"
$env:PROVIDER_CREDENTIAL_KEY = "<base64-encoded-32-random-bytes>"
go run ./cmd/server
```

管理员创建成功后，应从长期运行环境中移除引导密码。

## 容器运行

镜像以非 root 用户运行，并把 `/data` 作为默认 SQLite 数据目录。生产使用时应挂载持久化卷，并显式注入生产密钥：

```bash
docker build -t aster-gateway .
docker run --rm -p 8080:8080 \
  -v aster-gateway-data:/data \
  -e APP_ENV=production \
  -e AUTH_JWT_SECRET="<at-least-32-random-bytes>" \
  -e PROVIDER_CREDENTIAL_KEY="<base64-encoded-32-random-bytes>" \
  aster-gateway
```

容器内默认数据库地址为 `file:/data/aster-gateway.db`；宿主机直接运行时仍使用配置表中的开发默认值。

## 管理端接口

| 方法 | 路径 | 权限 | 作用 |
| --- | --- | --- | --- |
| `POST` | `/api/v1/auth/login` | 公开 | 使用后台邮箱和密码登录 |
| `GET` | `/api/v1/auth/me` | 已登录 | 读取当前用户 |
| `GET` | `/api/v1/admin/users` | `admin` | 列出后台用户 |
| `POST` | `/api/v1/admin/users` | `admin` | 创建 `admin` 或 `operator` |
| `GET` | `/api/v1/admin/api-tokens` | `admin` | 列出下游 API 令牌元数据 |
| `POST` | `/api/v1/admin/api-tokens` | `admin` | 创建下游 API 令牌 |
| `DELETE` | `/api/v1/admin/api-tokens/{id}` | `admin` | 幂等撤销下游 API 令牌 |
| `GET` | `/api/v1/admin/channels` | `admin` | 列出服务商渠道公开元数据 |
| `POST` | `/api/v1/admin/channels` | `admin` | 创建渠道并加密保存凭据 |
| `PATCH` | `/api/v1/admin/channels/{id}/status` | `admin` | 启用或禁用渠道 |
| `PUT` | `/api/v1/admin/channels/{id}/credential` | `admin` | 轮换渠道加密凭据 |
| `GET` | `/api/v1/admin/channels/{id}/models` | `admin` | 实时发现启用渠道可访问的 OpenAI 模型 |

受保护接口使用 `Authorization: Bearer <access_token>`。访问令牌是短期 JWT；服务会在每次请求中重新确认数据库用户仍处于启用状态。

下游 API 令牌格式为 `ag_<public-id>_<secret>`。完整令牌只在创建成功时返回一次，数据库只保存 secret 摘要；列表接口只返回公开前缀、状态、过期时间和使用时间。请在创建后立即把完整令牌保存到安全的密钥管理系统。

服务商渠道凭据使用 AES-256-GCM 认证加密后保存。管理接口只返回 `credential_configured`，不提供读取凭据明文或密文的能力。当前可保存 `openai`、`anthropic` 和 `gemini` 三类渠道；新渠道默认禁用，管理员确认配置后才能显式启用。

当前模型发现仅支持启用的 `openai` 渠道，并通过官方 `GET /models` 实时读取结果。请求使用 Bearer API Key、受配置超时限制并拒绝重定向；返回模型以当前渠道凭据实际可访问的集合为准，不硬编码“最新模型”。模型发现结果不会写入数据库。`anthropic` 和 `gemini` 渠道调用该接口时，会在解密凭据前返回明确的能力不支持错误。

## 模型调用接口

| 方法 | 路径 | 权限 | 作用 |
| --- | --- | --- | --- |
| `POST` | `/v1/chat/completions` | 下游 API Token | 转发非流式或 SSE 流式 OpenAI Chat Completions 请求 |
| `POST` | `/v1/responses` | 下游 API Token | 转发非流式或语义化 SSE 流式 OpenAI Responses 请求 |

调用方使用创建时一次性返回的 `ag_...` 令牌作为 Bearer API Key。为了在路由策略尚未启用时保持结果确定，数据库中必须恰好存在一个状态为 `active` 的 `openai` 渠道；没有启用渠道或同时启用了多个渠道都会返回 `503 provider_unavailable`，服务不会静默选择任意渠道。

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer <ag-api-token>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4.1-mini",
    "messages": [
      {
        "role": "user",
        "content": "请用一句话介绍 Aster Gateway"
      }
    ]
  }'
```

流式请求使用相同接口，并通过 `stream_options.include_usage` 请求终止标记前的完整用量块：

```bash
curl -N http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer <ag-api-token>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4.1-mini",
    "messages": [
      {
        "role": "user",
        "content": "请逐步说明 SSE 的作用"
      }
    ],
    "stream": true,
    "stream_options": {
      "include_usage": true
    }
  }'
```

Responses 非流式请求示例：

```bash
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer <ag-api-token>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4.1-mini",
    "input": "请用一句话介绍 Aster Gateway",
    "store": false
  }'
```

Responses 流式请求使用语义化事件，并以 `response.completed`、`response.failed`、`response.incomplete` 或 `error` 结束：

```bash
curl -N http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer <ag-api-token>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4.1-mini",
    "input": "请逐步说明 Responses API 的事件流",
    "store": false,
    "stream": true,
    "stream_options": {
      "include_obfuscation": false
    }
  }'
```

当前转发契约：

- `stream` 省略或设为 `false` 时返回完整 JSON；设为 `true` 时返回 `text/event-stream`。
- Chat Completions 保留 `chat.completion.chunk`、最终用量块和 `data: [DONE]`；Responses 保留带 `type` 的语义事件，不使用 `[DONE]`。
- `stream_options` 只允许用于流式请求。Chat Completions 校验 `include_usage` 和 `include_obfuscation`；Responses 校验 `include_obfuscation`，未知扩展字段保持透明。
- 两个接口的请求体和非流式成功响应上限均为 16 MiB。Chat Completions 单个 SSE 事件上限为 2 MiB；Responses 最终事件可能携带完整对象，因此单事件上限为 16 MiB。
- `input`、`messages`、`tools`、`tool_choice`、多模态内容、结构化输出、状态引用和其他官方扩展字段以原始 JSON 语义转发。
- 网关不执行工具、不下载媒体，也不把请求正文、SSE 事件或模型输出写入日志。
- 非流式成功响应经过最低 `chat.completion` 或 `response` 对象契约校验后完整返回，未知字段不会因固定 DTO 被删除。
- SSE 只按完整事件写入并立即刷新；整段流不会完整缓冲、写入磁盘或记录到日志。
- 客户端断开会取消对应上游请求。流式响应分别限制完整打开阶段、事件空闲时间、整段最大时长和每个下游事件写入时间。
- 首事件提交前的上游错误仍返回 OpenAI 形状 JSON；提交 200 后的超时或异常只结束 SSE，不会把 JSON 错误混入事件流。
- 每个请求最多调用上游一次；非流式和流式请求都不会自动重试，避免重复生成和重复计费。
- 成功与错误响应都设置 `Cache-Control: no-store`。

OpenAI 官方说明 Responses 默认会存储。Aster Gateway 不会静默插入或改写 `store`；需要无状态调用时请显式设置 `"store": false`。

常见错误：

| HTTP | code | 说明 |
| ---: | --- | --- |
| `401` | `invalid_api_key` | 下游 API Token 缺失、无效、过期或已撤销 |
| `400` | `invalid_request` / `invalid_type` / `unsupported_value` | 请求字段不合法或流式选项与请求模式不匹配 |
| `413` | `request_too_large` | 请求正文超过 16 MiB |
| `409` | `provider_operation_unsupported` | 当前渠道协议不支持所请求的管理操作 |
| `503` | `provider_unavailable` | 没有唯一启用的 OpenAI 渠道 |
| `400` | `provider_rejected_request` | 上游拒绝模型或调用参数 |
| `429` | `provider_rate_limited` | 上游触发限流 |
| `502` | `provider_authentication_failed` / `provider_unavailable` | 上游凭据或服务异常 |
| `504` | `provider_timeout` | 上游请求超过配置时限 |

请求格式以 [OpenAI Chat Completions 官方接口](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create) 和 [OpenAI Responses 官方接口](https://developers.openai.com/api/reference/resources/responses/methods/create) 为依据。Aster Gateway 只使用管理员明确配置的服务商 API Key，不支持消费者 ChatGPT 账号转换或账号池。

## 启动前端

```bash
cd frontend
npm install
npm run dev
```

开发环境中，Vite 会将 `/healthz` 和 `/readyz` 请求代理到本地 Go 服务。

## 质量检查

```bash
go test ./...
go vet ./...
go build ./...
cd frontend
npm run typecheck
npm run build
```

也可以在安装依赖后通过根目录的 `Makefile` 执行统一检查：

```bash
make check
```

## 当前功能

- Go HTTP 服务及优雅关闭。
- `GET /healthz` 健康检查接口。
- `GET /readyz` 数据库就绪检查接口。
- 启动前集中配置解析与完整校验。
- 基于 `log/slog` 的 JSON 日志和 HTTP 访问日志。
- 统一、可脱敏的 API 错误响应。
- 基于 `database/sql` 的 SQLite 连接与幂等迁移。
- bcrypt 密码哈希、管理员引导和严格 HS256 JWT。
- `admin`、`operator` 两级后台角色权限控制。
- 登录、当前用户和管理员用户管理接口。
- 下游 API 令牌创建、验证、列出、过期检查与幂等撤销。
- API 令牌仅一次展示，数据库只保存不可逆摘要。
- 服务商渠道创建、列表、启停和凭据轮换。
- 上游凭据 AES-256-GCM 认证加密及渠道上下文绑定。
- OpenAI 官方 API Key 鉴权和实时模型发现。
- Anthropic Messages 请求、非流式响应和 SSE 事件的内部双向适配及安全上游客户端。
- Gemini GenerateContent 请求、非流式响应和 SSE 事件的内部双向适配及安全上游客户端。
- 上游超时、限流、认证、不可用及异常响应的稳定错误映射。
- 使用下游 API Token 的 Chat Completions 与 Responses 公共接口，均支持非流式和 SSE 流式调用。
- 工具调用、多模态内容、结构化输出和未来 JSON 字段透明转发。
- 唯一启用渠道的确定性选择和上下游 Bearer 凭据隔离。
- 请求、非流式响应与 SSE 单事件大小限制，以及 OpenAI 形状错误响应。
- SSE 完整事件校验与逐事件刷新；Chat Completions 支持 `[DONE]` 及最终用量块，Responses 支持语义化终止事件。
- 客户端断开取消、流空闲超时、最大时长和逐事件写截止时间。
- React/TypeScript 运维界面基础。
- Go 单元测试和静态检查。
- 前端类型检查与生产构建。
- GitHub Actions 持续集成。
- 后端容器构建文件。

## 安全边界

当前能力允许管理员保存明确授权的模型服务商 API 凭据，并通过下游 API Token 发起非流式或 SSE 流式 Chat Completions 与 Responses 请求；不包含消费者账号转换或账号池。下游 API Token 只授权应用调用网关，不代表任何上游模型账户。上游凭据只在请求生命周期内解密，并替换下游 Authorization 后发送。

Responses 的 `store`、`previous_response_id` 和会话相关字段会按原始 JSON 透明转发，网关目前不会把上游响应资源的所有权绑定到具体下游令牌。只应向受信任的调用方开放该接口；不需要上游存储时应显式设置 `"store": false`。主密钥轮换、完整 SSRF 防护、响应资源生命周期隔离、调用审计和流量限制尚未实现；在这些安全控制完成前，不要把服务直接暴露到不可信公网。

## 开发方式

项目按照能力里程碑推进。每个迭代遵循以下流程：

1. 在仓库外完成本次设计文档。
2. 明确接口、数据结构、安全风险和验收条件。
3. 实现当前范围内的前后端代码。
4. 通过测试、静态检查和生产构建。
5. 创建范围清晰的 Git 提交。
