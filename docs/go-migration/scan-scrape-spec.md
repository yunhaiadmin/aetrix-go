# 第 4 步规格：扫描与刮削（scan-scrape-spec）

状态：前半段（盘点＋规格）施工稿。本单只出地基：全量盘点、切片顺序、
凭据子系统判断、对拍总门与闸门清单；实现代码留待后半段逐片派工。
基线：aetrix-go main 33241277；cedar-stack main faf17d78（读码 worktree
cedar-step4-read 核 tip 于 2026-11-30）。
现行实现依据：`backend/background_tasks.py`（TaskSpec 注册表）、
`backend/worker.py`（工人进程入口）、`backend/emby_server/scanner.py`、
`backend/emby_server/enrich_worker.py` 等（逐项见 §2 入口列）。

## 1. 范围与总原则

- 第 4 步把 Python 的**扫描入库、识别、补资料（刮削）**三条线搬到 Go
  （定格清单第 4 步原文）。归属总账以第 0 步盘点（inventory.md §6）为准：
  冻结点 = scanner、enrich_*、identify_*、metasources、mounts*、drive_*、
  transfer*；与 workers-spec §2 表归 4 的 TaskSpec 逐项对账见 §2。
- **按 Go 惯用形态设计，不平移 Python 结构**（用户 2026-11-29 22:09
  亲令，长期规矩）：每类任务一个有界 goroutine 池＋channel 派活（背压）、
  队列认领用 PG 的 `FOR UPDATE SKIP LOCKED`、每任务带 context（可取消/
  超时/优雅停机）、扇出用 errgroup＋SetLimit、重试指数退避＋随机抖动、
  外部限流用官方 `x/time/rate`、单任务 panic recover 隔离、slog 结构化
  日志＋计数器；不用要求自建任务表的重型队列框架。第 3 步框架
  （internal/workers 的 framework/pool/backoff/foreground/redismini/
  sysconfig）直接复用，不另起炉灶。
- **扫描/刮削按 Go 并发模型设计**（定格纪律点名）：目录遍历、Drive
  Changes 增量、SA 轮询都按 Go 的扇出形态来，不照搬 Python 的线程池/
  进程池结构（见 §4）。
- 行为对拍先行：每片搬迁前先钉死现行语义（队列/状态载体、认领、失败
  与重试、产出落点、DB 写口径），Go 侧写路径逐项对齐；对不齐的进偏差
  节（格式见 §8），不许静默改口径。表结构全程不动（定格纪律）。
- 每片先对拍保行为一致，随后**同片内加「强化」小阶段**（用户
  2026-11-29 19:55 亲令）：只做 Python 做不动的事，并用基准数字验收
  （同数据同请求，耗时/内存对比入各片规格小节）。
- **对拍总门（第 4 步总验收口径）**：
  - 扫描：同库同目录，两边各扫一轮，终态逐项全等——条目集合（guid
    集合一致）、每条关键字段（library_id / item_type / file_path /
    drive_file_id / name / production_year / 季集号 / 身份列 /
    enrich_status / 探测口径列）、清理集合（被删条目一致）、
    `emby_scan_runs` 统计键全等。
  - 刮削：同队列种子（识别/刮削两队列各备种子），两边各跑至排空，
    终态逐条全等——身份列、external_ids、文本字段、图片列与图片入队
    记录、enrich_status / attempts / next_retry_at 形态。外部源用录制
    回放（假 TMDB/豆瓣端点按请求回放同一份数据），保证同数据。
  - 基准红线：入库速度与队列消化速度不低于 Python 现行（扫描速度是
    用户 2026-09-26 亲定的硬要求）；后台不抢主链路（池/连接池上界＋
    前台让路闸，沿第 3 步口径）。
- 切换前 Python 与 Go 不许同时消化同一队列/同一水位（互斥办法逐项写
  在 §2 表与 §7 闸门清单内）。

## 2. 全量盘点（cedar-stack faf17d78 实查）

盘点口径：workers-spec §2 表归 4 的共 13 项（sa_premint、enrich_worker、
merge_versions_worker、auto_scan、dynamic_library、change_watcher、
drive_changes、pan115_mirror、fs_watcher、drive_cred_maintenance、
transfer_variant、scan_queue 消费者、p115 sidecar 监督），加上不在注册
表内、但同属扫描/刮削面的：scanner 本体、scan_queue 本体、启动维护扫描
三件套、metasources 引擎与各源客户端、BYOS 定向扫描。逐项如下
（切片编号见 §5：S0 凭据地基 / S1 drive_changes / S2 enrich 族 /
S3 触发与日级件 / S4 scanner 压轴 / 不搬 / 另定）。

### 2.1 扫描入库簇

| # | 项 | 入口（文件/函数） | 触发 | 状态载体 | 外部依赖 | 与已迁工人的边界 | 切片 |
|---|---|---|---|---|---|---|---|
| A1 | scanner 本体 | `emby_server/scanner.py`（7988 行）`scan_library_sync(db, library, snapshot, trigger, source_override)`；`_scan_library_body` 为主体 | scan_queue 派发（手动/定时/事件/定向） | `emby_libraries.is_scanning/scan_status/scan_stats`、`emby_scan_runs` 流水、`emby_scan_dirs`＋`directory_scan_snapshots`（目录指纹秒跳）、`emby_items` 全表 | mounts provider `list_dir`（local/rclone/drive/pan115/yun139 五种）、ffprobe/mediainfo 子进程、TMDB（非分层内联刮削时） | 扫描内联探测只探新文件/尺寸变化（`needs_probe`），存量补探归 probe 工人（已迁）；新条目写 `enrich_status=pending` 交 C1；落图入队交图片线（第 2/3 步已迁） | S4 |
| A2 | scan_queue 本体＋Redis 桥 | `emby_server/scan_queue.py`（1214 行）`enqueue/enqueue_targeted/enqueue_local`；`scan_queue_redis.py`（376 行）；worker.py 直挂 `scan_queue.start_redis_consumer()` | API 进程入队（手动扫描、auto_scan、watcher 族、drive_changes、管理端） | Redis 三键：`aetrix:scan:queue`（list，BLMOVE 原子转移）、`aetrix:scan:processing`（崩溃恢复）、`aetrix:scan:dedup`（set，TTL 1h）；进程内：挂载串行化＋全局并发 `EMBY_SCAN_MAX_PARALLEL`（默认 2）；进度快照进程内＋`scan_progress` | Redis、mounts（挂载 id 解析） | 扫完钩子 `new_media_notify.maybe_notify_new_media`（TG 入库播报，scan_queue.py:1084）随本项一并对齐；进度口径（snapshot/live_payload）管理端在读，字段不许变 | S4 |
| A3 | auto_scan 定时扫描 | `emby_server/auto_scan.py`（205 行）`start_auto_scan_scheduler()` | daemon 线程 60s tick；到点（`auto_scan_time` 默认 03:00）且当天未跑 → 本节点启用库按 trigger="auto" 入队 | SystemConfig 三键：`auto_scan_enabled`（默认开，业务开关）/`auto_scan_time`/`auto_scan_last_run` | scan_queue（A2）；节点归属（nodes） | 纯调度件，不碰扫描本体；有扫描在跑/排队时整轮跳过 | S3 |
| A4 | fs_watcher 本机目录监听 | `emby_server/fs_watcher.py`（668 行）`start_fs_watcher()`（watchdog/inotify） | 文件系统事件；1s 防抖＋同库 60s 合并窗口，延迟补发不丢弃 | 进程内（监听集启动时从 DB 库路径重建；大树 degraded 标记进程内）；`FS_WATCH_MAX_SUBDIRS` 默认 2000 超限降级 | inotify（watchdog 库）、scan_queue | 只入队 trigger="fs-event" 的增量扫描，不做遍历重活；降级时靠 A3 兜底 | S3 |
| A5 | change_watcher 追新 | `emby_server/change_watcher.py`（957 行）`start_chase_new_watcher()` | 周期轮询（`chase_new_interval` 用户可配）：local 用 `find -newermt`、rclone 用 ModTime 窗口，均走 mounts 公共通道（缓存/单飞/限流） | SystemConfig：`chase_new_enabled`（业务开关）/interval/排除库清单；运行历史落 `chase_run` 行；检测本身无游标（时间窗） | mounts provider、scan_queue | 发现新文件 → 整库入队 trigger="chase-new"；新条目刮削由 C1 承接；115 直挂不直接检测（每日扫描兜底） | S3 |
| A6 | drive_changes 增量发现 | `emby_server/drive_changes.py`（2031 行）`start()` | 守护线程 5 分钟轮询（`DRIVE_CHANGES_INTERVAL` 默认 300s，±20% 抖动为反风控亲定口径） | SystemConfig：`drive_changes_page_token_<drive_id>` 逐盘水位；dead 盘标记进程内（404 退避 24h） | **SA 池（S0）**：`/sa-accounts/sa/*.json` 轮询＋JWT RS256 换 token；rclone.conf 读 team_drive 映射；Drive Changes API | 变化 → walk parents 建路径 → 匹配库 Drive 子目录前缀 → `scan_queue.enqueue_targeted` 定向扫描（无 targeted 时回落整库）；不直接写条目 | S1 |
| A7 | 启动维护扫描三件套 | `emby_server/maintenance.py` `run_startup_maintenance(scan_owner)` 内：`reset_stale_scan_flags`/`close_stale_scan_runs`/`resume_interrupted_scans` | 进程启动一次；**只许真扫描进程做**（EA 传 False，2026-10-22 双跑事故口径） | `emby_libraries.scan_status/is_scanning`、`emby_scan_runs` | scan_queue（续扫入队） | janitor 本体（已迁，workers-spec §22）明确把这三件留给第 4 步：Go scanner 接管后 scan owner 易主到 Go worker，Python 侧须关（§7） | S4 |
| A8 | BYOS 定向扫描 | `emby_server/byos_scan.py` `scan_binding`（总开关 `BYOS_SCAN_ENABLED` 默认关） | 绑定事件（绑盘线） | 用户绑定行＋绑定级凭据 | scanner targeted 模式（source_override） | 绑盘已于 2026-11-23 下线、生产无调用：**只搬 A1 的 targeted 模式本体，BYOS 选源层不搬**（随第 7 步下线） | S4（仅 targeted 本体） |

### 2.2 识别/去重簇

| # | 项 | 入口（文件/函数） | 触发 | 状态载体 | 外部依赖 | 与已迁工人的边界 | 切片 |
|---|---|---|---|---|---|---|---|
| B1 | merge_versions 版本合并 | `emby_server/merge_versions_worker.py`（895 行）`start()` | 周期线程（`MERGE_VERSIONS_INTERVAL_SEC` 默认 24h）；`MERGE_VERSIONS_ENABLED` 默认开 | SystemConfig `series_merge_*` 开关族；`emby_items.merged_into_id` 物理合并标记 | dedup.pick_primary（主记录选择口径共用） | 数据层物理合并（按 tmdb_id 分组＋union-find 传递闭包；无 tmdb 不合）；展示层去重（readapi，第 2 步已迁）是合并前兜底，不动 | S3 |
| B2 | 识别路径（分散，不单独立项） | scanner 内联识别（A1，非分层/策略触发时）＋ enrich 识别队列（C1，`enrich_queues.py` 谓词）＋ `identify_two_stage.py`/`identity_gate.py`（绑定判据：任一身份列或 external_ids 在用来源键非空） | 随 A1/C1 | `emby_items` 身份列＋`external_ids`；未定身份走 `metadata_source='none'` 终态/审查 | metasources 引擎（C3）、TMDB（C4）、NFO（`nfo.py`，NFO 管文字口径不变） | 人工认亲任务表 `emby_identify_review_tasks` 由本线写入、管理端处理属第 6 步业务核心，本步只保证写入形态不变 | 随 A1/C1 |

### 2.3 刮削补资料簇（enrich）

| # | 项 | 入口（文件/函数） | 触发 | 状态载体 | 外部依赖 | 与已迁工人的边界 | 切片 |
|---|---|---|---|---|---|---|---|
| C1 | enrich_worker 本体 | `emby_server/enrich_worker.py`（7748 行）`start()`；`ENRICH_WORKER` env 默认开 | 常驻：N 个 worker 线程（io_bound，默认 8、上限 16，启动时解析）＋空转 30s 轮询；启动先 `_recover_crashed`＋`_suppress_flood` | `emby_items.enrich_status`（pending/enriching/done/failed）＋`enrich_attempts`/`enrich_claimed_at`（租约）/`next_retry_at`/`enrich_field_refill_done`；**双队列**（`enrich_queues.py`：识别队列＝未绑定 pending、刮削队列＝已绑定 pending；`ENRICH_TWO_QUEUE_ENABLED` 默认开）；组认领（按父级整组 `FOR UPDATE SKIP LOCKED`＋共享一份目录/NFO 上下文；纯继承零网络落 done）；失败 5 次转 failed、退避 60s×2^n；挂载不可用打回 pending 不涨 attempts | TMDB 批量计划（batch_search/batch_details，C4）、metasources 多源采集（C3）、豆瓣兜底（C5）、NFO、mounts（side 文件读取） | 落图决策在本项，编码/落盘/变体归图片线（第 2/3 步已迁，`_enqueue_item_images_after_commit` 入队为界）；演员行写入后 kick refresh_person（已迁，进程外等价口径照第 3 步 §15.4 先例）；单集补全夜间窗口（用户 2026-11-22 亲令已改全天开，配置口径照现行） | S2 |
| C2 | enrich janitor 环（与 C1 同进程同开关） | `enrich_worker._janitor_loop()` | 周期轮（与 worker 同启停） | 同 C1 状态列 | drive_share（`drive_share_patrol`）、TMDB（dirty_done 复核抽样） | 含：租约回收 `_reclaim_stale`、none/failed 自动重排、field_refill_recovery、`parity_patrol_rescue`（集号对齐救援）、fake_done/merged_pending/dirty_done 三巡检、image_backlog_patrol、**blurhash_patrol**（poster/backdrop 的 blur_hash 补算，probe §10.4 定性归 enrich 的那一半；episode_still 落图时算的是另一半，已迁）、阶段统计发布 Redis `aetrix:enrich:stage_stats`（health 在读，键名口径不许变） | S2 |
| C3 | metasources 多源引擎 | `emby_server/metasources/`：`engine.py`（按字段先到先得合并＋失败隔离＋external_ids 合并＋中文优先仅作用于 title/overview）、`sources.py`（7 源：tmdb/douban/bangumi/anilist/tvmaze/omdb/tvdb）、`keypool.py`（逐源密钥池：轮换起点＋逐 key 冷却，进程内状态）、`breaker.py`（逐源熔断）、`douban_frodo.py`、`zh_aggregate.py`、`people_scrape.py` | 被 C1（及手动识别、refresh_person）调用，无独立触发 | SystemConfig `meta_source_*` 族（开关/速率/keys）；熔断与冷却为进程内运行时状态（重启重置，与 Python 同口径） | 各源 HTTP API；豆瓣 Frodo 需用户自备 key（env `DOUBAN_FRODO_APIKEY`，内置公开 key 已被豆瓣拒、无 key 时 fail-fast 不发请求——2026-11-30 用户已定演员残余全量走 TMDB，Frodo 腿保持 fail-fast 形态原样搬，不新增能力） | Go 侧已有共享包 `internal/workers/tmdb`、`internal/workers/douban`（第 3 步 §13，为 refresh_person/missing_episodes 而建）是本引擎的子集；本步在共享包上扩齐引擎合并口径与剩余源，不另写第二套 TMDB/豆瓣客户端（横切只许一套） | S0（扩齐）＋S2（接线） |
| C4 | TMDB 客户端 | `emby_server/tmdb.py` `TmdbClient`（搜索/详情/分集/batch_search/batch_details/find by imdb） | 被 A1/C1/C3/D1 调用 | SystemConfig `tmdb_api_keys`（多 key 文本）；磁盘缓存 `tmdb_cache`（信封格式与 C3 共用） | TMDB API；**请求级令牌桶逐 key 独立**（`ENRICH_TMDB_PER_SEC` 默认 4/s/key，429 自适应降至 1/s；有效上限 = key 数 × 速率）——全站只有一个桶口径，scanner 内联刮削与 enrich 共用 | Go `internal/workers/tmdb` 已对齐核心（key 轮询＋逐 key 冷却＋令牌桶＋L1/L2 磁盘缓存＋熔断）；本步补 batch 与全端点口径，并成为 A1 内联刮削的唯一 TMDB 入口 | S0（补齐） |
| C5 | 豆瓣网页腿＋altmeta | `emby_server/douban.py`（subject_suggest 搜索＋subject 页 JSON-LD 详情，Chrome UA、默认 1/s 限速、封禁退避喂 metasources 熔断）、`altmeta.py`（同口径兜底：只补标题/年份/海报，只兜底不覆盖） | 被 C1/C3 调用（中文标题优先、TMDB miss 兜底、豆瓣封禁期降级口径在 enrich_worker 内） | 豆瓣封禁期为全局运行时状态（enrich 侧 `_douban_currently_banned` 等） | movie.douban.com（无需 key） | Go `internal/workers/douban` 已对齐限速/封禁退避/熔断；本步补 suggest＋JSON-LD 详情全口径 | S0（补齐） |
| C6 | 海报/图片补齐决策 | C1 内：`_enrich_season_posters_io`/`_apply_season_posters`、C2 的 image_backlog_patrol、`item_artwork.py` | 随 C1/C2 | `emby_items` 图片列＋`primary_image_source`（#574 口径） | TMDB/豆瓣图片 URL、图床本地目录 | 只搬「决定补哪张、从哪拉」的决策与拉取；编码/WebP/缩略图/落盘一致性归第 2/3 步已迁的图片线，不重做 | S2 |

### 2.4 动态库

| # | 项 | 入口（文件/函数） | 触发 | 状态载体 | 外部依赖 | 与已迁工人的边界 | 切片 |
|---|---|---|---|---|---|---|---|
| D1 | dynamic_library 动态库刷新 | `emby_server/dynamic_library.py`（861 行）`start_dynamic_library_scheduler()` | daemon 线程 60s tick；`next_refresh_at` 作租约（claim 推后 30 分钟，崩溃到期自愈）；`ENABLE_DYNAMIC_LIBRARIES` 默认开（总开关，关时 Views/直达一并摘除） | `emby_libraries.dynamic_rule/last_refresh_*/next_refresh_at/refresh_stats`；成员表 `emby_dynamic_library_items`（generation 原子换代，失败保留旧代） | TMDB 榜单（C4）、本地条目条件匹配（身份门同判据） | 成员只是现有条目的快照，条目本体/权限沿用原库（readapi 第 2 步已按此口径读）；封面派生归图片线 | S3 |

### 2.5 供给/凭据簇（§2 表归 4 的剩余项，逐项给去留判断）

| # | 项 | 入口（文件/函数） | 触发 | 状态载体 | 外部依赖 | 判断 |
|---|---|---|---|---|---|---|
| E1 | drive_auth SA 池 | `emby_server/drive_auth.py`（849 行）：SA 发现（复用 drive_changes 的 `_discover_sa_files`）、JWT 换 token（`_sa_access_token`）、进程内按 SA 缓存（TTL 55 分钟、剩余 >120s 命中、逐 SA 单飞铸币锁）、配额冷却（`note_sa_cooldown`）、affinity 选号＋随机抖动选号、401 按值失效 | 被调用（streaming/mounts/media_probe/variant_availability/transfer 等 17 个模块 import） | SA JSON 文件（`/sa-accounts/sa/*.json`，100 个号同一谷歌项目）；缓存/冷却全为进程内状态 | Google OAuth token 端点、Drive API | **必搬，S0 地基**（§3） |
| E2 | sa_premint 预铸 | `background_tasks._start_sa_premint` → `drive_auth.premint_tokens(max_workers=2, stagger)`；env `SA_PREMINT_STARTUP_DELAY_SECONDS`（默认 60）/`SA_PREMINT_STAGGER_SECONDS`（默认 180） | monolith 上下文一次性后台线程（启动延迟＋SA 间错峰） | 同 E1 进程内缓存 | 同 E1 | 随 E1 搬：Go 侧形态 = worker 启动钩子（延迟＋错峰＋有界并发铸满缓存），不单独立项 |
| E3 | drive_cred_maintenance 用户凭据维护 | `emby_server/drive_oauth.py` `start_drive_cred_maintenance_worker` → `sweep_drive_credentials`；`maint_enabled()` 门控 | worker 周期线程（启动即跑一轮） | 用户 Drive OAuth 凭据行 | Google OAuth | **不搬**：绑盘已于 2026-11-23 下线、播放门禁已改订阅口径，用户凭据线无活功能；随第 7 步下线。保留意见：派 S0 实现单前须以生产实查复核凭据行是否还有活行，有则改判（§9） |
| E4 | pan115_mirror＋p115 sidecar 监督 | `emby_server/pan115_mirror.py`（478 行）`start()`（`PAN115_MIRROR_ENABLED` 门控）；`p115_sidecar_supervisor.ensure_started()`（worker.py 直挂，`PAN115_SIDECAR_ENABLED` 默认开） | worker 常驻线程＋启动拉起 | `pan115_raw_nodes/pan115_sync_checkpoints/pan115_sync_tasks/pan115_life_events` 四表（代际镜像） | 115 API（sidecar 进程） | **不搬**：115 供给已下线（2026-11-21 实查定版）、生产无 115 挂载；镜像表与 sidecar 随第 7 步下线。Go probe 的 pan115 deferred 随之改记「不搬（供给下线）」，不再算挂账 |
| E5 | transfer_variant 转存变体守护 | `emby_server/transfer_variant.py`（8681 行）`start_transfer_daemon()`：事件唤醒（Redis publish）＋认领式并行＋60s 兜底扫＋租约回收看门狗＋每日巡检线程；一族 SystemConfig 闸（cross_provider/manifest/preheat 等，默认开） | worker 常驻守护（总闸关时空转） | 转存单/变体状态表族＋租约列 | Drive API（E1）、115/139 provider | **本步只盘点不排期**：它名义归 4（供给簇），实质是「按用户转存副本」的播放供给件，与第 5 步协议面/供给衔接更紧；且生产转存当前停转（副本未在制备）。搬迁时机请 parent 随第 5 步衔接另定，不塞进扫描刮削主线（§9） |
| E6 | mount_source_credentials 源级凭据 | `emby_server/mount_source_credentials.py`：KEK 文件信封（`kek-v1:`）＋旧密封（`fernet-v1:`）双读、源级行迁移/轮换运维函数；`MOUNT_SOURCE_CREDENTIALS_ENABLED` 默认关 | 被 mounts 读路径调用（仅 scope=source 行） | `mount_credentials` 表＋KEK 文件（`MOUNT_KEK_DIR`，0600、拒符号链接，fail-closed） | 无（本地解密） | 随 S0 做**读取兼容层**（两种密封格式都要能解，口径逐字对齐）；迁移/轮换运维函数不搬（显式运维动作，第 7 步前如需再议） |

## 3. 凭据子系统（S0 地基，本步必须一并解决 SA 池）

### 3.1 结论

**第 4 步一并落地 SA 池凭据层（E1＋E2＋E6 读取层），不等第 6 步。**
依据：

1. **drive_changes（S1）本身就是 SA 池消费者**：它靠 SA 轮询＋JWT 换
   token 才能调 Changes API。不搬凭据层，S1 无从搬起——凭据层是第 4 步
   内部的前置，不是外部依赖。
2. **probe 的挂账 D-1/D-2/D-3 在等这层**（workers-spec §10.5）：Drive
   （SA 池）resolve 未移植，致 .strm/Drive 目标探测缺 Bearer 头、变体
   探活 drive 目标跳过不记账。SA 池落地后三项可全部结案（结案动作在
   probe/variantprobe 侧补 resolve 接线，属 S0 的收尾小片）。
3. **scanner 的 drive 直挂来源**（A1 经 mounts 的 drive provider）与
   第 1 步中继 Drive 腿同样在等这层；先在工人侧落地、把铸币/缓存/冷却
   口径钉死，后续中继接线（第 5 步衔接）只消费不重写。
4. 范围可控：SA 池是无 DB 状态的进程内组件（文件发现＋JWT＋缓存＋
   冷却），对拍面小（见 §6），不是第 6 步那种账目级业务凭据。

**口径冲突明示**：第 1 步规格（relay-spec）第 15 节曾记「真实 SA 池属
第 6 步」。本规格建议改为第 4 步落地，请 parent 定夺后回写 relay-spec
口径；第 6 步届时只剩用户域业务凭据（OAuth 绑定等，而绑盘已下线、
E3 已判不搬，第 6 步凭据面实际已近乎清空）。

### 3.2 Go 侧形态（按 Go 最佳方案，不平移）

- 包位置：`internal/driveauth`（worker 与将来 readapi/relay 共用一套，
  横切只许一套）；本步先在 cmd/worker 接线。
- SA 发现：扫 `RCLONE_SA_DIR`（默认 `/sa-accounts`）下 `sa/*.json`，
  解析 client_email/private_key/project_id；文件增减按目录 mtime 定期
  重扫（Python 口径为进程内发现，逐项对齐后在偏差节登记）。
- 铸币：JWT RS256 断言换 access_token——标准库 `crypto/rsa`＋
  `x/sign` 口径手写断言或 `golang.org/x/oauth2/google`，二选一在实现
  单定；产出 token 与 Python `cryptography` 路径等价（同端点、同
  scope、同断言字段）。
- 缓存：进程内 map（client_email → token/expire），`sync.Mutex`＋逐 SA
  singleflight 铸币（对应 Python 逐 SA 锁）；TTL 55 分钟、剩余 >120s
  命中、401 按 token 值失效（不按 email 误删新 token）——逐项对齐
  drive_auth 头注口径。
- 选号：affinity 键稳定哈希选号（同亲和键同 SA）＋无亲和时随机选号；
  **轮询/选号加随机抖动**（反风控亲定纪律，drive_changes 的 ±20%
  抖动同源）；配额类失败（403/429 quota）记逐 SA 冷却，冷却中跳过、
  全冷却时仍发（与 keypool「冷却不是锁死」同口径）。
- premint：worker 启动钩子——延迟（默认 60s）后以有界并发（默认 2）＋
  SA 间错峰（默认 180s 总窗）铸满缓存；失败只记日志不挡启动。
- 安全口径：SA 私钥与 token 绝不进日志（只记 sa_log_id 脱敏标识，
  与 Python 同口径）；凭据原文不落盘、不进规格与 PR 描述。

### 3.3 D-1 挂账的最终处置

| 挂账项 | 处置 |
|---|---|
| Drive（SA 池）resolve | S0 落地后结案：probe/variantprobe/scanner 的 drive 目标补 Bearer 头与 resolve 接线（S0 收尾小片） |
| Pan115 resolve | 改记**不搬（供给下线）**：生产无 115 挂载，deferred 分支永不触发；Go probe 的 deferred 代码保留无害（E4） |
| yun139 resolve | **继续挂账但缩减**：生产 storage_mounts 只有 rclone 两条、无 yun139 直挂来源，deferred 无损放回口径不变；待真有 yun139 来源接入时另立小片，不阻塞第 4 步收口 |


### 3.4 S0 实现回填（2026-11-30，草稿 PR 阶段）

落地清单（包路径以 aetrix-go 仓库为准）：

- E1 `internal/driveauth`：SA 发现兜底链、JWT RS256 铸币（标准库
  手写，与 Python cryptography 产物互通）、单套令牌缓存（3300s/
  余量 120s、per-SA 铸币锁）、亲和（90+U(0,30)s、4096 条满清、
  亲和 SA 冷却中作废改选）、配额冷却（600+U(0,300)s、配额标记集
  与 `_is_quota_failure` 逐项对齐）、个人盘 OAuth、Drive API 客户
  端（`_api_get` 重试/退避/错误分类、x/time/rate 限流）。
- E2 premint：`Pool.Premint`（errgroup 有界并发）＋
  `StartPremintHook`（worker 启动钩子：延迟 60s、错峰 180s、
  max_workers=2，env 口径同 Python 钩子）。
- E6 `internal/fernet`＋`internal/mountcreds`：Fernet 按公开规范
  自实现（与 Python cryptography 双向互通已验）；fernet-v1/kek-v1
  双格式读、双格式写（key_id 给定走 KEK、否则 fernet），前缀严格
  分发不回落；KEK 文件 lstat fail-closed（符号链接/非 0600 拒）。
- C3 `internal/metasources`：七源适配＋按字段先到先得合并引擎
  （跳过原因文案、MAX_SOURCES=7、40s 预算、熔断自喂口径、原名
  接力与 IMDb 接力双桥、bangumi 演员附挂）＋KeyPool/RateGate。
- C4 `internal/workers/tmdb` 补齐：归一化全管线（繁简映射表自
  cedar zh_t2s/zh_s2t 机械生成）、搜索候选/Tier 打分、语言回退
  链、BatchSearch/BatchDetails（errgroup SetLimit(8)）。
- C5 `internal/workers/altmeta`：豆瓣网页腿（subject_suggest）＋
  Bangumi 搜索/角色；豆瓣 Frodo 线按用户 2026-11-30 定版不移植
  网络实现（D-S0-6）。
- probe 结案接线：probe 工人新增 Drive provider（list/resolve/
  play target + Bearer 头），StrmPlayTarget 三处调用点统一附
  Drive 头（D-3），variantprobe 同步；cmd/worker 已注入共享池
  与 premint 钩子（独立小连接池读配置）。只改 Go 侧，未动生产。

生产核实两项（2026-11-30 只读实查）：

- §9 未知 1（premint 落点）**已结案**：Python 现行三进程拓扑下
  sa_premint 实际不在任何进程运行——background_tasks 只在
  monolith 上下文注册它，生产 aetrix-api（ROLE=api）/aetrix-worker
  （ROLE=worker，注册表不含 premint）/aetrix-ea（不走注册表）三
  容器日志 grep「SA token 预铸」「sa_premint」均为 0 条。Go 侧以
  worker 启动钩子落地＝恢复设计意图（偏差 D-S0-1）。切换时注意：
  这会新增一轮启动后 60s 的 100 SA 预铸流量（此前实际为零）。
- §9 未知 2（drive_cred 活行）**已结案**：生产 DB 实查
  mount_credentials 总行数 0、user_storage_bindings 总行数 0。
  E3「不搬」成立；E6 兼容层在生产零行可读，对拍靠合成样本
  （双向互通已验），风险可控。

对拍结果（tools/workers-parity/，2026-11-30 测试机 muse 实跑）：

- s0driveauth：9 个事件（亲和命中/轮换/冷却登记/冷却避让/401
  失效后亲和作废改选/过期重铸/premint 汇总）逐项全等。
- s0metaengine：5 组多源 Hit 合并（中文优先/按序/external_ids
  setdefault 跳空/本地化字段限定/空命中）逐字段全等。
- s0mountcreds：3 明文 × 2 格式，两侧互开双向全等。

基准（同机同数据，2026-11-30）：

- 引擎合并 ×10000：Python 0.022s（2.2µs/次）；Go 1.29µs/次
  （777B/次、11 allocs）——Go 约 1.7×。
- premint 100 SA（并发 2、本机假端点）：Python 14.62s；Go
  13.28s（瓶颈为 RSA-2048 签名本身，两侧同量级，Go 约快 9%）。
- premint 30 SA 进程峰值 RSS：Python 52.0MB；Go 10.6MB（约 1/5）。

强化小阶段（§6 S0）：铸币 singleflight 已随 per-SA 铸币锁落地
（与 Python per-SA 锁同形态、粒度更细的写回复查已含）；affinity
命中/新建以结构化日志计数代偿，指标导出挂 S2 接线时补，不在本
片另造指标体系。

S0 偏差清单：

- D-S0-1 premint 生产无落点（口径差）：现象与证据见上「生产
  核实两项」。影响面：Go worker 上线即恢复预铸（此前实际未跑）。
  处置：接受（恢复设计意图）；结案条件：切换后首轮 premint 日志
  计数与 SA 总数对上。
- D-S0-2 SA 发现重扫口径：Go 发现结果在 Pool 生命周期内缓存
  （与 Python drive_changes 首次成功后永久缓存同口径）；运行中
  新增 SA 文件需重启进程才可见，两侧一致。处置：接受，无结案项。
- D-S0-3 Drive API 限流形态：Go 用官方 x/time/rate 令牌桶，不
  复刻 Python ApiRateLimiter 的 acquire 等待抖动。影响面：请求
  间隔分布形态不同（总量口径一致）。处置：接受；结案条件：S4
  扫描接线后以真实配额事件复核无异常突刺。
- D-S0-4 `_api_get` 重试计数载体：Python 用线程本地计数器，Go
  改为返回值传递。终态与重试次数一致，状态不跨调用泄漏。处置：
  接受（结构差异、行为等价），无结案项。
- D-S0-5 drive_error_events 观测行不移植：Python `_api_get` 对
  403/429 写 DB 观测行，Go 侧只记结构化日志。影响面：该观测表
  在 Go 接管 Drive API 流量后停增。处置：接受；结案条件：S2/S4
  接线时如仍需该观测再补写口。
- D-S0-6 豆瓣 Frodo 不移植网络实现：用户 2026-11-30 定版全量
  换 TMDB。Go metasources 的 douban 源 Frodo 兜底为
  DisabledFrodo（恒未命中、不发请求），FrodoSearcher 接口保留。
  影响面：豆瓣源只剩网页腿命中能力（与 Frodo 钥匙已失效的现状
  一致）。处置：接受；结案条件：无（定版口径）。
- D-S0-7 list_dir 列举缓存口径：Python RemoteMount 列举缓存跨
  实例 TTL 共享，Go DriveMount 只做实例内缓存（与 workers-spec
  D-5 同类）。终态一致，仅上游列举请求数差异。处置：接受；
  结案条件：S4 scanner 接线时统一评估跨实例缓存。
- D-S0-8 metasources 细节口径两则：①引擎 RateGate 逐字保留
  Python「每次新建、恒不等」形态（真实限速在各源请求层），不
  「顺手修好」；②Go httpJSON 的 SourceError 文案与 Python 不逐
  字一致——错误文案非契约，对拍只比结构化字段。处置：接受，
  无结案项。

## 4. Go 侧设计要点（逐簇，只写与 Python 形态不同处）

- **scanner（A1）**：遍历按来源分片扇出（errgroup＋SetLimit，Limit 按
  挂载串行化口径折算：同挂载的 list_dir 并发 = 1，其余来源并行）；
  list_dir 走进程内缓存＋singleflight（对应 Python 的目录缓存＋mounts
  公共通道的缓存/单飞/限流四件套，口径逐项对齐）；解析/指纹/落库三段
  用 channel 流水（背压），写库批量短事务（对应 Python「IO 在写事务
  之外、单条短事务」口径，按组批提交）；ffprobe/mediainfo 子进程带
  context 超时（L-045 头窗口径随 probe 已迁实现共用，不另写一套）。
- **scan_queue（A2）**：Redis 三键就是现成跨进程契约——Go 消费者
  BLMOVE 同口径接管，API 侧 Python 入队桥在 S4 期间不变（第 5 步再议
  入队侧）；进程内调度改为「每任务一个 goroutine＋per-mount 信号量＋
  全局信号量（默认 2）」，进度快照写回同一口径（管理端读面不变）。
- **watcher 族（A4/A5/A6）**：fs_watcher 用 `fsnotify` 替代 watchdog
  （防抖/合并窗口/大树降级口径逐项照搬）；change_watcher 的列举走
  provider list_dir 扇出＋ModTime 窗口过滤，不再 shell 出 `find`；
  drive_changes 的 parents walk 用带缓存的并发解析（同轮内同 parent
  只查一次），轮询抖动保留（反风控）。
- **enrich（C1/C2）**：直接套第 3 步框架——组认领 = 按父级整组
  SKIP LOCKED（认领 SQL 口径逐项对齐 `_claim_batch`/`_claim_group_atomic`，
  含租约列与 claim token 校验）；每组一个 context（组内共享目录/NFO
  上下文，对应 `_ScanContext`）；TMDB 批量计划保留（batch 先行、逐条
  兜底）；janitor 环拆成框架内的一个低频 Runner（各巡检按轮次模数
  触发，口径照 `_janitor_loop`）；夜间窗口/封禁降级等配置热读走
  sysconfig（第 3 步已有 sysconfig 包）。
- **metasources（C3–C5）**：在第 3 步共享包上扩：keypool 语义（轮换
  起点、逐 key 冷却、全冷却仍发）用 `sync.Mutex`＋`x/time/rate` 逐 key
  桶实现；引擎合并是纯函数（按字段先到先得＋external_ids 并集＋中文
  优先），天然可对拍；熔断器进程内状态、重启重置，与 Python 同口径。
- **凭据（E1）**：见 §3.2。

## 5. 切片顺序与理由（先稳妥后核心）

| 片 | 内容 | 前置 | 理由 |
|---|---|---|---|
| S0 | 凭据地基：driveauth 包（E1＋E2 premint 钩子＋E6 读取兼容）＋ metasources 共享层补齐（C3 引擎口径、C4 batch、C5 豆瓣详情）＋ probe/variantprobe 的 drive 接线结案 D-1/D-2/D-3 | 无 | 无 DB 写面、消费者明确、对拍面最小；解锁 S1/S2/S4 三片，是全步地基 |
| S1 | drive_changes（A6） | S0 | 状态只有 page token 水位、产出只是定向扫描入队（扫描本体仍在 Python），是真扫描链上风险最低的一环；先把「增量发现→入队」契约钉死 |
| S2 | enrich 族（C1＋C2＋C6，C3/C4/C5 接线） | S0 | 状态载体是现成队列（SKIP LOCKED 与第 3 步框架同构）、与 scanner 靠 enrich_status 解耦（SCAN_LAYERED 已分层）；对拍总门可独立验；体量最大但边界最干净，用户最在意的识别口径在此 |
| S3 | 触发与日级件：auto_scan（A3）、change_watcher（A5）、fs_watcher（A4）、dynamic_library（D1）、merge_versions（B1） | S1（入队契约已钉）、S2（D1 用 C4） | 全是「产出 = 入队/成员表」的轻件；scanner 本体搬迁前先把入队方换完，S4 切换时入队口只剩管理端一路 |
| S4 | scanner 压轴：scanner 本体（A1）＋scan_queue 消费（A2）＋启动三件套易主（A7）＋targeted 模式（A8 本体） | S1、S2、S3 | 全站写入面最大、与 probe/enrich/图片/通知四方耦合、进程拓扑变化（Go worker 成为 scan owner）；等入队方与下游都稳了再动，对拍总门在此片验收 |
| 不搬 | E3（用户凭据维护）、E4（115 镜像/sidecar）、A8 的 BYOS 选源层 | — | 功能已下线/无生产调用，随第 7 步下线 |
| 另定 | E5 transfer_variant | — | 只盘点，时机随第 5 步衔接由 parent 另定 |

- 每片验收红线：对拍总门对应部分全等（§6）＋基准不低于 Python＋
  回滚演练（关 Go 开关、恢复 Python 侧闸）做完才算切换完成，照第 3 步
  §5 先例。
- 冻结纪律：第 4 步开工即冻结上述 Python 文件的新功能（只修 P0/P1 且
  两边同步），冻结点清单 = inventory.md §6 第 4 步行。

### 5.1 S1 实现回填（2026-11-30，草稿 PR 阶段，未切换）

实现形态（internal/workers/drivechanges，独立 Runner＋开关
GO_WORKER_DRIVE_CHANGES_ENABLED 默认关，cmd/worker 注册）：

- 逐盘轮询与 poll_once 一一对应：page token 存 SystemConfig
  （键 drive_changes_page_token_<drive_id>、新行描述与 Python 同
  文案）；间隔 DRIVE_CHANGES_INTERVAL（默认 300s、下限 60s）＋
  ±20% 抖动（DRIVE_CHANGES_JITTER_RATIO，钳 [0,0.5]）；dead 盘
  退避 DRIVE_CHANGES_DEAD_RETRY_SEC（默认 86400、下限 3600，
  进程内集合）；守护循环复刻 start() 的启动门（无 SA 文件或
  无盘则不轮询）与首轮 60s 延时；轮末 chase_run 记录＋
  drive_changes_heartbeat 心跳与 Python 同键同形。
- 凭据只走 S0 的 driveauth 池（与 probe 共用同一池实例）：
  TokenForDrive 取盘令牌、APIGet 调 changes/startPageToken 与
  files/get；404/410 以 NotFoundError/PageTokenExpiredError
  分型处理，与 Python 的 DriveNotFoundError /
  PageTokenExpiredError 分支逐项对应；页护栏（1000 页 /
  20000 条 / pageToken 卡住）同阈值同语义。
- 映射口径逐项对齐 map_changes_to_libraries：库来源行（新表
  library_sources 优先、无行回落 derive_source_rows 的旧派生，
  含全角逗号与 subpath 挂载去重）→ drive 前缀（mount 的
  rclone:/drive: 两种指向）与 FUSE 前缀（历史常量打底＋启用
  挂载的 fuse_mount_point 派生、路径本身最长命中）；removed/
  trashed 只走软删（可见条目、仅 movie/episode 标 deleted_at，
  回数按「最后一次赋值」口径进 stats.removed_marked，与 Python
  的赋值非累加一致）；chase_run.error 无错时存空串（非 NULL，
  对拍实查对齐）。
- 入队走 Redis 桥 scan_queue_redis 契约（三键逐字对齐：
  aetrix:scan:queue / aetrix:scan:processing /
  aetrix:scan:dedup；SADD 去重 → RPUSH 载荷 → EXPIRE 3600）。
  说明：Python 侧 enqueue_targeted 是 worker 进程内入队、
  不是 Redis 桥；桥是 API 进程 enqueue() 的现成跨进程契约，
  Go 独立进程只能走桥。drive_changes 本体没有前台活跃/扫描中
  让路逻辑（实查无），Go 侧同口径不让路；Python 的
  DRIVE_CHANGES_ENABLED 总闸由框架开关替代（pollOnce 内不
  再重复判）。
- 强化（§6 S1 项）：parents walk 改 errgroup 并发（SetLimit
  ＝DRIVE_CHANGES_PARENT_CONCURRENCY，默认 8、钳 [1,32]），
  共享 parentCache（同祖先只查一次、只缓存成功，与 Python 的
  每盘缓存语义一致），产出集合与串行全等（对拍钉死）。
- driveauth 补了 DiscoverDrives（rclone.conf 的 drive 段 →
  盘集合，team_drive 优先、否则 myDrive:<remote>；解析器复用
  driveauth 既有 rclone.conf 解析，全仓只此一份）；
  workers 框架 RedisMini 补 SADD/RPUSH/EXPIRE 三原语。

对拍（tools/workers-parity/drivechanges，假 Drive＋假 Redis＋
双夹具库，7 盘 2 轮：多页拉取、文件夹/视频/非视频/盘外文件、
初始化、404 标 dead 次轮跳过、410 恢复、软删、FUSE 与 mount
双来源、来源行停用剔除、派生回落）：PARITY OK——两轮 stats
五键（轮 1：drives 7/changes 14/libraries 6/errors 1/
removed_marked 0；轮 2：7/2/2/0/0）、page token 终态 7 盘、
心跳、chase_run 两行、软删集 {101,103,104}、入队集合（按
D-S1-2 口径）逐项全等。

基准（单轮 1 万条变化集，100 目录 ×100 文件、10 页；同种子
两侧各一轮，stats 全等）：

| 口径 | Python | Go | 备注 |
|---|---|---|---|
| 默认 QPS 8/s | 14.55s / 140.4MB | 14.69s / 20.2MB | 112 个请求被两侧共享的同一限流器钉住，耗时打平；内存约 1/7 |
| drive_api_qps=200 | 6.66s / 141.5MB | 5.26s / 20.6MB | 抬掉限流后 Go 快约 1.27×（并发 walk）；内存仍约 1/7 |

耗时为整进程墙钟（含 Python 解释器与导入开销）；内存为
/usr/bin/time -v 的最大 RSS。

偏差清单：

- D-S1-1：桥载荷在现行四键之外多带 limit_prefixes（排序后
  的前缀集）与 targeted:true。现行 Python 消费者只读
  library_id/trigger/force_full、未知键忽略，效果＝整库增量
  扫（与 Python 侧 enqueue_targeted 不可用时的回落口径
  相同）。结案条件：S4 消费者接线读 limit_prefixes 后恢复
  定向。
- D-S1-2：同轮内同一库被多个盘触发时，桥 dedup 只保首个
  载荷，后续盘的前缀集不单独成载荷（现行消费者整库扫覆盖，
  无实际漏扫；Python 进程内队列是逐次合并范围）。结案
  条件：S4 消费侧做范围合并，或生产侧改轮末聚合后复核。
- D-S1-3：入队失败口径——Python 进程内路径只有
  enqueue_targeted 抛异常才回 False（其返回值被
  _trigger_scan 忽略，实查）；Go 桥把 Redis 推送异常按入队
  失败处理（回 false → 本轮不推进 token，下轮重拉）。差异
  只发生在 Redis 故障时，Go 侧更保守（重试而非丢变化），
  与 _trigger_scan 的文档口径一致。
- D-S1-4：心跳 last_poll_at 用 RFC3339Nano（Python 为
  isoformat），管理端按 ISO 时间解析，语义等价仅外观差。

切换命令清单（§7 第 7 项实查结论：停法现成，不需要 cedar
改动）：

1. 停 Python：生产 `.env` 加 `DRIVE_CHANGES_ENABLED=0`，
   重建 aetrix-worker（background_tasks.py 调
   drive_changes.start()，ENABLED 在模块导入时读 env，
   =0 即不起线程；轮询中的一轮跑完为止，无在途状态外泄）。
2. 开 Go：`.env.go-worker` 加
   `GO_WORKER_DRIVE_CHANGES_ENABLED=1`，用新镜像重建
   aetrix-go-worker（docker build -f deploy/Dockerfile
   .worker 口径）。前置核对：go-worker 容器内
   /sa-accounts 与 /config/rclone/rclone.conf 与 Python
   worker 同源可达（probe 已在生产用同一 driveauth 池取
   令牌，属已验状态，切换时再抽查一次），且 REDIS_URL 在位
   （前台闸已在用）。
3. 回滚：反之（Go 开关置 0 重建 go-worker；Python 删
   DRIVE_CHANGES_ENABLED 行或置 1 重建 aetrix-worker）。
   page token 在同一 SystemConfig 键上双向兼容，回滚不丢
   水位。

### 5.2 S3 实现回填（2026-11-30，草稿 PR 阶段，未切换）

实现形态（五件各一个独立 Runner，开关 GO_WORKER_<NAME>_ENABLED
默认关，cmd/worker 注册；与 S1 共用 driveauth 池、tmdb 共享客户端
与 Redis 桥三键契约，未另立第二套）：

- A3 auto_scan（internal/workers/autoscan）：守护循环先等 60s 再
  tick；get_config/should_run_today/enqueue_all 逐项对齐 Python
  （含「先写 last_run 再入队、忙不回滚」的占位口径、远程归属按
  Library.node_id→RemoteServer 存在性判定）。判忙跨进程等价见
  D-S3-10。入队走 Redis 桥整库四键载荷（D-S3-1）。
- A4 fs_watcher（internal/workers/fswatcher）：原生 inotify
  （标准库 syscall，无第三方依赖）替代 watchdog；事件防抖
  1.0s/最小间隔 60s/单轮最多 8 次触发、15 分钟对账同步、
  FUSE 与网络文件系统按 /proc/self/mountinfo 的 fstype 判定降级、
  子目录上限（FS_WATCH_MAX_SUBDIRS，缺省 2000）降级——全部按
  Python 代码逐字复刻（含 drain 超额弹出即丢弃，D-S3-2）。
  强化（§6 S3）：pending/last_trigger/coalesce 记账全在进程内，
  零 DB 读写；状态面 Status() 与 watcher_status() 同形。
- A5 change_watcher（internal/workers/changewatcher）：轮询守护
  ＋PG advisory lock 20261010 单例（专属连接持有）；本地 find
  （超时回退单层 scandir）、RC（operations/list＋heal_fs）、
  Drive（合并枚举 walk_media_merged、fid 缓存、分页护栏与
  drivechanges 同常量）三提供者；快照 diff 与源状态机逐字对齐。
  chase_run/chase_new_last_check/last_found 同键同形落库。
- B1 merge_versions（internal/workers/mergeversions）：五段
  （严格/宽松/宽松修复/按季折叠/单集版本）逐段独立事务口径与
  Python 一致；配置走 series_merge_config 同口径（布尔键 env
  覆盖 DB、其余 DB>env>缺省的反直觉顺序按代码复刻）；心跳
  worker:heartbeat:merge_versions 与 Python 同键。强化：Python
  的同进程 nudge() 跨进程无等价，改用 Redis processing 队列
  >0→0 边沿触发 Wake()（D-S3-5）。
- D1 dynamic_library（internal/workers/dynamiclibrary）：调度
  tick（到期序 LIMIT 20）＋claim 租约 30 分钟＋原子换代；
  normalize_rule 全部校验文案逐字复刻（会落 last_refresh_error
  对拍）；compute_members 的身份门/facets 双分支/派生来源与
  分辨率/按身份去重逐项对齐。时间口径全程本地 naive（同
  Python datetime.now() 落 TIMESTAMP 的墙钟语义）。
- 共享地基：libsrc（库/来源行/挂载解析、resolve_excluded 含
  legacy 迁移、SelfNodeID）、dedupcache（items_dedup_version
  bump，与 Python 同键同文案）、filenamemeta（filename_meta
  模式表逐字移植）、RedisMini.LLen、RedisBridge
  .PushScanRequestWhole（整库四键载荷）。

对拍（tools/workers-parity/{autoscan,fswatcher,changewatcher,
mergeversions,dynamiclibrary}/rerun.sh，2026-11-30 muse 实跑）：

- autoscan：三场景（到期首轮/同日复跑/忙占位）入队集合与
  last_run 终态全等，PARITY OK。
- fswatcher：真 inotify 端到端，两侧 captures/watched/degraded
  /triggers 全等，PARITY OK（事件原始计数不比，见夹具 README）。
- changewatcher：本地＋假 RC＋假 Drive 两轮，captures 与 chase
  三表终态全等，PARITY OK。
- mergeversions：五场景一轮，返回值（groups=1, merged=5）与
  全部条目终态全等，PARITY OK。对拍抓到并已修复两处 Go 侧
  偏差：宽松守卫 b 的年份完整性判定误用去重集（应为有年份
  成员数）、新建季行缺 ORM 客户端默认值（enrich_status=
  'pending'、is_hidden=false）。
- dynamiclibrary：成员表与刷新终态全等（含榜单不可用的失败
  路径与 claim 租约保留），PARITY OK。

基准（2026-11-30 muse，pg-repro 同机；方法见各夹具 bench.sh）：

- A5 单轮全库列举（RC 1000 文件＋Drive 500 文件＋本地 200
  文件，基线轮）：Python _check_once 6,675 ms vs Go CheckOnce 5,846 ms（listed=1700 两侧一致，单轮基线；耗时由假服务 HTTP 往返与 1700 行快照落库主导，Go 快约 13%）。
- D1 单库刷新（7 条候选小库，固定开销口径）：Python refresh_library 平均 21.4 ms vs Go Tick 平均约 4 ms（各 5 轮；小库固定开销口径，Go 快约 5 倍）。
- 其余三件为调度/事件件，按 §6 只验不劣化（对拍轮次耗时同
  量级，无单独基准）。

切换清单（parent 执行，本单不动 cedar、不动生产）：

- B1 停法现成：Python 侧 MERGE_VERSIONS_ENABLED=0 ＋ Go 侧
  GO_WORKER_MERGE_VERSIONS_ENABLED=1。
  注意：MERGE_VERSIONS_ENABLED 是 Python 与 Go 共读的模块级开关，
  只在 portal `.env` 写 0 会同时关掉 Go 的 merge_versions（Go 的
  mergeversions.Runner 在 Run 入口也读它，默认开）。正确做法是
  `.env` 写 0（停 Python）＋`.env.go-worker` 追加
  MERGE_VERSIONS_ENABLED=1 覆盖（env_file 后加载者胜出，仅 Go
  容器见效；Python worker 只读 `.env`，仍见 0）。实证：2026-11-30
  收口切换首轮 Go 侧日志报「版本合并工人已被
  MERGE_VERSIONS_ENABLED 关闭」，覆盖后 merge_versions rounds=2，
  Python 侧「多版本合并已禁用」仍在位。
- A3/A4/A5/D1 需 §7 新闸（#4 AUTO_SCAN_IN_SCHEDULER、#5
  CHASE_NEW_IN_SCHEDULER、#6 FS_WATCHER_IN_SCHEDULER、#9
  DYNAMIC_LIBRARY_IN_SCHEDULER）落地后，再 Python 关闸＋Go 开
  GO_WORKER_AUTO_SCAN_ENABLED / GO_WORKER_FS_WATCHER_ENABLED /
  GO_WORKER_CHANGE_WATCHER_ENABLED / GO_WORKER_DYNAMIC_LIBRARY
  _ENABLED。注意 A5 与 S1 的关系：Go chase 的远程 Drive 快照
  在 drive_changes 运行时跳过（同进程 Running() 注入），切换
  A5 时应与 S1 的 Go drive_changes 同进程部署。

偏差清单（D-S3-*）：

- D-S3-1 入队通道差异（A3/A4/A5）：Python worker 角色走进程内
  队列（同库重复入队在进程内合并），Go 跨进程走 Redis 桥
  （dedup 集占位、整库四键/定向扩展键载荷）。与 D-S1-1/D-S1-2
  同源：现行 Python 消费者忽略 limit_prefixes/targeted 扩展
  键、整库增量扫，无实际漏扫；S4 Go 消费者按桥契约接线后
  结案。处置：接受。
- D-S3-2 A4 drain 超额丢弃：到期 pending 超过 8 个时，Python
  代码把全部到期项弹出、只触发前 8 个（与本模块 docstring
  「下轮补发」矛盾），Go 按代码复刻。处置：接受（按代码）。
- D-S3-3 A5 Pan115 提供者未移植：mount_type=pan115 与未知
  类型在 Go 侧按构造失败跳过（Python 是走 list_dir BFS 的
  远程提供者）。生产 115 已下线、无此挂载；如恢复 115 供给
  需另立小片。处置：接受。
- D-S3-4 D1 facets 回填副作用未移植：Python ensure_ready 在
  水位不足时会顺带跑一轮 facets 回填（预算
  ITEM_FACETS_FILTER_BUDGET）；Go 只做 ready 判定与两分支
  条件（Python 自注两分支结果等价）。回填本体属 scanner/
  facets 线，随 S4 结案。处置：接受。
- D-S3-5 B1 nudge 跨进程等价（强化）：见上 B1 条。最坏退化
  为日级间隔轮询，与 Python 跨进程部署形态（nudge 本就只在
  同进程有效）一致。处置：接受。
- D-S3-6 无序查询确定性化（B1/D1）：Python 若干查询无
  ORDER BY（宽松修复孪生表 setdefault 首个、单集版本分组与
  孤儿回收顺序），Go 一律加 ORDER BY id。链式孤儿等顺序
  敏感场景的单次运行结果可能与 Python 某次运行不同（Python
  本身运行间亦不确定）；种子对拍全等。处置：接受。
- D-S3-7 A5 Drive 合并枚举顺序：Python 4 线程并行、Go 顺序
  BFS；产出经 (rel, file_id) 分组排序后确定性一致，仅同
  (rel, file_id) 重复条目的 setdefault 先到者在极端情况下
  可能不同。处置：接受。
- D-S3-8 D1 规则 JSON 损坏错误文本：parse_rule 对损坏 JSON
  的报错文本 Go 与 Python 天然不同（会落 last_refresh_error
  的具体字面），状态流（failed＋保留旧成员＋next 按租约）一
  致；夹具只比状态流不比该文本。处置：接受。
- D-S3-9 A5 列举 TTL 缓存未移植：Python mounts 有
  MOUNT_LIST_CACHE_SECONDS（缺省 30s）共享列举缓存，Go 每
  次实时列举——追新发现可能比 Python 早 ≤30s，仅时效差异、
  终态集合一致。对拍时 Python 侧置 0 后全等。处置：接受。
- D-S3-10 A3 判忙口径：Python snapshot() 读同进程扫描队列；
  Go 读 Redis 桥 queue＋processing 长度。S4 切换后桥即唯一
  队列、口径收敛；切换前 Go 判忙只对桥内请求可见（与 Python
  API 角色同口径）。处置：接受，S4 结案。


### 5.3 S2 实现回填（2026-11-30，草稿 PR 阶段，未切换）

实现形态（internal/workers/enrich，独立 Runner＋开关
GO_WORKER_ENRICH_ENABLED 默认关，cmd/worker 注册；盘点对照表
tools/workers-parity/enrich/INVENTORY.md，约 60 条 Python 语义逐项
落点）：

- 工人形态照第 3 步框架与 Go 最佳方案定版：认领走组快照＋
  FOR UPDATE SKIP LOCKED 原子认领（claim.go）；抓取三段
  （pre/post/写库）以 errgroup 式 FanOut＋SetLimit 有界并发，
  组间并发组内串行；每任务 context；失败退避逐字对齐 Python
  的无抖动 60s×2^(n-1)（本包专用，不用框架带抖动 backoff，
  见 D-S2-5）；panic 在任务粒度 recover 隔离；slog 结构化日志。
- 双队列（identify/fill 谓词与 enrich_queues.queue_filter 逐字
  对齐，fill＝identify 反面）＋两段写库（identify 段落绑定回
  pending、fill 段补资料置终态）＋经典单段模式（两开关全关时
  回落，含 stage 回填口径）；纯继承/阴性继承、绑定复核门、
  豆瓣 rich 兜底＋封禁降级、多源 guarded collect、altmeta 轻量
  兜底、NFO/side 信息、季海报、奇偶归一、字段级完整度回填
  （Step5 口径，块只在 series/movie 分支内）均已落地。
- janitor 环全量：租约回收、suppress_flood、none/failed 定时
  回捞、parity/fake_done/merged_pending/dirty_done 巡检、
  field_refill_recovery、image_backlog（播放信号门）、
  blurhash 补算；轮次口径（%30 / %1440）与 Python
  _janitor_loop 一致。RunOnce＝startup 恢复＋排空（上限 10 轮）
  ＋图片队列排空＋JanitorRound(1440)，供对拍与一次性触发。
- metasources 的 apply_to_item 落库在本批补齐
  （internal/metasources/apply.go：ApplyToItem＋
  OverrideDoubanRate）。S0 两笔挂账已接线：①豆瓣源 rate 以
  豆瓣客户端 MinInterval 覆盖默认间隔（collectMultisource 内
  SnapshotFromConfig 后调用 OverrideDoubanRate）；②driveauth
  Pool 新增 affinity 命中/未命中原子计数与 AffinityStats()
  导出（命中率可观测）。
- 图片线复用已迁实现：落盘走本包 imagestore（内容寻址＋
  WebP 转换共用 webpbackfill.ToWebPBytes；blurhash 共用
  episodestill 实现）；下载带出站守卫（对齐
  outbound_http.verify_outbound_url：协议/userinfo/解析 IP
  全公网才放行、重定向逐跳复验，上限 5 跳）——此守卫在对拍中
  补齐（Go 侧原缺失，属横切口径对齐）。prewarm 开关位置对齐
  Python：本体不查开关、抓取侧调用点（prewarm_images 等价点）
  查 EMBY_IMAGE_PREWARM、janitor 补下载巡检直调。
- 对拍中发现并修复的 Go 侧真 bug（均先红后绿、由夹具终态
  差异抓出）：组认领 ORDER BY 裸常量 0 被 PG 拒（快照查询
  整体失效、认领恒空）；BindingRejectReason 把数字型 TMDB id
  误判 details_not_found（搜索命中全被复核门拒）；
  backdrop_image_url 列名两处误写 backdrop_url（巡检 SQL
  报错＋背景图永不落盘）；SaveItem 跳过写回条件按 sets 长度
  误判（单集单脏列时整行被跳过，剧照落盘不回写）；
  图片队列非阻塞信号量满员丢任务（改无界队列，见 D-S2-11）。

对拍与基准（tools/workers-parity/enrich，假 TMDB 18741／假
豆瓣 18742，两侧同种子同假上游）：

- 对拍：26 条种子覆盖识别/继承/阴性继承/NFO/季海报/补资料/
  回填/豆瓣兜底/封禁重排/锁定/解绑填/崩溃恢复＋janitor 五
  巡检族，两侧排空＋一轮全量巡检后终态逐字段全等
  （items 26、people 9、stage 记录 9；归一化：时间戳只验
  set/null、本地图路径→LOCAL、blur→set/null、last_error→
  set/null、external_ids 按 JSON 比）。**PARITY OK**。
- 基准：300 条已绑定电影补资料队列排空——Python 18.70s／
  RSS 200,856KB，Go 1.56s／RSS 26,536KB（均含进程启动；
  Python 侧含解释器与导入约 2–3s）。Go 约 12× 快、内存约
  1/7.6，§6 红线（消化速度不低于 Python）达标。两侧均
  300/300 done。
- 外挂字幕一项夹具未触发：种子 10 的本地路径在两侧均无
  side 产出（streams 0＝0；生产条目为 mount:// 路径、
  scanfile-lite 覆盖挂载读）。ReplaceExternalSubtitles 的
  删/序号/默认轨口径已按 Python 逐项对齐并有 store 层
  单测覆盖，登记为夹具未覆盖项（§9 同步）。

偏差清单（D-S2，格式见 §8）：

- D-S2-1 组快照失效：Python 同进程靠 ORM 事件即时失效、
  跨进程靠 TTL；Go 无 ORM 事件，本包写路径显式调用
  InvalidateClaimGroups＋TTL 300s 兜底。跨进程口径与 Python
  一致，同进程即时性略弱。处置：接受（TTL 与 Python 同值）。
- D-S2-2 扫描让路 permit：Python 读 task_scheduler 扫描派发
  信号；Go 读第 3 步 foreground/scan 活跃标记等价实现。
  处置：接受，切换后观察让路行为。
- D-S2-3 Frodo 补资料字段：Go 侧 Frodo 按既定版禁用
  （DisabledFrodo），FRODO_FILL_FIELDS 恒空，与 Python 开关
  关时一致；开关开的形态不搬。处置：接受（既定口径）。
- D-S2-4 zh_aggregate 二次请求：apply_fill 的中文聚合补字段
  在 Go 侧消费 fetch 阶段已采集的 multisource fields（同
  白名单），不二次发请求。处置：接受（请求数更少、字段
  口径同）。
- D-S2-5 失败退避：Python 无抖动 60s×2^(n-1)；Go 本包专用
  同公式无抖动实现（不用框架带抖动 backoff）。逐值可对拍，
  非偏差性差异，登记备查。
- D-S2-6 drive_share 巡检（每 120 轮）：不在 S2 范围，
  janitor 只保留调用位，待供给侧切片接线。处置：挂账。
- D-S2-7 管理动作（retry_unmatched 等 API 触发面）：归第
  5/6 步，本批不实现。处置：挂账。
- D-S2-8 item_artwork 人工覆盖：读侧口径（第 2 步已迁），
  enrich 写路径不读。处置：登记不实现（与 Python 一致）。
- D-S2-9 flip 监控告警：Python 写 PG 事件；Go 以结构化
  日志＋计数等价，事件表写入归后续 API/审计面。处置：挂账。
- D-S2-10 scanfile-lite 范围：Go 侧 scanfile 只覆盖 enrich
  链需要的挂载读（side/NFO/字幕存在性与内容），不做全量
  扫描器文件枚举（归 S4）。处置：接受。
- D-S2-11 image_queue 等价形态（修订）：Python 进程内无界
  队列＋工作线程；Go 为大缓冲 channel＋溢出转投的无界队列
  ＋4 工作 goroutine，任务不丢弃（早先有界异步版会丢任务，
  对拍实证后已改）。ONCE 模式收尾排空、常驻模式持续消费。
  处置：接受（落盘结果一致）。
- D-S2-12 zh_aggregate 源本身未迁：多源集合不含中文聚合源
  （默认关口径下无差异）；源本体归 S3/S4 评估。处置：挂账。
- D-S2-13 pinyin 索引：多音字词组消歧与 Python pypinyin
  词组口径可有细差（单字口径一致）；sort_name 逐字对拍在
  夹具覆盖范围内一致。处置：接受，长尾差异靠生产抽查。
- D-S2-14 季海报 IO 位置：Python 在 apply 内拉季海报；Go
  写库阶段不碰网络，IO 内移到 fetch 阶段末（结果集合同，
  时序不同）。处置：接受（Go 最佳方案口径）。
- D-S2-15 绑定门现拉详情非瞬态错误：Python 抛异常整条走
  失败重试；Go 按「无证据放行」＋janitor 巡检兜底（避免假
  服务器/源站抖动把对绑定打成失败）。处置：接受，生产
  观察错绑率。
- D-S2-16 stage_stats Redis 发布跳过：Go noteStage 只有
  计数、无阶段耗时统计，payload 形状与 Python stage_stats()
  不同，宁可不发也不发错形状（框架有 Redis 客户端，缺的是
  耗时统计口径）。处置：挂账，待耗时统计口径统一后补。
- D-S2-17 挂载不可用重排触发面：scanfile-lite 下挂载不可用
  主要表现为 side/NFO 静默缺失，整条 mount 重排仅在错误
  冒泡到 fetch 顶层（文案匹配）时触发（与 D-S2-10 同源）。
  处置：接受。
- D-S2-18 Python 轻量兜底一处疑似 bug 的良性分歧：altmeta
  轻量兜底支在 tried 为真且 douban_hit 未 setdefault 时
  `if not result["douban_hit"]` 会 KeyError、被外层吞成
  ok=False 整条失败；Go 按 nil 检查继续走 Bangumi 兜底。
  处置：接受（Go 行为更接近设计意图，登记备查）。

切换命令清单（§7 闸门实查：enrich 的停法现成——
ENRICH_WORKER 开关在 monolith 与 worker 两上下文都读同一
env，本单不执行、待 parent 切换轮）：

1. 停 Python：生产 `.env` 把 `ENRICH_WORKER` 置 0（两上下文
   一并生效），重建 aetrix-worker（及承载 monolith 上下文的
   进程）。在途批次跑完为止；认领租约由 Go 侧 startup 的
   RecoverCrashed 按同口径回收，无状态外泄。
2. 开 Go：`.env.go-worker` 加 `GO_WORKER_ENRICH_ENABLED=1`，
   用新镜像重建 aetrix-go-worker。前置核对：TMDB/豆瓣配置
   （system_configs 与 env）与 Python worker 同源、图片目录
   EMBY_IMAGE_DIR 与 Python 同一挂载（落盘路径双向兼容）、
   EMBY_LOCALIZE_IMAGES 等图片开关两侧一致。
3. 回滚：反之（Go 开关置 0 重建 go-worker；Python
   ENRICH_WORKER 恢复 1 重建）。队列状态全在 emby_items
   认领列上、双向兼容，回滚不丢水位。

### 5.4 S4 实现回填（2026-11-30，草稿 PR 阶段，未切换）

实现形态（internal/scan 扫描器本体＋internal/workers/scanqueue
队列消费＋internal/workers/startupscan 启动三件套，cmd/worker
注册，两名新 Runner 开关默认关）：

- scanner 本体（internal/scan）：来源解析（新表 library_sources
  优先、无行回落旧 paths/mount_ids 派生，含 presets 收窄）→
  枚举（本机 filepath.WalkDir／挂载 provider WalkMedia，目录
  扇出＋传输变体目录与原盘结构目录剪枝）→ prepareBatch（解析、
  指纹/目录判定、IO 扇出 errgroup 有界并发：probe/侧图/NFO；
  TMDB 预取决策）→ emitBatch（claimBatchGUIDs 原子占位 →
  processOne → 目录状态/快照写回 → 整批一事务，唯一键冲突整批
  重走一次、死锁抖动重试 3 次）→ 清理段（快速路径／删除预算／
  可信度守卫／缺失宽限／软删＋到期回收或硬删）。分层模式
  （SCAN_LAYERED 默认开）下 NFO/TMDB 决策与应用整段推迟给
  enrich 工人，与 Python 的预取回收循环跳过 layered pending
  逐字对齐（nfoForWrite 门）。
- scan_queue 本体＋Redis 桥消费端（internal/workers/
  scanqueue，开关 GO_WORKER_SCANQUEUE_ENABLED 默认关）：
  BLMOVE(5s) 从 aetrix:scan:queue 消费到 processing，载荷坏/
  库不存在直接 ACK 跳过；入队时拍快照（SnapshotOf，targeted
  与 limit_prefixes 在此真正生效）；同库合并（QUEUED 并快照：
  整库超集、定向前缀并集、force_full 只升不降；RUNNING 登记
  pendingRescan 轮后补扫）；调度 FIFO＋全局并行
  EMBY_SCAN_MAX_PARALLEL（默认 2、钳 1–8）＋同挂载串行
  EMBY_SCAN_MOUNT_SERIAL（默认开）；ACK＝LREM processing 精确
  一条＋SREM dedup；进度 flusher 按 EMBY_SCAN_PROGRESS_FLUSH
  （默认 2s、下限 0.5s）写 Library.scan_progress（scan_progress
  的 PHASE_LABELS 与列集逐字对齐）；历史 EMBY_SCAN_QUEUE_
  HISTORY（默认 12、钳 0–50）。redismini 补 BLMove/LRem/
  LRange/SRem/SIsMember/LLen/RPopLPush 最小命令集。
- 启动维护三件套（internal/workers/startupscan，开关
  GO_WORKER_STARTUP_SCAN_ENABLED 默认关，Runner 只跑一轮）：
  reset_stale_scan_flags（无时间阈值全量复位 is_scanning，
  running 的库置 interrupted＋固定文案，构成 forced 集）→
  close_stale_scan_runs（SCAN_STALE_HOURS 默认 6h，forced 集
  不受阈值）→ resume_interrupted_scans（先 state_json 再
  stats 读 resume_scope，trigger="resume" 经 Redis 三键入
  队）。只搬扫描三件，maintenance 其余项不搬。
- A8 BYOS 定向扫描：只搬 targeted 模式本体（快照
  limit_prefixes/targeted＋前缀覆盖判定 prefixesCovered 带
  "/" 边界＋定向枚举根），绑盘选源层不搬（绑盘已下线）。

前置细盘结论（§9 未知项就此结案两条）：

- library_scan_presets：总开关 LIBRARY_SCAN_PRESETS_ENABLED
  默认关；preset 合法值 {movies, tvshows, mixed}；extensions
  与 VIDEO_EXTS 取交集只收窄；path_filters 先 JSON 数组解析、
  失败再逗号切；异常/无行/非法 preset 一律原样返回快照只记
  warning。Go 侧 presets.go 逐项对齐。
- scan_instrument/进度：PHASE_LABELS={enumerating: 枚举文件,
  processing: 处理条目, cleanup: 清理条目}；进度列集
  PROGRESS_COLUMN_KEYS 逐字对齐；Scanner.OnProgress 钩子在
  enumerating/首批后 processing/清理前 cleanup 三点触发，
  scanqueue flusher 落 Library.scan_progress。
- EA 与 scan 队列（逐行核实）：EA 不消费队列——全仓
  start_redis_consumer 只有 backend/worker.py 一个调用点；
  EA 启动维护写死 scan_owner=False。例外：EA 挂载的共享路由
  有两条请求触发入队（compat_routes 的 POST /Library/Refresh
  trigger="client"、nodes 的节点 scan trigger="node"），但
  scan_queue.enqueue 的 Redis 分流只认 AETRIX_ROLE=="api"，
  EA 角色下落进程内执行——Go 接管消费后 EA 仍是这两条路径
  的潜在第二执行体，收口需 cedar 改分流口径（见 D-S4-1）。

对拍（tools/workers-parity/scanner，pg-repro 双库＋双目录树，
ffmpeg 真视频/NFO/外挂字幕/strm/多集文件/无季剧集）：

- 三轮全过：首扫（条目 14/流 19/目录状态 4/scan_runs 2 逐项
  全等，含字段终态、指纹重算验、people、库级统计）→ 二扫
  （增量秒跳，unchanged 计数与目录 not_due 判定一致）→ 变异
  轮（删一文件＋改名一文件：软删/新增两侧一致、removed=1）。
- parse 对拍语料 118/118（gen_parse_corpus.py 同目录收存）。
- 对拍中修掉的移植真差（均已回改并复验）：季 guid 公式
  ItemGUID(series_guid+":S%02d")；目录指纹误用文件指纹（改
  _dir_fingerprint v2 配方）；分层 NFO/TMDB 推迟门；ORM 插入
  默认值（''/0）对 ClaimGUID/InsertItem 的影响；流
  frame_rate/level 的 varchar 原始串、language '' 与
  bit_rate 0 的落库口径；外挂字幕 stream_index 基准（Python
  会话 autoflush 可见性语义）；字幕语言标签的环视正则改代码
  边界检查（RE2 无环视）；emby_scan_runs 真实列名
  trigger_kind；emby_items 无 file_size 列（删除幻影字段）；
  目录状态双脏集（排期-only 写回不冲指纹）；SCAN_WORKERS
  未配置回落对齐 cpu_budget 公式（核数/2、封顶 16）；
  多集第二行 Parsed 用回填后的 p.Parsed（保年份）。

基准（3000 文件单库，muse 8 核，测时 load 25+ 多线争抢，
数字只作量级参考；整进程墙钟＋最大 RSS）：

| 场景 | Python | Go |
|---|---|---|
| 首扫 3000 文件 | 2:27.8 / 147MB | 2:37.1 / 57MB |
| 二扫（增量秒跳） | 2.41s / 123MB | 0.71s / 25MB |

首扫墙钟在重争抢下基本持平（ffprobe 进程开销主导），内存
约 2.6× 低；增量二扫 Go 快约 3.4×、内存约 1/5。红线（不低
于 Python）在内存与增量轮达成，首扫墙钟待空闲复测确认。

偏差清单：

- D-S1-1/D-S1-2 结案：S4 消费端已接线——入队快照读
  limit_prefixes/targeted 并真正限定枚举范围；同库合并做
  前缀并集与 force_full 只升，D-S1-2 的「后续盘前缀不单独
  成载荷」由消费侧合并覆盖。两条自本片起关闭。
- D-S4-1：EA 两条请求触发入队路径在 EA 角色下仍进程内执行
  （见细盘结论），Go 消费接管后存在双执行体窗口。处置：
  挂账——cedar 侧需把 enqueue 的 Redis 分流放宽到 EA 角色
  或给 EA 进程加同名闸，随 §7 闸门单处理；本片不改 cedar。
- D-S4-2：通知类钩子未移植：new_media_notify、TG proactive
  播报、_cover_autogen_after_scan 封面入队、scan feed、
  drive_share.note_new_file、_evict_gone_drive_files 缓存
  失效、merge_versions nudge。影响：Go 扫描不发入库通知、
  不预热封面队列；功能面（EA 读口/通知工人）不受影响。
  处置：接受为已知缺口，随第 5/6 步按需补齐。
- D-S4-3：Python re 与 RE2 的语义差：epMark 的 EP 分支
  (?!\\d) 用代码后检、resolution 用消费型边界近似（只取首
  命中，结果等价面已由语料覆盖）；\\d/\\s 的 Unicode 语义
  差异未逐项验。处置：接受＋语料兜底（118 条全过）。
- D-S4-4：pinyin.Initials 对多音字短语的读音可能与 Python
  pypinyin 不同（如「长津湖」的长），影响 sort_name 个别
  条目。处置：接受（S0 既定，与 D-S2-13 同一偏差；变基后共用 initials.go 的实现），对拍夹具样本内一致。
- D-S4-5：挂载行 load_mount 的 60s TTL 缓存 Go 侧未做，
  直查 DB。影响：每批多若干小查询。处置：接受。
- D-S4-6：explain_local_path_failure 的失败文案覆盖度与
  Python 不完全一致（仅影响 failed_roots 的可读性）。
  处置：接受。
- D-S4-7：图片 prewarm 未实现（EMBY_IMAGE_PREWARM 默认
  关；_set_image 只认已落盘文件）。处置：接受（默认关）。
- D-S4-8：指纹改名层为重构实现（同 size＋同解析身份 1:1
  匹配，版本签名回退为近似）。对拍变异轮两侧行为一致
  （本夹具改名因解析名变化未触发改名层，两侧同为删+增）。
  处置：接受，真实改名命中路径待生产灰度观察。
- D-S4-9：series_merge 开关 Go 侧只读 system_configs 键
  series_merge_enabled/series_merge_loose_enabled（键名与
  默认值已与 merge_versions_worker 核对一致），未读
  Python 的 env 覆盖层。处置：接受（生产未用 env 覆盖）。
- D-S4-10：scan_queue 的 cancel 与 API 读面
  （snapshot/live_payload）未移植，仍在 Python 进程（管理
  端队列面板读面）。处置：挂账第 6 步业务核心时一并处理；
  消费面已完整接管。
- D-S4-11：补扫死信（5 次）以「上一任务失败」计数近似
  Python 的派发失败计数。处置：接受。
- D-S4-12：进度 remote_lists/remote_reused/remote_last_at
  恒 0/null（挂载列举复用计数未埋点）；processed 以
  added+updated+unchanged 近似。处置：接受（展示面）。
- D-S4-13：快照 EntryCount 未知时写 0（Python 可为 NULL）；
  快照 Decision 不落库（表无此列，两侧同）。处置：接受。
- D-S4-14：定向枚举根 targetedLocalRoots 是对
  _targeted_walk_plan/_local_targeted_roots 的近似（前缀
  到目录边界的展开口径）。处置：接受，定向对拍待挂载侧
  夹具补强（本片夹具为本机源）。
- D-S4-15：_scan_has_metadata 的 NFO 判定 Go 侧按解析产物
  的 Plot 字段；Python 查 dict 的 "overview" 键而其解析
  产出键是 "plot"，疑似 Python 侧既有不一致。Go 按解析
  产物行事（更符合意图）。处置：登记备查，不改 Python。
- D-S4-16：stats 的 sources 多带 kind 字段（附加信息，
  Python 来源统计无此键；JSON 消费方忽略未知键）。
  处置：接受。
- 未覆盖：flat＋TMDB 在线对拍（夹具 TMDB 未配置，顶层
  TMDB/NFO 在线分支由单元测试代偿）；挂载源对拍（本机源
  夹具，挂载路径靠 S1 夹具与单元测试代偿）。

切换命令清单（§7 第 1/2/11 项；闸门本身是 cedar 改动，
先有闸再切换）：

1. 前置：cedar 闸门单落地（§7 表 #1 的
   SCAN_QUEUE_CONSUMER_IN_SCHEDULER 与 #2 的
   STARTUP_SCAN_TAKEOVER_IN_SCHEDULER，默认开）。
2. 停 Python：生产 `.env` 加
   `SCAN_QUEUE_CONSUMER_IN_SCHEDULER=0` 与
   `STARTUP_SCAN_TAKEOVER_IN_SCHEDULER=0`，重建
   aetrix-worker。API 侧 enqueue 桥不加闸、不改（三键契约
   不变，管理端手动扫描照常入队）。
3. 开 Go：`.env.go-worker` 加
   `GO_WORKER_SCANQUEUE_ENABLED=1` 与
   `GO_WORKER_STARTUP_SCAN_ENABLED=1`，用新镜像重建
   aetrix-go-worker。前置核对：REDIS_URL 在位（前台闸已在
   用）、go-worker 与 Python worker 连同一 DB/Redis。
4. 回滚：反之（Go 两开关置 0 重建 go-worker；Python 删两
   行闸 env 重建 aetrix-worker）。队列三键与 dedup 语义双
   向兼容，回滚不丢在队任务（processing 中的任务由新消费
   方的 recover_processing_queue 归队）。

## 6. 对拍判据与基准方法（逐片）

对拍夹具统一放 `tools/workers-parity/` 下按片建目录（照第 3 步先例：
种子→两边各跑→dump 终态→compare 逐项比对，归一化项必须在夹具
README 里明示）。

| 片 | 对拍判据 | 基准方法 |
|---|---|---|
| S0 | token 缓存行为对拍（假 OAuth 端点录制：铸币次数、命中/失效/冷却/affinity 选号逐项一致）；引擎合并纯函数对拍（同组多源 Hit 输入 → 合并结果逐字段全等）；密封双读对拍（fernet-v1/kek-v1 样本行两边解出同一明文） | 100 SA premint 全程耗时/铸币并发；引擎合并 1 万次耗时（纯函数，无外部 IO） |
| S1 | 同 page token 起点＋录制的 Changes 变化集，两边产出的定向入队集合全等（库、prefix 集、trigger）；dead 盘退避与抖动分布口径一致（抖动只验区间不验逐值） | 单轮 1 万条变化集处理耗时/内存 |
| S2 | §1 总门刮削部分：同队列种子（识别/刮削各 ≥25 条，覆盖纯继承、TMDB miss 豆瓣兜底、封禁降级、挂载不可用、5 次失败转 failed 等形态）跑至排空，终态逐条全等；janitor 环各巡检同种子各跑一轮，改动行集全等 | 同队列 300 条（录制回放源）耗时/内存，对照 Python 现行（口径照第 3 步基准先例：含/不含启动开销分别注明） |
| S3 | 五件逐件：同配置同输入 → 入队集合（A3/A4/A5）/成员表终态（D1）/合并行集（B1）全等 | A5 单轮全库列举耗时；D1 单库刷新耗时；其余调度件只验不劣化 |
| S4 | §1 总门扫描部分：夹具目录树（本地＋假 rclone provider，万级文件，覆盖新入/变更/删除/脏标题/多集文件/外挂字幕形态）两边各扫一轮，终态逐项全等＋清理集合一致＋scan_runs 统计键全等；再扫第二轮验指纹秒跳（两边第二轮耗时同量级、终态不变） | 万级文件首扫＋二扫耗时/内存；红线 = 不低于 Python（用户硬要求） |

强化小阶段（每片对拍过后、同片内做，数字入各片回填小节）：
S0：铸币 singleflight＋affinity 命中率统计；S1：parents walk 并发
缓存；S2：TMDB batch 计划＋组内上下文共享（Python 已有同名优化的，
只做其做不到的：如逐 key 桶的进程内自适应调速可视化计数）；S3：
fsnotify 事件合并的进程内零 DB 记账；S4：遍历扇出＋流水线写库。
不许为了「强化」改对拍口径——强化只动非功能形态，行为变更走偏差节。

## 7. 需要的 cedar-stack 配套改动清单（本单不改，仅登记）

照第 3 步 #590–#593 先例：调度闸 = `background_tasks.py` 加
`*_in_scheduler_enabled()`（env 默认开）＋启动器关闸日志行＋env.example
文档行＋闸门单测。逐项：

| # | 项 | 现行停法 | 需要的闸 | 备注 |
|---|---|---|---|---|
| 1 | scan_queue 消费者（A2） | 无（worker.py 直挂） | worker.py 直挂处加 env 闸 `SCAN_QUEUE_CONSUMER_IN_SCHEDULER`（默认开） | API 侧 enqueue 桥**不加闸、不改**：Redis 三键是跨进程契约，Go 消费同键即完成切换 |
| 2 | 启动三件套（A7） | 无（janitor 启动维护内、scan_owner 布尔） | `run_startup_maintenance` 的 scan_owner 在 Python worker 侧可关：env `STARTUP_SCAN_TAKEOVER_IN_SCHEDULER`（默认开） | 防双跑（2026-10-22 EA 事故口径）；Go worker 接管后 Python 侧关此闸、janitor 其余部分已迁不受影响 |
| 3 | enrich_worker（C1/C2） | **现成**：`ENRICH_WORKER=0`（start() 内判） | 无需新闸 | 注意 monolith 与 worker 两上下文都起 enrich，切换时两处 env 都要关；`_start_enrich` 无条件记 started 的日志形态照旧 |
| 4 | auto_scan（A3） | 业务开关 `auto_scan_enabled`（用户可配，不许当调度闸用） | 新闸 `AUTO_SCAN_IN_SCHEDULER`（默认开） | — |
| 5 | change_watcher（A5） | 业务开关 `chase_new_enabled`（同上） | 新闸 `CHASE_NEW_IN_SCHEDULER`（默认开） | — |
| 6 | fs_watcher（A4） | 无总停法（未启用时自记 not_started） | 新闸 `FS_WATCHER_IN_SCHEDULER`（默认开） | — |
| 7 | drive_changes（A6） | **现成**：`DRIVE_CHANGES_ENABLED`（模块级 env，默认开） | 无需新闸 | Go 侧用 `GO_WORKER_DRIVE_CHANGES_ENABLED`，切换 = Python 关旧 env＋Go 开新开关 |
| 8 | merge_versions（B1） | **现成**：`MERGE_VERSIONS_ENABLED`（默认开） | 无需新闸 | 同上形态 |
| 9 | dynamic_library（D1） | 总开关 `ENABLE_DYNAMIC_LIBRARIES`（关时连读面都摘，不许当调度闸） | 新闸 `DYNAMIC_LIBRARY_IN_SCHEDULER`（默认开） | — |
| 10 | sa_premint（E2） | 无（monolith 一次性线程） | 新闸 `SA_PREMINT_IN_SCHEDULER`（默认开） | 落点取决于 monolith 上下文在生产实际跑于哪个进程（§9 未知项），派闸门单前先核 |
| 11 | scanner 本体（A1） | 随 #1（无消费者即无扫描） | 无独立闸 | 管理端手动扫描入队口在 S4 期间仍走 Python API → Redis → Go 消费，口径不变 |

## 8. 偏差登记格式

照 workers-spec §10.5 体例：每片规格小节末尾设备差清单，逐条编号
`D-<片号>-<序>`，写清：现象（与 Python 的差异）、证据（代码行/对拍
用例）、影响面、处置（接受/修/挂账）、结案条件。已预知的登记方向：
SA 发现的重扫口径（§3.2）、抖动类随机口径只验分布不验逐值（§6 S1）、
Frodo fail-fast 形态原样搬（§2 C3）。不许把行为差异藏进实现里——
对拍 compare 不为凑绿放宽，差异一律先登记再定夺（第 3 步先例）。

## 9. 未覆盖/未知项

- 生产进程拓扑里 monolith 上下文（`_M`）实际落点未核（**其中
  sa_premint 已于 2026-11-30 实查结案：现行三进程均未运行，见
  §3.4**）：sa_premint、
  auto_scan、dynamic_library、change_watcher、fs_watcher 均有
  (worker, monolith) 双上下文注册，生产三进程（api/worker/ea）里
  monolith 路径由哪个进程承载，影响 §7 闸门落点与切换顺序，派实现
  单前须以生产进程实查为准（本单只读代码、未查生产）。
- E3 改判条件未核：drive_cred 用户凭据行在绑盘下线后是否还有活行，
  未查生产 DB；S0 派单前 parent 复核一次即可定 E3 生死。
  （**2026-11-30 已实查结案：mount_credentials 与
  user_storage_bindings 均为 0 行，E3 不搬成立，见 §3.4。**）
- EA 进程与扫描的关系只核到「EA 不做启动三件套（scan_owner=False）」；
  EA 是否消费 scan 队列、是否入队，未逐行核。
- metasources 的 `zh_aggregate.py`、`people_scrape.py` 未细读：前者是
  中文聚合源、后者与 refresh_person（已迁）的边界（演员刮削的归属）
  待 S2 派单前细盘。
- transfer_variant（E5）去留与搬迁时机未定：本规格只盘点，parent
  随第 5 步衔接另定；其 8681 行内的子件（preheat/manifest/cross
  provider）未逐件细盘。
- S2 对拍夹具未覆盖：外挂字幕刷新（种子本地路径两侧均无
  side 产出，见 §5.3）；Step5 经典单段模式的 stage 回填只由
  代码对齐覆盖、夹具默认两段模式不触发；多源 metasources
  默认关未在 enrich 夹具开启（引擎已由 S0 s0metaengine
  夹具对拍）。
- scanner 的库级扫描预设（`library_scan_presets`，L10 策略挂快照）
  与 scan_instrument 进度包装未细盘，S4 派单前补。
- §3.1 的口径冲突（SA 池第 4 步 vs relay-spec 第 15 节的第 6 步）
  待 parent 定夺后回写两处规格。
