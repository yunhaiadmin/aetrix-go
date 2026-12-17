# 第 3 步规格：后台工人（workers-spec）

状态：前半段（规格＋框架＋试点）施工稿，对拍与基准结果见 §7（施工后回填）。
基线：aetrix-go main 2756af8b；cedar-stack main 8074f9a8（读码 worktree 核 tip 于 2026-11-29）。
现行实现依据：`backend/background_tasks.py`（TaskSpec 注册表）、`backend/worker.py`（工人进程入口）、
`backend/emby_server/image_store.py`（试点本体）、`backend/emby_server/maintenance.py`（janitor 周期）。

## 1. 范围与总原则

- 第 3 步把 Python 的后台工人逐个搬到 Go。搬迁单位 = 注册表里的一个 TaskSpec
  （或一个 janitor 内钩子），逐个切换、逐个可回滚；切换前 Python 与 Go 不许同时
  消化同一队列（互斥办法逐项写在 §2 表内）。
- **按 Go 惯用形态设计，不平移 Python 结构**（用户 2026-11-29 22:09 亲令，长期
  规矩）：框架定版形态见 §3，逐项写明采用与理由。Python 的线程＋信号量＋轮询
  形态只作为行为对拍的参照，不作为 Go 的结构模板。
- 行为对拍先行：每个工人搬迁前先钉死现行语义（队列/状态载体、认领、失败与
  重试、产出落点、DB 写口径），Go 侧写路径逐项对齐；对不齐的进偏差节，不许
  静默改口径。表结构全程不动（定格纪律）。

## 2. 全量后台任务清单与归属

盘点口径：`background_tasks.TASK_SPECS` 共 29 个 TaskSpec（worker.py 进程跑
worker 上下文子集；monolith 上下文是另一子集，搬迁以 worker 进程为准），另有
2 个不在注册表内的 worker.py 直挂件与 janitor（maintenance）内的 3 个钩子。
归属记号：**3**=本步搬；**4**=第 4 步（扫描/刮削/供给）；**6**=第 6 步（业务
核心）；归属依据以第 0 步盘点（inventory.md §6 批次映射）为准，功能归属与盘点
簇归属冲突时在备注里写明取舍。

| # | 任务（注册名） | 队列 / 状态载体 | 认领与节奏 | 归属 | 与 Python 共存的互斥办法 |
|---|---|---|---|---|---|
| 1 | janitor（maintenance 本体） | 调度型，无单一队列；状态散在各业务表（会话清理、统计滚动、各类 prune） | 启动维护一次＋MAINTENANCE_INTERVAL（默认 600s）周期；重活带每日闸 | **3（第十二个，§22）** | 按钩子/子项逐个切，见 #30–#32；本体已落地（§22），切换待闸门 PR（§22.6） |
| 2 | sa_premint | 无队列：启动延迟＋SA 间错峰预铸令牌 | monolith 上下文一次性后台线程 | 4 | 随 Drive 供给线切；切前 Python 侧 env 关预铸 |
| 3 | enrich_worker | `emby_items` 的 enrich_* 列＋enrich 队列结构（enrich_queues） | 列状态认领＋分层扫描 L2/L3 | 4 | — |
| 4 | probe_worker | `emby_items` 探测状态列（probe 口径见 probe_worker 模块头）＋启动/6h triage 分段 | 列状态认领；`probe_worker_paused` 配置键可暂停；状态写 Redis `aetrix:probe:status` | **3（第二个）** | Python 侧已有 env 总开关（`probe_worker.enabled()`）＋暂停键；切时关 Python、开 Go，同队列 FOR UPDATE SKIP LOCKED 认领（§3.2） |
| 5 | license_client | 无队列：授权周期校验 | 周期线程 | 6 | — |
| 6 | subtitle_scan_worker | `system_configs.subtitle_scan_cursor` 游标 | 12h 一轮游标推进 | **3** | 现行无启停开关 → 需 cedar-stack 配套加 env 闸（§6 清单 2） |
| 7 | merge_versions_worker | `system_configs` 的 series_merge_* 开关族＋条目合并状态 | 每日一轮 | 4 | —（识别/去重簇） |
| 8 | missing_episodes_worker | 计算型：按剧聚合缺集；状态写 Redis `aetrix:missing_episodes:status` | `MISSING_EPISODES_ENABLED` env＋1h 周期 | **3** | env 开关现成：Python 关、Go 开 |
| 9 | mp_episode_fill | MP 订阅/下载衔接状态 | 事件＋轮询 | 6 | — |
| 10 | seek_fulfill_worker | 求片单状态（media_seek） | 轮询盯梢 | 6 | —（文件在 emby_server，但功能属求片业务，按功能归 6） |
| 11 | refresh_person_worker | `emby_people`（去重＋补头像） | 去重每日、补头像 30min＋enrich kick | **3** | 现行无总开关 → 需配套 env 闸（§6 清单 3） |
| 12 | reminders | 订阅到期数据＋TG/邮件通道 | 调度 | 6 | — |
| 13 | system_alerts | 告警规则与发送记录 | 调度 | 6 | — |
| 14 | auto_scan | 扫描计划（库配置） | 调度触发扫描 | 4 | — |
| 15 | dynamic_library | `emby_dynamic_library_items`＋TMDB 榜单 | 每日刷新调度 | 4 | —（盘点归媒体库与扫描簇） |
| 16 | tg_bot_poller | TG Bot 更新偏移 | 长轮询 | 6 | — |
| 17 | change_watcher | 追新订阅与新集发现 | 监听＋轮询 | 4 | — |
| 18 | drive_changes | Drive Changes 游标 | 增量拉取 | 4 | — |
| 19 | pan115_mirror | 115 增量镜像状态 | 轮询 | 4 | — |
| 20 | fs_watcher | 本机目录 inotify | 事件驱动 | 4 | — |
| 21 | list_projection | 列表投影表（重建水位在投影模块内） | env `LIST_PROJECTION_ENABLED` 门控的重建工人 | **3** | env 开关现成（关时注册表不启动重建工人） |
| 22 | item_sort_projection | 排序投影表 | env `ITEM_CURSOR_PAGINATION_ENABLED` 门控 | **3** | 同上 |
| 23 | variant_availability_probe | 变体可用性探测状态 | env `VARIANT_AVAILABILITY_PROBE_ENABLED`（默认关） | **3（随 probe 批）** | env 开关现成 |
| 24 | drive_cred_maintenance | 用户 Drive 凭据行 | 周期维护 | 4 | — |
| 25 | cover_mirror | 图床镜像队列（远程封面落本地） | env `COVER_MIRROR_ENABLED`（默认关）守护 | **3** | env 开关现成 |
| 26 | transfer_variant | 转存变体状态 | 守护（总闸关时空转） | 4 | — |
| 27 | episode_still_worker | `emby_episode_still_attempts` 表（item_id/attempts/status/last_attempt_at）＋`emby_items` 图片列 | 候选 SQL＋尝试门（每条 ≤2 次、重试隔日）；`episode_still_*` 配置族（enabled 默认开） | **3（第三个）** | 配置键 `episode_still_enabled=false` 即停 Python，无需改代码 |
| 28 | plugins_host | 插件注册表＋插件自有调度 | host bootstrap | 6 | — |
| 29 | cover_daily_rotation | `system_configs.library_cover_daily_rotation_last_date` | 每日调度 | **3** | 现行无启停开关 → 需配套 env 闸（§6 清单 4） |
| 30 | （非注册表）scan_queue 消费者 | Redis 扫描队列 | worker.py 直挂消费 | 4 | — |
| 31 | （非注册表）p115 sidecar 监督 | 进程守护 | worker.py 直挂 | 4 | — |
| 32 | janitor 内钩子：缩略图补生成 | `system_configs.thumb_backfill_last_id` 水位＋`emby_items` | 每维护周期一批（条数/240s 双限），扫描中/前台活跃让路 | **3（第四个，§12）** | 独立闸已由 cedar-stack PR #589 落地（`EMBY_THUMB_BACKFILL_IN_JANITOR`） |
| 33 | janitor 内钩子：WebP 存量转换 | `system_configs.webp_backfill_last_id` 水位＋`emby_items.poster_path/backdrop_path` | 同上，与 #32 共用让路时机 | **3（试点，本单）** | 同 #32（§6 清单 1）；切换前互斥靠该闸 |
| 34 | janitor 内钩子：缩略图预热队列 | 进程内队列（image_store._THUMB_QUEUE），由落图路径入队 | 单线程消费 | 备注 | 进程内队列无法跨进程认领；Go 侧对应物是 readapi 进程内预热（第 2 步已接变体生成），不进 worker 进程搬迁范围 |

第 3 步内部顺序（§5 详述）：WebP 存量转换（试点）→ probe（＋变体探活）→
episode_still → 缩略图补生成 → 字幕扫描/缺集/人物刷新/封面镜像/封面轮换/
投影重建 → janitor 本体。

## 3. Go 工人框架设计（cmd/worker ＋ internal/workers）

按用户 2026-11-29 22:09 定版形态逐项落地；每项写明采用方式与理由。

### 3.1 每类任务一个有界 goroutine 池＋channel 派活（背压）
- 框架提供 `Pool`：固定 N 个 worker goroutine 消费一个有界 channel
  （缓冲 = 2N）；`Submit` 在 channel 满时阻塞等待（背压），ctx 取消时放弃。
  禁止无界 `go func()` 扇出。
- 理由：Python 侧靠线程＋信号量东拼西凑（每工人自造一把闸）；Go 的惯用形态
  是池＋队列把「并发上限」做成结构属性，队列深度同时就是背压信号。
- 每类任务的 N 独立配置（env `GO_WORKER_<NAME>_CONCURRENCY`），互不借用。

### 3.2 队列认领：FOR UPDATE SKIP LOCKED
- 凡载体是「带状态列的业务表队列」（probe 的探测状态列、episode_still 的
  attempts 表等），Go 认领一律用一条语句完成：
  `SELECT ... WHERE <待处理谓词> ORDER BY ... LIMIT $n FOR UPDATE SKIP LOCKED`，
  在同一事务内把状态推进到「处理中/已认领」再提交，之后再做慢活。
- 理由：与 Python 工人共存期（灰度/回滚演练）两个进程同抢一队列时，
  SKIP LOCKED 保证不重复认领、不互相阻塞等待；这正是 PG 为队列场景准备的
  原语，比 Python 现行的「先查后改」竞态窗口严格。
- 例外（试点即是）：载体是**水位线**（单行 system_configs 键）而非行队列的
  任务没有可锁的行，认领语义由「水位推进＋按路径 CAS 改写」承担（§4.3），
  互斥主手段是任务级开关（同一时刻只许一侧驱动）。给水位任务硬造状态列
  等于改表结构，违反定格纪律，不做。

### 3.3 每个任务带 context.Context
- 进程根 ctx 由信号驱动（SIGTERM/SIGINT → cancel）；每轮 ctx 带轮次超时；
  每个 job 的 ctx 带单条超时。慢活（编码/外部调用）必须监听 ctx。
- 优雅停机：收到信号后停派新活，等在途 job 收尾（上限
  `GO_WORKER_SHUTDOWN_TIMEOUT_SEC`，默认 30s），超时强制退出并打点。
- 理由：Python 工人靠 stop_event 轮询＋daemon 线程硬断，在途工作状态靠
  各工人自觉回滚；ctx 把取消做成调用链上的一等公民，停机语义统一。

### 3.4 扇出用 errgroup＋SetLimit
- 一轮内对一批条目并行处理时用 `errgroup.Group.SetLimit(N)`（N 与池大小
  一致），任一 job 出错不取消其余 job 的既定收尾（结果按序回收后统一落库）。
- 理由：标准扩展库的惯用扇出形态，限制与等待组语义一体，避免手写
  WaitGroup＋信号量组合出错。

### 3.5 重试指数退避＋抖动；外部调用限流用 x/time/rate
- 框架提供 `Backoff`（基数 1s、倍率 2、上限 5min、全抖动），用于 runner
  异常退出后的重启间隔与外部调用重试；禁止固定间隔重试轰炸。
- 对外部系统（TMDB/MP/Telegram 等，第 4/6 步工人用）的调用一律过
  `golang.org/x/time/rate.Limiter`，速率按对方口径配置。
- 试点本身无外部调用；其「条目间 0.05s 小睡」在 Go 侧不复刻为 sleep，
  而是由池大小（CPU 上界）＋可选派活限速 `GO_WORKER_WEBP_BACKFILL_RATE`
  （默认 0=不限速）承担——差异与理由记入 §4.4 偏差表。

### 3.6 单任务 panic recover 隔离
- Pool 的每个 job、Supervisor 的每个 runner goroutine 都包 recover：
  panic 转 error＋计数＋slog 带堆栈，绝不许带崩进程或同池其他 job。
- 理由：Python 靠每工人 try/except 兜底，漏一处即整线程死；Go 侧把隔离
  做进框架层，业务代码不需要记得。

### 3.7 结构化日志（log/slog）＋计数器
- 全框架统一 slog（JSON 输出，attrs: service=worker、runner=<名>、
  round_id）；禁止 fmt.Println 式散打日志。
- 每 runner 一组原子计数器（rounds/processed/converted/skipped/failed/
  yielded/panics 等，按任务取舍），Supervisor 每 60s 打一条 `worker_stats`
  汇总日志，并提供 Snapshot() 供后续健康端点消费（本单不另开 HTTP 面）。

### 3.8 不用重型队列框架
- 不引入 River 等要求自建任务表的框架：现有队列都在业务表/水位里，
  标准库＋pgx 手搓认领最贴合；新表 = 改表结构，违反定格纪律。
- 本步新增依赖仅两个：`github.com/gen2brain/webp`（试点编码器，§4.2）、
  `golang.org/x/time`（rate）。`golang.org/x/sync`（errgroup）第 2 步已引入。

### 3.9 连接池与开关
- 每 runner 一个独立 pgxpool（默认 MaxConns=2、MinConns=0），与 readapi
  （32）/relay 的池互不相干，后台总连接数有硬上界，不抢主链路。
- 任务级开关：env `GO_WORKER_<NAME>_ENABLED`，**默认全关**；cmd/worker
  只注册被点亮的 runner。无 runner 点亮时进程照常驻留（零启用落地形态，
  供后半段先上容器再逐个切）。
- 配置双通道与现行对齐：env 读 `internal/config`（同键名口径）；
  system_configs 读/写走框架 `SysConfig`（pgx 实现，键名/描述与 Python
  `integrations.store` 一致，写后不提交的时机口径由调用方事务承担）。

## 4. 试点：WebP 存量转换（webp_backfill）

### 4.1 选择理由（三候选按证据比较）
- **WebP 存量转换（选它）**：状态载体最简——单行水位
  `system_configs.webp_backfill_last_id`＋`emby_items` 两列；零外部依赖
  （不碰挂载/rcd/Redis/ffmpeg/网络），只有本地文件＋PG 两类副作用；
  失败语义全确定性（文件缺失/坏图/已是 webp/路径不在图床内都可夹具复现）；
  消化速度可同队列同图直测。现行实现 `image_store.backfill_webp`。
- 截图补图（缓）：队列语义也清晰，但输入解析复用探测管线
  `media_probe.resolve_probe_input`（挂载 provider 解析是 probe 的核心
  资产），先搬它等于先搬半个 probe；且依赖 ffmpeg 子进程与 blurhash
  编码移植。排第三个，紧随 probe。
- 缩略图（缓）：补生成与试点同为水位型，但生成路径 `resized_variant`
  同时被读路径同步调用，写路径归属没有 webp 钩子干净；预热队列是进程内
  队列（#34），不在 worker 搬迁面内。排后批。

### 4.2 编码器选型
- Python：Pillow 调 libwebp，`quality=EMBY_IMAGE_WEBP_QUALITY`（默认 85）、
  method=4，且**转后不比原图小则不转**（to_webp_bytes 返回 None）。
- Go 候选：readapi 在用的 HugoSmits86/nativewebp 只有无损 VP8L、无质量
  参数——照片类图无损产物多半比 JPEG 大，配上「必须更小」规则会让转换
  决策大面积与 Python 分叉，排除。
- 采用 `github.com/gen2brain/webp`：Options{Quality, Method} 与 libwebp
  口径同名同义；构建加 `-tags nodynamic` 时走其 wasm2go 纯 Go 后端
  （libwebp 的 Go 翻译），不 dlopen 系统 libwebp、保持单二进制。
- 对拍口径：编码字节不承诺与 Pillow 逐字一致（libwebp 版本/实现差异，
  沿用 readapi 规格 §17.10 先例）；对拍判据 = 转换决策集合一致＋产出文件
  解码后尺寸一致＋DB 改写一致（§7 实测）。

### 4.3 语义对齐表（Python `image_store.backfill_webp` → Go runner）

| 项 | Python 现行 | Go 试点 | 对齐 |
|---|---|---|---|
| 总闸 | `image_store.enabled()`（EMBY_LOCALIZE_IMAGES，默认关）＋`webp_backfill_enabled()`（EMBY_IMAGE_WEBP_BACKFILL，默认关），任一关整轮空转 | 同 env 同默认，框架开关 `GO_WORKER_WEBP_BACKFILL_ENABLED` 为第三重（默认关） | ✓ |
| 水位 | `system_configs.webp_backfill_last_id`，缺省 "0"，描述「存量图片转 WebP 水位（条目 id）」 | 同键同描述同缺省 | ✓ |
| 批量 | `EMBY_IMAGE_WEBP_BACKFILL_BATCH` 默认 100，钳 [1,2000]；单轮时限 240s（_BACKFILL_MAX_SECONDS） | 同 env 同钳制；时限 env `GO_WORKER_WEBP_BACKFILL_MAX_SECONDS` 默认 240 | ✓ |
| 取数 | `id > 水位 ORDER BY id LIMIT 500` 分块 | 同 SQL | ✓ |
| 让路 | janitor 周期内：有库 is_scanning 则整轮跳过；前台活跃（Redis `aetrix:foreground:last_api_ts`，窗口 FOREGROUND_ACTIVE_SECONDS 默认 60s）则整轮跳过 | 同两闸同键同窗口；Redis 读失败按不活跃降级（与 Python 降级口径一致） | ✓ |
| 候选路径 | poster_path、backdrop_path 依次处理；空值/非图床内路径（is_cached_path：图床目录前缀、http 开头排除）/文件不存在 → 跳过 | 同判定（imageDir 解析：EMBY_IMAGE_DIR 优先，否则 EMBY_CACHE_DIR(默认 /tmp/aetrix_cache)/images） | ✓ |
| 单图转换 | 已 .webp → 跳过；.webp 孪生已存在且非空 → 直接复用（幂等）；读字节转码；写 `目标.part<pid>`＋fsync＋os.replace | 同；tmp 名加进程内序号防同进程并发同名（见偏差 3） | ✓（偏差 3 除外） |
| 不转判定 | 空字节/解码失败/已是 WEBP 或 GIF/动图 → 不转；转后 ≥ 原图大小 → 不转 | 同（动图含 APNG：查 acTL 块；GIF 按格式整类排除，与 PIL 的 format 先行判定等价） | ✓ |
| 色彩模式 | alpha 图保留 alpha，其余转 RGB | 解码后按源图 alpha 决定，编码器走 RGBA 输入 | ✓（解码像素级差异不判，判尺寸） |
| DB 改写 | 转换成功后按路径 CAS 改写：`UPDATE emby_items SET poster_path=新 WHERE poster_path=旧`，backdrop 同理（同图多条目一次全改） | 同两条 UPDATE、同事务 | ✓ |
| 提交粒度 | 每 500 块尾写水位＋commit；busy 退出时先落水位再 commit | 同（一轮内一块一事务） | ✓ |
| 计数 | 返回 {processed, converted, skipped, last_id, done}；processed 含无图可转的条目（计 skipped） | 同口径进计数器与轮次日志 | ✓ |
| 扫完判定 | 取数为空 → done=true；水位停在最大 id | 同 | ✓ |
| 条间节奏 | 每条 sleep 0.05s | 不 sleep；池并发即上界（偏差 1） | 偏差 |
| 并发闸 | 全局 _GEN_SEMAPHORE（EMBY_THUMB_CONCURRENCY 默认 4）非阻塞抢，抢不到 → busy 停批、水位不推进 | 独立池 N=同 env 默认 4；无跨进程共享闸 → 无 busy 停批（偏差 2） | 偏差 |

### 4.4 偏差表（明示，不静默改口径）
1. **条间 0.05s 小睡不复刻**：Python 的小睡是单线程时代的让路手段；Go 侧
   的资源上界由池大小（默认 4 个编码并发）与 DB 独立小池承担，前台让路闸
   （扫描中/前台活跃整轮跳过）保留。可选 `GO_WORKER_WEBP_BACKFILL_RATE`
   派活限速（x/time/rate）默认关，生产切流时如需更温和可开。
2. **busy 停批语义消失**：Python 的 _GEN_SEMAPHORE 与读路径（API 进程的
   缩略图生成）跨进程共享，抢不到说明前台正忙，停批是让路。Go worker 是
   独立进程、池为私有，保护对象（本机 CPU）已由池大小封顶；且切换后
   Python 侧该钩子关闭，共享场景不复存在。风险：与 API 进程的按需转码
   短时叠加 CPU——由池默认 4 的保守值＋让路闸兜底，切流观察项。
3. **tmp 文件名加序号**：Python 串行写，tmp 名只有 pid；Go 同进程并发写
   同一目标（同图多条目）时 pid 名会相撞，加进程内自增序号。tmp 名是实现
   细节，最终落盘路径与原子 replace 语义不变。
4. **编码字节与 Pillow 不逐字一致**：见 §4.2。连带影响：「转后必须更小」
   的判定在临界文件上可能与 Python 分叉（两边编码器产物大小不同）；
   §7 对拍会量化分叉数，夹具集内若出现分叉逐条记录，不掩盖。

### 4.5 轮次形态
- runner 循环：启动先跑一轮，之后每 `GO_WORKER_WEBP_BACKFILL_POLL_SEC`
  （默认 600s，与 janitor 周期同量级）一轮；done 后续轮为空转确认
  （取数为空立即返回），与 Python 在维护周期里反复空跑同性质。
- `GO_WORKER_ONCE=1` 时 cmd/worker 只跑一轮即退出（对拍/基准/运维手动
  消化用），退出码反映轮次成败。

## 5. 搬迁顺序与验收法（第 3 步全程）
1. **webp_backfill（本单）**：夹具对拍（§7）＋基准；后半段生产落地时
   先零启用上容器，再关 Python 钩子闸、同轮开 Go，三方对账（水位、
   转换计数、抽样文件）后定版。
2. **probe_worker（＋variant_availability）**：前置 = 移植
   resolve_probe_input 的挂载/provider 读路与 L-045 的 EBML 头窗规矩；
   认领走 SKIP LOCKED；验收 = 同队列夹具对拍（状态迁移/重试/熔断）＋
   消化速度基准（探测是 IO 等待型，Go 并发优势应最明显）。
3. **episode_still**：前置 = probe 的输入解析＋ffmpeg 调用口径＋blurhash
   移植；验收 = 同集截帧对拍（落盘字节由同一 ffmpeg 产出，应逐字一致）
   ＋attempts 台账迁移一致。
4. **轻工人类**（subtitle_scan/missing_episodes/refresh_person/
   cover_mirror/cover_daily_rotation/list_projection/item_sort_projection）：
   逐个照试点模板（开关→夹具对拍→基准→切换演练）。
5. **thumb_backfill → janitor 本体**：钩子拆完后 janitor 只剩清理类子项，
   逐项盘点再搬；janitor 落地即第 3 步收口。
- 每步验收红线：队列消化速度不低于 Python 现行（基准数字入规格）；
  后台不抢主链路（池/连接池上界＋让路闸）；回滚 = 关 Go 开关＋恢复
  Python 侧开关，演练过才算切换完成。

## 6. 需要的 cedar-stack 配套改动清单（本单不改，仅登记）
1. **janitor 钩子独立闸**：maintenance 调 webp/thumb 两个钩子处各加一个
   独立开关（建议 env `EMBY_IMAGE_WEBP_BACKFILL_IN_JANITOR` /
   `EMBY_THUMB_BACKFILL_IN_JANITOR`，默认开），使 Python 进程保留
   EMBY_IMAGE_WEBP_BACKFILL=1（状态接口要读）但不再亲自消化——Go 切换
   的前置条件。切换步骤：闸关 → Go 开 → 对账。
2. **subtitle_scan_worker 启停闸**：加 env（如 SUBTITLE_SCAN_ENABLED，
   默认开），现行只有间隔可调、无停法。
3. **refresh_person_worker 启停闸**：加 env 总开关，现行无停法。
4. **cover_daily_rotation 启停闸**：加 env 总开关，现行无停法。
5. **通用化建议**：上述闸统一成 `AETRIX_TASK_DRIVER_<NAME>=python|off`
   一套口径（go 侧由 GO_WORKER_<NAME>_ENABLED 对应），避免逐个发明。
   是否采纳由 parent 在派配套单时定。
6. probe/episode_still/missing_episodes/projections/cover_mirror/
   variant_availability 的停法已现成（§2 表），无需配套。

## 7. 对拍与基准结果（2026-11-29 实测回填）

夹具：muse 上 pg-repro 容器建 workers_parity_py / workers_parity_go /
workers_bench_py / workers_bench_go 四库（表结构由 cedar-stack ORM
create_all 生成）；种子与比对脚本随仓留存于 tools/workers-parity/
（seed.py / run_python.py / compare.py，复跑办法见该目录 README）。
图片为确定性生成的照片型图（渐变+纹理+颗粒，PIL 逐像素构造，两侧
种子字节一致）。

### 7.1 对拍（13 条覆盖用例）

用例：可转 JPG 海报、同图两条目共用、PNG 背景图、文件缺失、已
.webp、http URL、图床目录外路径、坏字节文件、GIF、双图齐全、双
NULL、16x16 极小 PNG（临界体积）、带 alpha 的 PNG。

- 结果计数两边完全一致：processed=13、converted=6、skipped=7、
  水位 13、done。converted=6 指 6 个不同文件（p1.jpg、b1.png、
  p2.jpg、b2.jpg、tiny.png、alpha.png）；路径改写覆盖 6 个条目
  （共用 p1 的两条一并改写，与 Python 的按路径 CAS 一致）。
- DB 终态逐条比对（poster_path/backdrop_path 归一化目录前缀后）：
  13/13 相同；水位键值相同。
- 产出文件：全部 .webp 的解码尺寸与格式两边一致；字节数差 1~3%
  （Go 产出略小，如 p1.webp：Pillow 21178B vs Go 20822B）——
  编码器实现差异，属 §4.3 既定口径（不承诺字节一致）。
- 临界分叉：本夹具未出现「一边转一边不转」的决策分叉（含极小
  PNG 与 alpha PNG）。生产临界文件仍可能有个位数分叉，切换期
  以水位单调前进兜底，不影响正确性。
- 幂等：两侧各复跑一轮，均为 processed=0、converted=0，DB 与
  文件零变化。
- 报告口径注记：done 标志的粒度不同——Python 的 backfill_webp
  在一次调用内循环取尽队列才报 done；Go 按轮次报（本轮取空才
  done）。同批量参数下两边停在同一水位、DB/文件终态一致，仅
  日志字段差异，不构成行为偏差。

### 7.2 基准（同队列 300 条 640x424 照片型 JPG）

进程 RSS 与墙钟用 /usr/bin/time -v 实测（muse 8 核共享机）：

| 形态 | 墙钟 | RSS 峰值 | 备注 |
|---|---|---|---|
| Python 现行（串行+信号量，批量不限） | 24.86s | 99.5MB | 含条间 0.05s 小睡共 15s；净编码/IO 约 9.9s |
| Go 并发 4（与 Python 信号量同参） | 20.26s | 80.1MB | 墙钟为 Python 的 0.82 倍，RSS 低 19% |
| Go 并发 8 | 18.14s | 119.2MB | 编码缓冲随并发涨，RSS 反超 |

- 验收口径「队列消化速度不低于现状」：按现行运行形态比，Go
  并发 4 即快于 Python（20.26s < 24.86s），达标。
- 必须明示的代价：单核编码吞吐 Go 纯 Go 编码器（wasm2go 版
  libwebp）约 270ms/张，慢于 Pillow 调 C libwebp 的约 33ms/张
  （约 8 倍差）——Go 的墙钟优势来自真并发与无小睡，不是编码器
  本身快。夹具图为颗粒重的难压缩图，属偏严苛口径。生产机
  40 核，提高 EMBY_THUMB_CONCURRENCY 即可线性提速；若将来
  接受 cgo，可换官方 libwebp 绑定再测（本单不做）。
- 基准终态对账：300 条 DB 改写与产出尺寸两边 0 差异。

## 8. 未覆盖项
- 编码器构建标签：gen2brain/webp 不带 -tags nodynamic 时在无系统 libwebp 的环境实测自动走纯 Go 后端（本机与 CI 均无 libwebp，裸 go test 已验通）；发布构建仍建议带 -tags nodynamic 把后端钉死，避免部署机恰好装有不同版本 libwebp 时行为漂移。
- 生产落地（容器/部署/切换演练）不在本单，后半段另派。
- probe 的输入解析移植、blurhash 移植不在本单（第 3 步后续批次）。
- 前台活跃闸的 Redis 读实现为框架最小 RESP 客户端（仅 GET＋AUTH/SELECT）；
  scan_queue 等 Redis 重度场景留第 4 步评估是否引入 go-redis。

## 9. 生产落地记录口径（第 3 步后半段）

工人容器每次落地/更新在本节追加一条记录，固定记五项：①日期时间；
②镜像 tag 与镜像 ID；③构建来源（aetrix-go 分支与 head SHA）；
④启用开关清单（逐个 GO_WORKER_<NAME>_ENABLED 的取值，零启用
落地记「全关」）；⑤验证证据（启动日志关键行、worker_stats 有无
活动、水位键 webp_backfill_last_id 与 emby_items 计数的前后值）。
回滚办法固定：停 aetrix-go-worker 容器即全停 Go 工人；已切任务
的回滚按该任务的切换记录执行（janitor 闸 env 改回开启并重建
对应 Python 容器）。

### 9.1 落地记录

- **2026-11-29 22:46 CST：首次落地（零启用）**。镜像
  aetrix-go-worker:step3（ID 36d16800ec37，44.8MB），构建来源
  分支 feat/step3-worker-deploy head cbe1c91；生产
  /opt/aetrix-go-src 已同步到该 head；.env.go-worker 仅含
  DATABASE_URL（权限 600）。启用开关：**全关**
  （GO_WORKER_WEBP_BACKFILL_ENABLED 未设）。验证证据：容器
  healthy、RestartCount=0、日志仅一行 idling
  （no worker tasks enabled ... idling）、worker_stats 0 行；
  水位 webp_backfill_last_id 落地前 2101 → 落地后 2101、
  emby_items 413402 → 413402，零变化。
- 落地中发现并已修复的框架缺陷：Supervisor.Run 在零 Runner
  时立即返回（WaitGroup 为空），进程随即退出、容器陷入重启
  循环，与 cmd/worker 头注释「无任务点亮时进程零启用驻留」的
  设计意图相悖。修法（commit cbe1c91）：cmd/worker 在零启用
  时直接等停机信号驻留，不走 Supervisor.Run；本地实测驻留
  满程＋SIGTERM 优雅停，go build/vet/test 全绿。首次启动的
  重启循环容器已在修复后 force-recreate 换代，本条记录的
  验证值均取自修复后容器。

- **2026-11-30 02:45 CST：镜像更新换代（probe＋variantprobe 入镜像，
  两开关仍关）**。镜像 aetrix-go-worker:step3（新 ID
  f23e972731b3，48MB；旧 ID 36d16800ec37），构建来源 main
  head 304c4b7d（PR #15 合并提交，含 probe 与 variantprobe 两
  Runner）；muse 构建后 save/load 导入生产，生产镜像 ID 与
  构建端逐字一致；生产 /opt/aetrix-go-src 已同步到
  304c4b7dc105。启用开关：GO_WORKER_WEBP_BACKFILL_ENABLED=1
  （延续在开）；probe、variantprobe 开关未设＝关
  （.env.go-worker 键仅 DATABASE_URL＋
  GO_WORKER_WEBP_BACKFILL_ENABLED）。验证证据：容器 healthy、
  RestartCount=0、运行镜像 ID f23e972731b3；启动日志
  runners=["webp_backfill"]（probe 不在列）；换代后首轮
  webp backfill round processed=100、converted=100、
  worker_stats 照常输出；水位 webp_backfill_last_id 换代前
  3701 → 换代后 3901；emby_items 413414（较首次落地
  413402 的 +12 为日常扫描新增、与本次换代无关）；公网
  https://cdn.aetrix.love/api/health 200。

## 10. 第二个工人：媒体信息探测 probe（2026-11-30 落地草稿）

范围：cedar-stack 的 probe_worker（队列认领/triage/回收/调度/熔断/
结局分类/写回/轨道替换/章节与片段同步/mediainfo JSON 持久化/状态
发布）＋ scanner.probe_metadata 全跳序（登录页预检、头尾探测含
L-045、双 Range 摘 moov、有界整拉、MediaInfo 兜底）＋ mounts 解析
的 local 与 rclone 两 provider ＋ variant_availability 变体探活。
代码：internal/workers/probe 与 internal/workers/variantprobe；
框架闸 GO_WORKER_PROBE_ENABLED / GO_WORKER_VARIANT_PROBE_ENABLED
（默认关），外加 Python 同名总开关 PROBE_ONDEMAND_ENABLED /
VARIANT_AVAILABILITY_PROBE_ENABLED 在 Runner 内再查一层。框架
RedisMini 为此加了 SetEX（状态发布写 rb:aetrix:probe:status，
TTL 180 与 Python 一致）。

### 10.1 语义对齐要点（逐项核对 Python 源码）

- 认领谓词、排序（probe_priority DESC, id DESC）、FOR UPDATE
  SKIP LOCKED、triage 四动作（含 NULL→pending 时 priority 直接
  置 500、近 30 天播放提权 800）、残留 probing 回收（TTL 900s、
  启动全量）、配额判死复活（1800s、[quota] 前缀、attempts 清零、
  +86400s）、暂停键 probe_worker_paused（10s 缓存）均逐字对齐。
- 结局分类顺序与全部错误文案逐字对齐（含 mark_retry 的
  60×2^n×uniform(0.8,1.2) 退避、mark_long_retry 的
  86400×uniform(0.7,1.3) 与 [kind] 前缀、auth 上限 2 次写死、
  超时达上限转 kind=timeout 长退避）。probe_one 的 iso→degraded
  捷径不在工人路径，未带入。
- 写回：只写非空/>0；轨道先删内封行再插入（列白名单＋按真实列宽
  截断＋外挂撞号顺延）；章节/轨道写失败按 Python 口径吞掉只记
  日志、不回滚条目级结果；兄弟行（同库同路径 pending/failed/
  NULL）同步标量＋轨道＋章节＋收尾；persist 指纹以 DB 列为准
  （size 两侧非 0 且相等、mtime 两侧非 0 才比对差 ≤1s），恢复
  只填空。
- 探测管线：ffprobe 参数、Range 注入、头尾窗口与 EBML 只取头
  窗＋截断（L-045）、头尾超时从熔断计数摘除、双 Range 的 moov
  摘取与 mdat 长度改写、自适应补尾、整拉上限与截断剥 size/
  bit_rate、合成 format 的 size/bit_rate 还原、HTTP 错误码提取
  与 _FFPROBE_HTTP_ERRORS 文案表、MediaInfo 兜底（仅本机、且
  最后一跳 ffprobe 非超时才跑；Duration 取 float/1000 系 Python
  原样，见 10.3 注记）均对齐。
- 变体探活：采样（24h 窗口、ok 事件、最新 500 条去重）、
  variant_key、状态机（unknown 不建行/只推 checked、ok 复位、
  连续失败达阈值才翻 unavailable 且 unavailable_since 只记
  首次）、HTTP 分类（206 ok、200 看 Content-Type、401/403
  credential、404 unknown、其余 remote_unavailable）对齐。

### 10.2 对拍结果（tools/workers-parity/probe/）

夹具：ffmpeg 确定性媒体（普通 mp4、多轨带章节 mkv、EBML 头后
大空洞 24MiB mkv、损坏文件）＋ 本地 HTTP 端点（Range/登录页/
403/404/429/500/rclone rc 形态）；种子 25 条覆盖认领边界、
结局分类六路、兄弟行、suppressed 片段、persist 恢复、残留
probing 回收、变体采样。

- 终态逐字段全等（PARITY OK）：条目状态/attempts/错误文案/
  编码/尺寸/码率/时长/moov、轨道行全字段、片段行、chapters_json、
  变体可用性行，两侧一致；next_retry_at 按窗口类别比对（普通
  重试与 24h 长退避均为带抖动的窗口值，逐字不可比）。
- L-045 专项：hole.mkv（24MiB、真实内容在头部）两侧均走头尾
  路径秒级完成、时长/码率一致（码率经合成 format 还原：
  372731×6=2236386），无超时、无熔断误记。
- 损坏文件：两侧均 3 次上限判 failed，文案一致。
- 基准队列 120 条的终态亦全等。

### 10.3 基准（同队列 120 个小 mp4，muse 实测 /usr/bin/time -v）

| 形态 | 墙钟 | RSS 峰值 |
|---|---|---|
| Python 现行（串行 process_item 循环） | 17.66s | 123MB |
| Go 并发 6（默认 PROBE_WORKERS） | 5.97s | 53MB |
| Go 并发 1 | 9.65s | 53MB |

同并发 1 下 Go 约为 Python 串行的 0.55 倍墙钟；RSS 约为 43%。
注记：MediaInfo 的 Duration 在 Python 源码里就是
float(Duration)/1000（疑似原作者笔误，但生产口径如此），Go
照抄以保持写回值一致；该兜底仅本机文件且 muse/生产均以
ffprobe 为主路径，实际触发面极小，修正与否待 parent 定夺。

### 10.4 blurhash 口径纠正

任务书原写「probe 含 blurhash 生成」与源码不符：probe 全链不产
blurhash——poster_blur_hash/backdrop_blur_hash 由 enrich 的
blurhash_patrol 与 episode_still 落图时计算。Go probe 同口径不
写这两列；对拍中两侧该两列均保持种子原值。blurhash 移植归
episode_still 批次（第 3 步第三个工人）。

### 10.5 偏差清单（与 Python 的已知差异，等审查定夺）

- D-1 凭据型 provider 未移植：Pan115（Cookie/换链）、Drive
  （SA 池）、yun139 的 resolve 依赖第 4 步凭据子系统，本批未
  搬。**【2026-11-30 第 4 步 S0 结案标注】Drive 部分已结案：
  `internal/driveauth` 落地并给 probe 补上 Drive provider 接线
  （见 scan-scrape-spec §3.4）；Pan115 按 §3.3 改记不搬（供给
  下线）；yun139 按 §3.3 缩减继续挂账。** Go 侧处置：这类挂载的条目在解析期返回内部 kind=deferred，
  processItem 无损放回 pending（不计 attempts、不写
  probe_last_error），仅进程内计数。生产现行 storage_mounts
  只有 rclone 两条（MP/paul_emby），对当前生产队列无实际影响；
  切换前须先落第 4 步凭据子系统或确认队列无此类挂载条目。
- D-2 变体探活的 drive_relay/drive_direct 目标：Go 侧跳过不
  记账（Python 会取 SA token 探活、无 token 时记
  credential_error）。若按 Python 落账会把未移植凭据误报成
  变体不可用，故宁可不记；待 drive_auth 移植后对齐。
  **【2026-11-30 第 4 步 S0 结案】drive_auth 已落地，
  variantprobe 已注入 SA 池：drive 目标走 Bearer 头探活、
  无 token 时按 Python 口径记 credential_error，本条结案。**
- D-3 .strm 与 Drive 目标的 SA Bearer 头缺失：Go 只附
  User-Agent（MOUNT_UA env 链已对齐）；私有 Drive 文件经 .strm
  探测会拿到登录页/403 走长退避，不会误判死。
  **【2026-11-30 第 4 步 S0 结案】StrmPlayTarget 三处调用点已
  统一经 attachDriveAuth 附 SA Bearer 头，本条结案。**
- D-4 validate_remote_url 不做 DNS pinning（Python 返回 pinning
  结果但探测链不消费），校验口径（scheme/内嵌凭据/私网拒绝）
  一致。
- D-5 变体探活不走 mounts 的解析缓存（Python fetch 经
  resolve_play_target 有 30s 列举缓存）：Go 每轮现解析，结果
  等价，仅请求量略增（探活为 5 分钟一轮、每轮 ≤20 目标）。
- D-6 调度器形态：Go 用「按轮认领一批（min(PROBE_CLAIM_BATCH,
  有效并发×PROBE_BACKLOG_FACTOR)）→ FanOut 扇出、任务内等挂载
  槽位（超 PROBE_BUFFER_MAX_SEC 放回）」，非 Python 的常驻线程
  池＋本地缓冲队列；提交节流（SubmitPacer）、播放降并发、空
  队列退避、单并发冷却均已复刻，DB 状态流转与计数口径一致；
  runtime_status 的 buffered 恒 0（无常驻缓冲），其余键与
  Python 同名同义，另附 statuses/total 两键。

## 11. 第三个工人：截图补剧照 episode_still（2026-11-30 草稿 PR）

Python 原实现：`backend/emby_server/episode_still_worker.py`
（522 行，#574 引入；cedar-stack tip 8074f9a8 起未变）＋
`backend/emby_server/blurhash_util.py`（落图 blurhash）＋
`image_store.enabled()/image_dir()`＋`EpisodeStillAttempt` 模型
（`backend/emby_server/models.py:3267`，表
`emby_episode_still_attempts`）＋`media_probe.resolve_probe_input`
＋`foreground_activity.active()`。Go 实现：
`internal/workers/episodestill/`（episodestill.go／ffmpeg.go／
blurhash.go／pgstore.go／episodestill_test.go／testdata/），
`cmd/worker/main.go` 注册 Runner（开关
`GO_WORKER_EPISODE_STILL_ENABLED`，默认关）。

### 11.1 语义对齐表（Python → Go，逐项核对 cedar-tip 源码）

- 候选谓词：episode＋未删＋未合并＋未锁定＋file_path 非空＋
  四图字段（poster_path、primary_image_url、backdrop_path、
  backdrop_image_url）全空＋container 非 iso；FindCandidates
  SQL 与 Python 的 find_candidates 逐字一致。
- 尝试门：无行可试；failed 且 attempts<2 且
  last_attempt_at<当日 0 点（SQL 里 `att.last_attempt_at <
  day_start`；NULL 行被 SQL 排除——与 `_attempt_allowed` 的
  None→True 不一致，但工人自产行恒有 last_attempt_at，实际无分叉）。
- 每晚默认 100 条（钳 [0,2000]）、超时 30s（钳 [5,120]）、
  probe 8MB（钳 [1,50]）、并发 1（钳 [1,2]）；每轮最多 20 条、
  id 升序；`_POLL_SEC` env `EPISODE_STILL_POLL_SEC` 默认 300
  钳 [10,86400]。
- 取帧位置：时长≥30s 取 1/3，否则固定 10s——用 DB
  duration_ticks，不用 ffprobe；近黑（灰度均值<6.0）换 1/2 处
  再截一次（取帧条件 `alt_lum is None or alt_lum >= lum`，
  再复核仍黑则不落图）；`capture_still` 的 1/2 回退仅在
  duration>=30 时做。
- ffmpeg 参数：`-probesize <probeMB*1024*1024> -analyzeduration
  10000000 -ss <seek:.3f> -i <path> -frames:v 1 -vf scale=640:-2
  -f image2pipe -vcodec mjpeg pipe:1`；帧字节 <1024 判失败；
  `_FRAME_WIDTH=640`、`_MIN_FRAME_BYTES=1024`、`_DARK_LUMINANCE=6.0`。
- 落图：sha1("episode-still:"+guid)[:24] 分片
  `<imageDir>/<2位>/<24位>.jpg`；tmp 名 pid＋随机 hex、
  os.replace 发布；回写 poster_path＋
  primary_image_source="screenshot"＋poster_blur_hash（算不出写
  NULL），与尝试记账分两次提交。
- 失败文案：「无法解析读取地址」／「截帧失败」；last_error 截
  255 字符（Python 按字符切片，Go 按 rune 截 255）；attempts
  满 2 次记 given_up；ok→done、last_error=NULL。
- 轮次驱动：`run_round`（cfg 检查→remaining→
  find_candidates(min(20, remaining))→逐条 process_item→
  yielded break→每条后 sleep 1s）；quota 在 processItem 内逐条
  重查、yielded 整轮 break；`process_item` 顺序：
  candidate_ok→attempt_allowed→nightly_used>=limit 记 quota→
  foreground_active 记 yielded→gate.acquire(blocking=False)
  拿不到记 busy→resolve→capture→land→commit→record ok。
- 缺失文件口径：本机路径经 `resolve_probe_input` 的
  `os.path.isfile` 查存在，不存在记「无法解析读取地址」
  （不是「截帧失败」）。施工中曾误读 media_probe docstring，
  以为本机路径不查存在，给 processOne 加了绕过 resolver 直
  接交 ffmpeg 的 bypass；Python 侧对拍终态证明缺失文件记的
  是「无法解析读取地址」，Go resolver 原本就一致——bypass
  已 revert，processOne 恢复走 resolver 全量路径。
- 时间一律本地时区（Python datetime.now() 同口径）；
  RecordAttempt 事务内先读后写（created_at/updated_at 显式写）；
  LoadItem 用指针接 NULL。

### 11.2 blurhash 移植（本单，probe §10.4 纠正的归属）

- 口径：episode_still 落图时算 poster_blur_hash；enrich 的
  blurhash_patrol 不在本单（第 4 步 enrich 族）。4×3 分量、
  32×32 LANCZOS 缩略、DCT＋base83、sRGB↔线性分段函数、DC 打包、
  AC signPow 量化，与 `blurhash_util.py` 逐字一致。
- 缩略数学（Pillow 10.4.0 源码核对，逐像素等价）：
  `thumbnail((32,32), LANCZOS)` 的 `reducing_gap=2.0` 两步缩略——
  先 `preserve_aspect_ratio()` 算目标尺寸（长宽比择优：
  `round_aspect` 在 floor/ceil 中按 `abs(aspect - n/尺寸)` 选更保
  真者，平局取 floor，再钳 ≥1；两边都 ≤32 时不缩放），再
  `resize(final_size, LANCZOS, box, reducing_gap=2.0)`；`resize`
  内 `factor = int((box宽)/size/2.0) or 1`，任一 >1 则先
  `reduce((fx,fy))`（全图 box 时 reduce_box 即全图），再 Lanczos
  缩到目标尺寸。Go 侧 `thumbnailTargetSize`＋`thumbnailResize`＋
  `reduceBox` 同口径；`draft()` 只对未加载 JPEG 生效，
  `encode_from_file` 先 `img.load()` 全解码故 draft 不插手。
- reduce 定点公式（Pillow 10.4.0 Reduce.c，GitHub raw 10.4.0
  标签）：所有 reduce 路径统一为
  `(sum + divider/2) * multiplier >> 24`，其中
  `multiplier = floor(2^32 / (256*divider))`，
  `amend = divider/2`（整数除）；2x2/3x3/4x4/5x5/1xN 专用路径
  与通用 NxN 用同一公式（2 的幂 divider 时乘数精确、等价半向上
  舍入，其余略小、恰 .5 处向下）；`ImagingReduceCorners` 补末行
  末列（末列 divider=余宽×fy、末行 divider=fx×余高、角
  divider=余宽×余高，同一公式）。Go 侧 `reduceBox` 用
  `reduceMultiplier`＋`reduceAverage` 同口径，边缘块 divider 取
  实际像素数。
- JPEG 解码（libjpeg 整数口径，纯色 4:4:4 上逐像素一致）：
  Go 的 image/jpeg 对下采样图做最近邻色度上采样，libjpeg 用
  fancy 上采样（可分离三角滤波 3/4–1/4），锐利彩色边缘可差
  ~10 级；Go 侧 `decodeImage` 复现 libjpeg fancy 上采样
  （jdsample.c：h2v2/h2v1/h1v2 整数，+8/+7、+1/+2 偏置）与
  YCbCr→RGB 整数查表（jdcolor.c：FIX 91881/116130/46802/
  22554）。施工中抓出的真 bug：`resamplePixel` 纵向调用把输出
  行/列写反（应为 `(mid, y, x, …)`）。
- JPEG 解码残差（IDCT，见 11.5 D-2）：Go 1.27 的 IDCT
  （Loeffler 11 乘法）与 libjpeg islow 的定点舍入不同；4:4:4
  实证 1747/230400 像素差 ±1–3，纯色块 0 差证明转换与上采样
  精确、残差纯属 IDCT。缩略平均后本种子集哈希全等（11.3），
  但边界帧仍可差 1 量子。

### 11.3 对拍结果（tools/workers-parity/episodestill/）

- 夹具：`gen_fixtures.py`（ffmpeg 确定性媒体：亮场 60s、全黑
  60s、前黑后亮 60s、20s 短片、纯音频、损坏文件、bench 亮场
  ×30）；`seed.py`（parity 21 条＋bench N 条；21 条因单轮上限
  20 条须跑两轮）；`run_python.py`（调 Python `run_round()`
  至多 5 轮至无进展→导出）、`run_go.sh`（编译 Go 工人跑两轮
  ONCE→导出）、`dump.py`（两侧共用）、`compare.py`（逐字段
  比对）、`rerun.sh`（重建两库→播种→Python 两轮→Go 两轮→对比）。
- 种子 21 条：1 bright→landed；2 dark→failed；3 halfdark→
  landed（1/2 回退）；4 short→landed；5 corrupt→failed；
  6 novideo→failed；7 缺失文件→failed「无法解析读取地址」；
  8 已有 poster_path→skipped；9 已有 primary_image_url→
  skipped；10 已有 backdrop_path→skipped；11 已有
  backdrop_image_url→skipped；12 movie→skipped；13
  metadata_locked→skipped；14 file_path NULL→skipped；15
  container=iso→skipped；16 昨日 failed 1 次→landed
  （attempts→2/done）；17 今日 failed 1 次→skipped；18 昨日
  failed 2 次→skipped；19 done→skipped；20 deleted_at→
  skipped；21 merged_into_id→skipped（第二轮）。
- 结果（2026-11-30 22:14，muse pg-repro）：**PARITY OK**——
  items=20、attempts=11、files=4；落图文件 sha256 全一致；
  两轮计数完全一致（Python round 0 landed 4 / failed 4 /
  skipped 0，round 1 全 0；Go 同）。item 20 未进 dump：cedar
  全局 ORM 钩子 `_hide_soft_deleted` 自动给 MediaItem 查询拼
  `deleted_at IS NULL`，两侧 dump 对称排除；两库原始行已核对，
  item 20 均未触碰（无图、无尝试行），尝试表各 11 行。
- 单测 14 项（`go test ./internal/workers/episodestill/` 全过，
  含真实 MJPEG 帧的 PIL 精确哈希回归、整数 fancy 上采样向量、
  yccToRGB 查表向量、reduce 定点向量、seek/尝试门/候选/落图
  路径/亮度/截断）；`go vet` 干净、`go test -race` 通过、
  `go build ./...` 通过。

### 11.4 基准（同队列 30 条亮场 mp4，muse 实测 /usr/bin/time -v）

- Python（run_round 循环至无进展，串行、条间 1s）：**37.88s**、
  最大 RSS **120.8MB**（123744KB）；round 0 landed 20、
  round 1 landed 10、round 2 为 0；30/30 landed。
- Go（ONCE 两轮，20＋10；串行、条间 1s；并发数 1）：**
  36.14s**（23.99＋12.15）、最大 RSS **76.6MB**（78396KB）；
  30/30 landed。
- 解读：两边各约 30s 是条间 1s 停顿（同口径），实际工作
  Python ~7.9s、Go ~6.1s；本工人 ffmpeg-bound（同 ffmpeg
  同参截帧），Go 的赢面主要在内存（-37%），耗时大体持平。
  换算单条约 1.2s（含 1s 停顿）。

### 11.5 偏差清单（与 Python 的已知差异，等审查定夺）

- D-1 凭据型 provider 未移植：与 probe D-1 同处置——这类挂载
  的条目解析期返回 kind=deferred，processItem 不记尝试、记
  skipped（与 probe 的「无损放回 pending」对应：episode_still
  无认领状态，不写尝试行即等于未处理，下轮可再试）；生产
  storage_mounts 只有 rclone 两条，对当前生产队列无实际影响。
- D-2 JPEG IDCT 残差：Go stdlib JPEG 的 IDCT（Loeffler 11
  乘法）与 libjpeg islow 的定点舍入不同，真实照片约 0.8%
  像素差 ±1–3（4:4:4 实证 1747/230400；纯色块 0 差）。缩略
  平均后本种子集 blurhash 全等，但边界帧仍可差 1 量子
  （AC 系数量化档位差 1）。纯 Go 逐字节消除须分叉
  image/jpeg 重写 IDCT——不做；落图字节与其他字段仍全等，
  哈希差 1 量子不影响展示（BlurHash 本就是近似占位图）。
- D-3 亮度判定：Python 用 PIL convert("L") 后 resize (16,9)
  取灰度均值，Go 用全图灰度均值（ITU-R 601-2 系数 299/587/
  114 相同）；夹具的黑/亮帧均值远离 6.0 阈值，两边决策一致。
  接近阈值的帧理论上可能分叉，未在夹具中出现。
- D-4 busy 在串行形态下不可达：Python 的 busy 是信号量
  `gate.acquire(blocking=False)` 拿不到时记；Go 轮次串行、
  判定逐条执行，Pool 满时阻塞而非返回 busy，故 busy 计数器
  恒 0（与 probe 的 runtime_status.buffered 恒 0 同类）。
- D-5 MediaInfo Duration 注记不在本工人路径：probe §10.3
  的 float/1000 注记属 probe 的 MediaInfo 兜底；episode_still
  取帧位置用 DB duration_ticks，不读 MediaInfo。
- D-6 轮次形态：Go 判定逐条串行（配额/尝试门/前台让路均在
  判定层串行执行），截帧经当轮并发建的 Pool 派发（并发数取
  配置，默认 1，等效串行）；与 Python 的逐条处理＋条间 1s
  停顿同口径。对拍与基准均按默认并发 1 测得。

### 11.6 部署要求：工人镜像须含 ffmpeg/ffprobe/mediainfo

- 落地时发现：`deploy/Dockerfile.worker` 运行层只装了
  ca-certificates，容器内无 ffmpeg/ffprobe/mediainfo；而
  episode_still 截帧调 ffmpeg 子进程（缺失时 `grabFrame` 因
  LookPath 失败返回 nil，记「截帧失败」耗 1 次尝试，2 次后
  不再重试——切换前必须先补镜像，否则会毒化尝试表）。
  probe 的 ffprobe/MediaInfo 兜底同样调子进程（缺失时退化，
  触发面见 §10.5）。
- 修法：运行层 `apk add --no-cache ffmpeg mediainfo`
  （ffmpeg 包自带 ffprobe；与 api 容器口径一致，api 内三者
  均在 /usr/bin）。镜像体积会涨，正确性优先。
- 验收：新镜像 `docker run --rm <image> sh -c 'which ffmpeg ffprobe mediainfo'`
  三者均在位；切换后首轮 episode_still 有 landed 计数再算通。
  > 现状注记（2026-12-05）：五个 Go 服务与前端已合入全合一
  > 镜像 `deploy/Dockerfile.app`（aetrix-app，角色由容器
  > command 选择，运行层并集含 ffmpeg/mediainfo），单服务
  > Dockerfile 已删除；本节为当时记录。

## 12. 缩略图补生成（thumb_backfill，第四个工人）

实现：`internal/workers/thumbbackfill/`（thumbbackfill.go／
thumb.go／pgstore.go＋单测 12 项）；`cmd/worker` 注册
`GO_WORKER_THUMB_BACKFILL_ENABLED`（默认关）；对拍夹具
`tools/workers-parity/thumbbackfill/`。

### 12.1 语义对齐表

Python 源：`backend/emby_server/image_store.py` 的
`backfill_thumbnails(db, batch_size=200, max_seconds=240)`＋
`backend/emby_server/maintenance.py` 约 690–745 行的 janitor
钩子；测试钉死行为见 cedar-stack
`tests/test_image_thumbnails.py`（分批续跑、远程 URL 跳过）。

| # | 语义点 | Python 口径 | Go 口径 | 状态 |
|---|--------|-------------|---------|------|
| 1 | 调度 | janitor 每 600s 一轮调钩子 | Runner.Run 每 PollSeconds（默认 600s）一轮；ONCE 模式单轮 | 对齐 |
| 2 | 总开关 | `EMBY_LOCALIZE_IMAGES`（默认关）或无引擎时返回空结果 | LocalizeEnabled（同键默认关）；无引擎概念（纯 Go 解码器常驻） | 对齐 |
| 3 | 让路 | 扫描中跳过；前台活跃（`FOREGROUND_ACTIVE_SECONDS` 默认 60）跳过 | AnyScanning（`emby_libraries.is_scanning`）；ForegroundActive（同键） | 对齐 |
| 4 | 水位 | `system_configs.thumb_backfill_last_id`，非法值按 0 | 同键；`workers.SysConfig` SetTx（upsert，description 只在插入时写） | 对齐 |
| 5 | 认领 | `id > 水位 ORDER BY id LIMIT 500` 每块；每块后写水位＋commit；取空即 done | 同谓词同块大小；每块后 SaveWatermark；取空即 done | 对齐 |
| 6 | 轮限 | batch_size 默认 200、max_seconds 默认 240 双限 | BatchSize 默认 200（钳 [1,2000]）、MaxSeconds 默认 240 | 对齐 |
| 7 | 计数 | processed/generated/skipped/last_id/done；generated 以条目计（任一变体落盘/已存在即 generated） | 同口径 | 对齐 |
| 8 | 档位 | `EMBY_THUMB_WIDTHS` 默认 "160,320,600,640,1280"，每档钳 1..`EMBY_THUMB_MAX_DIM`（默认 4096）、去重保序，全非法回落 [320] | thumbWidths 同口径 | 对齐 |
| 9 | 宽度吸附 | `_snap_to_configured_width`：命中原值，否则不小于请求宽度的最小档，都没有取最大档；非法返回 None | snapWidth 同口径 | 对齐 |
| 10 | 变体路径 | 图床内沿用文件名去后缀当 digest；图床外 sha1("绝对路径\|mtime\|大小")；`_w{宽}.jpg` 落图床根 | thumbVariantPath 同口径 | 对齐 |
| 11 | 变体复用 | 已存在非空变体直接复用 | 同口径（锁内二次检查） | 对齐 |
| 12 | 单飞锁 | 按目标路径单飞（`_LOCKS`） | sync.Map 按目标路径单飞 | 对齐 |
| 13 | 策略检查 | 读头失败返回 ""；像素 >25MP（`EMBY_THUMB_MAX_MEGAPIXELS` 默认 25）拒绝；已够小（ow<=box_w 且 oh<=box_h）返回 "" | DecodeConfig 读头；MaxPixels 同阈值；已够小同判定 | 对齐 |
| 14 | 编码 | JPEG 质量 82；tmp＋fsync＋os.replace 原子发布 | 标准库 JPEG 质量 82；tmp＋fsync＋rename | 对齐 |
| 15 | 解码广度 | Pillow（JPEG/PNG/GIF/WebP/BMP/TIFF 等） | 标准库＋x/image 注册 JPEG/PNG/GIF/WebP/BMP/TIFF | 对齐 |
| 16 | 尺寸取整 | Pillow `thumbnail` 四舍五入 | math.Round（见 D-7：初版截断已修） | 对齐 |
| 17 | 适用对象 | poster+backdrop 两路；只处理 `is_cached_path`（非 http、绝对路径以图床根＋分隔符为前缀）且文件存在的路径 | 同谓词（isCachedPath＋os.Stat） | 对齐 |

### 12.2 对拍结果

- 夹具 `tools/workers-parity/thumbbackfill/`（seed.py／
  run_python.py／run_go.sh／dump.py／compare.py／rerun.sh／
  bench.sh／README.md），pg-repro 容器，16 条种子。
- 结果 **PARITY OK**：水位 16=16；变体文件集 27=27；每文件
  （格式，宽，高）全等；逐轮计数序列全等（单轮
  processed=16 generated=10 skipped=6 done）。
- 种子覆盖：共享图（两条目同一 poster）、backdrop、缺失文件、
  WebP 源、远程 URL、图床外路径、坏字节文件、GIF 首帧、
  poster+backdrop 双图、双 NULL、16x16 极小图、含 alpha 的 PNG、
  2000x1500 大图、1920x1080 大背景、BMP。
- 对拍中修掉的真差异：尺寸取整（Python Pillow 四舍五入 vs
  Go 初版截断，6 处差 1px：480x320→w160 为 107 vs 106，
  640x360→w600 为 338 vs 337）——已改 Go 侧四舍五入（D-7）。
  另对拍首轮暴露夹具缺 `EMBY_LOCALIZE_IMAGES=1`（Python 侧
  空跑 5 轮 0 条）——夹具已补，属夹具问题非生产 bug。
- 300 条基准终态亦 PARITY OK（水位 300，变体 900 个，
  两轮计数序列逐项一致）。

### 12.3 基准

同数据 300 条（640x424 JPEG，各 3 档 → 900 变体），muse
（1.5 核共享 cell），`/usr/bin/time -v`：

| 侧 | 耗时 | RSS（max） | 备注 |
|----|------|-----------|------|
| Python 串行 | 22.57s | 98.7MB | 其中约 15s 是条间 0.05s 小睡；纯工作约 7.6s |
| Go 并发 1 | 15.47s | 55.6MB | 纯 Go CatmullRom 单张成本约 Pillow C 路径 2 倍 |
| Go 并发 4（默认） | 10.01s | 126.5MB | 比 Python 墙钟快 2.25 倍 |

- 结论：提速来自去掉条间小睡＋并发；单张编码 Go 不比
  Pillow 快（纯 Go vs C），内存并发 4 时高于 Python
  （99→127MB），并发 1 时低于 Python（56MB）。
- 并发收益在 1.5 核 cell 上受限（并发 1→4 仅 1.55 倍）；
  生产机多核上收益更大。生产默认值并发 4（`EMBY_THUMB_CONCURRENCY`）。

### 12.4 已接受偏差清单

- D-1 凭据型 provider 不适用：本工人只读本地图床文件，不调
  任何远端凭据解析——无此偏差（probe §10.5 D-1 的 deferred
  口径不涉及本路径）。
- D-2 条间 0.05s 小睡不复刻：Go 用池并发＋可选
  `GO_WORKER_THUMB_BACKFILL_RATE` 限速；终态与计数一致。
- D-3 跨进程共享信号量的 busy 停批消失：Python 的
  `_GEN_SEMAPHORE` 是进程内信号量（janitor 单进程内共享），
  Go 的 FanOut 阻塞背压；busy 计数器恒 0。注：Python 的 busy
  语义本就只在同进程多并发路径出现，backfill 串行调用时恒 0
  ——生产行为一致。
- D-4 编码字节不一致：CatmullRom＋标准库 JPEG 基线 vs
  Lanczos＋Pillow 优化/隔行；判据＝变体文件集＋解码尺寸＋
  计数一致，字节数不判。
- D-5 尺寸取整已对齐（D-7 修掉，不再是遗留偏差）：见 12.2。
- D-6 整块先转后记账 vs Python 逐条转换：Go 每块先并行转
  全部唯一（原图，宽度）对、再按 id 顺序记账；Python 逐条
  转逐条记账。终态（水位/文件集/计数）一致；中途崩溃时 Go
  可能多转未记账的变体（下次复用，不重算），Python 可能多
  记账少转——两者都在下一轮收敛。batch cap 200 时对拍种子
  16 条不触发中途截断；300 条基准两轮计数序列逐项一致。
- D-7 尺寸取整口径（已修，非遗留偏差）：Go 初版 scaleToFit
  用截断（复刻 readapi），与 Pillow thumbnail 的四舍五入差
  1px（480x320→w160：106 vs 107；640x360→w600：337 vs
  338）。已改本工人 scaleToFit 为 math.Round；readapi 的
  imageops 未动（readapi 图片端点另有自己的对拍口径，不在
  此单改动范围）。
- D-8 WebP 变体回退路不可达：Python resized_variant(fmt=webp)
  时单引擎失败会回退同尺寸 JPG；backfill 只调 fmt=jpg，
  此路不可达，Go 不实现。
- D-9 信号量抢不到的返回 "" 口径：Python `_resized_variant`
  在信号量抢不到时返回 ""（该条目记 skipped，下一轮重试）；
  Go FanOut 阻塞等待，不存在此分支——终态一致，轮内计数在
  极端并发下可能差一轮（下一轮收敛）。
- D-10 vips 引擎差异：Python 在 vips 可用时优先 vips
  （thumbnail size="down"、no_rotate=True）；Go 恒用纯 Go
  CatmullRom。源图均为本地落盘图（已按 Pillow 口径处理过
  方向），终态尺寸一致；像素值本就因编码器不同而不判。

### 12.5 部署要求

- 无新增系统依赖：纯 Go 解码/编码，不调 ffmpeg 子进程；
  `deploy/Dockerfile.worker` 无需改动（§11.6 的 ffmpeg 要求
  属 episode_still/probe，与本工人无关）。
  > 现状注记（2026-12-05）：单服务 Dockerfile 已删除，工人
  > 镜像口径见全合一镜像 `deploy/Dockerfile.app`；本节为当时记录。
- 切换闸门已由 cedar-stack PR #589 备好：
  `EMBY_THUMB_BACKFILL_IN_JANITOR`（默认开，关即停 Python
  钩子）；Go 侧开关 `GO_WORKER_THUMB_BACKFILL_ENABLED`
  （默认关）。切换＝两边 env 各改一键＋重建两容器，与
  probe/episode_still 同形态。
- 切换后验收：首轮 Go worker_stats 含 thumb_backfill，
  processed/generated 计数推进，水位
  `thumb_backfill_last_id` 前进；变体文件 `_w{宽}.jpg`
  在图床根落盘。
## 13. 共享包：tmdb 与 douban（轻工人族前置，2026-11-30）

missing_episodes 与 refresh_person 共用两个外部源客户端，与 Python 的
`emby_server/tmdb.py`（单例）＋`emby_server/douban.py`（模块级全局）逐项对齐：

### 13.1 internal/workers/tmdb

- 设置：env（TMDB_API_BASE/TMDB_IMAGE_BASE/TMDB_KEY_COOLDOWN_SEC/
  TMDB_KEY_INVALID_COOLDOWN_SEC/TMDB_LANGUAGE）＞ SystemConfig
  （tmdb_api_base 等）＞ 默认值，30s TTL；密钥 env TMDB_API_KEYS/
  TMDB_API_KEY 优先、否则 SystemConfig tmdb_api_keys。
- 密钥轮询：随机起点＋确定性轮转（_pick_key 同构：跳过被排除与冷却中
  的 key，全部冷却时允许取冷却中的）；429 → Retry-After（上限 20s）
  或配置冷却（默认 900s）＋换 key；401 → 失效冷却（默认 6h）；
  全部 429 → 瞬态错误（先睡最后一个 wait）；全部 401 → 负结果。
- 逐 key 令牌桶（x/time/rate）：ENRICH_TMDB_PER_SEC 默认 4.0、
  下限 ENRICH_TMDB_MIN_PER_SEC 默认 1.0；429 自适应减半、成功恢复。
- 网络重试 TMDB_NET_RETRIES 默认 2，退避 0.5s 起翻倍、上限 4s、带抖动；
  5xx/解析失败/网络耗尽 → ErrTransient；4xx → 负结果。
- 熔断：与 douban 共用进程级单例（metasources/breaker 同构：403/429
  首次即开、阈值 3、冷却 60s、半开单探针、PROVIDER_BREAKER_ENABLED
  关时只记不开）。
- 两级缓存：L1 内存 300s/上限 20000 条、淘汰到 75%；L2 磁盘
  （tmdb_cache 同构：信封 {"at","v","hits","raw"}、sha1 分片键、
  search 7 天/负结果 24h/details 30 天、RAW_MAX_KB 64、剪枝同口径），
  与 Python 写的缓存文件互读。details 老载荷无 credits 键视为过期重拉；
  真 404 写持久负标记；season_episodes 的 200 无 episodes 数组 → 瞬态。
- 对外方法：Details / SeasonEpisodes / FindEpisode / Person /
  SearchPerson / ImageBase / Configured；IsRomanizedRole 在 roles.go。

### 13.2 internal/workers/douban

- 限速：间隔读 SystemConfig douban_min_interval（默认 2.5s），实际
  等待 = 间隔 × [1.0,1.6) 随机；总开关 douban_enabled（缺省开、
  读不到时 fail-closed）。
- 封禁：403/418/429 或 200+sec.douban.com/captcha 页 → BanError，
  冷却 900×2^(n-1) 上限 7200s ＋ 0–60s 抖动，一次成功清零连续封禁
  计数，并同步共享熔断 record_failure("douban", 403)。
- 方法：Search（只取首条、清洗后标题精确或互为前缀、年份须符、
  series 类型须 tv/show/series）/ GetDetails（subject 页 JSON-LD）/
  GetCelebrities（/celebrities 页正则解析，与 Python 同正则）/
  ParseCelebrities / NameMatches / DisplayName / ParseISODuration。

### 13.3 已接受偏差（共享包）

- D-13-1 tmdb Details 的 L1 负结果（nil）在 300s L1 窗口内直接返回、
  不再复查 L2——窗口内观测等价。
- D-13-2 douban 的封禁状态与限速器在 Go 侧挂 Client 实例（Python 是
  模块级全局）；cmd/worker 每进程只建一个实例，行为等价。

## 14. 字幕扫描游标 subtitle_scan（第五个工人，2026-11-30）

### 14.1 语义对齐表

- 开关/参数：SUBTITLE_SCAN_ENABLED（默认开）、SUBTITLE_SCAN_INTERVAL_SEC
  （默认 43200、钳 ≥3600）、SUBTITLE_SCAN_BATCH_LIMIT（默认 10000、
  钳 100–100000），与 Python 同名同义；Go 侧另有 cmd 总闸
  GO_WORKER_SUBTITLE_SCAN_ENABLED。
- 游标：system_configs.subtitle_scan_cursor；每轮取 movie/episode、
  未删、未合并、file_path 非空、id>游标、id 升序、limit；到尾绕回；
  max_id>last_id 才持久化游标。
- 探测：subtitle_match 全量移植（同名/前缀/分辨率一致/集号+剧名核心/
  rclone sidecar 两轮剥扩展名；语言表 zh-cn/zh-tw/chs/cht/简/繁→chi
  等；RE2 无 lookbehind/lookahead，ASCII 标签词边界与 EP 分支的
  (?!\d) 守卫手工重写）。目录不可访问（含 mount://）→ 跳过（未知），
  绝不按"无字幕"处理；目录枚举用 Readdirnames（与 os.listdir 同源）。
- 写回：DB 外挂字幕集合（emby_media_streams，stream_type=Subtitle、
  is_external）与探测集合不一致才更新：删旧外挂轨、建新轨
  （stream_index 从现存最大+1、第一条 is_default、codec=扩展名、
  language=subtitle_language(名)、display_title/title=basename）；
  同步 item.subtitle_languages（全部字幕轨语言去重排序逗号拼接、
  无则 NULL）。

### 14.2 对拍结果（tools/workers-parity/subtitlescan/）

- 游标 20=20、字幕轨 19 条逐字段全等、两轮 rounds
  [{checked:15, updated:13}, {checked:15, updated:0}] 两边完全一致。
- **唯一分歧：13 条更新条目的 subtitle_languages——Python 侧全是种子
  原值，Go 侧为正确同步值。此分歧是 Python 真 bug（见 14.4），
  compare 未为凑绿放宽，rerun 结论为 PARITY FAIL（Python 侧）。**

### 14.3 基准（300 条，2 轮，muse 实测 /usr/bin/time -v）

- Python：wall 3.75s / RSS 117744 KB。
- Go：wall 0.52s / RSS 18352 KB（约 7 倍快、约 6 倍省内存）。
- 轮次与终态（游标 300、轨 300 条）一致；compare 仅在 langs 一项失败。

### 14.4 Python 侧缺陷（对拍发现，Go 按正确语义实现）

- 根因一（值算错）：_scan_once 在 update_external_subtitles 刚
  db.add() 新轨后立即 db.query(MediaStream) 查 langs；生产
  SessionLocal 为 autoflush=False（database.py:166），待提交 INSERT
  对查询不可见——新轨语言永远不在 langs 里，无内嵌轨时 langs 恒 []、
  恒写 None。隔离复现 workers_sub_repro2 钉死。
- 根因二（写不下去）：循环 finally 里立即 db.expunge(item)，批量提交
  在整轮结束后——被 expunge 的对象不再属于会话，赋值被丢弃。隔离
  复现 workers_sub_repro 钉死：设值→expunge→commit→重读仍为原值。
- 生产破坏面：每 100 条提交边界上提交先于当条 expunge，NULL 真落库
  （bench 300 条里恰好 id 100/200/300 被写成 NULL，其余 297 条保留
  旧值）。即生产 subtitle_languages 基本靠旧值残留、新扫描不更新。
- 覆盖：只影响 _scan_once 的 langs 同步；字幕轨删旧建新不受影响。
  未知：生产 subtitle_languages 是否另有写入路径兜底，未查。
- 处置：修法须同时动两处（langs 查询前 db.flush()＋expunge 移到提交
  后或去掉），须走 cedar-stack PR；本单不改 cedar-stack。Go 切换后
  subtitle_languages 将按正确语义更新——属行为修正，切换时须明示。

### 14.5 已接受偏差（Go 侧）

- D-14-1 逐条事务代替 Python 的 100 条攒批提交：终态一致；单条失败
  只回滚该条（Python 会连带同批未提交条目）。
- D-14-2 探测取消的条目保持"未知"、永不删轨（与 Python 一致，非偏差，
  登记备查）。
- D-14-3 任务书勘误：字幕轨表实为 emby_media_streams 而非
  emby_subtitles；语言回落实为 eng（subtitle_language 无标签无中文时
  返回 eng），源码里的 language=lang or "und" 在实践中不可达，
  Go 与 Python 行为一致（19 条轨全等为证）。

### 14.6 部署要求

- cedar-stack 侧无需改代码：portal/.env 置 SUBTITLE_SCAN_ENABLED=0
  即停 Python（start() 读该开关）；Go 侧开
  GO_WORKER_SUBTITLE_SCAN_ENABLED=1。
- 切换前须先定 14.4 的 Python 修复是否先行（或接受 Go 先行修正
  subtitle_languages 的行为变化）。

## 15. 缺集检查 missing_episodes（第六个工人，2026-11-30）

### 15.1 语义对齐表

- 开关/参数（全部热读）：MISSING_EPISODES_ENABLED（默认开）、
  MISSING_EPISODES_INTERVAL_SEC（默认 3600、钳 60–86400）、
  MISSING_EPISODES_REFRESH_DAYS（默认 7、钳 0–90）、
  MISSING_EPISODES_MAX_SERIES_PER_ROUND（默认 200、钳 1–5000）、
  MISSING_EPISODES_MAX_TMDB_CALLS_PER_ROUND（默认 400、钳 1–100000，
  含缓存命中）、MISSING_EPISODES_ROUND_BUDGET_SEC（默认 600、钳
  10–7200）、MISSING_EPISODES_INCLUDE_SPECIALS（默认关）、
  MISSING_EPISODES_JITTER_SEC（默认 2、钳 0–60）、
  MISSING_EPISODES_BUSY_PLAYS_5MIN（默认 30）、
  MISSING_EPISODES_LOAD_RATIO（默认 0.85）。
- 让路顺序：总开关 → 1 分钟负载/CPU 数 → 近 5 分钟播放数
  （emby_play_start_events）→ 逐部核算（轮次时间＋TMDB 双预算）。
- 应有集：TMDB details（季表）＋season_episodes（每集 air_date），
  air_date ≤ 今天（Asia/Shanghai）才算；第 0 季默认不算；任一季
  取不到/瞬态异常 → 整部跳过；预算耗尽整部放弃。
- 实有集：series 名下可见 episode 行的 (season, episode) 集合。
- 台账 emby_missing_episode_records：open/resolved、missing_detail
  JSON（{季号:[集号...]}，键数值升序、紧凑分隔符——Go map 序列化会
  按字典序排 "10" 在 "2" 前，故手工拼串）、missing_count、
  first_detected_at/resolved_at/last_checked_at；新发现 open →
  first_detected_at=now；补齐 → resolved＋未完结补缺求片置 completed
  并走"到货通知"落库（见 15.4）；部分补齐只刷新求片快照；剧不可见
  → open 行置 resolved。
- 到期排序：从未核算优先，其次 last_checked_at 最久在前，单轮截断
  max_series；无 tmdb_id 的剧计 skipped_no_tmdb。
- 状态发布：Redis 键 aetrix:missing_episodes:status（TTL 1800，
  runtime_status JSON）；Redis 不可用时降级跳过发布（对拍环境无
  Redis 也可跑）。

### 15.2 对拍结果（tools/workers-parity/missingepisodes/，假 TMDB）

- 轮次统计两边逐项一致：checked=5 opened=1 kept_open=1 resolved=1
  clean=2 tmdb_skipped=1 skipped_no_tmdb=1 invalidated=1
  requests_closed=1 tmdb_calls=12；终态 dump 一致：台账 7 行、求片
  2 行、通知 2 行逐字段全对。连续两遍通过。**PARITY OK**。
- 覆盖：新发现缺集（A 剧 {"1":[2,3],"2":[1]}）、全部补齐→resolved＋
  求片 completed＋通知入队、部分补齐→kept_open＋快照刷新不发通知、
  TMDB 404→tmdb_skipped、無 tmdb_id→skipped_no_tmdb、7 天内算过
  →不算、open 行剧已软删→invalidate resolved。

### 15.3 基准（100 部剧，300 次 TMDB 调用，muse 实测）

- Python：wall 75.44s / RSS 123416 KB。
- Go：wall 74.10s / RSS 19376 KB。
- 耗时基本持平：两边都被 4 req/s 限流钉住；Go 内存约为 Python 的 1/6。
  bench 终态也是 PARITY OK。

### 15.4 求片到货通知（seek.fulfilled 的跨进程等价）

- Python 的 seek.fulfilled 是进程内插件事件；其订阅者终点是向
  tg_proactive_notices 的一次 INSERT（唯一约束 kind/subject_id/
  user_id，status pending）。Go 直接复刻该 INSERT，门控相同：
  plugin_registry 里 aetrix.proactive-notify 无行时按内置启用、
  system_configs tg_notify_store_arrival_enabled 缺省开、web_users
  有 telegram_id 才留。_mark_wake 是 session.info 标记、无跨进程
  效应，跳过。

### 15.5 对拍发现并已修的 Go 缺陷（2 项，属本工人与共享包）

- D-15-F1 tmdb doRequest 提前 cancel：http.Do 一返回就取消上下文，
  响应体还没读完，读体随机报 context canceled（直调复现 6/30 次），
  工人把整部剧误判 tmdb_skipped。修法：doRequest 返回
  (resp, cancel)，调用方读完/关掉 body 后再 cancel。修后直调
  0/30。最小实验证实：提前 cancel 8/50 失败，读完再 cancel 0/50。
- D-15-F2 redismini dial 空指针：RedisFromURL("") 返回 typed nil
  *RedisMini，塞进 StatusPublisher 接口后 == nil 恒为假；无 Redis
  时轮次末尾 publishStatus → SetEX → dial 取 r.addr panic。修法：
  dial 首行判 nil 返回 "redis not configured" 错误，调用方按降级
  处理（临时堆栈补丁定位后已还原）。
- D-15-F3（日志）：RunOnce 不打轮次日志；抽 logRound 供 Run/
  RunOnce 共用，并补 requests_closed 字段进日志行。

### 15.6 已接受偏差

- D-15-1 每部剧一个事务（Python 每部剧提交一次，同口径，非偏差，
  登记备查）。
- D-15-2 负载比读 /proc/loadavg（与 Python os.getloadavg 同源）。
- D-15-3 worker_registry 心跳由 Supervisor 的 worker_stats 替代。
  **（2026-12-17 修正）** worker_stats 只进日志，管理端读不到：顶栏
  `/services/status` 读 Redis 键 `aetrix:worker:heartbeat`（Python
  worker_registry 契约），Go 工人从不写它 → 顶栏永报「aetrix-worker
  无心跳」，而系统健康页 workers 探针是硬编码绿灯，两面自相矛盾。
  现由 `internal/workers.StartHeartbeat`（cmd/worker 启动时拉起，
  20s 一跳、TTL 60s、零启用驻留也发）写这个键，payload 与 Python
  契约同构并多带 `runners` 名单；biz 的 obsProbes workers 段读同一个
  键与同一套 60s 口径。worker_stats 日志保留。
- D-15-4 状态 JSON 里空 reason/stopped 用 ""（Python emits null）。
- D-15-5 request_detail/missing_detail JSON 手工拼串、季键数值排序
  （见 15.1）。

### 15.7 部署要求

- cedar-stack 侧无需改代码：MISSING_EPISODES_ENABLED=0 即停
  Python；Go 侧开 GO_WORKER_MISSING_EPISODES_ENABLED=1。

## 16. 人物刷新 refresh_person（第七个工人，2026-11-30）

### 16.1 语义对齐表

- 节奏：去重每 PERSON_REFRESH_INTERVAL_SEC（默认 86400）、补头像
  每 PERSON_FILL_INTERVAL_SEC（默认 1800，kick 唤醒）；进程内
  PERSON_FILL_RETRY_SEC（默认 86400）防同批重试；FILL_BATCH
  默认 50；PERSON_DOUBAN_ITEMS_PER_RUN 默认 10；NO_TMDB_MARK="none"。
- 去重：单条窗口函数 DELETE（按 item_id, person_tmdb_id 分组，
  优先保留有头像、其次 id 最小；person_tmdb_id 非空且 ≠'none'）。
- 补头像：有 tmdb id 的按 id 降序取 FILL_BATCH×4、先滤 24h 内试过
  的、取 50 → TMDB /person/{id}（language en-US）→
  image={image_base}/w185{profile_path}；无 tmdb id 的按名 →
  TMDB /search/person，只接受名字完全一致（多同名优先有头像、
  再按热度第一）→ 补 person_tmdb_id（[:32]）或记 "none"；搜不到
  不记头像。
- 豆瓣兜底 fill_from_douban：按条目（series/movie）取有缺头像演员
  或汉字演员缺角色名的条目，item.name 须含 CJK → douban search
  （名＋production_year＋item_type）→ get_celebrities → 按
  name_matches 匹配 → 头像为空才写（[:1024]）、角色为空或是汉字
  演员配拼音角色（IsRomanizedRole）才写（[:200]）；DoubanBannedError
  时本条不算试过、本轮停止。
- run_once = 去重＋补头像；启动即跑一轮，此后去重按 24h 节奏、
  补头像按 30m/kick 节奏。

### 16.2 对拍结果（tools/workers-parity/refreshperson/，假 TMDB＋假豆瓣）

- deduplicated=2 images_fixed=8；18 行演员终态按 id 逐字段全对。
  连续两遍通过。**PARITY OK**。
- 覆盖：去重（删无头像、留小 id、'none' 不参与）、有 id 补头像
  （有头像/无 profile/404 三态）、无 id 按名搜（唯一/多同名优先
  有头像/搜不到记 none/非精确记 none/精确无头像只补 id）、豆瓣
  兜底（CJK 补头像+角色、拼音角色换中文、已有中文角色不动、导演行
  跳过、非 CJK 条目不走豆瓣、搜不到不动）。

### 16.3 基准（200 演员行，muse 实测）

- Python：wall 25.35s / RSS 103876 KB。
- Go：wall 24.12s / RSS 17604 KB。bench 终态 PARITY OK。
- 注：一轮 images_fixed=100 是设计如此：FILL_BATCH=50 每阶段只取
  50 行（50 有 id＋50 无 id），其余 100 行下一轮才补，两边一致。

### 16.4 已接受偏差

- D-16-1 逐行显式 UPDATE 代替 ORM 脏检查＋段末提交（同终态）。
- D-16-2 豆瓣候选顺序显式按最大 person id 降序排（Python 的
  MediaItem 查询无 ORDER BY，属未定义顺序；Go 取确定性顺序）。

### 16.5 部署要求

- **cedar-stack 侧需加闸**：refresh_person_worker.start() 无任何
  总开关、无条件拉线程。建议照 probe 形态在 background_tasks.py
  加 REFRESH_PERSON_WORKER_IN_SCHEDULER（默认开）。Go 侧开
  GO_WORKER_REFRESH_PERSON_ENABLED=1。

## 17. 封面镜像 cover_mirror（第八个工人，2026-11-30）

### 17.1 语义对齐表

- 开关/参数：COVER_MIRROR_ENABLED（默认关）、COVER_MIRROR_BORROW_ENABLED
  （默认关）、COVER_MIRROR_RETRY_MAX（默认 3、钳 0–10）、
  COVER_MIRROR_WORKER_CONCURRENCY（默认 1、钳 1–4）；工人间隔 60s、
  每轮 20 行；镜像目录 image_dir/cover-mirrors；单文件上限 8MB；
  下载超时 15s；磁盘入队护栏 1GB；退避 60s 起翻倍、上限 3600s。
- 源指纹：本地文件（大小，mtime_ns）、远端 URL 本身；
  source_hash=sha256("local:{size}:{mtime_ns}" 或 "url:{url}")，一行一指纹。
- 认领：pending 全认领、failed 只认领过了 next_attempt_at 的；逐行
  UPDATE status CAS → running，updated==1 才算认领成功。
- 取源顺序：hint 文件（指纹不符 → source_changed，绝不用错文件）→
  Images 路由 guid 解析（先库 guid → cover_path，再条目 guid →
  poster_path）→ http(s) 远端下载（跟随重定向、8MB 上限）。
- 扩展名：本地取后缀（须在已知集）、远端取 content-type 映射、
  再按文件头嗅探（JPEG/PNG/WebP/GIF），未知 → unknown_type。
- 落盘：临时文件＋fsync＋rename 原子写；成功 status=success、
  mirror_rel={hash}{ext}、attempts 清零；失败 attempts+1、达上限
  dead、否则 failed＋next_attempt_at=now+退避。
- 读口（apply_mirror/enqueue_mirror/classify_enqueue/mirror_stats/
  retry_mirror）属 API 层，不在本批。

### 17.2 对拍结果（tools/workers-parity/covermirror/）

- claimed=14 success=8 failed=6，与设计完全一致；16 行逐字段相等，
  含 source_changed / local_missing / http_404 / too_large /
  unknown_type / unresolvable 六种失败 kind；failed 未到期与 dead 行
  原样不动；镜像文件 8=8、sha256 全等。**PARITY OK**。

### 17.3 基准（100 行 hint，1 轮，muse 实测 /usr/bin/time -v）

- Python：wall 0.71s / RSS 83348 KB。
- Go：wall 0.07s / RSS 14828 KB。
- 注：一轮只认领 20 行（每轮上限，两边同值），终态 PARITY OK。

### 17.4 已接受偏差

- D-17-1 并发 >1 时 Go 用 errgroup＋SetLimit 在共享 pgxpool 上跑
  （Python 是逐行新开 SQLAlchemy session）；连接池上限 2，背压等价。
- D-17-2 HTTP 超时 Go 为 15s 总超时（Python httpx timeout=15 为逐
  操作口径），Go 更严。
- D-17-3 ExtFor 对 content-type 先剥 ";..." 参数再查表（与 Python
  _download_http 同口径，非偏差，登记备查）。

### 17.5 部署要求

- cedar-stack 侧无需改代码：COVER_MIRROR_ENABLED=0 时 Python 守护
  进程照常起但空转；Go 侧开 GO_WORKER_COVER_MIRROR_ENABLED=1。

## 18. 媒体库列表投影 list_projection（第九个工人，2026-11-30）

### 18.1 语义对齐表

- 开关/参数：LIST_PROJECTION_ENABLED（默认开）、LIST_PROJECTION_REFRESH_SEC
  （默认 120、钳 10–3600）、LIST_PROJECTION_MAX_STALE_SEC（默认 900、
  钳 60–86400）；计数类型仅 movie/series。
- 目标库：is_enabled 且非虚拟（is_virtual false）。
- child_count：lib.item_count 有值直接用；否则实时计数（movie/series、
  merged_into_id IS NULL、deleted_at IS NULL）。
- earliest：每库 min(date_added)（movie/series、deleted_at IS NULL；
  注：Python 与 Go 的 earliest 查询都没有 merged 过滤——同一 quirk，
  两边一致，见 18.2）。
- cover_tag：无封面 "1"、有封面取文件 mtime、读不到 "1"（相对路径
  拼 image_dir）；computed_at 同批一致。
- 重建形态：staging 切换——build_staging（清 staging→算行→写）→
  switch_to_staging（校验 staging 覆盖全部目标库、缺任一抛错且 live
  原样保留 → 删全部 live 行 → 只把目标库 staging 行拷进 live）。
  Go 侧 staging DELETE+INSERT 与 live 切换在单个事务内完成（Python
  靠两次显式 flush，同终态、避免唯一约束撞车）。
- 读口（load_projection/projection_health/refresh_now）属 API 层，
  不在本批。

### 18.2 对拍结果（tools/workers-parity/listprojection/）

- live 6 行 / staging 6 行逐字段相等；rounds libraries=6 updated=6
  deleted=2 两边一致。**PARITY OK**。
- 覆盖：item_count 有值直用（42）、NULL 实时计数（child=3：2 movie+
  1 series；episode/软删/已合并不计）、无条目库 child=0/earliest
  NULL、禁用库与虚拟库的预置旧 live 行被删、相对封面 cover_tag=
  钉死 mtime、缺失封面 "1"、绝对路径封面、预置 staging 垃圾行被清。
- quirk 记录：已合并行仍进 earliest（两边查询都无 merged 过滤），
  对拍证实两边一致，不改口径。

### 18.3 基准（50 库 × 每库 200 条目 = 10000 条，muse 实测）

- Python：wall 0.91s / RSS 79MB。
- Go：wall 0.18s / RSS 14MB。基准终态仍 PARITY OK。

### 18.4 已接受偏差

- D-18-1 整个重建在单个事务内（Python 是 staging 与 live 两段显式
  flush）；校验失败时 live 原样保留的语义一致。

### 18.5 部署要求

- cedar-stack 侧无需改代码：LIST_PROJECTION_ENABLED=0 时
  start_projection_worker 返回 False 不启动；Go 侧开
  GO_WORKER_LIST_PROJECTION_ENABLED=1。

## 19. 条目排序投影 item_sort_projection（第十个工人，2026-11-30）

### 19.1 语义对齐表

- 开关/参数：ITEM_CURSOR_PAGINATION_ENABLED（默认关——注意这是
  功能总开关，Python 默认就不跑）、ITEM_SORT_PROJECTION_REFRESH_SEC
  （默认 300、钳 10–3600）、ITEM_SORT_PROJECTION_MAX_STALE_SEC
  （默认 900、钳 60–86400）；排序类型仅 movie/series。
- 键：title_key=pinyin_full(name)（依赖 internal/workers/pinyin，
  对照 pypinyin 0.55.0 共 46169 例零差异）；year_key=
  production_year（空=NULL）。
- 活条目：目标库（启用非虚拟）内 movie/series、merged_into_id
  IS NULL、is_hidden=false、deleted_at IS NULL。
- 增量重建：缺行补、键变化重算（脏检查只比键）、失效行删（库不在
  目标集或条目不在该库活集合）；computed_at 同批一致。
- 读口（游标分页 _projection_page/live_page/load_page）属 API 层，
  不在本批。

### 19.2 对拍结果（tools/workers-parity/itemproj/）

- 11 行逐字段相等；rounds libraries=2 updated=11 deleted=6 两边
  一致；重跑第二遍同样 OK。**PARITY OK**。
- title_key 逐项核对：santi、hongloumeng、qingyunian2、dune、
  liulangdiqiuthewanderingearth、""（空名）、fanhua、quyoufengdedifang、
  wodealeitai、changanshiershichen（旧错值被重算）、shanhualanmanshi
  （换库后 library_id 修正）；is_hidden/已合并/已软删/episode/禁用库
  条目均不建行且旧行被删，孤行被删。title_key 预期值事先用
  smoke-venv 实测 pinyin_full 验证，非估算。

### 19.3 基准（2 库 × 5000 条目 = 10000 条，混合中英文名，muse 实测）

- Python：wall 2.64s / RSS 191MB。
- Go：wall 0.99s / RSS 28MB。万行终态 PARITY OK。

### 19.4 已接受偏差

- 无语义偏差。读口不在本批（见 19.1）。

### 19.5 部署要求

- cedar-stack 侧无需改代码。**注意：ITEM_CURSOR_PAGINATION_ENABLED
  在 Python 侧默认关、工人默认不跑；Go 侧开
  GO_WORKER_ITEM_SORT_PROJECTION_ENABLED=1 等于新开一个功能，
  切换时须按新功能验收，不得按"平移"处理。**

## 20. 封面日轮换 cover_daily_rotation：阻塞说明与本批闸门清单

> 2026-11-30 更新：阻塞经用户亲令改走 Go 从零重写并已落地，见 §21；本节保留为历史定性与闸门清单出处。

### 20.1 阻塞（未实现，2026-11-30 定性）

- cover_rotation 工人（126 行）唯一的工作是到点调用
  backend/api/library_cover.py 的 enqueue_cover_regeneration，把
  渲染任务塞进 **Python 进程内的内存队列**（_COVER_PENDING 集合＋
  _COVER_WAKE 事件＋_COVER_STATUS 字典），由同进程的 _cover_worker
  线程用 library_cover_render.py（613 行，PIL 拼贴＋文字＋WebP、
  三种模板）渲染。
- Go 工人是独立进程，无法向 Python 进程的内存队列投递；把渲染器
  整体移植超出"轻工人"范围。**不写"只写日期标记不渲染"的假实现**
  （会让库封面静默停更，比不迁移更坏）。
- 待定夺：① 留 Python 继续跑（现状，无风险）；② 另立单移植封面
  渲染器（613 行 PIL → Go 图像栈，需单独对拍封面字节级观感）。
- Python 侧该调度线程无停用开关（start_cover_rotation_scheduler
  无条件启动）；若将来选 ②，须同时在 cedar-stack 给它加闸。

### 20.2 本批 cedar-stack 闸门清单（已逐个核 cedar-tip 源码）

| 工人 | Python 侧停法 | 需 cedar-stack 改代码 |
|---|---|---|
| subtitle_scan | portal/.env 置 SUBTITLE_SCAN_ENABLED=0（start() 读开关） | 否 |
| missing_episodes | MISSING_EPISODES_ENABLED=0（config enabled） | 否 |
| refresh_person | **无停法**（start() 无条件拉线程） | **是：建议照 probe 形态在 background_tasks.py 加 REFRESH_PERSON_WORKER_IN_SCHEDULER（默认开）** |
| cover_mirror | COVER_MIRROR_ENABLED=0（守护进程空转） | 否 |
| list_projection | LIST_PROJECTION_ENABLED=0（start 返回 False） | 否 |
| item_sort_projection | ITEM_CURSOR_PAGINATION_ENABLED=0（默认即 0） | 否（且属新开功能，见 19.5） |
| cover_daily_rotation | 无停法 | 是：见 §21.6（建议名 COVER_ROTATION_WORKER_IN_SCHEDULER） |

Go 侧开关（cmd/worker 注册、默认全关）：GO_WORKER_SUBTITLE_SCAN_ENABLED /
GO_WORKER_MISSING_EPISODES_ENABLED / GO_WORKER_REFRESH_PERSON_ENABLED /
GO_WORKER_COVER_MIRROR_ENABLED / GO_WORKER_LIST_PROJECTION_ENABLED /
GO_WORKER_ITEM_SORT_PROJECTION_ENABLED。

### 20.3 本批范围说明

- 规格 §2 把 merge_versions（#7）与 dynamic_library（#15）归第 4 步；
  本批任务书列了这两个名字但同时声明"按规格为准"，故本批做的是
  §2 第 3 步归属里的 subtitle_scan（#6）、missing_episodes（#8）、
  refresh_person（#11）、cover_mirror（#25）、cover_daily_rotation
  （#29，阻塞见 20.1）、list_projection（#21）、
  item_sort_projection（#22）。merge_versions 与 dynamic_library
  留第 4 步，未动。

## 21. 封面日轮换 cover_daily_rotation：Go 从零重写（2026-11-30 草稿 PR）

### 21.1 背景与定版

§20.1 的结构性阻塞经用户 2026-11-30 亲令解开：**不做跨进程移植，
调度＋渲染整套在 Go 侧从零重写**（用户定版：Go 功能按 Go 最佳方案
做，不平移 Python 结构；同日追加令：充分发挥 Go 的优势——可并行
的活用有界 goroutine 池＋errgroup 扇出、可复用的东西进程内缓存、
基准给同数据耗时＋RSS 对比并诚实分解）。实现为
`internal/workers/coverrotation`：独立 Runner＋有界 goroutine 池
（FanOut 并发默认 4，GO_WORKER_COVER_ROTATION_CONCURRENCY 钳
1–4）、每库一任务带 context、双层 panic recover、slog＋原子计数
器、轮次内用 x/time/rate 按 COVER_MIN_INTERVAL_SEC 限速；开关
`GO_WORKER_COVER_DAILY_ROTATION_ENABLED` 默认关，cmd/worker 注册。
渲染内部再并行（像素口径不变，见 21.4 分解）：底图与各卡片的
取图＋cover-fit 用 errgroup 并发准备、合成仍按 Python 次序串行；
全画布逐像素效果（暗角/底影/微光/渐隐/混合/去 alpha）按行分带
并行（min(8, GOMAXPROCS)）。进程内缓存两处：字体 Face（fontLoader，
与 Python 的 _font_cache 对应）＋本地来源图解码缓存（键＝路径＋
大小＋mtime、上限 128MiB、超限整表清空；远程图不缓存）。处理
次序与 Python 串行队列不同（并发交错），选库/计数/标记口径不变
——日期标记在整轮 FanOut 完成后才写。Python 的进程内队列
（_COVER_PENDING/_COVER_WAKE/_COVER_STATUS）不复刻：Go 在一轮内
同步处理选中库，状态只体现在 worker_stats 轮次日志与 DB 终态。

### 21.2 语义对齐表（逐项对 Python 源码核实）

调度（backend/emby_server/cover_rotation.py）：

| 项 | Python | Go |
|---|---|---|
| 检查间隔 | COVER_ROTATION_CHECK_SECONDS 默认 1800（钳 ≥60） | 同 env、同默认、同钳制 |
| 轮换时点 | ROTATION_HOUR 默认 5（钳 0–23），本地时间 hour≥此值 | COVER_DAILY_ROTATION_HOUR，同 |
| 每轮上限 | COVER_DAILY_ROTATION_MAX_LIBS 默认 200（钳 ≥1），只数成功入选 | 同 env、同口径 |
| 日期标记 | system_configs 键 library_cover_daily_rotation_last_date（ISO 日期） | 同键同格式 |
| due 判定 | hour≥ROTATION_HOUR 且标记≠今天 | 同（本地时间） |
| 选库 | 全部库 id 升序：mode=daily＋模板非空＋非手传，入选才计数 | 同 |
| mode 推导 | 显式档位（trim 后 ∈{off,on_new,daily}）优先；否则 cover_auto_regen→on_new；否则 off | 同（coverRefreshModeOf） |
| source 推导 | 显式（trim 后 ∈{generated,upload}）优先；无 cover_path→无；有模板→generated；否则 upload | 同（coverSourceOf） |
| 手传保护 | cover_path 非空且 source=upload 不入选；worker 二次闸再查一次 | 同（选库＋processLibrary 双闸） |
| 标记写入 | 跑完必写（哪怕入选 0 个） | 同 |
| 任务间隔 | 队列 worker 两任务间 ≥COVER_MIN_INTERVAL_SEC（默认 2.0） | rate.Limiter 同 env 同默认 |
| 渲染失败 | 旧封面不动，状态 failed | 同（rendered/failed 计数） |

取图与渲染（backend/api/library_cover.py＋emby_server/
library_cover_render.py）：

- 静态库：emby_items 按 last_scraped_at DESC（非空且 poster_path/
  primary_image_url 任一非空），查询 limit=max(need*4,20)，逐行取
  首个 usable（poster_path 优先；usable＝http(s) 原样、本地须
  isfile）；backdrop 同口径 limit 20（backdrop_path→
  backdrop_image_url）；poster/visual 无 backdrop 时用 posters[0]。
- 动态库（kind='dynamic'）：当前代（max(generation)）成员按 rank
  ASC，posters fetch=max(need*4,20)、backdrop fetch=20。
- 海报张数：poster/visual=3、filmstrip=4，不足少放；无可用海报
  渲染失败保旧封面。
- 画布 1920×1080，WebP quality=86/method=5；模板 poster（默认）/
  visual/filmstrip，非法模板回退 poster。三模板几何常量逐项照
  Python 源值实现（卡片尺寸/间距/位置、面板墨色 (13,16,24)、
  渐隐带、暗角、底部阴影、标题/副标题字号与坐标、金线/分隔线、
  眉题「AETRIX · 媒体库」等），明细在 render.go 常量与注释。
- 文字：render_text 替换 {library}/{type}/{year}（{type} 走
  TYPE_LABELS 中文映射、未知原样；{year} 为渲染时年份；未知占位
  符保留；strip）；标题＝cover_title 非空优先否则库名，副标题＝
  cover_subtitle 或 ""。字体 NotoSansSC Bold/Regular（与 Python
  同一份仓库 assets 字体文件），缺失/损坏时省略文字照常出图
  （与 Python 同口径）。
- 远程图：GET 15 秒超时、跟随重定向、HTTP ≥400 失败（两侧同）。

写回（library_cover._write_generated_cover）：

- 文件名 library-covers/<库 guid>.<uuid4 前 8 位>.webp（image_dir
  下），tmp（.<pid>.<uuid8>.rendering）＋fsync＋os.replace 原子
  发布；写回 cover_path＋cover_source='generated'，commit 后清理
  旧文件。
- **旧文件清理逐字复刻 Python 的实际行为**：_cleanup_old_cover_
  by_path 经 image_store.local_path 做内容寻址（sha1 前 24 位＋
  扩展名白名单、两位分片），相对路径算出的哈希路径实际不存在，
  故对生成封面恒为无操作、旧文件保留。Go 同样复刻（localPathFor
  Cleanup），对拍已验旧文件在两侧都保留——这是保终态一致的
  有意对齐，不是疏漏。

### 21.3 对拍（tools/workers-parity/coverrotation/）

夹具四相位（种子 12 库覆盖：daily 渲染/手传保护/无模板/on_new/
off/双推导/filmstrip 仅 2 张/无海报失败保旧/动态库成员取图/
source NULL 推导/visual 带 backdrop）：

- 相位 A（正常到期）：**PARITY OK**——selected/enqueued=6、
  rendered/done=5、failed=1、标记 2026-12-01 两侧一致；库行逐
  字段相等、文件集合相等；新封面视觉差（48×27 下采样平均绝对
  差）：poster 库 0.55–0.60、filmstrip 0.82、visual 0.92。
- 相位 B（MAX_LIBS=1）：**PARITY OK**——两侧都只处理 id 最小的
  到期库（enqueued/selected=1、rendered=1），标记照写。
- 相位 C（标记已是今天）：**PARITY OK**——两侧都不动，库行与
  文件集合不变，标记保持 2026-12-01。
- 相位 D（凌晨 3 点未到时点）：**PARITY OK**——两侧都不动，
  不写标记（标记仍为 NULL）。

视觉等价判据（像素不要求与 PIL 逐字一致）：尺寸 1920×1080
WebP 两侧一致；模板版式探针全过（poster 左上墨色面板＋标题区
亮度＋卡片行非空、filmstrip 左上底色＋标题区亮度、visual 标题
区亮度）；对照图在 /tmp/cr-parity/compare/<相位>/（上 Python、
下 Go）。

### 21.4 基准（30 个 daily 库全渲染，poster 模板，同数据三方）

夹具 bench.sh 三方同数据实测（每方独立库、种子相同；区间为
多轮实测范围，中值取最近一轮）：

| 侧 | wall | 峰值 RSS | 终态 |
|---|---|---|---|
| Python（串行队列，间隔 0） | 14.0–15.1s | 约 192,000 KB | 30 done |
| Go 并发 1（ONCE 模式） | 27.2–30.0s | 约 200,000–210,000 KB | 30 rendered |
| Go 并发 4（默认） | 14.2–17.2s | 约 458,000–507,000 KB | 30 rendered |

终态对拍 PARITY OK（30 张新封面视觉差均 0.55–0.56；并行化后
四相位对拍的视觉差与串行版逐项相同——只改调度、未动像素）。

诚实分解（数字证明优势与短板各在哪）：

- **单张延迟 Go 慢约 2 倍**（并发 1 折算约 0.93s/张 vs Python
  约 0.48s/张）：差在 WebP 编码——Python 的 Pillow 用 C libwebp
  （约 0.15s/张），Go 用纯 Go 编码器 gen2brain/webp method 5
  （约 0.6s/张，与 §4 webp 工人的同栈结论一致）。这是图像库
  生态差距，不是语言运行时差距；产物口径（q86/method 5）两侧
  一致，不降 method 换速度。
- **扩展性 Go 赢**：Python 队列架构上串行（并发无从谈起）；Go
  库级 FanOut 并发 1→4 把整轮 27.2–30.0s 压到 14.2–17.2s
  （约 1.8 倍），且渲染内部还有一层并行（底图/卡片并发准备＋
  全画布效果行分带）。在 8 核夹具机上整轮与 Python 打平；在
  核更多的生产机（40 核）上 Go 还能继续压、Python 不变。
- **解码缓存 Go 赢**（含在本组数字内）：本组 30 个库共享同一
  批来源图，Go 进程内解码缓存使每张来源图只解码一次，Python
  每库重解码；真实负载里动态库成员跨库共享海报，同一效应
  成立（量级随共享度变化，不单独夸大）。
- **RSS Go 并发 4 约为 Python 的 2.5 倍**：4 张 1920×1080 流水
  线同时在途（画布＋适配图＋编码工作集）＋Go GC 余量；并发 1
  时与 Python 同量级（约 200,000 KB vs 192,000 KB，Python 侧
  含解释器＋应用导入、Go 侧含 worker 启动开销，均为夹具口径）。
  日轮换一天一轮、峰值短暂，生产 60G 内存下可接受；要压峰值
  把 GO_WORKER_COVER_ROTATION_CONCURRENCY 调低即可（1 时回到
  同量级、整轮约 2 倍时间）。
- **生产节流口径下两侧打平**：生产 COVER_MIN_INTERVAL_SEC=2.0
  时，两侧的任务启动都被 2 秒间隔钳住（Python 是任务间 gap、
  Go 是 rate.Limiter），200 个上限的一轮都约 7–9 分钟，间隔
  主导；把间隔调小才轮到上面的扩展性差异。

### 21.5 偏差清单

- D-1 渲染像素与 PIL 不逐字一致：缩放 CatmullRom（x/image/draw）
  vs Lanczos、圆角/投影 SDF 近似 vs PIL 高斯模糊、文字 opentype
  光栅 vs FreeType、渐变/暗角掩膜低分辨率近似后上采样。版式
  几何常量逐项对齐，视觉等价判据见 21.3。
- D-2 gen2brain/webp 纯 Go**解码**器对暗色有约 +13 提亮，只
  影响 Go 侧自检读数；**编码产物经 PIL 解码逐值精确**（实测
  纯色 (19,22,30)：PIL 读回 (19,22,30)、Go 解码器读回
  (32,35,42)）。生产文件不受影响。
- D-3 字体光栅差异：同一份 NotoSansSC TTF，Go 用 opentype/
  rasterx 光栅、Python 用 FreeType，字形边缘像素略异；字号、
  坐标、行距对齐（letter-spacing 以空白字形宽近似 Python 的
  spacing 口径）。**部署要求**：工人镜像须带字体到
  /usr/local/share/aetrix/fonts（或 env
  GO_WORKER_COVER_ROTATION_FONT_DIR 指向仓库
  backend/assets/fonts）；本单不改 Dockerfile，落地步由 parent
  处理。无字体时两侧行为一致（省略文字出图）。
- D-4 due 判定用进程本地时间：容器 TZ 须与 Python 进程一致
  （生产同机部署，两侧同 TZ，无实际差）。
- D-5 跨进程互斥不复刻：Python 的队列与状态是进程内的，两侧
  同开会双渲染双写（版本文件名带随机段不互相覆盖，但
  cover_path 写回互相覆盖、标记重复写无害）。切换必须先关
  Python 侧再开 Go 侧，步骤见 21.6。
- D-6 首检时点：Python 调度线程启动后先等一个 CHECK_INTERVAL
  再首检；Go Runner 启动即首检、其后每 CheckInterval 一轮。
  对 due 判定无影响（按日期标记幂等）。
- D-7 cover_status 进程内状态字典不落库、不复刻（前端封面状态
  展示在切换后需另行接线，不在本单范围）。
- D-8 依赖新增：golang.org/x/image/vector 需要 golang.org/x/sys
  （v0.50.0，indirect）随字体光栅引入，已入 go.mod/go.sum。
- D-9 并发次序差异（发挥 Go 优势的定版形态，非缺陷）：库级
  FanOut 默认并发 4＋渲染内部并发准备/行分带，单轮内各库的
  处理次序与 Python 串行队列不同；选库集合、上限计数、每库
  的 DB/文件终态、轮次计数与日期标记（整轮完成后写）逐项
  一致，对拍四相位＋基准终态已验。
- D-10 解码缓存口径：本地来源图解码结果进程内缓存（键＝路径
  ＋大小＋mtime，文件被替换即失效；上限 128MiB、超限整表清
  空）；远程图不缓存、每次现拉（与 Python 一致）。Python 无
  此缓存、每库重解码——终态无差，只影响耗时。
- D-11 opentype.Face 并发缺陷（已修，有回归测试）：x/image 的
  opentype.Face 内部字形掩膜缓存不支持并发使用——初版 FanOut
  默认 1 时未暴露，并发压测（30 库×并发 4）偶发 panic
  （drawGlyphOver index out of range），且 panic 被 FanOut 的
  errs 吞掉、结果位落空表现为「少渲染一个库且无日志」。修法
  三件：① 排字/量测全程串行化（faceDrawMu，排字占比小、无感）；
  ② RunBatch 不再丢弃 FanOut 错误——结果位落空按 failed 计并
  打出 panic 栈；③ 新增并发压力回归测试
  TestRunnerConcurrentRenderStress（16 库×并发 4×3 轮、真实
  渲染器）。修复后 30 库循环 6/6 轮全 rendered、压力测试与
  -race 包测试通过。

### 21.6 Python 侧停法与切换清单（parent 落地用，本单不施工）

- **现行无 env 停法**：cover_rotation.start 经 background_tasks
  在 worker 与 monolith 两进程无条件启动，无 env 闸；§20.2
  表格中 cover_daily_rotation 一行就此更新为「需闸门 PR」。
- 需 cedar-stack 闸门 PR：在 _start_cover_rotation（或
  cover_rotation.start）加 env 闸，建议名
  `COVER_ROTATION_WORKER_IN_SCHEDULER`（默认开，照 #591
  EPISODE_STILL_WORKER_IN_SCHEDULER 形态），两进程启动路径都
  要覆盖。
- 切换步骤：① 闸门 PR 合并部署；② portal/.env 置
  COVER_ROTATION_WORKER_IN_SCHEDULER=0 并重建 api/worker；
  ③ .env.go-worker 置 GO_WORKER_COVER_DAILY_ROTATION_ENABLED=1
  ＋字体就位，重建 go-worker；④ 对账首轮 worker_stats
  （selected/rendered/failed）与日期标记。
- 回滚：两边 env 改回＋重建两容器。

## 22. janitor 本体（第十二个工人，2026-11-30，第 3 步收口）

实现：`internal/workers/janitor`（janitor.go／pgstore.go／
files.go），开关 `GO_WORKER_JANITOR_ENABLED` 默认关，cmd/worker
已注册。对拍对象：cedar-stack bccc0555 的
`backend/emby_server/maintenance.py` `janitor_tick(heavy=True)`
（调度入口 `background_tasks._start_janitor`：启动维护一次＋
`start_janitor` 周期线程，周期 `MAINTENANCE_INTERVAL` 默认
600s、下限 60，首拍不等、启动即跑）。

### 22.1 盘点：tick 分项与去向

移植（16 项，全部在本单落地）：

| # | 分项 | 状态载体 | 口径要点 |
|---|------|----------|----------|
| 1 | reap_stale_playback_sessions | emby_playback_sessions | STALE 默认 10 分钟；逐条 settle 后关单 |
| 2 | prune_playback_sessions | 同上 | RETENTION_DAYS 默认 0＝关 |
| 3 | purge_expired_emby_tokens | emby_api_tokens | expires_at 非空且已过 |
| 4 | facets.ensure_backfill | emby_item_facets＋水位键 | 批 2000、水位推进与批同事务 |
| 5 | facets.prune_orphans | emby_item_facets | NOT EXISTS 删除、30s 语句超时 |
| 6 | last_content.ensure_backfill | emby_items.last_content_added_at | 批 2000、series 取未软删单集最大值 |
| 7 | prune_scan_dir_states | emby_scan_dirs | 库已删的目录状态 |
| 8 | prune_scan_runs | emby_scan_runs | 孤儿＋每库 keep（默认 20，钳 [1,10000]） |
| 9 | transfer_decisions.purge_expired_rounds | transfer_decision_rounds | config 保留天数默认 30 钳 [1,365] |
| 10 | drive_error_events.purge_expired_events | drive_api_error_events | 默认 14 天 |
| 11 | play_access_events.purge_expired_events | drive_play_access_events | 默认 30 天 |
| 12 | image_store.prune | 图床目录＋引用集快照 | 见 22.2 |
| 13 | prune_ai_usage | ai_usage | day 字符串 < 今天-90 天 |
| 14 | prune_subtitle_cache | 字幕缓存目录 | 天数＋数量双限 |
| 15 | tmdb_cache.prune(force=True) | TMDB 磁盘缓存 | TTL＋容量淘汰到 80% |
| 16 | _idle_gc_if_quiet | 进程内 | 无 running 扫描时 GC＋归还内存 |

不移植（写明归属）：

- **启动维护扫描三件套**（reset_stale_scan_flags／
  close_stale_scan_runs／resume_interrupted_scans）：与 scanner
  进程内 `_ACTIVE_SCANS` 状态和 scan_queue 入队绑死（2026-10-22
  EA/worker 双跑三件套出过事故），归**第 4 步**随 scanner 迁。
- **启动变体回收**（run_startup_maintenance 以 stale_minutes=1
  跑一遍 reap）：与 Python 进程生命周期绑死——它是「进程重启
  时上一进程的活会话必然已死」的推论；Go 工人不是会话属主，
  照搬会误杀活会话。周期回收（10 分钟口径）已覆盖，Go 启动
  不做 1 分钟变体。
- **thumb/webp 两钩子**：已迁出（§4／§12），tick 里恒
  thumbs_backfilled=0／thumbs_backfill_done=false、webp 键不
  出现，与 Python 关闸后口径一致。
- resource_report／active_scan_count：健康检查只读口，非
  janitor 职责（后者是 scanner 进程内状态）。

**settle 的现行语义**：watch_settle 三条奖励腿（点数／活力／
推广）均已下线，`settle_session_rewards` 是空转；现行语义
只剩幂等标记——rewards_settled_at 为空才置 now。Go 按此实现
（单条 UPDATE 内 COALESCE 两列），不复刻已下线的奖励计算。

**软删钩子（对拍实证）**：Python 的 facets 回填、last_content
回填、图片引用集扫描都走 ORM 查询，被 cedar 的全局软删钩子
（with_loader_criteria）隐式加上 `deleted_at IS NULL`——源码
函数体内看不见。对拍首轮即因此差 1 条（软删单集）。Go 三处
均显式补该谓词，终态全等。此条对第 4 步同样适用：凡 Python
ORM 查询移植成裸 SQL，必须先确认软删钩子是否在该实体上。

### 22.2 image_store.prune 口径

总闸 `EMBY_LOCALIZE_IMAGES`（默认关）。引用集走 C-05 快照：
全量快照按 TTL（`EMBY_IMAGE_REF_CACHE_TTL_SECONDS` 默认
21600，0＝每轮全量）重建，轮间只增量合并水位后新行；
built_at 是删除安全界（mtime 不早于 built_at 的文件本轮绝不
删，快照后新落盘的图天然受保护）。全量构建先取 items/people
各自 max(id) 为上界再按 5000 批扫：items 取 poster/backdrop
中 is_cached_path 者的 basename；people 取 http(s) URL 经
sha1 前 24 位＋后缀规则映射的原图名与 .webp 兄弟名。枚举只
进根目录＋2 位十六进制分片子目录（library-covers 等业务子
目录绝不枚举，与 WebP/thumb 工人的写面不冲突）。主循环三
分支：引用中（含「原图 digest 被引用」的缩略图）保留，其中
配置档位（EMBY_THUMB_WIDTHS）变体记 protected；孤儿缩略图
不享保护期、直接删（仍守快照界）；其余未引用文件过保护期
（`EMBY_IMAGE_GRACE_SECONDS` 默认 3600）后级联删（本体＋其
缩略图）。总量超 cap（`EMBY_IMAGE_CACHE_MB` 默认 2048MiB）
时两遍淘汰：pass1 按 mtime 升序删未 protected 者，pass2 只
删缩略图（protected 也删），两遍都守快照界。

### 22.3 Go 形态（22:09 定版在本单的落法）

- 分项不是 16 个 Runner，而是一个 janitor Runner 内按依赖
  分组扇出：会话组（回收→裁剪→令牌清理，组内顺序，回收要
  先 settle）先行；facets 组（回填→孤儿，组内顺序）与
  last_content、扫描清理、三类保留期清理、ai_usage 共 6 组
  经 errgroup＋SetLimit(4) 并发；文件三项（图片/字幕/TMDB）
  随后并发；idle_gc 收尾。单组失败只记该组（subDuty 双层
  panic recover），不拖垮整轮——与 Python 的逐项 try 口径
  一致（结果字典只记成功项，失败项键缺失，两边同形）。
- 批量写：facets 回填用 unnest 数组参数整批插入＋水位同事务
  推进；各类 prune 用集合式 DELETE；scan_runs 裁剪用「孤儿
  一条＋分组 OFFSET 一条」两条语句代替 Python 的逐行收集。
- 进程内缓存：只缓存图片引用集快照（口径即 Python 的 C-05
  缓存，本就为跨轮复用设计）；其余分项全部现查现删，不引
  入新缓存。
- 让路：Python tick 本体不做前台活跃/扫描中整轮让路（只有
  thumb/webp 钩子让路），Go 同样不让路；heavy 语义即本单
  范围（EA 进程的 light tick 见 22.6）。

### 22.4 对拍（tools/workers-parity/janitor/）

种子覆盖 16 分项的删/留两侧（明细见夹具 README），文件树
双边各自独立目录、同名同大小同 mtime。结论 **PARITY OK**：
rounds 字典 19 键逐键全等（sessions_reaped=3、facets
backfilled=8、scan_runs_pruned=7、images_pruned=5、
images_freed_bytes=180000 等），DB 全表终态（会话/令牌/
facets 行集/水位/last_content/扫描/三类事件/ai_usage）与三
棵文件树（相对路径＋大小）逐项全等。归一化仅一处：由运行
时刻写下的会话时间戳在 dump 里记 "SET" 只断言非空（见
README）。单测 6 项（facet 切分截断、缩略图命名、字幕/
TMDB 淘汰、URL digest、is_cached_path）。go build／vet／
test -race 全仓全绿。

基准（bench.sh，同种子放量：300 stale 会话＋2000 过期令牌
＋3000 过期事件＋3000 条 facets 待回填＋3000 条扫描记录＋
每树 300 文件；两边 rounds 逐键全等）：

| | Python | Go |
|---|---|---|
| wall | 5.06s | 0.93s |
| RSS | 146,844 KB | 40,064 KB |

诚实分解：Python 的 5.06s 含解释器＋cedar 全量导入约
1.5–2s，tick 本体约 3s——大头是逐行 ORM：300 条会话逐条
settle＋逐条 commit、facets 逐条 sync（删＋插走 ORM）。
Go 的 0.93s 含 run_go.sh 里一次热缓存 `go build` 空转
（约 0.3–0.5s），tick 本体约 0.5s：集合式删除＋unnest 批
插＋6 组并发扇出。内存差（约 3.7 倍）主要来自解释器与 ORM
常驻，Go 侧是单二进制常驻。

### 22.5 偏差清单

- D-1 会话回收的单行错误语义：Python 逐条 commit_with_retry
  （退避重试 3 次），单行重试耗尽会中断整组回收；Go 逐行
  UPDATE、单行失败记日志跳过（reaped 只数成功行）。终态在
  无错误时一致；有坏行时 Go 更能推进其余行。判定可接受。
- D-2 facets 值的 strip：Python str.strip() 去除全部 Unicode
  空白；Go 用 unicode.IsSpace 判定的手写 trim——集合一致
  （含 U+3000 等），零宽字符两边都不去。一致。
- D-3 facets 回填期 Python 的进程内 values 缓存（facets.py
  模块级、最长 600s TTL）可能让 API 进程在回填中途读到旧
  值集；Go 工人无此缓存（回填只写表）。生产水位已满、回填
  恒空跑，无实际影响。
- D-4 thumb_mem_drop（image_store 进程内缩略图记忆缓存的
  淘汰通知）是 Python 进程内操作，Go 工人无对应缓存，不
  适用；readapi 进程的变体缓存与图床文件删除的联动不在
  本单范围（与 Python 时代同一问题形态：删文件后进程内
  记忆至多多留已删路径，读时落空回源）。
- D-5 idle_gc：Python gc.collect()＋malloc_trim(0) 的返回值
  决定 idle_gc_done；Go 用 runtime.GC()＋debug.FreeOSMemory()
  （等价的「请求归还」语义），done 只表达「已执行」。对拍
  以 running 扫描记录钉住两边同为 false；无扫描时两边同为
  true。
- D-6 §10.3 注记（MediaInfo Duration 口径）不在 janitor 路径。
- D-7 引用集快照的 built_at：Python 在 prune 内部取，Go 在
  Runner 内取，均为本轮 prune 开始时刻；跨轮 TTL 语义一致。

未发现 Python 真 bug（subtitle_scan 那类）。发现一条隐性
口径并已对齐：22.1 的软删钩子。

### 22.6 切换方法与 cedar-stack 闸门需求清单（只列不施工）

切换步骤（parent 执行）：

1. cedar-stack 落地下方闸门 PR 并部署。
2. 生产 portal/.env 写 `JANITOR_WORKER_IN_SCHEDULER=0`、
   .env.go-worker 写 `GO_WORKER_JANITOR_ENABLED=1`，重建
   aetrix-worker 与 aetrix-go-worker 两容器。
3. 亲验：Python worker 日志出现关闸行；Go worker_stats 出现
   janitor 轮次日志（`"msg":"janitor round"`）；公网 health
   200；抽查一轮计数与 DB 终态。
4. 回滚：两边 env 改回、重建两容器。

闸门需求清单（cedar-stack 侧，本单未施工）：

- **worker 进程的 janitor 需新闸**：`background_tasks.py`
  `_start_janitor()` 现无条件拉起（run_startup_maintenance＋
  start_janitor）。需加 `JANITOR_WORKER_IN_SCHEDULER`（默认
  开，照 #590/#592 形态）：关时跳过周期 janitor 线程并打
  关闸日志。注意启动维护里的**扫描三件套不在本闸范围**
  （归第 4 步）——闸只关 janitor_tick 周期线程，启动维护
  本体保持原样。
- **EA 进程的 light janitor 待定去留**：EA 以 heavy=False
  周期跑同一 tick 的轻分项（会话回收/裁剪、令牌清理、字幕
  缓存），与 Go janitor 重活 tick 的同分项是**幂等双跑**
  （谓词互斥、重复执行无害，Python 时代 EA 与 worker 本就
  双跑）。切换时二选一并写进切换单：①EA light 保持（Go
  侧同分项变成三跑，仍无害）；②EA 侧也加同一闸（light
  分项全归 Go）。本单建议①（少动 EA），由 parent 定夺。
- env.example 补 `JANITOR_WORKER_IN_SCHEDULER` 文档行
  （r44 envdoc 门）。

### 22.7 第 3 步收口状态

至此 §2 归属第 3 步的工人全部落地：WebP 试点（§4）、probe
（§10）、episode_still（§11）、缩略图（§12）、轻工人族六个
（§13–§19）、封面日轮换（§21）、
janitor 本体（本节）。第 3 步余下动作只剩各工人的生产切换，均由 parent 调度。
