# S2 enrich 族盘点对照表（Python 语义 → Go 落点）

基线：cedar-step4-read faf17d78 的 enrich_worker.py（7748 行）＋ enrich_queues.py
＋ identify_two_stage.py（1441 行）＋ tmdb.py apply 族 ＋ nfo.py/altmeta.py/
metasources/engine.py 的 apply ＋ identity_gate.py。Go 落点统一在
`internal/workers/enrich`（新包），共享件注明复用包。行为口径以 Python 现行
代码为准；偏差编号 D-S2-* 记入 scan-scrape-spec S2 回填小节。

状态（2026-11-30）：实现完成，对拍 PARITY OK（26 条种子终态
逐字段全等），基准 Go 1.56s/26.5MB vs Python 18.70s/200.9MB
（300 条补资料队列）；偏差定稿 D-S2-1…D-S2-18 见规格 §5.3。
对拍抓出并修复的 Go 真 bug 五处（组认领 ORDER BY 常量、
BindingRejectReason 数字 id、backdrop_image_url 列名、
SaveItem 跳过写回、图片队列丢任务）亦见 §5.3。

## A. 认领与调度（_claim_batch / _claim_group_atomic / _worker_loop）

| # | Python 语义 | Go 落点 |
|---|---|---|
| A1 | 队列载体 emby_items.enrich_status 四态＋attempts/claimed_at/claim_token/next_retry_at/field_refill_done/priority 六列 | enrich/claim.go：Item 行结构＋同列读写 |
| A2 | 组认领：组键 coalesce(series_id,id)；组聚合排序＝max(priority) desc→新鲜窗 case（48h）→库轮转 case→max(date_added) desc；组快照 TTL 300s＋防抖 MIN_REFRESH 60s＋consumed 标记＋代际失效（before_flush/do_orm_execute 监听按相关列集收窄） | claim.go：组聚合 SQL 一次查（上限 max(400,limit)）；快照＝进程内缓存同 TTL/防抖/consumed 口径；失效监听在 Go 侧无 ORM 事件，等价实现＝写路径显式调 InvalidateClaimGroups（本包内所有打回 pending/新 pending 写入点）＋TTL 兜底（偏差 D-S2-1：跨进程仅 TTL，与 Python 跨进程口径一致；同进程 Python 靠事件即时失效，Go 靠显式调用点覆盖本包写路径，外部进程写仍 TTL） |
| A3 | S1 两段认领：gate=组内有 pending series/season；第一段只认领 gate 组至 ceil(limit×50%)，第二段全组填满；pct=0 跳过第一段 | claim.go 同口径（reserve pct 来自 sysconfig/ env 解析链） |
| A4 | 组员认领：谓词全套实时（due/unlocked/not_manual_unbound(fill 队列豁免)/not_episode/not_merged/not_ban_backfill/queue_pred/parent_ready）＋组员谓词 series_id=gid OR id=gid；组内排序 父级先→season→episode→date_added desc；原子 UPDATE…WHERE status='pending'＋token 查回（PG 候选 SELECT 带 FOR UPDATE SKIP LOCKED） | claim.go：单事务内 SELECT … FOR UPDATE SKIP LOCKED 取候选 id → UPDATE 设 enriching＋token → 按 token+id 查回 |
| A5 | due 谓词：next_retry_at IS NULL 或 ≤now 或 repair_requested_at 非空 | claim.go |
| A6 | 单集认领门 parent_ready：相关 EXISTS 反连接（series/season 父级未终态挡；父级不存在/已删/已合并 不挡） | claim.go：同形 EXISTS SQL |
| A7 | 单集夜间：配额制 flag 开→窗口外按日配额（当天 enrich_claimed_at≥0 点的 episode 计数；封禁期配额×0.5；配额 0＝禁令）；flag 关→禁令制（窗口内才认领单集） | claim.go＋tuning.go：_episode_night_config 同口径（开关只认 DB 键 enrich_episode_night_only 缺省开；窗口 02:00–06:00 Asia/Shanghai，env ENRICH_NIGHT_START/END/TZ 覆盖） |
| A8 | 豆瓣封禁 hold：ban_remaining>0 时不认领 priority=-20 行；判定异常不拦 | claim.go：douban.BanRemaining |
| A9 | 库轮转游标 _library_turn：进程内，本轮实际认领首行 library_id 记为下轮起点（消费库沉底） | claim.go 进程内状态 |
| A10 | worker loop：ENRICH_WORKERS 线程（启动解析 env→DB→默认 8，上限 16）×_worker_loop；批次 ENRICH_BATCH（tuning 热读，默认 200 下限 10）；两队列开时先 identify 后 fill 补满；TMDB_BATCH 开且批>1 走批量，否则逐条；空批睡 ENRICH_IDLE_POLL_SEC 30s；批次异常兜底不杀线程；task_scheduler 扫描让路 permit（保留 ENRICH_PREEMPT_MIN_THREADS，等待 0–2s 抖动） | enrich.go Runner：框架有界池（池大小＝workers），每 worker 一循环同口径；让路 permit 读 foreground/扫描活跃信号等价实现（第 3 步 foreground 闸复用，偏差 D-S2-2：Python permit 来自 task_scheduler 的扫描派发信号，Go 侧以 scan 活跃标记键等价） |
| A11 | 启动三件：_recover_crashed（enriching 全打回 pending）、_suppress_flood（pending＋无指纹＋有 last_scraped_at＋identity_gate 已绑定 → done，翻前先清空白身份列）、线程数解析 | enrich.go Start 前置（Runner 的 Prepare 钩子）同口径 |
| A12 | 停法：ENRICH_WORKER=0 时 start() 直接不起（monolith 与 worker 两上下文同） | 切换清单见回传正文；Go 侧 GO_WORKER_ENRICH_ENABLED 默认关 |

## B. 取数管线（_enrich_fetch_pre / _enrich_fetch_tmdb_post / _enrich_fetch）

| # | Python 语义 | Go 落点 |
|---|---|---|
| B1 | 快照 _EnrichItemSnapshot：IO 前把 ORM 字段拷出，IO 段不碰 DB 事务；组共享 holder＝scanner._ScanContext（目录列举/NFO 缓存同组共享） | fetch.go：Snapshot 结构＋GroupContext（目录列举缓存 map，组内共享） |
| B2 | ScanFile 重建：mount://→mounts.build_provider；byos://→binding_provider（失败回落无 provider 远程文件）；本地路径直构；series/season 无 file_path 只走 TMDB；episode/movie 无 file_path 且非托管 → ok=False | fetch.go：provider 构造复用 S1 drivechanges/mount 客户端；托管判据 upstream_source_id |
| B3 | side 图/外挂字幕：scanner._side_info（同目录 poster/fanart＋外挂字幕清单） | fetch.go sideInfo（本地 FS＋挂载列举两路） |
| B4 | 纯继承判定（pre）：父级 done＋有图/tmdb → 零网络；父级终态 none → 阴性继承；上游托管单集同口径；本集有自带 NFO 不算纯继承（目录列举判定，判定不了保守当有） | fetch.go inheritParent＋episodeHasOwnNFO |
| B5 | NFO：scanner._nfo_work（tvshow.nfo/集 nfo 解析）→ nfo_data | fetch.go：NFO 解析（nfo.py parse 口径：title/year/ids/plot/rating/genres/actors/streamdetails） |
| B6 | TMDB 计划 _tmdb_plan_for_item：NFO tmdb_id 且（repair 或缺图）→details；别名索引命中→details；否则 series/movie→search（年份缺失用片名尾年份）；episode→父级季接口 | fetch.go tmdbPlan；别名索引＝进程内 TTL 300s/上限 5 万行（items aliases＋media_alias 表，开关 alias_table_enabled） |
| B7 | 批量三轮 _run_tmdb_batch：R1 details、R2 search＋stale 别名回退、R3 hit/existing 的 details；transient 逐项标记→整条 ok=False | fetch.go：tmdb.BatchDetails/BatchSearch（errgroup SetLimit 已有）＋同三轮编排 |
| B8 | 单条 TMDB 工作 _tmdb_work（scanner）：分层搜索＋置信判定（Tier 口径） | tmdb.Search（第 3 步已移植同口径） |
| B9 | 文件夹名并行候选：file_path 父目录上溯 ≤3 层、跳季文件夹、须带年份或含 CJK、与存名归一不等；存名未命中时 TMDB/豆瓣各再搜一次，命中仍过全部门，result 标 tmdb_hit_folder_title/year | fetch.go folderCandidate |
| B10 | 豆瓣 rich 兜底：仅 CJK 标题 series/movie、无 tmdb_id、未 locked、豆瓣开关开 → search+details+celebrities；封禁返回 banned → 整条 ok=False＋douban_banned（不烧 attempts）；封禁期预搜索跳过（repair 不跳；降级激活不延后） | fetch.go：douban 客户端（已有）＋同谓词 |
| B11 | 绑定复核门（post）：新绑 tmdb_id（非 NFO 同号）落库前过 binding_reject_reason_for_item（逐已知年份）＋search 来源标题硬门（归一零交集硬拒、文件夹命中并入文件夹名对账）；证据优先 完整 details＞现拉 details＞残缺退回 hit；瞬态→ok=False；被拒→丢新绑定用已存编号拉详情走存量分支（标 tmdb_details_fallback_existing），无已存编号则无详情 | fetch.go gateCheck：tmdb.BindingRejectReason（需移植，见 E10）＋identify 侧同名函数 |
| B12 | 多源兜底/补缺：_collect_multisource（ms_config 快照、总开关关走老路；降级期归并命中从严；桥候选再过复核门，不过只摘 tmdb 键记 multisource_tmdb_rejected，过门且归并无 cast 时并入 details credits）；并发信号量 2，拿不到跳过；miss 门＝CJK＋总开关＋子项；补缺门＝poster/overview/genres/rating 预测仍缺 | fetch.go：metasources.Engine.Collect（已有）＋同门谓词＋信号量 |
| B13 | 单集 TMDB _fetch_episode_tmdb：父级有 tmdb_id 走季接口 find_episode（两级缓存同季 1 请求）；分项开关（title/overview/still，env 优先缺省全开）全关直返；父级无 id 标 episode_tmdb_skipped_no_parent_id；瞬态上抛、非瞬态静默；剧照 w500 预热（still 关跳过） | fetch.go：tmdb.FindEpisode/SeasonEpisodes（已有） |
| B14 | 库级语言：_item_library_lang（元数据语言覆盖 None＝跟随全局、海报语言、无文字优先）；_details_with_lang/_lang_kwargs 无覆盖时调用签名与旧版逐字一致；海报语言非 system 或无文字优先时 post 预取 tmdb_images_lang | fetch.go＋tmdb 客户端 lang 参数（已有 PreferredLanguageForLibrary 需核） |
| B15 | 图片预热（post 末尾）：hit/details 图＋douban_hit/bangumi_hit 图＋多源 poster＋cast 头像 URL 集 → image_store.prewarm（开关 EMBY_IMAGE_PREWARM 默认关） | fetch.go：图片线 Prewarm（第 2 步图片线落点） |
| B16 | 季海报 IO（C6）：series 且有 tmdb_id → 名下四图全空的季逐季 season_poster（季号空跳过）；瞬态整条重试；预热开才 prewarm，fetched[season_posters] 交写库 | fetch.go seasonPostersIO |

## C. 写库·经典路径（_enrich_apply）

| # | Python 语义 | Go 落点 |
|---|---|---|
| C1 | 锁后认领：apply 开头 metadata_locked → done＋清 error/租约＋清空白身份＋queue probe，return | apply.go |
| C2 | manual_unbound：跳过一切身份/候选详情/演员写入；NFO 只落文字；本地 side 图与外挂字幕照常 | apply.go 全程守卫 |
| C3 | side 图只填空；外挂字幕全量刷新 MediaStream（删旧 external 行后按 max(stream_index) 续号重插，sanitize 截断） | apply.go：media_streams 同口径 SQL |
| C4 | TMDB 落库分支四路：fetched.tmdb_id（只填空含空白口径）＋details 门控（repair/缺图/缺 imdb 才 apply_details；repair/缺图才 apply_images；NFO imdb 在则跳 apply_details）＋apply_nfo；tmdb_hit 路 apply＋同门控 details；仅 nfo 路 apply_nfo；存量详情路（已有 tmdb_id、本轮无 hit、非门拒或门拒回落标记）apply_details＋缺图 apply_images＋source=none 纠正为 tmdb | apply.go＋tmdbapply 子包（apply/apply_details/apply_images/apply_episode/apply_runtime/_set_image/clean_title，tmdb.py 口径逐项移植；Go tmdb 包现无此族，本批补 internal/workers/tmdb/apply.go） |
| C5 | 演员：_apply_cast（details credits → _apply_people_rows 全仓唯一实现：已有行不新增、backfill_existing 时只按名补空头像/空 person_tmdb_id；豆瓣口径 backfill_existing=False）＋_apply_douban_cast＋bangumi_cast；缺头像唤醒 refresh_person | people.go：ApplyPeopleRows（与 refreshperson 的 pgstore 同表同口径，本包实现写入、refreshperson 只读刷新不冲突）；唤醒＝置 refresh 队列口径照第 3 步 §15.4 |
| C6 | apply_runtime 只补空 metadata_runtime_ticks（异常只 debug） | tmdbapply |
| C7 | 单集 TMDB 落库：apply_episode（分项门控）＋剧照落字段（localize allow_download=False） | apply.go＋tmdbapply.ApplyEpisode |
| C8 | 奇偶归一（写库内、episode）：路径 A（TMDB 季集数 N＝可见行数且集号恰 2,4,…,2N）/路径 B（TMDB 集数＝2N、集号 1..2N、本地偶数半＋时长证据：可比行 ≥3 且 ≥50%、实测 ≥参照×1.5 占 ≥2/3）；进程内每季只判一次（上限 5000 超限清空）；异常清标记不拖垮条目 | parity.go 同口径 |
| C9 | 父级图物化回退：episode/season 无图时按 parent_id→series_id 顺序拷父级 poster/backdrop（不覆盖专属图） | apply.go |
| C10 | 季海报落库（C6）：_apply_season_posters 只给仍无图的季写 primary_image_url＋localize(False) 落 poster_path | apply.go |
| C11 | repair 消费：needs_repair → repair_requested_at=None（经典路无条件清；两段 fill 路为图落上才清） | apply.go |
| C12 | 豆瓣兜底落库：douban_fallback_hit/details 只补缺项（标题须 overview 空＋无图三无才写且过 clean_title；年份/简介 ≤2000/runtime/rating 只填空，rating 判 None 非 falsy；图走 _set_image；last_scraped_at 补空；source 改 douban 仅确实补了字段且原 source≠nfo；豆瓣号只填空写 external_ids.douban） | apply.go doubanFallbackApply |
| C13 | alt 兜底落库：douban_hit 优先、否则 bangumi_hit → altmeta.apply（只补缺：三无才写标题、年份、图 _set_image、last_scraped_at 补空、metadata_source=source 无条件写）；bangumi_cast 走 ApplyPeopleRows | apply.go＋tmdbapply 同源的 AltApply |
| C14 | 多源落库：metasources apply_to_item（fill_missing_only=¬repair；见 H1）＋last_scraped_at 补空 | metasources.ApplyToItem（本批补） |
| C15 | 终态判定链（顺序不可乱）：pure_inherit（source 空/none→inherit；竞态：抓取时跳过单集 TMDB 且写库时父级已有 tmdb → 打回 pending 短退避 300s、attempts=0、priority=0、queue probe、return）→ series/movie 搜过无命中（tmdb configured＋无 tmdb＋无 douban_first＋(无 alt/multi 或复核门全拒无身份)＋ok＋非 repair＋无 fetched/nfo tmdb＋无 hit → searched_no_hit：source=none＋attempts 保留计 1（done 分支）＋NONE_AUTO_RESCHEDULE 开时 next_retry_at=now；封禁跳过豆瓣且非补刮轮且候选 → 进 -20 补刮队列跳过终态；低置信审查入队 identify_review.maybe_enqueue_terminal_none（入队失败回滚整轮））→ 字段级补齐（Step5：非 no_hit 非 incomplete 且开关开：核心齐（tmdb 或 标题/年份/海报 ≥2）缺次要（overview/genres/cast）：未补过→pending＋priority=-10＋field_refill_done=True＋attempts=0 跳过尾部；已补过→终态化计数）→ 无简介且非 no_hit：核心不齐（标题/年份/海报 <2 且无 tmdb）→ incomplete → episode 等父级（非 pure_inherit＋source 空：_parent_should_wait 打回，见 E4）→ source 仍空且 kind 四类 → source=none → 假完成守卫（series/movie＋非 no_hit＋identity_gate 未绑定 → unearned：计次退避，超限 failed 留痕，绝不转 none）→ incomplete 计次退避（超限：NONE_AUTO_RESCHEDULE 开→done+none＋next_retry_at=now＋last_scraped_at=now、attempts 不清零；关→failed＋固定文案）→ done（清空白身份、清 error、last_scraped_at 补空（source/last 双空记 warning））→ 尾部统一：清租约、priority 归零（fc/豆瓣补刮入队例外）、series 新获 tmdb 标 fetched[_parent_tmdb_newly_acquired]、queue probe、可见性治理入队（done 才转调，失败只 warning） | apply.go applyTerminal 同序实现（本包最核心函数，对拍逐条比对面） |
| C16 | 身份物化列：identity_gate 的 flush 钩子按 is_bound_row 口径维护 identity_bound/has_identity（series 翻转级联子行 has_identity）——Python 靠 ORM 事件，Go 无事件：本包所有写身份列的 UPDATE 必须同事务重算这两列（自身行＋series 翻转时其 season/episode 子行） | apply.go identityFlags.go：RecomputeIdentityFlags（is_bound_row Python 口径：tmdb/imdb strip 非空或 external_ids 七键任一非空；has_identity：movie/series＝own、season/episode＝own 或 series 有效（已绑定且未软删）、其余类型恒真） |

## D. 写库·两段式（identify_two_stage，默认双开）

| # | Python 语义 | Go 落点 |
|---|---|---|
| D1 | 分发 _apply_write_phase：queue=None 读两段开关（任一开走两段、全关经典）；queue=identify/fill 显式一段；未知队列 ValueError | twostage.go |
| D2 | extract_binding（纯函数）：tmdb 优先序 条目＞fetched＞nfo＞hit（全 strip 归一）；imdb 优先序 条目＞details＞nfo＞fetched 顶层；全空 → 多源桥（external_ids 的 tmdb/imdb）→ 豆瓣认亲（三路：条目已存 douban＞rich 命中复核（标题一致＋年份同）＞多源 douban）；confidence：explicit（自带/NFO）/search；evidence 快照 | twostage.go ExtractBinding |
| D3 | apply_identity：manual_unbound 直返 None；豆瓣绑定时先试远端继承（更强身份优先）；无绑定 → inherit_binding_from_remote_identity（file_id 层＞content_hash 层，donor 恰一种绑定对才继承、歧义弃且不退弱层；仅 movie/series；已有号不继承）；落库前复核门（fetched 现成 details/hit 证据，details_not_found 在此豁免；search 来源加标题硬门）；有 tmdb 无 imdb → resolve_imdb_id（条目＞details.imdb＞details.external_ids.imdb＞nfo＞fetched＞fetcher 现拉，仅 movie/series）；身份列只填空；douban 号 _merge_external_id 只填空；upsert enrich_stage_records（stage=identified＋rule_pack 版本/哈希打戳） | twostage.go ApplyIdentity；rule_pack 口径见 D6 |
| D4 | apply_fill：未绑定（identity_gate.is_bound_row）拒写返 []；候选 fill_candidates_from_fetched（白名单 overview/poster/backdrop/rating/genres；genres 只认 TMDB：details genres 优先、否则 hit genre_ids 经 _GENRE_NAMES，上限 4）；文字三项只填空；图：side 本地图直落本地列、details 相对路径走 _land_remote_image（拼 image_base＋w500/w1280 → _set_image 口径）；仍缺 FRODO_FILL_FIELDS（overview/rating/poster）问 Frodo（开关默认关；Go Frodo 按用户定版 DisabledFrodo → 恒空，偏差 D-S2-3 登记）；仍缺问中文聚合 zh_aggregate（Go 侧以 fetch 阶段已采集的 multisource fields 消费同白名单，偏差 D-S2-4：不再二次发请求）；人物环节 _apply_people_fill（无行：ensure details（无 credits 且已绑 tmdb 且 movie/series 时经 fetcher 补拉恰好 1 次）→ cast_list 建行 → 仍空且 series 走 aggregate_credits 回落恰好 1 次；有行：people_scrape 开关开时按名以本轮 credits 补 role/image/person_tmdb_id 空缺）；upsert stage=filled（binding 由条目现身份拼，evidence={filled_fields}） | twostage.go ApplyFill＋people.go |
| D5 | 两段收尾（_enrich_apply_two_stage）：识别段独立 commit；识别异常回滚＋回落经典；识别未定＋fill 关 → 经典接管终态；fill 开未绑定 → 经典；fill 开已绑定：无 tmdb 且本轮有候选 → 先识别段做身份升级独立 commit 再 fill；fill 异常 → 回滚＋打回 pending（next_retry=now＋unfilled_retry_sec 300s、清租约）；fill 成功收尾：repair 图落上才清、done、清空白身份、attempts=0、清 error/next_retry、last_scraped_at 补空、清租约、priority=0、series 新获 tmdb 标记、queue probe；识别段开 fill 关且已绑定 → 回 pending＋300s 延迟等刮削队列 | twostage.go ApplyTwoStage |
| D6 | rule_pack 打戳：default_pack().version＋effective_hash（名＋版本＋生效词表规范 JSON 的哈希）写 enrich_stage_records 两列＋evidence 内各一份 | twostage.go：rulepack.go 移植 PACK_VERSION 与词表＋哈希算法（与 Python 逐字一致，对拍 stage_records 时比对） |
| D7 | 两段开关：IDENTIFY_STAGE_ENABLED/FILL_STAGE_ENABLED env 启动读、默认双开；IDENTIFY_FRODO_FILL_ENABLED 默认关；IDENTIFY_UNFILLED_RETRY_SEC 默认 300 | enrich.go 配置解析 |

## E. 失败与重排（process 层）

| # | Python 语义 | Go 落点 |
|---|---|---|
| E1 | _process_item：snapshot→父级查询＋文件夹候选（短事务后 rollback）→IO→季海报 IO→写库（重载 fresh、_claim_still_ours 校验、commit、dedup bump、image_queue 入队、inherit 联动翻转）；outcome 由终态映射 done/failed/retry | enrich.go processItem |
| E2 | _process_batch：_split_batch_for_inherit 先父级后单集分段；Phase1 pre（组并发 ENRICH_IO_WORKERS，=1 串行）→Phase2 _run_tmdb_batch→Phase3 post（3a 并发算＋短会话季海报 IO、3b 串行处置）；批量 TMDB 异常整批回退逐条 | enrich.go processBatch：有界池＋errgroup 同构 |
| E3 | _mark_failed：token 归属校验（僵尸跳过）；attempts+1；超限 failed（error 截 250）否则 pending＋60s×2^(n-1) 退避（tuning 热读） | enrich.go markFailed（退避用框架 backoff 同公式：Python 为无抖动 60×2^n——注意框架 backoff 带全抖动，口径差异登记 D-S2-5：终态时刻影响 next_retry_at 逐值对拍，夹具归一化项处理） |
| E4 | _parent_should_wait：父级 pending/enriching → 打回 pending＋指数退避（300s 起 2^n 上限 7200s、进程内计次）；上限 20 次仅 NO_FALSE_NONE=0（默认关）时转 none；默认开＝不转 none 不抬优先级 | apply.go parentShouldWait（进程内计数 map） |
| E5 | _requeue_mount_unavailable：MountError → pending＋MOUNT_UNAVAILABLE_RETRY_SEC 长退避、attempts 不涨、token 校验 | enrich.go |
| E6 | _requeue_for_douban_ban：降级开（默认）→ pending＋priority=-20＋next_retry=None、attempts 不涨；降级关 → _requeue_douban_banned：pending＋max(60, ban_remaining＋随机 5–605s) | enrich.go（随机散开只验区间，夹具归一化） |
| E7 | _claim_still_ours：token 为 None 不校验；否则行 token 须等于本次 token | claim.go |
| E8 | inherit 联动翻转：父级 series 新获 tmdb（commit 后）→ 名下 done＋inherit＋未锁未合并＋缺单集数据（简介空且图与父级同值/空）的 episode 翻 pending（priority=50、清与父级同值的物化图拷贝、清租约）＋flip 监控留痕；存量补排 requeue_stuck_inherit_children 同谓词 | enrich.go requeueInheritChildren |
| E9 | 图文解耦入队：写库 commit 后 fresh 有远程图无本地图 → image_queue.enqueue_item_images（三写库路径共用；失败不影响刮削） | enrich.go：图片线入队口径照第 2/3 步图片队列 |
| E10 | tmdb.binding_reject_reason（details_not_found/kind_mismatch/year_mismatch＞1 年）＋details_media_kind＋clean_title＋strip_year_suffix＋_norm_text：横切单套 | internal/workers/tmdb 补 binding.go/clean.go（norm 已有 NormText 需核口径） |

## F. janitor 环（C2，ENRICH_JANITOR_INTERVAL_SEC 60s 一轮）

| # | Python 语义 | Go 落点 |
|---|---|---|
| F1 | 每轮固定：TMDB 钥匙热同步 refresh_keys（env 优先其次 DB）；_reclaim_stale 租约回收（enriching 且 claimed_at≤now-lease（默认 900 tuning 热读）或 claimed_at 空且 date_modified≤cutoff → pending＋清租约，不动 attempts/next_retry） | janitor.go：tmdb.Client.RefreshKeys（已有需核）＋reclaimStale |
| F2 | 每轮：none 定时回捞 enrich_none_auto_reschedule（开关默认开；周期 14 天/上限 6 轮/长尾 30 天；谓词见 _none_reschedulable_query：done＋无 tmdb＋无海报双空＋series/movie＋指纹（自身或 series 任一可见子集）＋未锁未解绑未合并＋source none/NULL＋轮数口径 coalesce；最旧优先 NULL 最先；单轮 2000；翻 pending＋priority=50＋轮数+1＋next_retry=now＋清 TMDB 阴性搜索缓存；空结果短路缓存 600s 只记时间戳） | janitor.go noneReschedule（清缓存＝tmdb 磁盘缓存 invalidate_search，Go cache 已有需核） |
| F3 | 每轮：failed 定时回捞（开关默认开；周期 30 天/上限 3 轮；failed＋可见＋未解绑＋轮数<上限＋next_retry NULL/超期；同翻回动作，last_error 保留） | janitor.go failedReschedule |
| F4 | 每轮：image_backlog_patrol（C6，见 G2）＋blurhash_patrol（见 G3） | patrols.go |
| F5 | 每 30 轮：parity_patrol_rescue（候选预筛 集号恰 {2,4,…,2N} 的季 → 清进程内已判标记 → _maybe_parity_renumber_season 复查归一；单轮 200 季） | patrols.go |
| F6 | 每 30 轮：fake_done_patrol（done＋last_scraped_at NULL＋series/movie＋可见＋未锁未解绑 → pending＋attempts=0＋priority=50；单轮 1000，id 升序） | patrols.go |
| F7 | 每 30 轮：merged_pending_patrol（merged_into_id 非空＋pending → done；单轮 2000） | patrols.go |
| F8 | 每 30 轮：enrich_field_refill_recovery（P5 存量：done＋CMS 库（libraries.upstream_source_ids 非空）＋核心齐＋缺次要＋refill_done 非真＋source 非 none → pending＋priority=-10＋refill_done=True；单轮 2000；无 tmdb 行清阴性缓存） | patrols.go |
| F9 | 每 120 轮：drive_share_patrol（drive_share 模块，播放供给侧）——**不在 S2 范围**：S1/供给侧已有归属，janitor 环只保留调用位登记（偏差 D-S2-6：Go janitor 不调，待供给侧切片接线） | 登记不实现 |
| F10 | 每 1440 轮（约每日）：dirty_done_patrol（开关 enrich_dirty_done_patrol 默认开；候选 done＋series/movie＋可见未锁未解绑＋（有指纹或有 repair）＋（last_scraped 空/超 7 天或有 repair）；last_scraped 最旧优先单轮 200；逐行 details 复核：bind_<reason> 清 tmdb、no_poster、no_tmdb_no_poster、no_tmdb → pending＋attempts=0＋next_retry=now＋priority=50；瞬态跳过本行） | patrols.go（tmdb.Details＋BindingRejectReason） |
| F11 | 每轮尾：_publish_stage_stats_to_redis（stage_stats＋throughput JSON 写 aetrix:enrich:stage_stats，读侧只采信 ≤180s） | janitor.go：redismini 写同键 |
| F12 | 管理动作（非 janitor 环、API 触发）：retry_unmatched（done＋none＋无 tmdb＋series/movie＋有指纹 → pending＋priority=50＋清阴性缓存＋flip 告警）、requeue_missing_metadata_top、enqueue_details_refill、none_stock_stats/field_missing_stats 只读统计 | 登记：归第 5/6 步 API 面，本批只在 janitor 包内备同口径查询函数供对拍（偏差 D-S2-7） |

## G. 图片决策（C6：只搬决策与拉源，编码落盘走图片线）

| # | Python 语义 | Go 落点 |
|---|---|---|
| G1 | 季海报决策＋拉源：见 B16/C10（四图全空才拉、季号空跳过、只落 URL＋已预热本地路径） | fetch.go/apply.go |
| G2 | image_backlog_patrol：候选 可见未合并＋（primary_image_url 有而 poster_path 空 或 backdrop 同）；id 倒序分块（单轮扫描顶 PER_ROUND×40、块 PER_ROUND×4）；播放信号门 first_play.any_play_signal_item_ids；进程内失败冷却 1800s（表 >10000 清过期）；单轮 60 条；prewarm 后 localize(False) 回写 poster/backdrop_path，落盘即算 blurhash 写 poster/backdrop_blur_hash；image_store.enabled/backfill_enabled（EMBY_IMAGE_BACKFILL=0 关）双开关 | patrols.go：下载走图片线 Prewarm/Localize；blurhash 用第 3 步已移植 blurhash 算法（episodestill 包） |
| G3 | blurhash_patrol：poster_path 有而 poster_blur_hash 空 或 backdrop 同；可见未合并；id 倒序单轮 60；本地文件算哈希回写，文件缺失跳过不写 | patrols.go（workers-spec §10.4：poster/backdrop blur_hash 在此落） |
| G4 | item_artwork 人工覆盖：读侧覆盖优先（开关默认关）属读路径（第 2 步已迁图片/读接口面）；enrich 写路径不读覆盖行——登记不实现（偏差 D-S2-8） | 登记 |
| G5 | _set_image/localize 口径：远程 URL 始终落 *_image_url；localize(allow_download=False) 命中已预热文件才落 *_path；primary_image_source 列（#574 口径）由图片线维护，enrich 不写 | tmdbapply.SetImage＋图片线 Localize |

## H. 横切与挂账

| # | Python 语义 | Go 落点 |
|---|---|---|
| H1 | metasources apply_to_item 落库（本批补齐）：fields 只补空（fill_missing_only=False 时可覆盖）：title 过 clean_title、overview、genres 逗号拼接、rating 判 None、year、poster 只写 primary_image_url；external_ids 合并（已有列值优先：item.tmdb_id/imdb_id 反写 ids，采到的 tmdb/imdb 反落列）；cast 走 ApplyPeopleRows；changed 非空且 source 空 → metadata_source=result.primary 或 multisource | internal/metasources/apply.go ApplyToItem（CollectResult 已有 FromDict 需核） |
| H2 | tuning 配置面 _ENRICH_TUNING_SPECS：store 热读 60s 缓存（system_configs），env-only 三键 workers/batch/tmdb_batch；其余键：claim_lease 900、max_attempts 5、retry_base 60、episode_day_quota 2000、quota_mode 开、none 周期 14/上限 6/长尾 30、failed 周期 30/上限 3、field_completeness 开、dirty_done_patrol 开、none/failed auto_reschedule 开；读不到回落 env/缺省不抛 | tuning.go：workers.SysConfig（已有）＋同键名同缺省 |
| H3 | 分项/夜间/豆瓣/altmeta 开关：episode_field 开关（env 优先）、douban.enabled/min_interval、altmeta.enabled/min_interval/min_interval_bangumi（60s 缓存读不到按关/缺省）、enrich_douban_ban_downgrade、enrich_unified_fallback（rich→多源单一调用点） | tuning.go＋既有 douban/altmeta 包配置面 |
| H4 | S0 挂账 1：豆瓣源 rate 特殊口径以豆瓣客户端 MinInterval 覆盖（metasources 豆瓣源 RateGate 不再用统一值） | metasources 引擎接线处改读 douban.Client.MinInterval |
| H5 | S0 挂账 2：driveauth affinity 命中率指标导出（亲和命中/未命中计数，health/日志可读） | internal/driveauth 加计数器＋导出函数 |
| H6 | probe 衔接 _maybe_queue_probe：scanner.needs_probe 真且 probe_status 不在 pending/probing → probe_status=pending、probe_priority=max(现值,100)、probe_attempts=0、next_retry=None（apply 各终态点与锁定早退点都调） | apply.go：needs_probe 口径查第 3 步 probe 包既有实现复用 |
| H7 | flip 监控 enrich_flip_monitor.alert_flip：批量翻转留痕（PG 事件）——Go 侧以结构化日志＋计数等价（偏差 D-S2-9：告警事件表写入归后续 API/审计面） | enrich.go logEvent |
| H8 | 阶段统计 progress.stage_stats/throughput/remote_stats：进程内阶段耗时＋完成速率＋挂载 IO 统计（health 读 Redis 快照，见 F11） | stats.go 进程内计数（口径同 Python 键名） |
