# covermirror 对拍夹具

图床镜像（`internal/workers/covermirror`）的 Python/Go 终态对拍。

## 复跑

```sh
sh tools/workers-parity/covermirror/rerun.sh   # 对拍：16 行种子
sh tools/workers-parity/covermirror/bench.sh   # 基准：100 行 hint
```

前置：pg-repro 容器在跑（0.0.0.0:54399），`/data/home/gate-shell-repo`
为 cedar-stack 克隆，`/data/home/smoke-venv` 有 cedar 依赖。共享源文件
在 `/tmp/cm-parity/shared`（hint/库封面/条目海报源/假 HTTP 源，两边读
同一份，只读）；镜像输出两侧分开（`py-images` / `go-images` 下的
`cover-mirrors`）。假 HTTP 源只在对拍期间跑（127.0.0.1:18711）。

## 种子（16 行；预期一轮 claimed=14 success=8 failed=6）

| # | 情形 | 预期 |
|---|------|------|
| 1 | hint 文件正常（jpg） | success，mirror_rel={hash}.jpg，image/jpeg |
| 2 | hint 文件正常（png） | success，.png |
| 3 | hint 文件指纹已变 | failed，source_changed，attempts=1，next_attempt_at 非空 |
| 4 | hint 文件缺失 | failed，local_missing |
| 5 | Images 路由库封面 guid（cover_path 绝对路径，共享目录） | success |
| 6 | Images 路由条目海报 guid（poster_path 在各侧 image_dir 内） | success |
| 7 | http 远端小图（假服务器 /ok.jpg） | success |
| 8 | http 404 | failed，http_404 |
| 9 | http 超大（9MB > 8MB 上限） | failed，too_large |
| 10 | http 未知类型（text/plain，无文件头） | failed，unknown_type |
| 11 | failed 且已过 next_attempt_at（hint 正常） | 被认领并 success，attempts 清零 |
| 12 | failed 且未到 next_attempt_at | 不认领，原样不动 |
| 13 | dead 行 | 不动 |
| 14 | 非 http(s) 且非路由形态的 URL | failed，unresolvable |
| 15 | hint 文件后缀未知（.xyz）但内容是 JPEG | 按文件头猜出 .jpg，success |
| 16 | hint 文件大写后缀（.PNG） | success，.png |

## 比对口径

硬判：行按 source_hash 逐字段相等（source_url/source/backend/status/
mirror_rel/content_type/local_path_hint/attempts/last_error_kind/
next_attempt_at 只判空/非空；created_at/updated_at 不比精确时间）；
镜像文件集相等且每文件 sha256 相等（字节数仅提示）；一轮
{claimed, success, failed} 相等。

## 已知口径差

- Python `httpx timeout=15` 是分段超时，Go 是整请求 15 秒上限；本夹具
  的本地小图/大图不受影响。
- Python 失败记账用 `datetime.now()`，Go 用 `time.Now()`；
  next_attempt_at 只比空/非空。
- 读口（apply_mirror / enqueue / classify / stats / retry）属 API 层，
  不在本夹具范围。
