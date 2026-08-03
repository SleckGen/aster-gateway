# Aster Gateway

Aster Gateway 是一个由个人持续维护、独立实现的 AI 模型接口网关，用于通过统一的运维入口管理经过授权的模型服务商，并逐步提供兼容 OpenAI 接口格式的调用能力。

目前已完成 Go 服务和 React/TypeScript 管理后台，以及集中配置、结构化日志、SQLite 持久化、管理员认证、角色权限控制、下游 API 令牌、上游服务商渠道加密存储、OpenAI 官方模型发现、非流式与 SSE 流式 Chat Completions、Responses API 转发，以及 OpenAI、Anthropic Messages 与 Gemini GenerateContent 的多渠道路由。路由支持同协议优先级、权重、提交前故障转移和进程内熔断；模型调用同时具备输出额度预留、累计用量结算、失败释放、入口速率与并发保护，以及可查询的持久化安全审计轨迹。服务提供逐次拨号的公网地址守卫、精确 CORS 白名单、浏览器安全响应头、敏感日志字段脱敏、Prometheus 指标、W3C 链路上下文、存活与就绪探测和管理员运行诊断；管理后台支持管理员登录、标签页级会话恢复、运行概览，以及渠道创建、筛选、启停、路由调整、凭据轮换和 OpenAI 模型发现。

## 项目结构

```text
cmd/server/       Go 服务进程入口
internal/app/     HTTP 应用与接口契约
internal/abuse/   登录和模型入口速率与并发保护
internal/apitoken/ 下游 API 令牌生命周期
internal/audit/   安全审计事件模型与服务
internal/config/  环境配置加载与校验
internal/credential/ 上游凭据认证加密
internal/logging/ JSON 结构化日志
internal/modelapi/ 供应商无关的模型请求规范化
internal/observability/ 指标注册表与 W3C 链路传播
internal/routing/ 多渠道选择、故障转移与熔断
internal/httpx/   HTTP JSON 响应工具
internal/identity/ 用户、密码、JWT 与认证服务
internal/provider/ 服务商渠道领域
internal/storage/ 数据库连接与迁移
internal/upstream/ 官方上游协议适配器
internal/usage/   用量解析、额度预留与幂等结算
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
curl http://127.0.0.1:8080/metrics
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
| `HTTP_CORS_ALLOWED_ORIGINS` | 开发环境为 `http://127.0.0.1:5173`，生产环境为空 | 逗号分隔的精确浏览器来源；生产环境只接受 HTTPS，空值禁止跨域 |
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
| `PROVIDER_REQUEST_TIMEOUT` | `15s` | 单次模型发现或非流式上游调用的超时，也是单次流式连接、请求上传与响应头返回的完整打开时限；允许 1 秒到 2 分钟 |
| `PROVIDER_STREAM_IDLE_TIMEOUT` | `60s` | 两个完整 SSE 事件之间的最大等待时间，允许 1 秒到 5 分钟 |
| `PROVIDER_STREAM_MAX_DURATION` | `10m` | 单次 SSE 流的最大时长，允许 1 秒到 30 分钟且不得短于空闲超时 |
| `ROUTING_MAX_ATTEMPTS` | `2` | 单个下游请求最多实际调用的不同渠道数，允许 1 到 5；设为 1 可关闭自动故障转移 |
| `ROUTING_TOTAL_TIMEOUT` | `25s` | 候选选择和提交前故障转移的总预算，允许 1 秒到 5 分钟且不得短于单次上游超时 |
| `ROUTING_FAILURE_THRESHOLD` | `3` | 普通渠道健康故障触发熔断前允许的连续失败次数，允许 1 到 20 |
| `ROUTING_OPEN_DURATION` | `30s` | 普通故障或认证失败后的渠道熔断时长，允许 1 秒到 10 分钟 |
| `ROUTING_RATE_LIMIT_DURATION` | `10s` | 渠道受到上游限流后的独立冷却时长，允许 1 秒到 10 分钟 |
| `USAGE_RESERVATION_TTL` | `15m` | 未结算输出预留的崩溃恢复租约，允许 1 分钟到 1 小时，且必须覆盖路由总预算与最长流生命周期之和 |
| `ABUSE_LOGIN_IP_LIMIT` | `30` | 单来源地址在登录窗口内允许的请求数 |
| `ABUSE_LOGIN_IDENTITY_LIMIT` | `5` | 单来源地址与规范化邮箱组合在登录窗口内允许的请求数 |
| `ABUSE_LOGIN_WINDOW` | `15m` | 登录速率窗口，允许 1 秒到 24 小时 |
| `ABUSE_MODEL_IP_LIMIT` | `300` | 单来源地址在模型窗口内允许的请求数 |
| `ABUSE_MODEL_TOKEN_LIMIT` | `60` | 单个有效 API 令牌在模型窗口内允许的请求数 |
| `ABUSE_MODEL_WINDOW` | `1m` | 模型速率窗口，允许 1 秒到 24 小时 |
| `ABUSE_MODEL_TOKEN_CONCURRENCY` | `4` | 单个有效 API 令牌允许的在途模型请求数 |
| `ABUSE_MODEL_GLOBAL_CONCURRENCY` | `100` | 当前进程允许的在途模型请求总数，不得小于单令牌上限 |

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
| `PATCH` | `/api/v1/admin/users/{id}/status` | `admin` | 启用或停用其他后台用户 |
| `GET` | `/api/v1/admin/api-tokens` | `admin` | 列出下游 API 令牌元数据 |
| `POST` | `/api/v1/admin/api-tokens` | `admin` | 创建下游 API 令牌 |
| `DELETE` | `/api/v1/admin/api-tokens/{id}` | `admin` | 幂等撤销下游 API 令牌 |
| `PUT` | `/api/v1/admin/api-tokens/{id}/quota` | `admin` | 设置全生命周期输出令牌额度；`null` 表示无限 |
| `GET` | `/api/v1/admin/usage` | `admin` | 查询已结算用量，可按 `user_id`、`api_token_id` 和 `limit` 筛选 |
| `GET` | `/api/v1/admin/audit-events` | `admin` | 查询审计事件，可按动作、结果、用户、API 令牌和数量筛选 |
| `GET` | `/api/v1/admin/channels` | `admin` | 列出服务商渠道公开元数据 |
| `POST` | `/api/v1/admin/channels` | `admin` | 创建渠道并加密保存凭据 |
| `PATCH` | `/api/v1/admin/channels/{id}/status` | `admin` | 启用或禁用渠道 |
| `PUT` | `/api/v1/admin/channels/{id}/credential` | `admin` | 轮换渠道加密凭据 |
| `PUT` | `/api/v1/admin/channels/{id}/routing` | `admin` | 原子更新渠道优先级和权重 |
| `GET` | `/api/v1/admin/channels/{id}/models` | `admin` | 实时发现启用渠道可访问的 OpenAI 模型 |
| `GET` | `/api/v1/admin/diagnostics` | `admin` | 读取进程、HTTP、Go 运行时和数据库连接池诊断快照 |

受保护接口使用 `Authorization: Bearer <access_token>`。访问令牌是短期 JWT；服务会在每次请求中重新确认数据库用户仍处于启用状态。

每个请求都会获得服务端生成的 `X-Request-ID` 和符合 W3C Trace Context 的 `traceparent`。合法入站链路会继续使用原 trace ID，并为当前服务和每次上游调用创建独立 span ID；请求号与链路号会进入访问日志，但不会作为指标标签。登录、管理端写操作和公共模型调用会形成只追加审计事件，记录可信主体、固定动作、结果、资源 ID、直接连接来源和状态码；不会记录密码、JWT、API Key、Authorization、查询参数、提示词、工具参数或模型输出。审计查询默认返回 50 条、最多 200 条。审计追加发生在请求处理结束后；数据库写入失败会记录脱敏错误，但不能回滚已经提交的 HTTP 响应。

## 运行观测

`GET /healthz` 只表示进程存活；`GET /readyz` 会探测数据库，依赖不可用时返回稳定的 `503 service_not_ready`。`GET /metrics` 输出 Prometheus 0.0.4 文本，包含固定路由模板的 HTTP 请求量与耗时、上游服务商结果与耗时、数据库就绪探测、在途请求数、构建信息和 Go 运行时容量。该端点不包含用户、令牌、渠道、模型、IP、请求号或原始路径，但默认与业务接口监听同一地址，生产部署时仍应由入口网络策略限制抓取来源。

管理员诊断接口返回服务启动时间、累计 HTTP 摘要、Go 堆内存和协程数，以及数据库 Ping 延迟和连接池状态。管理后台的“运行诊断”区域会展示这些数据。诊断接口不会返回 DSN、环境变量、凭据或业务实体；当前链路能力只负责上下文传播与日志关联，不包含外部追踪存储或采样导出器。

下游 API 令牌格式为 `ag_<public-id>_<secret>`。完整令牌只在创建成功时返回一次，数据库只保存 secret 摘要；列表接口返回公开前缀、状态、过期时间、使用时间以及输出额度的上限、已用、预留和剩余计数。创建令牌时可通过 `output_token_limit` 设置全生命周期额度，省略或传 `null` 表示无限。请在创建后立即把完整令牌保存到安全的密钥管理系统。

服务商渠道凭据使用 AES-256-GCM 认证加密后保存。管理接口只返回 `credential_configured`，不提供读取凭据明文或密文的能力。当前可保存 `openai`、`anthropic` 和 `gemini` 三类渠道；新渠道默认禁用，管理员确认配置后才能显式启用。渠道 `priority` 允许 `0..1000` 且数值越小越优先，`weight` 允许 `1..1000` 并决定同优先级渠道的相对首选概率；两者默认均为 `100`。

当前模型发现仅支持启用的 `openai` 渠道，并通过官方 `GET /models` 实时读取结果。请求使用 Bearer API Key、受配置超时限制并拒绝重定向；返回模型以当前渠道凭据实际可访问的集合为准，不硬编码“最新模型”。模型发现结果不会写入数据库。`anthropic` 和 `gemini` 渠道调用该接口时，会在解密凭据前返回明确的能力不支持错误。

## 模型调用接口

| 方法 | 路径 | 权限 | 作用 |
| --- | --- | --- | --- |
| `POST` | `/v1/chat/completions` | 下游 API Token | 转发非流式或 SSE 流式 OpenAI Chat Completions 请求 |
| `POST` | `/v1/responses` | 下游 API Token | 转发非流式或语义化 SSE 流式 OpenAI Responses 请求 |

调用方使用创建时一次性返回的 `ag_...` 令牌作为 Bearer API Key。Chat Completions 通过模型名前缀显式确定服务商：没有保留前缀的模型使用 OpenAI，`anthropic/<model>` 使用 Anthropic，`gemini/<model>` 使用 Gemini；发送给 Anthropic 或 Gemini 前会移除前缀。其他包含 `/` 的模型名仍按原值发送给 OpenAI，以兼容自定义 OpenAI 协议服务。Responses 始终保持 OpenAI 专属。

路由只在已经确定的同一服务商协议内比较渠道，不会把一个模型名跨协议盲目重试。系统先选择数值最小的可用 `priority`，再按 `weight` 从同优先级渠道中抽取；当前优先级没有可用渠道或调用失败后，才会考虑下一优先级。没有可用渠道或所有渠道均处于熔断、限流冷却状态时返回 `503 provider_unavailable`。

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
    ],
    "max_completion_tokens": 1024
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
    "max_output_tokens": 1024,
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
    "max_output_tokens": 1024,
    "store": false,
    "stream": true,
    "stream_options": {
      "include_obfuscation": false
    }
  }'
```

当前转发契约：

- `stream` 省略或设为 `false` 时返回完整 JSON；设为 `true` 时返回 `text/event-stream`。
- 有限额度令牌必须在 Chat Completions 中声明 `max_completion_tokens` 或 `max_tokens`，在 Responses 中声明 `max_output_tokens`。网关会在访问上游前预留该上限，成功后只扣除最终有效尝试报告的实际输出，失败或租约到期会释放预留。
- 没有保留模型前缀的 Chat Completions 请求保留最低校验后的 OpenAI 原始 JSON；Anthropic 与 Gemini 请求使用严格的供应商无关模型规范化和协议转换。
- Chat Completions 保留 `chat.completion.chunk`、最终用量块和 `data: [DONE]`；Responses 保留带 `type` 的语义事件，不使用 `[DONE]`。
- 流式聊天内部始终向上游请求累计用量；调用方未设置 `stream_options.include_usage` 时，独立用量块只用于结算而不会写入下游响应。Responses 从终止事件的 `response.usage` 完成结算。
- `stream_options` 只允许用于流式请求。Chat Completions 校验 `include_usage` 和 `include_obfuscation`；Responses 校验 `include_obfuscation`，未知扩展字段保持透明。
- 两个接口的请求体和非流式成功响应上限均为 16 MiB。Chat Completions 单个 SSE 事件上限为 2 MiB；Responses 最终事件可能携带完整对象，因此单事件上限为 16 MiB。
- OpenAI 路径中的 `input`、`messages`、`tools`、`tool_choice`、多模态内容、结构化输出、状态引用和其他官方扩展字段以原始 JSON 语义转发；Anthropic 与 Gemini 路径只接受能够由当前规范化层无损转换的字段。
- 网关不执行工具、不下载媒体，也不把请求正文、SSE 事件或模型输出写入日志。
- 非流式成功响应经过最低 `chat.completion` 或 `response` 对象契约校验后完整返回，未知字段不会因固定 DTO 被删除。
- SSE 只按完整事件写入并立即刷新；整段流不会完整缓冲、写入磁盘或记录到日志。
- 客户端断开会取消对应上游请求。流式响应分别限制完整打开阶段、事件空闲时间、整段最大时长和每个下游事件写入时间。
- 首事件提交前的上游错误仍返回 OpenAI 形状 JSON；提交 200 后的超时或异常只结束 SSE，不会把 JSON 错误混入事件流。
- 非流式请求以及 SSE 首事件提交前的可切换错误，最多调用 `ROUTING_MAX_ATTEMPTS` 个不同渠道；同一请求不会重复调用同一渠道，首个 SSE 字节提交后永不切换。
- 成功与错误响应都设置 `Cache-Control: no-store`。
- 模型接口在验证 API 令牌前执行来源限速，验证后执行令牌限速与两级在途并发限制；拒绝响应使用 `429`、稳定错误码和 `Retry-After`。

生成请求的传输失败无法证明上游尚未开始处理。切换到其他渠道可能产生重复生成、重复工具调用或重复计费；对该风险不可接受时，应把 `ROUTING_MAX_ATTEMPTS` 设置为 `1`。熔断状态、连续失败次数、入口速率计数、在途并发计数和限流冷却仅保存在当前进程内存中，服务重启后清空，也不会在多个实例之间共享。

普通健康失败达到阈值、认证失败或限流会暂时排除对应渠道。冷却结束后只允许一个 half-open 探针；流式探针会保持独占直到收到合法终止事件或被关闭，因此只有一个渠道且探针生成时间较长时，其他请求可能暂时得到 `503`。这是为了避免并发探针再次压垮尚未确认恢复的渠道。

OpenAI 官方说明 Responses 默认会存储。Aster Gateway 不会静默插入或改写 `store`；需要无状态调用时请显式设置 `"store": false`。

常见错误：

| HTTP | code | 说明 |
| ---: | --- | --- |
| `401` | `invalid_api_key` | 下游 API Token 缺失、无效、过期或已撤销 |
| `400` | `invalid_request` / `invalid_type` / `unsupported_value` | 请求字段不合法或流式选项与请求模式不匹配 |
| `400` | `max_output_tokens_required` | 有限额度令牌的请求没有声明最大输出令牌数 |
| `413` | `request_too_large` | 请求正文超过 16 MiB |
| `429` | `rate_limit_exceeded` | 来源地址或有效 API 令牌超过入口速率上限 |
| `429` | `concurrency_limit_exceeded` | 单令牌或进程在途模型请求已达到上限 |
| `409` | `provider_operation_unsupported` | 当前渠道协议不支持所请求的管理操作 |
| `503` | `provider_unavailable` | 没有可用渠道，或候选均处于熔断或限流冷却状态 |
| `400` | `provider_rejected_request` | 上游拒绝模型或调用参数 |
| `429` | `provider_rate_limited` | 上游触发限流 |
| `429` | `insufficient_quota` | API 令牌剩余输出额度不足以建立本次预留 |
| `502` | `provider_authentication_failed` / `provider_unavailable` | 上游凭据或服务异常 |
| `504` | `provider_timeout` | 上游请求超过配置时限 |

请求格式以 [OpenAI Chat Completions 官方接口](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create) 和 [OpenAI Responses 官方接口](https://developers.openai.com/api/reference/resources/responses/methods/create) 为依据。Aster Gateway 只使用管理员明确配置的服务商 API Key，不支持消费者 ChatGPT 账号转换或账号池。

## 启动前端

```bash
cd frontend
npm install
npm run dev
```

开发环境中，Vite 会将 `/healthz`、`/readyz` 和 `/metrics` 请求代理到本地 Go 服务。

前端还会代理 `/api` 管理接口。先启动后端并配置首位管理员，再访问 `http://127.0.0.1:5173`。登录成功后，运行概览会并发读取健康状态、运行诊断、用户、API 令牌、渠道、最近 20 条已结算用量和最近 12 条审计事件。渠道管理页面可以创建 OpenAI、Anthropic 和 Gemini 渠道，切换启停状态，原子修改优先级与权重，并安全轮换只写凭据；模型发现只对已启用的 OpenAI 渠道开放。

渠道停用后不会进入路由候选，但实体仍会保留，以便历史用量和审计事件继续关联。管理后台不提供凭据读取或渠道删除功能。

后台 JWT 只保存在应用内存和当前标签页的 `sessionStorage` 中，不使用长期 `localStorage`。页面刷新时会通过 `/api/v1/auth/me` 重新验证用户状态和管理员角色；退出、令牌失效、用户禁用或角色不符时会清除会话。前端角色判断不替代后端 RBAC。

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
- Prometheus 低基数 HTTP、上游、就绪和 Go 运行时指标。
- W3C `traceparent` 入站延续、响应返回、上游子跨度传播和日志关联。
- 管理员运行诊断接口及管理后台响应式诊断面板。
- 启动前集中配置解析与完整校验。
- 基于 `log/slog` 的 JSON 日志和 HTTP 访问日志。
- 敏感日志字段兜底脱敏和控制字符清理。
- 统一、可脱敏的 API 错误响应。
- 基于 `database/sql` 的 SQLite 连接与幂等迁移。
- bcrypt 密码哈希、管理员引导和严格 HS256 JWT。
- `admin`、`operator` 两级后台角色权限控制。
- 登录、当前用户和管理员用户管理接口。
- 下游 API 令牌创建、验证、列出、过期检查与幂等撤销。
- API 令牌仅一次展示，数据库只保存不可逆摘要。
- API 令牌全生命周期输出额度、并发预留计数器和剩余额度派生值。
- 服务商渠道创建、列表、启停和凭据轮换。
- 上游凭据 AES-256-GCM 认证加密及渠道上下文绑定。
- OpenAI 官方 API Key 鉴权和实时模型发现。
- Anthropic Messages 请求、非流式响应和 SSE 事件的双向适配及安全上游客户端。
- Gemini GenerateContent 请求、非流式响应和 SSE 事件的双向适配及安全上游客户端。
- 上游超时、限流、认证、不可用及异常响应的稳定错误映射。
- 使用下游 API Token 的 Chat Completions 与 Responses 公共接口，均支持非流式和 SSE 流式调用。
- OpenAI 路径透明转发兼容字段，Anthropic 与 Gemini 路径严格转换工具调用和受支持的多模态内容。
- 同协议优先级、加权选择、提交前故障转移和并发安全的内存熔断。
- 最终有效尝试的输入、输出和总令牌用量记录，以及预留、结算、释放三态持久化。
- 幂等结算、并发防超额、过期租约回收和管理端用量筛选接口。
- 登录来源与身份组合限速、模型来源与令牌限速，以及单令牌和进程级在途并发保护。
- 请求关联 ID、固定动作白名单、持久化只追加审计事件和管理员筛选接口。
- 上下游凭据隔离，以及只对实际选中渠道进行凭据解密。
- 每次上游拨号重新校验 DNS 全部结果，只允许公网单播地址，并禁用环境代理与重定向。
- 精确来源 CORS 白名单、严格预检校验、统一浏览器安全头和入站请求头大小限制。
- 管理写接口统一要求 `application/json`，并拒绝超限、未知字段、多值及尾随正文。
- 请求、非流式响应与 SSE 单事件大小限制，以及 OpenAI 形状错误响应。
- SSE 完整事件校验与逐事件刷新；Chat Completions 支持 `[DONE]` 及最终用量块，Responses 支持语义化终止事件。
- 客户端断开取消、流空闲超时、最大时长和逐事件写截止时间。
- React/TypeScript 管理后台登录、标签页级会话恢复、响应式运行仪表盘和服务商渠道管理。
- Go 单元测试和静态检查。
- 前端类型检查与生产构建。
- GitHub Actions 持续集成。
- 后端容器构建文件。

## 安全边界

当前能力允许管理员保存明确授权的模型服务商 API 凭据，并通过下游 API Token 发起非流式或 SSE 流式 Chat Completions 与 Responses 请求；不包含消费者账号转换或账号池。下游 API Token 只授权应用调用网关，不代表任何上游模型账户。上游凭据只在请求生命周期内解密，并替换下游 Authorization 后发送。

渠道基础地址只能指向公网 HTTPS 服务。网关在保存配置时拒绝本机、内网和内部域名，并在每次实际拨号前重新解析域名；只要解析结果中包含一个非公网地址就会整体拒绝，以抵御 DNS 重绑定。上游传输禁用环境代理、拒绝重定向并要求 TLS 1.2 或更高版本。若未来确需访问私有模型服务，应通过独立受信网络出口和显式管理员策略实现，不应放宽默认公网守卫。

生产环境默认禁止浏览器跨域访问；如需分离部署管理后台，必须通过 `HTTP_CORS_ALLOWED_ORIGINS` 配置精确 HTTPS 来源。所有管理写接口只接受严格 JSON，日志处理器会对常见凭据字段执行兜底脱敏，服务响应统一附带禁止缓存和浏览器安全策略。

Responses 的 `store`、`previous_response_id` 和会话相关字段会按原始 JSON 透明转发，网关目前不会把上游响应资源的所有权绑定到具体下游令牌。只应向受信任的调用方开放该接口；不需要上游存储时应显式设置 `"store": false`。入口限制器只保护单个进程，并且来源地址只使用直接连接的 `RemoteAddr`，不信任 `Forwarded` 或 `X-Forwarded-For`；反向代理或多实例部署必须在入口层增加集中式限流。主密钥轮换、响应资源生命周期隔离和事务内强一致审计尚未实现，在这些安全控制完成前不要把服务直接暴露到不可信公网。

## 开发方式

项目按照能力里程碑推进。每个迭代遵循以下流程：

1. 在仓库外完成本次设计文档。
2. 明确接口、数据结构、安全风险和验收条件。
3. 实现当前范围内的前后端代码。
4. 通过测试、静态检查和生产构建。
5. 创建范围清晰的 Git 提交。
