# Aster Gateway

Aster Gateway 是一个由个人持续维护、独立实现的 AI 模型接口网关，用于通过统一的运维入口管理经过授权的模型服务商，并逐步提供兼容 OpenAI 接口格式的调用能力。

目前已完成 Go 服务和 React/TypeScript 前端工程，以及集中配置、结构化日志、统一错误响应、SQLite 持久化和数据库迁移基础。模型服务商接入、身份认证、智能路由和额度管理将在后续里程碑中逐步实现。

## 项目结构

```text
cmd/server/       Go 服务进程入口
internal/app/     HTTP 应用与接口契约
internal/config/  环境配置加载与校验
internal/logging/ JSON 结构化日志
internal/httpx/   HTTP JSON 响应工具
internal/storage/ 数据库连接与迁移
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

配置在服务启动前统一校验。可以复制 `.env.example` 查看完整示例；程序不会自动读取 `.env` 文件，需要由终端、容器或部署平台注入环境变量。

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
- React/TypeScript 运维界面基础。
- Go 单元测试和静态检查。
- 前端类型检查与生产构建。
- GitHub Actions 持续集成。
- 后端容器构建文件。

## 安全边界

当前里程碑不包含任何模型服务商凭据，也不包含消费者账号池。后续集成只会接受上游服务商明确授权的凭据和访问方式。密钥加密、权限控制、调用审计和流量限制将在对应设计完成后实现。

## 开发方式

项目按照 21 天里程碑推进。每天遵循以下流程：

1. 在仓库外完成当日设计文档。
2. 明确接口、数据结构、安全风险和验收条件。
3. 实现当天范围内的前后端代码。
4. 通过测试、静态检查和生产构建。
5. 创建范围清晰的当日 Git 提交。
