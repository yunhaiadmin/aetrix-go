# Aetrix 后端全模块盘点（Go 迁移第 0 步）

- 盘点对象：`yunhaiadmin/cedar-stack` 的 `backend/`（含仓库根的 `emby_api/` 与启动器）
- 基线：2026-11-29 在测试机 gate-shell-repo `git fetch origin main` 实测 tip
  `2ea874a7c0525ad507902c81f94c1ed630c65d86`（含 PR #585）
- 家底（实测）：backend 共 **404 个 py 文件 / 199,085 行**；仓库 `tests/` 共 917 个文件 / 219,276 行
- 口径：本文件只盘点、不改任何 Python 代码；迁移批次编号与定格清单一致
  （1 中继/网关、2 图片与只读、3 后台工人、4 扫描刮削、5 Emby 协议面、6 业务核心）

## 1. 进程拓扑与入口

| 进程 | 入口 | 端口 | 职责 |
|---|---|---|---|
| EM（门户+Emby 合一） | 仓库根 `serve.py` → `backend/main.py` | 8000 | 门户 API、自建 Emby 协议面、静态前端托管，单进程单端口 |
| EA（Emby API 面） | 仓库根 `serve_emby.py` → `emby_api/main.py`（3 文件 / 900 行） | 8001 | 与 EM 分开部署的 Emby API 面，与 EM 共用模型与库 |
| Worker | `backend/worker.py`（`AETRIX_ROLE=worker`） | 无 | 只跑后台任务，Redis 分布式锁单实例，优雅关闭 |
| 合并容器启动器 | `backend/run_all.py` | — | 同容器拉起 API+Worker+EA 三子进程，worker 指数退避重启、永不拉停容器 |

- `backend/main.py` 装配：FastAPI 应用 + 6 个中间件（DownloadGuard、AccessGuard、
  AdminWriteAudit、ImageObs、RequestTiming、SiteCors）+ `/metrics` 挂载 +
  约 90 次 `include_router`（见 §2.2）+ 健康端点 `/api/health`
  （未授权最小存活体 `{"status","service":"em","timestamp"}`，status 由
  `health_report.py` 按真实指标判定 healthy/degraded/unhealthy）。
- 后台调度统一注册表：`backend/background_tasks.py`，共 **29 个 TaskSpec**
  （括号内为运行角色 W=worker、M=main/api 进程）：
  janitor(W,M)、sa_premint(M)、enrich_worker(W,M)、probe_worker(W,M)、
  license_client(W,M)、subtitle_scan_worker(W)、merge_versions_worker(W)、
  missing_episodes_worker(W)、mp_episode_fill(W)、seek_fulfill_worker(W)、
  refresh_person_worker(W)、reminders(W,M)、system_alerts(W,M)、auto_scan(W,M)、
  dynamic_library(W,M)、tg_bot_poller(W)、change_watcher(W,M)、drive_changes(W)、
  pan115_mirror(W)、fs_watcher(W,M)、list_projection(W)、item_sort_projection(W)、
  variant_availability_probe(W)、drive_cred_maintenance(W)、cover_mirror(W)、
  transfer_variant(W)、episode_still_worker(W)、plugins_host(W)、cover_daily_rotation(W,M)。

## 2. 模块盘点

### 2.1 backend/ 根目录（78 文件 / 34,774 行）——共享服务层与业务核心

被 api/ 与 emby_server/ 大量复用的服务层（实测 85 个 api 文件 import 根模块），
同时是业务核心本体，迁移批次以 6 为主。

- **进程与数据底座**：`main.py`（应用装配）、`worker.py`、`run_all.py`、
  `database.py`（连接与池，键 DATABASE_URL/DB_POOL_SIZE）、`db_retry.py`、
  `models.py`（站务域 84 张表，见 §3）、`version.py`（版本号单一真源）。
- **账号与安全**（→5/6）：`security.py`（站内 JWT 签发/校验、bcrypt-sha256 密码哈希）、
  `account_security.py`、`admin_accounts.py`、`admin_roles.py`（RBAC）、
  `api_key.py`、`node_auth.py`（节点间鉴权）、`authlog.py`、`usernames.py`、
  `user_lifecycle.py`、`devices.py`（设备与会话）、`sub_accounts.py`（家庭子账号）、
  `user_grants.py`、`access_guard.py`、`domain_guard.py`、`share_guard.py`、
  `download_guard.py`、`metrics_guard.py`。
- **经济域**（→6，管钱，最后动）：`wallet.py`（钱包账本）、`wallet_topup.py`（充值）、
  `subscriptions.py`、`entitlements.py`（权益判定）、`auto_renew.py`、
  `payment_gateway.py`（易支付）、`coupons.py`、`codes.py`（兑换/注册码）、
  `agents.py`（代理分销）、`invite_rebate.py`（邀请返利）、`invite_promoter.py`、
  `invite_trial.py`（福利试用码）、`teams.py`（团队）、`realms.py`（线路/节点域）。
- **配置与系统**（横切，见 §5）：`config_service.py`、`config_schema.py`、
  `config_self_heal.py`、`system_alerts.py`、`health_report.py`、`panel_stats.py`、
  `panel_feed.py`、`governance.py`、`governance_report.py`（举报治理）、
  `license_client.py`（授权校验）、`network_info.py`。
- **播放与流量策略**（→5）：`playback_policy.py`、`traffic_gate.py`、
  `traffic_quota.py`、`line_quota.py`、`library_scope.py`（可见范围）、`player_prefs.py`。
- **求片与外部下载**（→6）：`media_seek.py`（求片额度与状态机）、`moviepilot.py`
  （MP 客户端，已 key-only）、`mp_manual.py`（MP 补集核心通道）、
  `qbittorrent.py`、`missing_episodes.py`、`servers.py`（外部服务注册与推送）。
- **通知与社交**（→6）：`notifications.py`（含 TG 公告通道）、`notify_prefs.py`、
  `reminders.py`、`tg_bind.py`、`danmaku.py`、`danmu_api.py`（弹幕）、
  `watch_together.py`（一起看）、`websocket.py`。
- **调度与杂项**：`background_tasks.py`（29 个 TaskSpec 注册表，横切）、
  `ratelimit.py`（通用限流，见 §5）、`error_lexicon.py`（错误文案词典，见 §5）、
  `signing_util.py`（Ed25519 签名，见 §5）、`log_redact.py`（日志脱敏）、
  `request_timing.py`、`cors_origins.py`、`register_channel.py`。

### 2.2 backend/api/（87 文件 / 31,424 行）——HTTP 接口层

FastAPI 路由层，本身不持有业务状态，调根目录服务层与 emby_server。
`main.py` 约 90 次 include_router，主要前缀（实测样本）：
`/api/admin`（12 个路由模块）、`/api/user`（6）、`/api/admin/plugins`、`/api/admin/emby`、
`/api/site`、`/api/plugins`、`/api/play`、`/api/platform`、`/api/panel`、
`/api/user/{auth,economy,invite,teams,security,media-library,home,governance,agent,...}`。

- **用户端**（→6，随业务核心；其中只读浏览类→2）：`user.py`、`wallet.py`、`economy.py`、
  `invitation.py`、`sub_accounts.py`、`teams.py`、`series_follow_api.py`、
  `home_summary.py`、`homepage_sections.py`、`guide.py`、`site.py`、`panel.py`、
  `play_status.py`、`player_prefs.py`、`media_library.py`、`library_cover.py`、
  `library_order.py`、`store_requests.py`（求片）、`danmaku.py`、`danmu_api.py`、
  `tg_bind.py`、`realms.py`、`servers.py`、`emby_servers.py`、`emby_portal.py`、
  `install_app.py`、`agent_center.py`、`traffic.py`。
- **管理端**（→6）：`admin.py`、`admin_core.py`、`admin_ops.py`、`admin_auth.py`、
  `admins_admin.py`、`admin_readonly.py` 及约 40 个 `admin_*.py` 专项页
  （dashboard/economy/wallet/invitation/teams/plugins/player_blacklist/softdecode/
  subtitles/segments/people/identify_review/missing_episodes/probe_4k/search/
  danmaku/danmu_api/audit/alerts/apikey/license/landing/magic/passkeys/totp/
  privacy/services/site_drawer/tasks/user_favorites/user_grants/watch_together/
  series_follows/media_governance/artwork/scrape/login_lockout）。
- **插件分发**（→6）：`plugin_dispatch.py`（插件路由强制挂 `/api/plugins/<id>/…`、
  禁用按状态 404 断流）、`admin_plugins.py`。
- **基础设施**：`pagination.py`、`setup.py`（初始化向导）、`probe_4k.py`、
  `governance_admin.py`、`orders_admin.py`、`coupons_admin.py`、`agents_admin.py`、
  `capabilities_admin.py`、`welfare_admin.py`、`reminders_admin.py`、`tg_bot_admin.py`、
  `playback_admin.py`、`account_security.py`。

### 2.3 backend/emby_server/（177 文件 / 115,923 行）——媒体引擎

全仓最大块，占后端约 58% 行数。内部互 import 极密（121 个文件 import 同包兄弟），
迁移时必须整簇搬，不许拆单文件。

- **协议与会话**（→5）：`api.py`（emby_router 本体）、`compat_routes.py`、
  `portal.py`（user/admin emby 路由）、`auth.py`（Emby 令牌签发 issue_token）、
  `session_routes.py`、`play_session.py`、`path_auth.py`、`user_bindings.py`、
  `models.py`（媒体域 76 张表，见 §3）。
- **播放供给与中继**（→1，本步之后第一个搬）：`streaming.py`、`stream_routes.py`、
  `stream_accel.py`、`stream_limits.py`、`stream_nodes.py`、`relay_hot_cache.py`
  （热缓存：双腿共享 20GiB、1MB 分段、LRU、磁盘护栏）、`edge_cache.py`、`cdn.py`、
  `delivery_plan.py`、`playback_delivery.py`、`play_variants.py`、`episode_versions.py`、
  `variant_availability.py`、`variant_switch.py`、`play_sign.py`（播放签名，见 §5）、
  `playback_gate.py`（订阅门禁执法）、`playback_security.py`、`playback_strategy.py`、
  `playback_tune.py`、`playback_risk.py`、`playback_source_health.py`、
  `play_preflight.py`、`play_preflight_api.py`、`play_timing.py`、`first_play.py`、
  `play_events.py`、`play_access_events.py`、`play_line.py`、`line_health.py`、
  `line_stats.py`、`traffic_meter.py`、`player_blacklist.py`（播放器登录黑名单，→5）。
- **媒体库与扫描**（→4）：`scanner.py`、`scan_queue.py`、`scan_queue_redis.py`、
  `scan_progress.py`、`scan_snapshots.py`、`scan_instrument.py`、`auto_scan.py`、
  `fs_watcher.py`、`change_watcher.py`、`drive_changes.py`、`library_scan_presets.py`、
  `dynamic_library.py`（动态媒体库）、`path_alias.py`（扫库播报路径映射）、
  `mounts.py`、`mount_sources.py`、`mount_routes.py`、`portal_mount_routes.py`、
  `mount_drive.py`、`mount_rclone.py`、`mount_serving.py`、`mount_sidecar.py`、
  `mount_health.py`、`mount_source_credentials.py`、`mount_yun139.py`、
  `library_source_health.py`、`library_source_health_pilot.py`。
- **识别与补资料**（→4）：`enrich_worker.py`、`enrich_queues.py`、`enrich_flip_monitor.py`、
  `merge_enrich_sync.py`、`identify_review.py`、`identify_two_stage.py`、`identity_gate.py`、
  `tmdb.py`、`tmdb_cache.py`、`douban.py`、`nfo.py`、`altmeta.py`、`filename_meta.py`、
  `title_beautify.py`、`media_alias.py`、`episode_groups.py`、`season_fold.py`、
  `dedup.py`、`items_dedup_cache.py`、`merge_versions_worker.py`、
  `metasources/`（10 文件：engine/keypool/breaker/config/sources/douban_frodo/
  people_scrape/version_cache/zh_aggregate，多源聚合与熔断）。
- **探测与媒体信息**（→3/4）：`media_probe.py`、`probe_worker.py`、
  `mediainfo_persist.py`、`mp4_faststart.py`。
- **图片**（→2）：`image_routes.py`、`image_store.py`、`image_queue.py`、`image_obs.py`、
  `item_artwork.py`、`cover_mirror.py`、`cover_rotation.py`、`library_covers.py`、
  `library_cover_render.py`、`blurhash_util.py`。
- **搜索与列表读模型**（→2）：`search.py`、`search_api.py`、`unified_search.py`、
  `search_stats.py`、`facets.py`、`list_projection.py`、`item_sort_projection.py`、
  `items_list_cache.py`、`item_status_counts.py`、`last_content.py`、`pinyin_sort.py`、
  `zh_s2t.py`、`zh_t2s.py`。
- **后台工人实现**（→3）：`maintenance.py`（janitor 与每日维护）、
  `episode_still_worker.py`（截图补剧照）、`subtitle_scan_worker.py`、
  `missing_episodes_worker.py`、`refresh_person_worker.py`、`seek_fulfill_worker.py`、
  `task_scheduler.py`、`worker_registry.py`、`loop_monitor.py`。
- **Drive/115 供给与转存**（→4，随供给线）：`drive_auth.py`、`drive_oauth.py`、
  `drive_error_events.py`、`drive_share.py`、`p115_sidecar.py`、
  `p115_sidecar_supervisor.py`、`pan115_cipher.py`、`pan115_mirror.py`、
  `transfer115.py`、`transfer_cleanup.py`、`transfer_decisions.py`、
  `transfer_manifest.py`、`transfer_variant.py`、`byos_scan.py`。
- **字幕与片段**（→3/5）：`subtitles.py`、`subtitle_match.py`、`media_segments.py`
  （片头片尾）、`ad_skip_fingerprints.json`。
- **治理与观测杂项**：`observability.py`、`audit.py`、`visibility_governance.py`、
  `soft_delete.py`、`node_health.py`、`nodes.py`、`server_ops.py`、`quota_dashboard.py`、
  `shared_quota_pace.py`、`cpu_budget.py`、`dns_pinning.py`、`outbound_http.py`、
  `provider_runtime.py`、`public_url.py`、`query_params.py`、`env_util.py`、
  `fastjson.py`、`proc_util.py`、`secret_sealing.py`、`rule_pack.py`、`disc_filter.py`、
  `reachability.py`、`foreground_activity.py`、`watch_activity.py`、`watch_settle.py`、
  `new_media_notify.py`、`nextup_dismissals.py`、`missing_episodes.py`、
  `series_follow.py`、`play_start_admin.py`、`store_requests_contract.py`、
  `external_failure_counts.py`、`item_anchor.py`、`media_routes.py`。

### 2.4 backend/plugins/（8+6 文件 / 3,063 行）——插件体系（→6）

- 框架：`manifest.py`（清单校验）、`registry.py`（注册与生命周期状态机，含墓碑）、
  `host.py`（宿主契约）、`events.py`（进程内事件总线）、`scheduler.py`、
  `packages.py`（Ed25519 验签安装）、`core_api.py`（ctx.core 门面，插件只许走它）。
- 内置插件（`builtin/`）：`tickets.py`（工单）、`proactive_notify.py`、
  `tg_rankpush.py`、`tg_updatedigest.py`、`meta_bangumi.py`。
- 边界评价：全仓隔离最干净的一块（实测对 emby_server 的直接 import 为 0），
  是第 6 步里最适合先搬的试点。

### 2.5 backend/tg_bot/（27 文件 / 9,372 行）——Telegram 机器人（→6）

`poller.py`（长轮询）、`router.py`、`handlers.py`、`callbacks.py`、`features.py`
（求片等命令，带插件状态门）、`proactive.py`、`rankpush.py`、`updatedigest.py`、
`sender.py`、`scheduler.py`、`identity.py`、`login_token.py`、`role_gate.py`、
`bot_perms.py`、`policy.py`、`command_scopes.py`、`ephemeral.py`、`inline_search.py`、
`layout.py`、`queries.py`、`reconcile.py`、`whois.py`、`whois_panel.py`、
`playrank.py`、`playrank_poster.py`、`rank_poster.py`、`assets/`。
注意：机器人本体与 `notifications.py` 的 TG 公告发送通道是两回事，后者是核心留置的
最小发送通道，迁移时不许合并处理。

### 2.6 backend/integrations/（11 文件 / 1,661 行）——外部集成叶子层

`mail.py`（seek.li 发信）、`telegram.py`、`geoip.py`、`proxy.py`、`branding.py`、
`community.py`、`landing_content.py`、`privacy_policy.py`、`site_drawer.py`、`store.py`。
实测不 import 任何其他后端包（纯叶子），随各自消费方批次走，不单独成步。

### 2.7 emby_api/（仓库根，3 文件 / 900 行）——EA 面

`main.py`、`asgi_middleware.py`、`__init__.py`。与 EM 共用 `backend/` 的模型与
emby_server 能力，独立进程部署（:8001）。迁移批次随第 5 步（协议面）。

## 3. 数据表 touching 面

全仓 ORM 定义共 **161 张表**（`__tablename__` 实测；无裸 CREATE TABLE，
补列走代码内 `_auto_migrate` 口径）。表结构全程不动，Go 侧只映射同一批表。

- **站务域 84 张**（`backend/models.py`，→6 为主，鉴权相关→5）：
  admin_users、admin_roles、admin_logs、system_configs、server_realms、
  server_realm_lines、remote_servers、notification_history、station_messages、
  web_users、user_play_lines、subscription_plans、user_subscriptions、
  subscription_reminders、subscription_orders、emby_servers、plan_server_relations、
  user_emby_accounts、emby_sessions、movie_bookmarks、tickets、ticket_messages、
  announcements、exchange_discount_credits、code_redemptions、code_batch_claims、
  registration_codes、whitelist_serials、agent_levels、agents、agent_balance_logs、
  user_wallet_balances、wallet_ledger、wallet_topup_orders、agent_purchases、
  agent_sales、user_devices、login_logs、password_reset_tokens、danmu_api_tokens、
  email_verification_codes、admin_magic_links、admin_magic_exchange_codes、
  share_guard_events、ai_usage、invitation_codes、invitation_records、
  invite_rebate_accruals、invite_promoter_profiles、invite_trial_codes、
  invite_trial_grants、coupon_codes、coupon_usages、movie_requests、
  movie_request_supplements、movie_request_votes、governance_reports、
  governance_review_votes、governance_suspensions、system_metrics、alert_rules、
  alerts、media_requests、reviews、governance_audit_logs、governance_freezes、
  tg_bind_codes、tg_update_digest_sent、tg_proactive_notices、revoked_jwt、
  user_web_sessions、revoked_token_families、api_keys、user_totp、user_passkeys、
  user_platform_api_keys、panel_activity、probe_4k_results、emby_image_obs_daily、
  teams、team_members、team_orders、plugin_registry、plugin_kv。
- **媒体域 76 张**（`backend/emby_server/models.py`，按簇分步 touching）：
  emby_libraries、emby_dynamic_library_items、emby_items、emby_people、
  emby_user_person_favorites、emby_media_segments、emby_media_streams、
  emby_user_media_data、user_nextup_dismissals、danmaku_comments、danmaku_mutes、
  emby_playback_sessions、emby_play_start_events、emby_watch_stream_activity、
  user_traffic_usage_daily、line_traffic_usage_daily、user_traffic_exchange_logs、
  emby_item_facets、emby_scan_dirs、emby_nfo_caches、emby_scan_runs、
  emby_identify_review_tasks、emby_visibility_tasks、emby_item_visibility_decisions、
  emby_visibility_events、emby_media_aliases、emby_library_scan_presets、
  enrich_flip_events、emby_item_hidden_ledger、storage_mounts、library_sources、
  library_source_health、emby_cover_mirrors、emby_transfer_variants、
  emby_direct_issue_logs、emby_transfer_jobs、emby_transfer_throttle_waivers、
  transfer_decision_rounds、drive_api_error_events、drive_play_access_events、
  emby_missing_episode_records、emby_missing_episode_fill_attempts、
  transfer_content_manifests、transfer_deliveries、playback_delivery_plans、
  emby_series_follows、mount_credentials、user_storage_bindings、pan115_accounts、
  pan115_raw_nodes、pan115_sync_checkpoints、pan115_life_events、
  yun139_account_pools、yun139_account_pool_members、emby_api_tokens、
  chase_file_snapshot、chase_run、chase_source_state、
  emby_library_list_projection、emby_library_list_projection_staging、
  emby_item_artwork_overrides、emby_item_sort_projection、emby_home_sections、
  directory_scan_snapshots、variant_availability、enrich_stage_records、
  role_templates、user_role_templates、role_template_source_path_grants、
  user_source_path_grants、library_access_grants、source_path_policies、
  drive_oauth_states、emby_search_term_stats、emby_search_term_overrides、
  emby_episode_still_attempts。
- **单例 1 张**：external_failure_counts（`emby_server/external_failure_counts.py`）。

## 4. 依赖关系（实测 import 文件数）

| 发起方 | →根服务层 | →emby_server | →plugins | →tg_bot |
|---|---|---|---|---|
| api/（87 文件） | 85 | 31 | 6 | 4 |
| emby_server/（177 文件） | 32 | 121（包内互引） | 3 | 3 |
| plugins/ | 0（走 core_api 门面） | 0 | 6（包内） | 3 |
| tg_bot/ | 3 | 6 | 2 | 21（包内） |
| integrations/ | 0 | 0 | 0 | 0 |

读法：根目录是共享服务层（api 几乎全体依赖它）；emby_server 是自成一体的大引擎
（包内互引最密，整簇搬）；api 是 HTTP 壳；plugins 靠门面隔离、边界最干净；
tg_bot 是消费方；integrations 是纯叶子。迁移顺序与依赖方向一致：先搬被依赖少的
供给侧（中继），最后搬人人都依赖的根服务层与业务核心。

## 5. 横切能力清单（迁移时只许收敛成一套）

### 鉴权（现行 5 套，并存有历史原因，Go 侧收敛为一个 identity 包）
1. 站内 JWT：`backend/security.py`（签发/校验、token_version、bcrypt-sha256 密码哈希），
   消费方含 api/user.py、websocket.py、api/emby_portal.py 等 13 个文件涉及 jwt 字样。
2. 管理端：`api/admin_auth.py` + `admin_accounts.py`/`admin_roles.py`（RBAC）、
   `api/admin_magic.py`（免登录链接换码）、`api/admin_passkeys.py`、`api/admin_totp.py`。
3. Emby 令牌：`emby_server/auth.py` 的 `issue_token()` → `emby_api_tokens` 表，
   请求头 `X-Emby-Token`；播放器登录黑名单在此执法（只拦新签发）。
4. API Key：`backend/api_key.py` + `api_keys`/`user_platform_api_keys` 表 +
   `api/admin_apikey.py`；节点间 `backend/node_auth.py`；路径级 `emby_server/path_auth.py`。
5. 求片/外部服务凭据：各服务 config JSON 内的密钥字段（脱敏回显口径已统一在
   servers 的 mask/merge 逻辑上，#585 后 MP 只认 api_token）。

### 配置读取（现行 2 条通道 + 环境变量散读）
1. .env/环境变量：实测 **107 个文件**触碰 `os.environ/os.getenv`（含 database.py 的
   DATABASE_URL、DB_POOL_SIZE 等只读 env 键）。
2. SystemConfig（库内键值）：`config_service.py`（读写+schema 校验）+
   `config_schema.py`（键注册表）+ `config_self_heal.py`（自愈补种），
   实测 41 个文件调用 config_service/get_config；store 热读缓存 TTL 60 秒。
- Go 侧口径：`internal/config` 已按同键名承接第 1 条；第 2 条随第 6 步进 core，
  且只许一个带缓存的 reader，不许各包直查 system_configs 表。

### 限流（1 套通用 + 多套领域限流）
1. 通用：`backend/ratelimit.py`（按路径规则，/api/health 豁免）。
2. 领域：`emby_server/stream_limits.py`（并发流）、`emby_server/shared_quota_pace.py`、
   `backend/traffic_gate.py`、`traffic_quota.py`、`line_quota.py`、
   `api/admin_login_lockout.py`（登录锁定）、中间件 DownloadGuard/AccessGuard。
- Go 侧口径：只建一个 limiter 库，领域限流以策略参数注入，不许各包自造计数器。

### 错误码（现行没有统一错误码体系——盘点结论）
- `error_lexicon.py` 是「错误文案翻译词典」（100 条高频错误→大白话→排查步骤，
  供健康页/日志旁展示），不是错误码体系。
- 接口错误靠 FastAPI `HTTPException` 在 **107 个文件**里各自抛，detail 文案即契约，
  前端按状态码+文案消费；管理端另有契约脚本钉住路径清单。
- Go 侧口径：不许借迁移发明新错误码；每步迁移按「状态码+detail 文案」逐字对拍，
  错误形状先在第 0 步对拍工具上钉住，后续步骤沿用。

### 签名校验（现行 3 套，用途不同，Go 侧共用一个 crypto 包与密钥口径）
1. Ed25519：`backend/signing_util.py`（canonical_bytes/sign/verify/generate_keypair），
   用于插件包验签与授权（license_client.py）。
2. 播放签名：`emby_server/play_sign.py`（HMAC 签名、TTL 按条目时长签发）+
   `playback_security.py`（防盗链：签名+来路检查）。
3. 凭据密封：`emby_server/secret_sealing.py`（挂载凭据等静态加密）。

## 6. 迁移批次映射与建议冻结点

| 区域 | 批次 | 建议冻结点（该步开工即冻结 Python 侧对应文件的新功能，只修 P0/P1 且两边同步） |
|---|---|---|
| emby_server 播放供给与中继簇 | 1 | streaming/stream_routes/relay_hot_cache/edge_cache/delivery_plan 等 |
| emby_server 图片簇 + 搜索/列表读模型 + api 只读浏览 | 2 | image_*、library_covers*、search*、list_projection 等 |
| 后台工人实现（探测/截图/字幕/缺集/人物/维护） | 3 | probe_worker、episode_still_worker、maintenance 等 worker 文件 |
| 扫描/识别/补资料/挂载/Drive 供给 | 4 | scanner、enrich_*、identify_*、metasources、mounts*、drive_*、transfer* |
| Emby 协议面（api/portal/auth/session）+ EA + 门禁与黑名单 | 5 | emby_server/api.py、portal.py、auth.py、playback_gate、player_blacklist |
| 根服务层业务核心 + api 业务接口 + plugins + tg_bot + integrations | 6 | wallet/subscriptions/media_seek/mp_*、plugins/、tg_bot/ 全部 |
| 横切（鉴权/配置/限流/签名） | 随各步收敛 | 每步只搬该步用到的切片，最终在第 6 步收口为一套 |

## 7. 未知项与说明

- 未逐文件统计 404 个文件的行数（只有目录级总量）；逐文件职责以簇为粒度，
  簇内长尾小工具文件未逐个展开，需要时在对应步骤开工前补细盘。
- emby_router 内部路由条数未逐条计数（只数了 main.py 的 include_router 约 90 次）；
  第 5 步开工前需出协议面路由全清单做对拍基线。
- EA（emby_api）与 EM 共用模型与库，其 900 行只是壳；真实协议逻辑在 emby_server。
- 本盘点基于 2ea874a7 单点快照；后续每步开工前先 fetch 复测 tip 并增量更新本文件。
