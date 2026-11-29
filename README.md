# aetrix-go

Aetrix 后端分步迁移 Go 的独立仓库（私有）。

- 主项目（现行 Python 后端与前端）：`yunhaiadmin/cedar-stack`
- 迁移方式：按风险从低到高逐块搬，每步独立上线、可单独回滚；前端与数据库表结构全程不动。
- 定格任务清单与进度在 cedar-stack 侧的目标档案（goal `aetrix-go`）中维护；
  本仓 `docs/go-migration/` 存放盘点与迁移文档。

## 当前进度

第 0 步「盘点与地基」：全模块盘点（`docs/go-migration/inventory.md`）、
Go 工程骨架、对拍工具。本步不含任何业务实现。

## 目录与定格步骤的对应

| 路径 | 内容 | 对应步骤 |
|---|---|---|
| `cmd/server` | 最小可运行服务（仅健康端点） | 第 0 步 |
| `cmd/dbcheck` | PostgreSQL 只读连通自检 | 第 0 步 |
| `cmd/parity` | 对拍命令行 | 第 0 步 |
| `internal/config` | 配置加载（与现行 .env 同键名） | 横切 |
| `internal/httpserver` | 健康端点（形状与现行 /api/health 对齐） | 第 0 步 |
| `internal/parity` | 对拍核心库 | 横切 |
| `internal/relay` | 占位 | 第 1 步 中继/网关 |
| `internal/readapi` | 占位 | 第 2 步 图片与只读接口 |
| `internal/workers` | 占位 | 第 3 步 后台工人 |
| `internal/scan` | 占位 | 第 4 步 扫描与刮削 |
| `internal/emby` | 占位 | 第 5 步 Emby 协议面与播放门禁 |
| `internal/core` | 占位 | 第 6 步 业务核心 |

## 本地运行

```bash
go build ./... && go vet ./... && go test ./...

# 骨架服务（默认 :8080，健康端点 GET /api/health）
GO_SERVER_ADDR=:8080 go run ./cmd/server

# PG 连通自检（只读；DATABASE_URL 取自 .env 或环境变量）
AETRIX_GO_ENV_FILE=/path/to/.env go run ./cmd/dbcheck

# 对拍：同一份请求清单打新旧两个服务
go run ./cmd/parity -old http://127.0.0.1:8000 -new http://127.0.0.1:8080 \
    -file tools/parity/cases.example.json -ignore timestamp
```

## 红线

- 不改 cedar-stack 现有 Python 代码与行为；不改数据库表结构。
- 横切能力（鉴权、配置、限流、错误码、签名）在本仓只许一套实现，
  盘点里列出的现行多套实现在各自步骤迁移时收敛，不许再复制一套新的。
