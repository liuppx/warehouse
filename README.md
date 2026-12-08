# warehouse

Warehouse 是基于本地文件目录和 PostgreSQL 的资产仓库，供用户、应用和服务保存、访问及共享文件。它提供 Web 管理界面、WebDAV、S3 兼容接口、HTTP API 和资产 Tool。当前部署由主节点对外服务，备用节点通过 Warehouse 的内网复制保存文件副本。

## 目录说明

| 路径 | 用途 |
| --- | --- |
| `cmd/warehouse/` | 服务和运维 CLI 入口 |
| `internal/`、`pkg/` | 服务内部实现和可复用组件 |
| `web/` | Vue 3 前端 |
| `scripts/` | 本地调试、测试、打包和部署脚本 |
| `resources/` | 邮件模板等静态资源 |
| `config.yaml.template` | 服务配置模板 |
| `.env.template` | 测试使用的环境变量模板 |
| `docs/` | 项目文档 |

## 本地环境要求

- macOS 或 Linux，Go 1.24.2 或兼容版本。
- PostgreSQL 16 或兼容版本。先启动数据库并创建业务库，Warehouse 启动时会执行建表和迁移。
- 运行或构建前端时需要 Node.js 20 或更新版本和 npm。

## 本地快速开始

1. 克隆代码并进入项目目录。

   ```bash
   git clone https://github.com/yeying-community/warehouse.git
   cd warehouse
   ```

2. 准备 PostgreSQL。已有实例时，准备一个可连接的 `warehouse` 数据库和拥有建表权限的用户。需要启动本地中间件时，参照 Deployer 的 PostgreSQL 说明。[PostgreSQL 中间件手册](https://github.com/yeying-community/deployer/blob/main/middleware/postgresql/README.md)
3. 复制配置、安装 Go 依赖并启动服务。

   ```bash
   cp config.yaml.template config.yaml
   # 编辑 config.yaml 中的数据库、文件目录和 JWT 配置
   go mod download
   go run ./cmd/warehouse
   ```

4. 如需通过网页管理文件，在另一个终端启动前端，打开 `http://localhost:5125`。前端开发服务器默认将 API 和 WebDAV 请求代理到 `http://localhost:6065`。

   ```bash
   cd web
   npm ci
   npm run dev
   ```

## 配置说明

从仓库根目录运行时自动读取 `config.yaml`，也可用 `go run ./cmd/warehouse -c <配置文件>` 指定文件。首次启动检查以下设置。

- `database.*` 对应本地 PostgreSQL 的地址、端口、用户、密码和库名。
- `webdav.directory` 指向可写的数据目录。
- `web3.jwt_secret` 填写至少 32 字符的随机字符串。
- 默认 HTTP 后端端口为 `6065`。修改端口后同步修改前端开发代理。验证主备复制时参照[本地双实例脚本](docs/operations/scripts-specification.md#localsh)。

## 本地验证

```bash
curl --fail http://localhost:6065/api/v1/public/health/heartbeat
curl --fail http://localhost:6065/api/v1/public/health/readiness
./scripts/test.sh
```

健康检查任一请求失败时，查看 `go run` 的终端输出。网页登录、WebDAV 和 S3 客户端的验证步骤见[用户指南](docs/clients/用户指南.md)。

## 常见问题

| 现象 | 检查方式 |
| --- | --- |
| 数据库连接失败 | 确认 PostgreSQL 正在运行、目标库已创建，并用 `psql` 验证 `database.*` 对应的连接。 |
| 启动时提示配置文件不存在 | 从仓库根目录启动，确认已用模板生成 `config.yaml`，或通过 `-c` 指定实际路径。 |
| 监听端口已被占用 | 用 `lsof -iTCP:6065 -sTCP:LISTEN` 检查后端端口，释放端口或修改 `server.port`。 |
| JWT 密钥校验失败 | 为 `web3.jwt_secret` 设置至少 32 字符的随机值。 |

## 相关文档

- [文档入口](docs/README.md)和[核心概念](docs/architecture/核心概念.md)
- [系统架构](docs/architecture/系统架构.md)、[部署架构](docs/architecture/部署架构.md)和[本地盘集群方案](docs/architecture/演进/本地盘集群方案.md)
- [OpenAPI](docs/openapi/README.md)和[前端开发说明](web/README.md)
- [部署手册](docs/operations/部署手册.md)和[运维手册](docs/operations/运维手册.md)
- [社区 PR 流程](https://github.com/yeying-community/book/blob/main/yeying/specification/GITHUB_PULL_REQUEST.md)
