# Aster Gateway

Aster Gateway 是一个由个人持续维护、独立实现的 AI 模型接口网关，用于通过统一的运维入口管理经过授权的模型服务商，并逐步提供兼容 OpenAI 接口格式的调用能力。

目前已完成 Go 服务和 React/TypeScript 前端工程，以及集中配置、结构化日志、SQLite 持久化、管理员认证、角色权限控制、下游 API 令牌、上游服务商渠道加密存储和 OpenAI 官方模型发现。模型请求转发、智能路由和额度管理将在后续里程碑中逐步实现。

## 项目结构

```text
cmd/server/       Go 服务进程入口
internal/app/     HTTP 应用与接口契约
internal/apitoken/ 下游 API 令牌生命周期
internal/config/  环境配置加载与校验
internal/credential/ 上游凭据认证加密
internal/logging/ JSON 结构化日志
internal/httpx/   HTTP JSON 响应工具
internal/identity/ 用户、密码、JWT 与认证服务
internal/provider/ 服务商渠道领域
internal/storage/ 数据库连接与迁移
internal/upstream/ 官方上游协议适配器
frontend/         React 和 TypeScript 前端应用
.github/          持续集成配置
```

每天的内部设计文档保存在 Git 仓库之外，不会提交到项目历史中。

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
| `HTTP_WRITE_TIMEOUT` | `30s` | 响应写入超时 |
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
| `PROVIDER_REQUEST_TIMEOUT` | `15s` | 单次模型服务商 HTTP 请求总超时，允许 1 秒到 2 分钟 |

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

服务商渠道凭据使用 AES-256-GCM 认证加密后保存。管理接口只返回 `credential_configured`，不提供读取凭据明文或密文的能力。新渠道默认禁用，管理员确认配置后才能显式启用。

启用的 `openai` 渠道可以通过模型发现接口调用官方 `GET /models`。请求使用 Bearer API Key、受配置超时限制并拒绝重定向；返回模型以当前渠道凭据实际可访问的集合为准，不硬编码“最新模型”。模型发现结果不会写入数据库。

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
- 上游超时、限流、认证、不可用及异常响应的稳定错误映射。
- React/TypeScript 运维界面基础。
- Go 单元测试和静态检查。
- 前端类型检查与生产构建。
- GitHub Actions 持续集成。
- 后端容器构建文件。

## 安全边界

当前里程碑允许管理员保存明确授权的模型服务商 API 凭据，并仅在管理员主动发现模型时连接 OpenAI 官方接口；尚不转发任何生成请求，也不包含消费者账号池。已经实现的下游 API 令牌用于授权应用调用网关，不代表任何上游模型账户。主密钥轮换、完整 SSRF 防护、调用审计和流量限制将在对应设计完成后实现。登录与令牌速率限制计划在 Day 14 完成；在此之前不要把服务直接暴露到不可信公网。

## 开发方式

项目按照 21 天里程碑推进。每天遵循以下流程：

1. 在仓库外完成当日设计文档。
2. 明确接口、数据结构、安全风险和验收条件。
3. 实现当天范围内的前后端代码。
4. 通过测试、静态检查和生产构建。
5. 创建范围清晰的当日 Git 提交。
