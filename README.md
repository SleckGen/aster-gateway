# Aster Gateway

Aster Gateway 是一个由个人持续维护、独立实现的 AI 模型接口网关，用于通过统一的运维入口管理经过授权的模型服务商，并逐步提供兼容 OpenAI 接口格式的调用能力。

第一天完成面向生产环境的 Go 服务基础和 React/TypeScript 前端工程。模型服务商接入、身份认证、数据持久化、智能路由和额度管理将在后续里程碑中逐步实现。

## 项目结构

```text
cmd/server/       Go 服务进程入口
internal/app/     HTTP 应用与接口契约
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
```

当前支持的环境变量：

| 环境变量 | 默认值 | 作用 |
| --- | --- | --- |
| `HTTP_ADDR` | `127.0.0.1:8080` | HTTP 服务监听地址 |
| `APP_VERSION` | `dev` | 健康检查返回的应用版本 |

## 启动前端

```bash
cd frontend
npm install
npm run dev
```

开发环境中，Vite 会将 `/healthz` 请求代理到本地 Go 服务。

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
