# aetrix-go

Aetrix 自建影音平台的 Go 后端与双前端主仓：一个镜像 `aetrix-app`（五个 Go 服务
＋ 用户端/管理端两个前端 ＋ nginx），生产一个容器跑六个角色。

- 版号：`VERSION`（当前 `2.54.0`），与 `deploy/docker-compose.app.yml` 的
  `AETRIX_APP_VERSION` 及镜像 tag `aetrix-app:step<N>` 同步。
- Go 版本：1.27（`go.mod`、`.github/workflows/ci.yml`、`deploy/Dockerfile.app`
  构建阶段同一口径）。
- 迁移来源：本仓由 cedar-stack 的 Python 后端按风险从低到高逐块迁出，每步独立
  上线、可单独回滚。各步的规格与盘点在 `docs/go-migration/`。

## 架构一览

一个镜像（`deploy/Dockerfile.app`）打包五个 Go 服务二进制、双前端静态与 nginx；
2026-12-07 起六个角色合进**一个容器**，容器入口是看护进程 `cmd/conductor`
（PID 1）：拉起 nginx 与五个 Go 二进制、单角色崩溃只重启该角色（退避 1s→30s）、
SIGTERM 转发与孤儿回收、六角色聚合健康检查。服务代码不再区分「单服务容器」与
「合并容器」两种形态。

| 角色 | 入口 | 职责 | 监听 |
|---|---|---|---|
| web | nginx（`docker/nginx.conf`） | 用户端静态（`/`）、管理端静态（`/admin/`）、`/api`、`/emby`、`/ws` 反代 | 容器内 80（发布 8081:80） |
| biz | `cmd/biz` | 门户与管理端业务 API（路由表见 `internal/biz/router.go`） | `BIZ_GO_ADDR`（:18084） |
| readapi | `cmd/readapi` | 图片与只读接口 | `READAPI_GO_ADDR`（:18082） |
| proto | `cmd/proto` | Emby 协议面与播放门禁 | `PROTO_GO_ADDR`（:18083） |
| relay | `cmd/relay` | 中继/网关（云盘直连流的转发与热缓存） | `RELAY_GO_ADDR`（:18081） |
| worker | `cmd/worker` | 后台工人（探测、补全、扫描、浏览投影等） | 无 HTTP 端口 |

角色表在 `cmd/conductor/main.go` 的 `roleSpecs()`（有测试钉住）；只有单一读者
的 env 键在 `deploy/docker-compose.app.yml` 的 `environment`，多读者须分值的键
（`EMBY_IMAGE_DIR`、`RELAY_HOT_CACHE_DIR`、`ENRICH_WORKER`）由 conductor 按角色
注入。单角色直跑仍可经 `deploy/entrypoint.sh` 或 `aetrix-conductor <role>`（调试
与回滚用）。

仓库内还有三个不参与容器角色表的二进制：

| 入口 | 用途 |
|---|---|
| `cmd/browseproj-reconcile` | 浏览投影对账脚本（一次性任务，低峰跑；退出码 0/2/1 见文件头） |
| `cmd/server` | 第 0 步最小骨架服务（仅健康端点，联调与对拍工具用） |
| `cmd/dbcheck` | PostgreSQL 只读连通自检 |

## 目录

| 路径 | 内容 |
|---|---|
| `cmd/` | 各服务与工具的 `main` 包 |
| `internal/biz/` | 业务面 HTTP 框架与装配：路由表（`router.go`）、管理端、经济/订阅/充值（`econ*.go`）、普查补迁端点（`census_*.go`）、访问拦截（`accessguard*.go`）等；领域子包 `internal/biz/{pyjson,errlex,webauthn,geoip,pyvalidate,watchtogether,acctsec,ledgershadow}` |
| `internal/proto/` | Emby 协议面与播放门禁 |
| `internal/readapi/` | 图片与只读接口 |
| `internal/relay/` | 中继/网关 |
| `internal/workers/` | 后台工人（各工人一个子包，如 `browseproj`、`enrich`、`probe`） |
| `internal/scan/` | 扫描与刮削 |
| `internal/webauth/` | 鉴权横切唯一实现（JWT 校验、限流、锁定、来源 IP） |
| `internal/bizcfg/`、`internal/bizcore/` | 业务配置热读与核心门面 |
| `internal/httpx/` | HTTP 响应信封与访问日志的唯一实现 |
| `internal/plugins/` | 插件宿主与内置插件 |
| `internal/seeksvc/` | 求片端点集 |
| `internal/tgbot/`、`internal/notify/` | Telegram Bot 与通知中枢 |
| `internal/wsproto/` | 手写 WebSocket 服务端 |
| `user_frontend/` | 用户端 Vue 前端（构建产物挂 nginx `/`） |
| `admin_frontend/` | 管理端 Vue 前端（构建产物挂 nginx `/admin/`） |
| `deploy/` | 部署：镜像、编排、入口脚本、迁移存档（见下） |
| `docs/go-migration/` | 各步规格与盘点（business / protocol / readapi / relay / workers / scan 等） |
| `scripts/` | 一次性回填与前端契约检查脚本 |

## 本地构建与测试

```bash
# 后端：构建、静态检查、全部单测
go build ./...
go vet ./...
go test ./...

# 单包 / 单测
go test ./internal/biz -run TestXxx -v

# 骨架服务（默认 :8080，GET /api/health）
GO_SERVER_ADDR=:8080 go run ./cmd/server

# PG 只读连通自检（DATABASE_URL 取自 .env 或环境变量）
AETRIX_GO_ENV_FILE=/path/to/.env go run ./cmd/dbcheck
```

CI：`.github/workflows/ci.yml`（`go-ci`，Go 1.27，跑 `go build/vet/test ./...`）
与 `.github/workflows/frontend-ci.yml`（两个前端 `npm ci` → 契约检查脚本 →
`vue-tsc` → `vite build`，仅前端相关路径变更时触发）。

前端本地构建（与镜像构建阶段同命令）：

```bash
cd user_frontend  && npm ci && npm run build-only   # dist → nginx /
cd admin_frontend && npm ci && npm run build        # dist → nginx /admin/
```

## 部署

- 入口文档：`deploy/DEPLOY.md`（一版的完整流程：定版 → 构建一次 → 发版 →
  验收 → 回滚，含 12-09 假通过事故的验收口径）。
- 编排：`deploy/docker-compose.app.yml`（单容器六角色，文件头有与旧六容器形态的
  逐项对照表，改编排先对那张表）。
- 镜像：`deploy/Dockerfile.app`（Go 构建阶段 ＋ 双前端构建阶段 ＋ 运行阶段）。
- 回滚：镜像 tag 退一版重发；回旧六容器形态用 `deploy/archive/` 的六份 compose
  与**合并前的镜像 tag**（新镜像的 nginx 上游是回环地址，配旧编排必 502）。

```bash
# 构建与发版（在生产机目标 commit 的检出根目录执行）
docker build -f deploy/Dockerfile.app -t aetrix-app:step<N> .
docker compose -p aetrix-portal -f docker-compose.app.yml -f docker-compose.frontend.override.yml up -d --no-build
```

## 数据库变更

本仓**没有迁移运行器**：表结构由各服务启动阶段的幂等 ensure（`CREATE TABLE/
INDEX/COLUMN IF NOT EXISTS`、`CREATE OR REPLACE FUNCTION` 等）建回；
`deploy/migrations/` 下的 SQL 是同口径存档，供审阅与部署对账，不由任何程序自动
执行、也不要手工对生产库跑。命名、幂等与回滚口径见
[`deploy/migrations/README.md`](deploy/migrations/README.md)。

新增结构只能追加（新表 / 新列 / 新索引），不改写既有列语义、不删列；SQL 存档与
代码侧 ensure 必须逐字一致，改一处须同步另一处。

## 红线

- 不改 cedar-stack 现有 Python 代码与行为；迁移以「行为可对拍」为准，差异须在
  代码注释或 `docs/go-migration/` 里写明。
- 横切能力（鉴权、配置、限流、错误码、签名、响应信封、繁简转换、时间口径）在本
  仓只许一套实现，已收敛的不得再复制第二套。
- 不绕过 `deploy/DEPLOY.md` 的发版与验收流程；角色表、编排与镜像三处口径同改。
