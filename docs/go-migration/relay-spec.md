# 中继/网关行为规格（第 1 步）

> 来源：cedar-stack `origin/main`（tip 2ea874a7）现行 Python 实现逐项提炼。
> 主要出处：`backend/emby_server/streaming.py`（中继主体）、
> `backend/emby_server/relay_hot_cache.py`（热缓存）、
> `backend/emby_server/play_sign.py`（播放签名）、
> `backend/emby_server/playback_security.py` / `stream_nodes.py` /
> `dns_pinning.py`（URL 校验与 pinning）、`backend/emby_server/drive_auth.py`
> （Drive URL 构造与域名名单）、`backend/emby_server/transfer_variant.py`
> （额度页判定）、`backend/emby_server/edge_cache.py`（边缘调试头）。
> 本规格是 Go 实现（`internal/relay`、`internal/playsign`、`cmd/relay`）
> 的唯一口径：与 Python 不一致即算 bug（判定清单见第 14 节）。

## 1. 范围与分工

- 中继主体只有一个：`serve_mount_relay_async`。挂载腿（经 rcd/挂载解析
  取流）与 Drive 腿（SA/BYOS 凭据取流）共用它；Drive 特有行为（专用池、
  熔断、最终 URL 缓存、流内预读、额度页嗅探、热缓存身份）经上下文注入。
  Go 侧对应：`Relay.ServeMount`，Drive 上下文经 `MountArgs.Drive` 显式传参。
- Drive 入口 `serve_drive_relay_async` 只管凭据与地址：URL 构造、SA
  failover、BYOS 单次直试。Go 侧对应：`Relay.ServeDrive`。
- 播放签名（签发/校验/TTL/防盗链 Referer）是 `play_sign.py` 的独立能力，
  中继主体不验签（验签在上层 video_stream 链）。Go 侧对应：
  `internal/playsign`。
- 本步不含：客户端路由（/Videos/{id}/stream.* 等 Emby 协议面，第 5 步）、
  选路/门禁/fastpath 解析缓存（第 5/6 步）、SA 池本体（原记第 6 步，
  经 `TokenSource` 接口承接；**2026-11-30 parent 裁定改归第 4 步 S0，
  已落地 `internal/driveauth`，见 scan-scrape-spec §3.4 回填**）。

## 2. 路由与服务契约

Python 侧中继没有独立 HTTP 路由：它嵌在 Emby 协议面请求里被调用
（api.video_stream 选路后调用 serve 函数，入参 = 已解析的上游 URL +
凭据头 dict + 客户端 Request）。Go 独立 relay 服务（cmd/relay）为对拍
自定内部契约，与 Python harness（tools/parity/harness/py_relay_harness.py）
同形：

| 路径 | 语义 |
|---|---|
| `GET /relay/mount?u=<上游URL>&identity=<热缓存身份>&media_type=<mt>` | 挂载腿中继。客户端 Range 头即请求自身的 Range；上游凭据头以 `X-Relay-Fwd-<头名>` 传入（值 URL 转义）；`X-Pickcode` 以同名头传入 |
| `GET /relay/drive?drive_id=&file_id=&media_type=&rotate_on_quota=&max_attempts=` | Drive 腿中继。BYOS 令牌走 `X-Relay-Byos-Token` 头；SA 令牌来自 TokenSource |
| `GET /__flush` | 等热缓存写队列排空，回 `{"flushed":true}`（对拍/测试用） |
| `GET /__stats` | 热缓存统计快照（运维口径） |
| `GET /api/health` | 存活检查（独立 relay 的自有形状，service=relay） |

错误渲染：`{"detail": "<文案>"}` + 状态码（FastAPI HTTPException 线形）；
`QuotaPageError` 在 Python 侧不是 HTTP 形状（由 video_stream 调用方
处置），独立服务映射为 502 + detail「上游响应为 Quota 额度页」——
**这是新契约口径、不是 Python 既有线形，部署半步定夺**。

## 3. 请求头处理与 Range 口径

- 转发头 = 调用方凭据头拷贝，剔除 `X-Pickcode`（内部头，绝不转发上游）；
  `User-Agent` 缺失时补 `REMOTE_UA`（env `MOUNT_UA`，缺失回落
  `PAN115_UA` = env `PAN115_USER_AGENT` 或内置 Chrome/122 串）。
- 客户端 `Range` 头**原样**转发上游（中继不解析、不改写；解析只发生在
  热缓存命中判定里）。Range 头为空串视为无 Range。
- 上游决定状态码与区间：中继透传上游状态码（≥400 的映射见第 5 节）。

热缓存侧 Range 解析（`relay_hot_cache.parse_range`，Go `ParseRange`）：

- 无 Range 头 → `(0, total-1)`（整文件）。
- 只认单段 `bytes=`（单位大小写不敏感）：含逗号、横杠数 ≠1、起止非
  整数、后缀 N≤0、两端皆空、`start >= total`、`end < start` → 解析失败
  （命中路径放弃、回透传，由上游按原口径处置含 416）。
- `end` 钳到 `total-1`；后缀 `bytes=-N` → `(max(0, total-N), total-1)`。
- 整数解析按 Python `int()` 语义：允许首尾空白与正负号。

## 4. 响应头口径

**热缓存全命中/部分出流**（本地出字节，不回源）：

- `Accept-Ranges: bytes`、`Content-Length: end-start+1`、
  `X-Accel-Buffering: no` 恒带；
- 有 Range 头时带 `Content-Range: bytes {start}-{end}/{total}`
  （部分出流时 end 为实际覆盖末尾）；无 Range 头不带 Content-Range；
- meta 有 etag/last_modified 时带 `ETag` / `Last-Modified`；
- 状态码：有 Range 头 206、无则 200；
- Content-Type：meta.content_type，缺失回落入参 media_type。

**透传**（回源）：

- 从上游原样带（有才带）：`Content-Range`、`Accept-Ranges`、
  `Content-Length`、`Last-Modified`、`ETag`；
- `Accept-Ranges` 上游缺失时补 `bytes`；恒带 `X-Accel-Buffering: no`；
- `EDGE_CACHE_MODE=query_ignore` 时加调试头
  `X-Edge-Cache-Mode: query-ignore`（edge_cache 通用能力；模式热读、
  别名 query-ignore/queryignore 归一、非法值归一 off）；
- 状态码 = 上游状态码原样；Content-Type = 上游 content-type，缺失
  回落入参 media_type（默认 `video/mp4`）。

## 5. 错误形状（全部 `{"detail": ...}`）

| 场景 | 状态码 | detail | 备注 |
|---|---|---|---|
| 连接池等待超时（PoolTimeout） | 503 | 远程挂载代理繁忙，请稍后重试 | 带 `Retry-After: 2` |
| 其他传输异常（建连/读写） | 502 | 源站不可达 | |
| 上游终态 ≥400 且 <500 | 原样 | `源站返回 {status}` | |
| 上游终态 ≥500 | 502 | `源站返回 {status}` | detail 里是上游原状态码 |
| 重定向目标非法（MountError） | 403 | MountError 原文（见第 8 节） | |
| 重定向目标解析畸形 | 502 | 源站不可达 | |
| 重定向超限（>5 跳） | 502 | 源站重定向次数过多 | |
| Drive 凭据获取失败/无可用凭据 | 503 | Drive 凭据不可用 | |
| Drive failover 预算耗尽兜底 | 502 | Drive 中继失败 | Python 注释标明实际不可达 |
| 额度页（QuotaPageError） | 非 HTTP 形状 | — | 调用方处置；独立服务映射见第 2 节 |

流中途传输中断：响应头已发出，不再报错——结束该流（播放器自会重发
Range）。上游 403/404/410 的连带动作见第 6 节。

## 6. 两腿上游解析

### 6.1 挂载腿

- 上游 URL 与凭据头由调用方（挂载解析）给出，中继不构造、不校验起始
  URL（配置侧来源）。
- 热缓存身份：调用方对有 `drive_file_id` 的条目传 `mount:{drive_file_id}`，
  无 fid 传空——空身份时热缓存完全不介入（命中/写穿/预读都不发生）。
- 上游终态 403/404/410 且凭据头带 `X-Pickcode` 时：连带失效 115 直链
  缓存与解析结果缓存（挂载侧动作，Go 以 `MountArgs.OnPickcodeDead`
  钩子承接，失效失败只记日志）。

### 6.2 Drive 腿

- 起始 URL 构造（drive_auth 纯函数，Go `Config.DriveUsercontentDownloadURL`
  / `DriveAPIMediaURL`）：
  1. `https://drive.usercontent.google.com/download?id={file_id}&export=download&confirm=t`
     （`confirm=t` 是契约，不许删）；
  2. 转 API 地址：host=drive.usercontent.google.com 且 path=/download
     且有 id → `https://www.googleapis.com/drive/v3/files/{id}?alt=media&supportsAllDrives=true`；
     host=drive.google.com 且 path=/uc 且有 id →
     `https://www.googleapis.com/drive/v3/files/{id}?alt=media`
     （legacy 分支不带 supportsAllDrives）；其余原样、永不抛。
- 热缓存身份恒为 `drive:{drive_id}:{file_id}`。
- 取流前过全局限速 try-acquire（快速失败型：拿不到照常直发、永不挡
  播放；Go 以 `Relay.RateLimitHook` 承接，预读取段同样过）。
- **SA failover**：触发状态码 {401, 403, 429}（404 不换号、原样透传）；
  总尝试次数 = 调用方传入（SystemConfig 键
  `drive_relay_sa_failover_max_attempts`），未传默认 3（含首次、下限 1）。
  每次失败先记已试 SA 邮箱再失效凭据（失效清缓存后反查恒空）：
  401 → `note_drive_unauthorized`；403/429 → 按值失效令牌 +
  per-SA 配额冷却登记。轮换抽中已试 SA 时有界重抽上限 3 次，耗尽
  接受最后抽到的。预算耗尽回最后一次的原始错误。凭据获取抛错/回空
  → 503「Drive 凭据不可用」。
- **额度页**：仅 SA 腿开嗅探——上游回 200 时预读首块（至多 READ_CHUNK
  =1MiB，带 Range 同样嗅，A-089），`is_quota_page_bytes` 三条件全中才
  算（status=200、content-type 以 text/html 开头、体内含标记
  `quota exceeded` / `quotaexceeded` / `downloadquotaexceeded`，
  大小写不敏感）：命中 → 与 429 同口径失效+换号（共用尝试预算）；
  `rotate_on_quota=False` 时第一次即抛 QuotaPageError；预算耗尽原样
  抛。未命中 → 首块作 prelude 原样续流、字节不少。嗅探预读失败 →
  按未嗅探照常转发。
- **BYOS 用户令牌腿**：access_token 给定时单次直试——不嗅探、不重试、
  任何错误原样抛（换凭据 = 跨用户复用，铁律不许）；最终 URL 缓存键
  为空（不落缓存），其余 Drive 腿设施（专用池/熔断/热缓存/预读）在位。

### 6.3 Drive 最终 URL 缓存

- scope 键 `relay:{drive_id}:{file_id}`（缓存键
  `drive_final_url:{scope}`，Python 走 CacheManager playback 域：
  Redis 优先、内存回退；**Go 本步为进程内实现，跨进程共享是部署
  半步的接线点**）。
- TTL：env `DRIVE_RELAY_FINAL_URL_CACHE_TTL_SEC` 默认 120、钳 [0,600]、
  0=关；命中值必须以 http:// 或 https:// 开头才采用。
- 命中时直打缓存终点且**不带 Authorization**（签名 URL 自带授权）。
- 写入条件：未用缓存、终点 ≠ 起始 URL、终态状态码 <400。
- 失效：以缓存终点取流失败（传输失败/池超时/终态 ≥400/额度页）立即
  失效、回现解析。

### 6.4 Drive 池熔断

- env `DRIVE_RELAY_POOL_BREAKER_THRESHOLD` 默认 3（下限 1）、
  `DRIVE_RELAY_POOL_BREAKER_COOLDOWN_SEC` 默认 15.0（下限 1.0）。
- 传输层失败计数（池超时也计），达阈值打开冷却；冷却期内 Drive 腿
  回退一次性冷客户端（max 4 / keepalive 2 / pool 超时 3s、用完关闭）；
  拿到任何终态响应即复位计数并关闭熔断。

## 7. 连接池与超时

| 项 | 挂载池 | Drive 池 | 一次性冷客户端 |
|---|---|---|---|
| max_connections | env `RELAY_MAX_CONNECTIONS` 默认 32，钳 [1,512] | env `DRIVE_RELAY_MAX_CONNECTIONS` 默认 32，钳 [1,512] | 4 |
| max_keepalive | env `RELAY_MAX_KEEPALIVE_CONNECTIONS` 默认 16，钳 [0,512] 且 ≤max | `DRIVE_RELAY_MAX_KEEPALIVE_CONNECTIONS` 同口径 | 2 |
| keepalive_expiry | 30s | 30s | — |
| timeouts | connect 10s / read 30s / write 30s / pool 10s | 同左 | pool 3s，其余同左 |

- 池按进程（Python 按 event loop）一份，请求路径上只关响应、绝不关
  池客户端。
- 客户端停读看门狗：env `MOUNT_RELAY_STALL_TIMEOUT_SEC` 默认 60
  （0=关、负数钳 0、非法回默认）：消费方停读超阈值 → 关上游响应、
  本流结束（防弃用连接占池名额）。
- Go 映射差异：httpx 的 read 超时是「读间隙」语义，Go 侧以
  ResponseHeaderTimeout（响应头等待）+ 出流泵的读空闲监视近似；
  write 超时对 GET 无对应物。差异记第 15 节。

## 8. 重定向与 SSRF 校验

- 手动逐跳跟随（客户端不自动跟随）：循环上限 6 次 send；跳转码
  {301,302,303,307,308} 且有 Location 才算跳；终态响应不关、由调用
  方消费。
- 每一跳的目标先过校验（`validate_remote_url`，reject_private=True）：
  - 协议必须 http/https，否则 MountError「播放地址必须是 http 或 https URL」；
  - URL 带内嵌凭据 → MountError「播放地址禁止携带内嵌凭据」；
    主机为空同此错误；
  - env `EMBY_MEDIA_URL_ALLOWLIST`（逗号分隔 host）命中 → 跳过私网检查；
  - 主机为 localhost / *.localhost、字面 IP 或解析后任一 IP 命中
    private/loopback/link-local/multicast/reserved/unspecified →
    MountError「播放地址指向受保护的内部地址」；
  - DNS 解析失败 fail-open、不 pin（生产事故教训，绝不改回 fail-closed）。
- 校验通过把解析到的 IP 快照存入 pin 缓存（TTL 300 秒、上限 4096 条；
  总开关 env `EMBY_DNS_PINNING` 默认开，取值不在 {1,true,yes,on}
  内即关；关时不存不查）；建连时直连 pin 住的 IP（TLS SNI/证书仍用
  URL 主机名），堵 rebinding TOCTOU。
- 凭据剥离（`_redirect_headers`）：同主机全保留；跨主机剥
  authorization/cookie/proxy-authorization；但目标在 Drive 域名
  白名单 {drive.google.com, drive.usercontent.google.com,
  docs.google.com, www.googleapis.com} 时只保留 authorization。
- silent 模式（预读/预热取数用）：传输失败、非法目标、解析畸形、跳转
  超限一律回 (None, current, hops) 静默失败；非 silent 按第 5 节抛。

## 9. 热缓存（relay_hot_cache）

- 总开关 env `RELAY_HOT_CACHE_ENABLED` 默认开；目录 env
  `RELAY_HOT_CACHE_DIR` 默认 `/data/relay-hot-cache`。
- 落盘布局：`{dir}/sha256(identity) 十六进制/seg-{idx:08d}.bin` +
  `meta.json`（字段 identity/total_size/etag/last_modified/
  content_type/updated_at，缺失校验器为 null；Go 与 Python 可互读）。
- 分段大小 SEGMENT_SIZE = 1MiB（与 READ_CHUNK 对齐）；分段应有长度：
  整段 1MiB、尾段为剩余；「在盘」判定要求长度精确相等。
- 总容量：SystemConfig 键 `relay_hot_cache_max_bytes` 热读（60 秒进程
  内缓存；无行/非法/读失败回默认 **20GiB**；钳 [0, 1e15]；**0 = 关
  缓存，不读不写**）。两腿共享一池一上限。
- 磁盘护栏：env `RELAY_HOT_CACHE_MIN_FREE_BYTES` 默认 **10GiB**
  （钳 [0,1e15]）：可用空间低于即停写新分段（提交时查、写线程不再
  查）；读命中不受影响；盘信息读不到不拦投递。全部 fail-open。
- 校验器登记（note_validators，写穿/预热时调用）：总大小或校验器
  （etag/last_modified，仅双方都有值时比）变化 → 整身份失效（代际+1
  + 删整个身份目录）后按新值重建 meta；一致 → 原样返回已存 meta。
- 代际：写穿计划/预读开始时捕获 current_generation，提交与写线程落盘
  前后双验，期间被失效 → 丢弃。代际字典上限 4096 条、空闲 TTL 3600
  秒两级清理（二级只删空闲 ≥60 秒且盘上无分段的身份）。
- 全命中（open_segments）：区间覆盖的每段都在盘且长度精确才出流；
  打开时 seek 到段内起点、刷新 mtime（LRU 依据）；先打开再出流
  （淘汰 unlink 不影响已打开句柄）。
- 部分出流（L-007，open_covered_prefix）：全覆盖失败、带 Range 头、
  env `RELAY_HOT_CACHE_PARTIAL_ENABLED`（默认开）、且非后缀 Range
  时：自起始段起最长连续覆盖前缀 ≥1 段 → 短 206 出流（Content-Range
  末尾钳到 covered_end）；起始段缺失 → 不出。**后缀 Range 绝不走
  部分出流**。
- miss 计数口径：无 meta 记 miss；Range 解析失败**不记** miss；全覆盖
  与部分都够不着记 miss。
- 写穿（tee）：透传时按响应头算计划——content-type 以 text/html
  开头绝不写穿；206 从 Content-Range 正则 `bytes (\d+)-(\d+)/(\d+)`
  取 start/total；200 从 Content-Length 取 total、start=0；其余状态
  不写穿。旁路按绝对偏移攒段：**流完整覆盖的分段才投递，从段中间
  进入的首段永不投递**；记账异常立即停记账、透传不受影响。
- 写队列：进程内有界队列（maxsize 128）+ 单写线程；请求路径只非阻塞
  投递，满了丢弃计数。落盘 = 临时文件 + 原子换名 + 刷新 mtime。
- 总字节记账：首次投递前扫描盘面初始化，之后纯增量（**绝不写后
  扫描**，防重复计账误淘汰）；覆写按新旧长度差增量。
- 淘汰（仅写线程串行）：total > cap 时按 mtime 从旧到新 unlink 到
  target = cap × 0.95。
- 统计键（stats）：hit_requests、hit_bytes、miss_requests、
  segments_written、segments_dropped、segments_evicted、
  prefetch_fetched、prefetch_bytes、prefetch_blocks、
  prefetch_fetch_ms、partial_requests、partial_bytes。

## 10. 跨请求预读与预热

- 锚点 = 客户端 Range 解析出的 start（无 Range 为 0）；窗口 =
  env `RELAY_HOT_CACHE_PREFETCH_BYTES` 默认 **128MB**（钳 [0,256MB]、
  向下对齐整段、0=关）。
- 覆盖前沿：锚点段起第一个未落盘分段（扫描以一个窗口为界）；窗口
  从前沿起算：win = [frontier×1MiB, min(frontier×1MiB + window,
  total))。
- 取数块：env `RELAY_HOT_CACHE_PREFETCH_FETCH_BYTES` 默认 **32MB**
  （钳 [1 段, 64MB]、向下对齐整段）；一次取回整块本地切 1MiB 段逐段
  投递（已在盘的跳过、切段长度不符即停该块）；单块取数失败/不全只
  丢该块、不整窗停摆。
- 并发：env `RELAY_HOT_CACHE_PREFETCH_CONCURRENCY` 默认 4（钳
  [1,16]、全进程共享信号量）；在途任务上限 16 个。
- single-flight：同身份同锚点已有窗 → 返回；新锚点落在在途窗覆盖
  [anchor_seg, reach_seg] 内 → 不取消旧窗；锚点越出窗外（真拖动）
  → 取消旧窗接管；takeover=False（预热）一律让路。
- 取数 fetcher：挂载腿用同一 URL + 同一份 forward 头（剔
  X-Pickcode）只换 Range、走挂载池；Drive 腿用现取/本次令牌 +
  Drive API 地址、走 Drive 池/熔断口径 + 限速 try；两者都走 silent
  重定向跟随、要求上游回 206、读全。
- 预热（PlaybackInfo warmup）：env `RELAY_HOT_CACHE_WARMUP_BYTES`
  默认 **32MB**（钳 [0,128MB]、对齐整段、0=关）；锚点恒为字节 0、
  takeover=False；无 meta 时按 total_size_hint 登记（已有 meta 绝不
  被 hint 改写）。
- 调度点：挂载腿在 ServeMount 内（命中后一次；透传路径在上游
  响应头到达、planTee 后一次，与出流并发——2026-12-01 起播加速
  由「出流完成后」提前，见下「起播大窗」）；Drive 腿在
  ServeDrive 成功返回后。调度永不抛、不阻塞本次响应。
- 取数块切分避让在途登记（2026-12-01 起播加速）：runPrefetch 组
  块时把已被任一在途取数（写穿流/起播大窗/其他预读块）覆盖的
  分段整段剔除、连续未覆盖段合并为子块；fetchBlock 开流前复查
  整块全落盘则跳过。避免多路取数对同一批字节重复开流。
- **任务书旧口径「跨请求预读缺省 2 段」已废止**，现行口径以本节为准
  （L-007 重做 + 2026-11-25 二次优化）。

### 起播大窗与合并等待（2026-12-01，relay-startup-boost；Go 侧强化，Python 无对应行为，不进第 14 节判定清单）

背景：挂载腿上游（rcd 的 Drive 团队盘远程）每次开流首字节约
1.7s 且无预热效应，播放器起播期连发的多个 Range 各付一次冷开。
本节机制把「多次冷开」收敛为「一次大窗开流＋本地供数」。

- 起播大窗：identity 的段 0 未落盘、且无任一在途取数覆盖段 0
  时（single-flight），以**单条**上游流式请求取 [0, 起播窗)，
  逐段投递（首段在开流＋1MiB 传输后即落盘可用）。窗口 env
  `RELAY_HOT_CACHE_STARTUP_BYTES` 默认 **16MiB**（钳 [0,128MiB]、
  整段对齐、0=关）。触发点：命中路径在命中后、透传路径在
  planTee 后（均与本次响应并发，绝不阻塞）。挂载腿取数器按
  上游 URL＋forward 头自建；Drive 腿由 ServeDrive 按本次令牌
  经 MountArgs.StartupStream 注入，未注入不起播。客户端首请求
  自身覆盖 [0, 起播窗) 时其写穿流即头部来源（在途登记使后续
  请求可合并等待，见下），起播取数仍可并发补窗（块切分避让
  已覆盖段）。与预读共享并发信号量（PrefetchConcurrency）；
  总时长上限 60s；统计并入 prefetch_* 计数。
- 在途分段登记：写穿流（覆盖其 Range 的分段）、起播大窗、预读
  块在取数前登记覆盖区间、结束注销。渐进登记（写穿/起播）逐段
  推进前沿；预读块为整块落盘、不参与「即将覆盖」判定。
- 合并等待：带 Range 的请求在命中判定前，若所需分段每段不是
  已落盘就是有渐进在途取数「即将」覆盖（在登记前沿＋起播窗
  跨度之内）且至少一段在途 → 有界等待落盘后走正常命中判定。
  上限 env `RELAY_HOT_CACHE_STARTUP_WAIT_MS` 默认 **4000ms**
  （钳 [0,30000]、0=关）。后缀 Range、整文件请求、跨度 >512
  段的请求不等待；存在无人接续的缺口段不等待；在途结束未落盘
  给 400ms 写队列宽限后放弃。等待全程 fail-open：超时/失败照
  旧透传，绝不改变线形行为（状态码/响应头/错误形状不变）。

### 冷启双开流收敛（2026-12-01，relay-startup-converge；Go 侧强化，Python 无对应行为，不进第 14 节判定清单）

背景：第 15 节第 11 项①——冷 identity 的首请求自身仍须冷开
一次、起播大窗在其响应头到达后才触发，起播第一段要串行付两次
开流（生产实测冷启五段 5.03s 中探测段 2.87s＋seg0 段 1.76s）。
本节机制把首请求并入起播流，冷启只开一次流。

- 取数器 onMeta 钩子：SegmentStreamFetcher 在拿到 206 响应后、
  读体前回传 Content-Range 解析出的总长＋校验器（ETag/
  Last-Modified/Content-Type），钩子回 false 即中止本流；读取
  区间尾按 Content-Range 的实际尾钳制（请求窗大于文件时末段
  按真实长度读满，小文件不再因末段读不满而整流失败）。onMeta
  为 nil 的既有路径钩子不触发、钳制照样生效；Content-Range
  无从解析时，带钩子的调用方视为本流失败。
- 冷启触发（scheduleStartupCold）：meta 尚不存在时同步登记
  [0, 起播窗末段] 渐进在途（single-flight：并发冷请求共用同一
  条流），goroutine 内以流式取数拉整窗，onMeta 回填 meta 走与
  planTee 相同的登记口径（NoteValidators；text/html 拒绝；回
  填后以新代际为准）；本流在回填前失败即中止（回填先于任何
  分段投递，不落半截缓存）。
- 请求路径收敛（coldStartServe）：准入＝identity 在位、起播
  取数器非 nil、StartupWait>0、带非后缀 Range、起点 < 起播
  窗、GetMeta==nil；整文件请求（无 Range）不进此路。流程＝
  触发冷流 → 在 StartupWait 总预算内等 meta → AwaitSegments
  等所需分段 → tryHotCache 命中出流；任一步失败/超时一律回
  落既有等待/命中/透传（fail-open）。Drive 腿经
  MountArgs.StartupStream 同一取数器自动受益，不另写一份。
- 实测（假上游 harness，1/10 缩放，与上一小节同口径）：起播
  序列上游开流 2→1、总时长 512ms→343ms；起播关闭时 1005ms/
  5 开流，与 relay-startup-boost 前后两轮一致（零回退）。生产
  口径预期再省约 1.8s，待部署后实测复核。

### 预读收窄（Phase 0，2026-12-29；Go 侧新增，Python 无对应行为，不进第 14 节判定清单）

背景：网页 remux 引擎（Phase 1 L1/L2 MSE 播放器）每次起播/seek 发
一条 ~6MB 的有界 Range 并主动 abort 旧请求；旧口径下每条这类请求
miss 都会拉起 128MB / 32MB 块 / 4 并发的后台预读，造成上游流量放
大。Phase 0 按请求类别收窄后台预读（起播大窗与流内预读不变）：

- 请求类别判定（`relay.PrefetchPolicyFor`）：显式标记（query
  `?mse=1|true` 或请求头 `X-Aetrix-Client: web-player`，由
  `relay.HasRemuxMarker` 识别；`play_sign` 只签 uid/exp/sign，不校验
  额外 query 字段）优先；其次（可开关）未标记的单段有界小块 Range
  （`bytes=A-B` 两端显式给出且长度 ≤ 阈值；无 Range、开放尾
  `bytes=A-`、后缀 `bytes=-N`、多段/畸形都算常规）。类别只有
  `regular` 与 `small_range` 两个值（零高基数标签）。
- 收窄口径：`RELAY_HOT_CACHE_PREFETCH_NARROW_ENABLED`（默认 **true**，
  显式标记路径总开关；旧客户端不带标记，默认开也零旧流量影响）、
  `RELAY_HOT_CACHE_PREFETCH_SMALL_RANGE_ENABLED`（默认 **false**，未
  标记小 Range 自动收窄开关，避免误伤现行 libmedia 5MiB 顺序读）、
  `RELAY_HOT_CACHE_PREFETCH_SMALL_RANGE_MAX_BYTES`（默认 **8MiB**）、
  `RELAY_HOT_CACHE_PREFETCH_NARROW_BYTES`（默认 **16MiB**、整段对齐、
  0=不预读）、`RELAY_HOT_CACHE_PREFETCH_NARROW_CONCURRENCY`（默认
  **1**，在全局 PrefetchConcurrency 内再套本地信号量）。常规请求维
  持原 128MB / 4 并发口径不变；开关关即回常规。
- 观测：Stats 增低基数两桶字段 `prefetch_{regular,small_range}_`
  `{triggers,fetched,bytes,hit_requests,hit_segments}`（与聚合
  `prefetch_*` 并行累加，命中率可取 hit_segments/fetched 或
  hit_requests/triggers）；取流日志（首字节行与 outcome 行）带
  `req_class=regular|small_range`、outcome 行带 `remux` 与有界 Range
  的 `bounded_range_bytes`。

## 11. 流内预读（Drive 腿）

- 只对 Drive 腿生效：env `STREAM_RELAY_PREFETCH_CHUNKS` 默认 3
  （钳 [0,8]、0=关）；生产者提前读块进有界队列抹平上游抖动；异常在
  原位置重抛（出流层表现为结束流）；消费端结束即取消生产者。
- 管线顺序：原始字节 → 写穿 tee → 流内预读队列 → 客户端（tee 在
  预读上游，挂载腿无预读时直通）。

## 12. 播放签名（play_sign）

- 签名 = `HMAC-SHA256(key=SECRET_KEY 的 UTF-8 字节,
  msg="{user_id}:{item_id}:{exp}")` 的 hexdigest **前 32 个字符**。
  SECRET_KEY 来自 env `SECRET_KEY`（未设时 Python 进程随机生成并有
  启动守卫；Go 侧读同名 env）。
- 校验（verify）：exp/user_id 先按 int() 解析（失败 → False）；
  `exp <= now` → False；sign 必须 str 且 len==32 且全 ASCII；最后
  hmac.compare_digest 常量时间比较。
- 签发：exp = now + ttl。固定口径 SIGN_TTL_SECONDS=900（不按时长
  发放的签发点用）。
- 按时长 TTL（ttl_for_runtime 纯函数）：runtime>0 时 base =
  runtime + buffer，否则 base = unknown；结果 =
  max(floor, min(cap, base))（下限/上限配反时下限优先）。默认旋钮：
  buffer=900、floor=1800、cap=21600、unknown=3600。测试向量（默认
  旋钮，源自 tests/test_play_sign_duration_ttl.py）：2700→3600、
  7800→8700、0/负数→3600、60→1800、900→1800、36000→21600。
- 旋钮热读键（SystemConfig，读失败/非法回默认）：buffer =
  `play_sign_ttl_buffer_seconds`（钳 [0,86400]）、floor =
  `play_sign_ttl_min_seconds`、cap = `play_sign_ttl_max_seconds`、
  unknown = `play_sign_ttl_unknown_seconds`（后三者钳 [60,86400]）。
  旧键 `play_sign_ttl_seconds`（默认 900、钳 [60,86400]）不再驱动
  条目签发、保留兼容。
- 防盗链 Referer（check_referer）：总开关 SystemConfig 键
  `hotlink_protection_enabled` 默认 True（**注意：写侧已改走 env
  `HOTLINK_PROTECTION_ENABLED`，读侧仍读 SystemConfig——Go 照读侧
  口径**）；白名单键 `play_allowed_referers`（逗号分隔域名、归一化
  host：小写、取 hostname、去方括号与尾点、含空白无效）；白名单
  为空 → 不检查；Referer 缺失 → 放行；host 不在白名单 → 403
  detail「Referer 不在白名单」。

## 13. 配置键总表

env（进程级，Go 在 LoadConfig 一次性解析；Python 多为热读——差异见
第 15 节）：见第 6/7/9/10/11 节各表。SystemConfig 热读键：
`relay_hot_cache_max_bytes`（第 9 节）、`drive_relay_sa_failover_max_attempts`
（第 6.2 节，Python 由调用方读后传入；Go 独立服务暂以 env
`RELAY_SA_FAILOVER_MAX_ATTEMPTS` 承接、默认 3，部署半步接回
SystemConfig）、play_sign 四旋钮 + 旧键 + 防盗链两键（第 12 节）。

## 14. 判定清单：与 Python 不一致即算 bug

1. 签名算法/截断长度/校验四步（解析、过期、长度+ASCII、常量时间比）。
2. TTL 纯函数公式与默认旋钮、钳制域；第 12 节测试向量全过。
3. Range 解析全表（第 3 节）：多段/畸形回透传、后缀钳制、end 钳制。
4. 命中/部分/透传三路的响应头集合与状态码（第 4 节），不多不少。
5. 错误形状全表（第 5 节）：状态码与 detail 文案逐字。
6. X-Pickcode 绝不转发；403/404/410 连带失效钩子触发条件。
7. Drive URL 构造两步（confirm=t、supportsAllDrives 只在
   usercontent 分支）。
8. failover 触发集 {401,403,429}、404 不换号、BYOS 单次直试、
   凭据失败 503、额度页与 429 同口径且 rotate_on_quota=False 首抛。
9. 最终 URL 缓存：命中不带 Authorization、写入/失效条件全集。
10. 熔断：计数对象（传输失败含池超时）、复位条件（任何终态响应）、
    冷却期回退冷客户端。
11. 重定向：6 次 send 上限、每跳先校验、MountError→403、超限
    502 文案、凭据剥离三规与 Drive 白名单例外、pinning 开关语义。
12. 热缓存：落盘布局与 meta 字段、分段长度精确判定、校验器失效、
    代际双验、写穿首段规则、淘汰到 95%、护栏停写、miss 计数口径、
    容量 0 关缓存。
13. 预读：窗口/块/并发默认值与钳制、frontier 起窗、single-flight
    接管规则、预热锚点 0 与 hint 只登记不改写。
14. 配置默认值与钳制域（第 13 节各表）逐项。

## 15. 已知偏差与未定项

1. **对拍覆盖**：parity 工具只比状态码与响应体（JSON 语义/字节），
   不比响应头；响应头口径由 Go 单元测试断言（命中/透传头集合）+
   本规格第 4 节兜底。
2. **Drive 腿真对拍不可行**：起始 URL 写死 googleapis 域名、需真实
   凭据；以 Go 单元测试（httptest 桩 + 假 TokenSource）覆盖
   failover/额度页/BYOS/最终 URL 缓存/熔断，URL 构造基址在测试里
   指向桩（生产恒为默认域名）。
3. **最终 URL 缓存跨进程**：Python 走 Redis 共享，Go 本步进程内；
   多进程部署前须接 Redis（键形 `rb:d:playback:drive_final_url:{scope}`）。
4. **TokenSource 真实实现未落**：SA 池选号/失效/冷却本体在
   drive_auth/drive_changes；本步只有接口 + 静态源。**2026-11-30
   更正：SA 池本体已按第 4 步 S0 落地 `internal/driveauth`
   （parent 2026-11-30 14:31 裁定，不再属第 6 步）；relay 侧
   TokenSource 接线随 Drive 腿接线时进行。**
5. **配置热读差异**：Python 多数 env/SystemConfig 为请求时热读，
   Go 独立服务在启动时解析 env（SystemConfig 键仍走 60 秒热读）；
   部署半步决定是否需要热读 env。
6. **传输层细差**：Go 与 httpx 的超时粒度不同（第 7 节）；连接等待
   超时由信号量模拟 httpx pool 超时；Go Transport 的
   MaxConnsPerHost 是按主机口径、httpx limits 是客户端全局口径——
   单上游主机场景等价，多主机场景 Go 更宽松。
7. **IP 分类边缘差异**：内网判定 Go 用 net 标准分类 + 手工补
   0.0.0.0/8、240.0.0.0/4；Python ipaddress 的个别 IETF 特殊登记段
   （如 192.0.0.0/29、198.18.0.0/15 的 is_private 归类）与 Go
   IsPrivate 可能有个别出入，未逐段对齐（这些段实际不会是媒体
   上游，影响面仅限重定向校验的边缘情形）。
8. **int() 解析边缘**：Python int() 接受下划线数字串（"1_0"）等
   极端写法，Go 未兼容（Range 与签名入参不会出现，已在代码注释
   标明）。
9. **观测性未搬**：[range-log]、[play-timing] 打点、failover 日志
   行不在本步范围（不改变线形行为）；`_leg.capture` fastpath 捕获
   盒是第 5 步解析缓存的接线，本步未落。
10. **QuotaPageError 的 HTTP 映射**是独立服务的新契约（第 2 节），
    部署半步定夺。
11. **起播加速的边界（2026-12-01）**：①冷 identity 的第一个请求
    仍须自己冷开（meta/校验器只能由首个上游响应登记），且起播
    大窗在其响应头到达后才触发——「1 字节探测＋紧随其后要 seg0」
    的播放器，第一段字节仍要串行付两次开流（探测一次＋起播窗
    一次）；后续段全部收敛。把首请求本身并入起播流（请求到达
    即触发、由起播流回填 meta）可再省一次，属后续改造。——
    **已于 2026-12-01 由 relay-startup-converge 落地**（见第
    10 节「冷启双开流收敛」）：首请求到达即触发冷启流回填
    meta 并合并等待命中，harness 开流 2→1、起播序列 512ms→
    343ms；生产复核待部署后实测。②尾部
    索引（MKV cues/尾置 moov）不做尾部窗口：尾部 Range 照旧透
    传冷开一次（其锚点预读随后接续）。③Drive 腿的常规预读调度
    点仍在 ServeDrive 成功返回后（未随挂载腿提前）；Drive 腿
    起播大窗已随 ServeMount 内的 planTee 触发点生效。④起播窗
    定值（16MiB）按 2160p 约 10Mbps 码率估算，真实 Range 模式
    分布待 [range-log] 观测（第 9 项）后细调。

## 16. 部署与灰度（第 1 步后半段定夺，2026-11-29）

### 16.1 部署形态

- Docker 容器，与主栈同 compose 项目（aetrix-portal）、独立
  compose 文件 `deploy/docker-compose.go-relay.yml`，服务名
  `aetrix-go-relay`，监听 :18081 只在项目内网、**不发布端口**。
- 选容器而非 systemd：与现栈同生命周期/网络/卷口径；api 以
  服务名 DNS 达之；停用 = 该 compose 文件 down，不动其他服务。
- env 与 api 同一份 .env（RELAY_* 与 Python 中继同口径），
  `environment` 只覆盖两键：RELAY_GO_ADDR、RELAY_HOT_CACHE_DIR。
  DATABASE_URL 例外：生产 .env 无此键（主栈由 compose
  environment 注入），Go 中继经同目录 `.env.go-relay` 单独
  注入（从在跑的 api 容器环境提取，值不入仓）供热读
  `relay_hot_cache_max_bytes`；缺失时回落默认 20GiB——生产
  该键当前无行、Python 侧同为默认，行为一致。
- extra_hosts `host.docker.internal:host-gateway` 与 api 同款
  （上游 rcd 在宿主机，上游 URL 必须同样可达）。
- 镜像 `deploy/Dockerfile.relay`：多阶段构建静态二进制 +
  alpine 运行层（ca-certificates 供 Drive 腿 https 上游）。
  > 现状注记（2026-12-05）：五个 Go 服务与前端已合入全合一
  > 镜像 `deploy/Dockerfile.app`（aetrix-app，角色由容器
  > command 选择），单服务 Dockerfile 已删除；本节为当时记录。

### 16.2 灰度开关（cedar-stack 侧，emby_server/go_relay.py）

- 落点：请求链不变（nginx → Python api），现行全链
  （get_play_user 验签/令牌 → 可见范围 → 订阅/转存门禁 →
  delivery_plan 选路）跑完、挂载腿上游 URL 与凭据头解析出来
  之后，只在 video_stream 挂载腿分发点决定字节搬运者。**Go
  中继不自立鉴权**：它只接已过门禁的搬运活。
- 键（SystemConfig 热读，store 60 秒 TTL，**无行＝关**）：
  `go_relay_enabled`（总开关，默认关）、`go_relay_percent`
  （0–100，按 (user_id, item_id) md5 稳定分桶，同用户同条目
  恒落同一侧）、`go_relay_allowlist_users` /
  `go_relay_allowlist_items`（逗号分隔 id，命中优先于比例）、
  `go_relay_base_url`（默认 `http://aetrix-go-relay:18081`）。
  家族在 config_schema 注册为 `go_relay`，写入走
  config_service 校验。
- 回滚：`go_relay_enabled` 置关即一键全量回 Python（≤60 秒
  热读生效）；另有单请求级双保险——Go 侧在响应头到达前传输
  失败（连不上/超时/池满）时，本次请求自动回落 Python 中继；
  响应头到达后原样透传（错误形状已对拍一致，不二次回落
  避免双打上游）。
- 范围：本步只接挂载腿主分发点。Drive 腿不接——SA 池
  TokenSource 当时只有静态占位、不得承接生产凭据流量
  （2026-11-30 更正：SA 池本体已归第 4 步 S0 并落地
  `internal/driveauth`，Drive 腿接线时以它实现 TokenSource）；
  fastpath 续段仍走 Python（首播走主分发，段间混腿无状态、
  字节口径一致）。

### 16.3 热缓存：灰度期独立目录（定夺）

- 结论：Go 用 `/data/relay-hot-cache-go`（与 Python 同卷、
  不同目录），**不共写** Python 的 `/data/relay-hot-cache`。
  第 7 步全量接管后只剩单写者，可沿用任一目录（布局逐字节
  一致、互读无碍，见第 9 节）。
- 理由：①总账是进程内增量记账（双方都「绝不写后扫描」），
  共写使各自 total 视图缺对方写入，合计可冲过 20GiB 上限
  近一倍、淘汰决策失真；②代际/校验器失效是进程内状态，
  Python 失效删目录与 Go 写穿竞态时，Go 可能按旧代际重建
  已更换文件的分段，有读到旧字节的正确性风险；③分段文件
  本身是临时文件+原子换名，文件级共写不会坏文件——问题
  只在协调状态，灰度期没必要冒这个险。
- 代价与护栏：Go 侧冷缓存起步（灰度流量小，正好是冷起播
  的诚实样本）；两池各读同一 `relay_hot_cache_max_bytes`
  上限键，最坏合计 40GiB，生产盘余量充足且 10GiB 磁盘
  护栏按真实余量在两侧都生效。

### 16.4 第 2 节遗留定夺

- QuotaPageError 的 HTTP 映射维持现实现：502 + detail
  「上游响应为 Quota 额度页」。理由：本步接线的挂载腿在
  Python 语义下本就不产生该错误（额度嗅探只在 Drive 腿）；
  Drive 端点未接生产流量、映射处于惰性状态，Drive
  接线时随 SA 池（已归第 4 步 S0，见 §15 第 4 条更正）一并复核。
