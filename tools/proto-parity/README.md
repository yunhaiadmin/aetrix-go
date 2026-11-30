# 协议面对拍（第 5 步 S1 静态兼容面＋S2 未迁只读面）

## 有效路由清单（规格 §11 未知 1 的交付物）

`effective-routes-em.json` / `effective-routes-ea.json` 是从运行期
导出的**有效路由全清单**：在 cedar-stack 现行代码上导入 app 后
展开 FastAPI 0.162 的惰性 `_IncludedRouter`（真实路由在
`original_router.routes`，main.py 的三个 installer 已在 include
前就地替换，故展开结果即有效表），只保留 endpoint 在
`backend.emby_server.*` 的路由，并按 router 对象 identity 标注
归属。生成脚本 `introspect_routes.py`（只读内省，sqlite 假库 +
关 Redis/身份门 env，见脚本头注）。

实测：EM 350 条（emby_router 269 + search_router 4 +
preflight_router 2 + 其他门户面 75）、EA 277 条（emby_router 269
与 EM 逐条一致 + search_router 4 + 节点面 4）。第 5 步协议面基线
= emby_router 269 + search 4 + preflight 2（EM）。

`s1-routes-em.json` / `s1-routes-ea.json` 是 S1 子集（从全清单按
切片表筛出，含小写别名与 /emby 本体；POST /Users/{user_id}/Policy
属 S3 已剔除）：EM/EA 各 58 条物理路由。

## S1 对拍

组成：

- `harness/py_proto_harness.py`：最小 FastAPI 应用（只挂
  emby_router；S1 端点全在其上，installer 替换的三组路由均不在
  S1 范围。注意 compat_routes 是导入即注册，必须显式导入）。
- `harness/proto_seed.py`：用 cedar-stack 自身 ORM 建表并写确定
  性种子（staff/普通/无 emby_username/禁用四类用户 + 有效/过期/
  吊销/禁用用户四类令牌；服务器名行由 PROTO_SEED_SERVER_NAME
  控制）。夹具库需先开 `pg_trgm` 扩展。
- `s1-cases.json`：48 条用例（无鉴权静态面、鉴权静态面、四种令牌
  候选通道、DTO/Policy、403/401/405/404 形状、尾斜杠）。
- `harness/proto_deep_compare.py`：无 EMBY_PUBLIC_URL 时
  System/Info 的 host 归一化深比（与第 2 步 DirectPlayUrl 同口径）
  + /Users 按 Id 排序后逐字段比（Python 无 ORDER BY）。

跑法：`bash tools/proto-parity/run-proto-parity.sh`（三阶段：
P1 env 服务器名 + EMBY_PUBLIC_URL、P2 配置行服务器名、
P3 无公开地址深比对；夹具 PG 复用第 2 步的 127.0.0.1:54399，
独立库 proto_parity，凭据从第 2 步夹具 env.sh 派生不落盘）。

2026-11-30 实测：P1 48/48、P2 48/48、P3 深比对全等。

## S1 基准

`bash tools/proto-parity/run-proto-bench.sh`（同夹具同 env，
并发 50 × 2000 请求/端点 + 两边进程 RSS）。2026-11-30 两轮
（muse load 约 24.8、8 核，并行施工线在跑，绝对值带污染、
方向稳定）：

| 端点 | Python rps | Go rps | Python 中位 | Go 中位 |
|---|---|---|---|---|
| GET /emby/System/Ping | 2081–2261 | 2430–2804 | 17.0–18.0 ms | 10.9–13.2 ms |
| GET /emby/System/Info | 1041–1104 | 2581–2754 | 37.3–39.3 ms | 10.9–12.2 ms |
| GET /Users/Me（鉴权） | 98–129 | 1538–1710 | 338–483 ms | 16.9–21.7 ms |

RSS（VmHWM）：Python 约 139 MB、Go 约 44.5 MB。/Users/Me 的
Python 绝对值被机器争用主导（单进程 uvicorn + 同步依赖线程池），
只作方向参考，生产预期须空闲机复测。

## S2 对拍

组成：

- `harness/s2_seed.py`：S2 种子（叠在 `proto_seed` 上：四库门禁组合、
  电影/剧集/人物/片段/UMD 样本、3000 行填充电影、TMDB 磁盘缓存、
  库范围覆盖配置）。
- `s2-cases.json`：67 例（facets 就绪）。
- `s2-cases-fallback.json`：7 例（facets 未就绪回退；未就绪态由夹具库
  INSERT 触发器钉住 facet 回填恒失败制造——`ensure_backfill` 是整表
  排干式，靠行数/预算钉不住）。
- `s2-cases-segoff.json`：2 例（片段开关关）。

跑法：`bash tools/proto-parity/run-proto-parity-s2.sh`（三阶段：
A 就绪 / B 回退 / C 片段关）。2026-11-30 实测：67/67、7/7、2/2 全 PASS。

## S2 基准

`bash tools/proto-parity/run-proto-bench-s2.sh`（同夹具同 env，
并发 50 × 2000 请求/端点 + 两边进程 RSS）。数字与口径见规格 §13.3
（2026-11-30，muse load 约 33，绝对值重污染、仅作方向参考）。
