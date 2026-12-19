# 第 6 步规格：业务核心（business-spec）

> 定格清单口径（GOAL.md）：第 6 步＝业务核心（订阅/钱包账本、求片与 MP 对接、插件体系、TG 通道、管理端接口，约 1–2 周，最后动）；第 5 步收口后按全链贯通亲令自动接续，第 6 步完接第 7 步收口。
> 本单只出盘点＋规格＋切片计划，不写业务实现代码。盘点基准：cedar-stack GitHub main 克隆 `~/workspace/tmp/cedar-ref`（2026-12-01 实查）；Go 侧现状以 aetrix-go main tip `db1ce750` 为准。
> **验收总门（用户亲定，硬门）：账目对拍分毫不差——同一批操作在新旧两边跑出同一余额、同一到期时间、同一流水，才许切换。** 任一片账目对拍不过，该片不许开灰度。

## 1. 范围与总原则

### 1.1 范围

本步搬 cedar-ref/backend 中尚未被 Go 接管的全部业务面：

- 账号与门户会话：注册/登录 JWT 签发本体、web 会话、改密/找回、安全面（TOTP/passkey/设备/登录日志）、管理端登录与免登录链接；
- 经济簇：订阅套餐与发放、钱包账本与充值（易支付）、兑换码、优惠券、邀请（返利/福利码/体验码三套分清）、代理分销、团队、流量购买/兑换、自动续订、观看结算入账；
- 求片与 MP 对接：求片反馈（media_seek 本体）、外部服务（remote_servers）、MoviePilot 客户端与手动触发、到货衔接；
- 插件体系：宿主框架（registry/host/core_api/验签安装/调度器）、常驻分发路由、内置插件（工单/主动通知/TG 榜单与更新摘要/Bangumi 元数据）、插件管理端；
- TG 与通知：notifications 全渠道（站内/邮件/SeekLi/TG/Webhook）、TelegramChannel 最小发送通道、tg_bind、tg_bot 包本体、管理端人工公告；
- 管理端接口全量：/api/admin/* 剩余全部（配置、用户、媒体治理、扫描治理、审计、仪表盘、站点与内容、许可证等）；
- 业务背景作业：auto_renew、订阅提醒、求片到货盯梢等仍在 Python `background_tasks.py` 的业务类任务（扫描/刮削类已在第 3/4 步接管，不重盘）。

不属于本步：Emby 协议面（第 5 步已收口，含 play_sign/门禁/令牌校验）、只读媒体面（第 2 步 readapi）、中继字节面（第 1 步）、工人执行面（第 3/4 步）——本步只收它们在业务侧的接触点（§3 边界表）。

### 1.2 红线（现行定版，逐字承接，实现不许漂移）

1. **货币口径**：全站美元、美分计价（`*_fen` 键名不变、语义＝美分）；只用现金余额一种货币，无积分/能量第二货币；充值走易支付收人民币，按下单时快照汇率（市场价＋2% 缓冲、可配）入账美元，手续费 5%（管理端可配）；购流量 $0.30/100GB 起、最低 100GB（价格可配）；订阅购买走余额。
2. **订阅目录**：只开国际线路 2 档（id1 Global 国际版 $1.20/30 天/500GiB；id2 Global 家庭版 $3.60/1.5TiB/子账号 2/同时播放 2 路）；时长档 1/3/6/12 个月、仅年付折扣（11 个月价）；发放统一走 `_grant_subscription`（已有 active 顺延；站内 365 天＝12 个月）。
3. **兑换码一人一批一码**：同批再兑拒绝、并发同批只成一单，余额码与订阅码都管；存量不追溯。
4. **邀请三套分清**：普通邀请返利（`invite_rebate.py`，按每位好友累计付费计、前 $50 按 5%、超出 1%）保留；福利邀请码（累计成功充值满 $10 可发）保留；推广奖励（promotion.py）已于 2026-11-29 整套删除、**不许复活**；`invite_promoter_profiles` 是返利档案不许删。
5. **播放门禁已定版**（第 5 步承接）：有有效订阅或团队播放资格即可播、管理员不豁免、绑盘已下线——本步的订阅/团队发放是门禁的**数据来源**，发放口径变＝门禁变，不许顺手改。
6. **插件生命周期口径**（2026-11-29 定版）：启停/卸载热生效、不重启容器；内置插件卸载落墓碑态、重启不复活；插件只许走 `ctx.core` 门面，不许直碰核心表（框架现状对 emby_server 直接 import 为 0，此隔离不许破）。
7. **MP 对接口径**（2026-11-29 定版）：站内对接 MoviePilot 只用 API 密钥（`X-API-Key`），不许恢复用户名/密码换 JWT 的路径；管理端添加外部服务只填地址＋密钥。
8. **TG 公告口径**：站内广播已取消，公告只走 TG 正式群；公开公告不写具体原因、不点名账号；机器人令牌只存 `system_configs.telegram_bot_token`，不进日志/仓库。
9. **生产特意关着的键保持关**：`chat_points_enabled`、`altmeta_enabled`、`system_alerts_enabled` 写进文件配置当默认值、保持关；摘面板键前先保值（`enrich_batch` 生产 200、`db_pool_size` 生产 25 是 env 侧既有保值例）。
10. **服务器地址不公开**：客户端服务器地址只许登录后经后端端点下发给订阅用户，公开面（安装页/落地页）不许出现。
11. **账号体系**：只用网站账号（WebUser）一套；删号清单含 `revoked_jwt` 等 10 表（第 5 步已记），本步用户管理写路径逐字承接。

### 1.3 Go 最佳方案纪律（用户 2026-11-29 亲定，长期规矩）

同前步：有界 goroutine 池＋channel 派活、PG `FOR UPDATE SKIP LOCKED` 认领、每任务带 context、errgroup＋SetLimit、指数退避＋抖动、官方 rate 限流、单任务 panic recover 隔离、slog 结构化日志；标准库＋pgx 手搓，不用重型队列框架。账本类额外一条：**写路径串行化靠 PG 行锁＋幂等键，不靠进程内锁**（多进程/灰度期双进程并存，进程内锁无效）。

## 2. 全量盘点（cedar-stack 实查，2026-12-01）

路由计数口径：对 `backend/api/*.py` 装饰器静态提取（`@router.get/post/put/patch/delete`），共 **554 条**；另有 `api/plugin_dispatch.py` 用 `api_route` 全方法全捕获 2 条（§2D），合计 **556 条**。前缀以文件内 `APIRouter(prefix=...)` 为准；标「主装配」的表示前缀在 `main.py` include 时或同文件多段定义、逐条以运行期路由表为准（实施首片照第 5 步 S1 法从运行 app 导出全表做基线）。`main.py` 本体另有 `/api/health`、`/api/health/detailed`、`/speedtest/bin` 与前端兜底路由（非业务面，第 7 步部署收口时处置，本步只登记）。

### 2A. 账号与门户会话（JWT 本体在此收口）

| 编号 | 面 | 现行实现 | 路由 | 数据表 | 外部依赖 | 钱相关 |
|---|---|---|---|---|---|---|
| A1 | 门户登录/注册/登出 | `api/emby_portal.py`（auth_router `/api/user/auth`＋password_reset_router `/api/auth`，18 条）＋`security.py`（335 行：`create_access_token` 载荷 `sub`＋`tv=token_version`＋`fid`、`decode_token`、`enforce_token_freshness`、jti 吊销） | POST 为主 14 | `web_users`、`revoked_jwt`、`user_web_sessions`、`revoked_token_families`、`password_reset_tokens`、`email_verification_codes` | SeekLiMailChannel 发码（§2E） | 否 |
| A2 | 用户自助面 | `api/user.py`（`/api/user`，30 条：资料/改密/头像/设备/删除账号等） | GET 17/POST 11/DELETE 2 | `web_users`、`user_devices`、`login_logs` | — | 改密触发令牌全量吊销（安全写） |
| A3 | 账号安全面 | `api/account_security.py`（`/api/user/security`＋`/api/platform`，15 条）＋`account_security.py`、`devices.py`、`usernames.py` | 混合 | `user_totp`、`user_passkeys`、`user_devices`、`login_logs`、`user_platform_api_keys` | WebAuthn/TOTP 本地算法 | 否 |
| A4 | 管理端登录 | `api/admin_auth.py`（4 条）＋`admin_accounts.py`、`admin_roles.py`、`api/admins_admin.py`（`/api/admin/admins`，4 条） | POST 3＋CRUD | `admin_users`、`admin_roles`、`admin_logs` | — | 否 |
| A5 | 免登录链接 | `api/admin_magic.py`（5 条）：密钥只存 SHA-256 哈希、60 秒一次性交换码、每次使用写 AdminLog 审计 | GET 2/POST 3 | `admin_magic_links`、`admin_magic_exchange_codes`、`admin_logs` | — | 否（高敏面） |
| A6 | 登录锁定/限流横切 | `ratelimit.py`、`security.py` 内 login_lockout、`authlog.py`、`api/admin_login_lockout.py`（2 条） | — | `login_logs`＋Redis 窗口 | Redis | 否；第 5 步 S6 已在协议面复刻滑动窗口，本步收口为全仓一套（inventory 横切口径） |
| A7 | TG 绑定 | `api/tg_bind.py`（`/api/user/telegram`，4 条）＋`tg_bind.py` | POST 2/GET 1/DELETE 1 | `tg_bind_codes`、`web_users`（tg 字段） | TG Bot API 校验 | 否 |
| A8 | 子账号管理 | `api/sub_accounts.py`（`/api/user`，3 条）＋`sub_accounts.py`：独立 WebUser、上限＝套餐 `sub_account_limit`、子账号禁经济动作（后端 403） | POST/DELETE/GET | `web_users`（parent 关联）、`user_subscriptions`（按主账号算） | — | **是**（权益边界写） |
| A9 | 用户授权/发放（管理端） | `api/admin_user_grants.py`（1 条）＋`user_grants.py`、`user_lifecycle.py` | GET 1＋服务层 | `user_subscriptions`、`wallet_ledger` | — | **是**（管理员直发订阅/余额） |
| A10 | 找回密码 | A1 内 password_reset_router：令牌哈希存库＋30 分钟有效＋双端点＋限流/防枚举（账号不存在统一应答） | POST | `password_reset_tokens` | EmailChannel（seek.li） | 否 |

第 5 步接触点回收：第 5 步 §2 B5 记的三个 JWT 接触点（`get_admin_or_emby_user` 的 JWT 优先回落、拼播放 URL 时 JWT 改发 play_sign、门户账号卡下发 web 专用令牌）已在 Go proto 侧按 Python 现行行为落地；本步搬 JWT **签发/校验本体**后，三处接触点的校验实现须收敛到同一 Go 实现，不许留两套 freshness 判定。

### 2B. 经济簇（钱面全集；写路径单独成列见 §2B-2）

#### 2B-1 面盘点

| 编号 | 面 | 现行实现 | 路由 | 数据表 | 外部依赖 |
|---|---|---|---|---|---|
| B1 | 套餐与订阅（用户端） | `api/economy.py`（`/api/user/economy`，7 条）＋`subscriptions.py`（266 行：`_grant_subscription` 发放本体）、`entitlements.py` | GET 5/POST 2 | `subscription_plans`、`user_subscriptions`、`subscription_orders` | — |
| B2 | 钱包（用户端） | `api/wallet.py`（`/api/user` 下 wallet 段，8 条）＋`wallet.py`（373 行：余额/流水唯一写口） | GET 4/POST 4 | `user_wallet_balances`、`wallet_ledger` | — |
| B3 | 充值（易支付） | `api/wallet.py` topup 段＋`wallet_topup.py`、`payment_gateway.py`（商户三键管理端自填）、汇率服务（Frankfurter 主源＋open.er-api 兜底＋缓存价再兜底＋手填覆盖，生效价＝市场价＋2%） | POST orders＋网关回调（notify） | `wallet_topup_orders`、`wallet_ledger` | 易支付网关、Frankfurter/open.er-api 汇率 |
| B4 | 兑换码 | `codes.py`（1230 行）＋`api/admin.py` 内码管理段＋B2 redeem 端点：格式 `REN-<base32-20>`、整批共用 `new_batch_id()`、`reward_type="balance"`/订阅码、生成入口 `POST /api/admin/registration-codes/generate` | 兑现 POST 1＋管理生成/列表 | `registration_codes`、`code_redemptions`、`code_batch_claims`（一人一批一码的并发闸） | — |
| B5 | 优惠券 | `api/coupons_admin.py`（`/api/admin/economy/coupons`，8 条）＋`coupons.py`＋B1 quote 端点 | 管理 CRUD＋quote POST | `coupon_codes`、`coupon_usages` | — |
| B6 | 邀请返利 | `api/invitation.py`（`/api/user/invite`，8 条）＋`invite_rebate.py`（计提/冲正）、`invite_promoter.py`（档案） | GET 5/POST 3 | `invitation_codes`、`invitation_records`、`invite_rebate_accruals`、`invite_promoter_profiles` | — |
| B7 | 福利码/体验码 | `api/invitation.py` trial 段＋`invite_trial.py`；`api/welfare_admin.py`（2 条，福利门槛配置：累计成功充值满 $10） | POST claim 等 | `invite_trial_codes`、`invite_trial_grants`、`wallet_topup_orders`（累计口径来源） | — |
| B8 | 代理分销 | `api/agent_center.py`（`/api/user/agent`，8 条）＋`api/agents_admin.py`（`/api/admin/agents`，13 条）＋`agents.py`（327 行）：等级/折扣全可配、代理身份管理员指定、进货花代理余额生成订阅码、核销归属出码代理、账目全程留痕 | 用户 GET 7/POST 1；管理 13 | `agent_levels`、`agents`、`agent_balance_logs`、`agent_purchases`、`agent_sales` | — |
| B9 | 团队 | `api/teams.py`（`/api/user/teams`，7 条）＋`api/admin_teams.py`（5 条）＋`teams.py`（790 行）：购买制（Global 起订 10TB $10/月、Premium 起订 5TB $20/月，单价/起订管理端可配）、子账户数＝流量 GB/100、成员＝团长建的子账户、无邀请码入团 | 用户 7＋管理 5 | `teams`、`team_members`、`team_orders` | — |
| B10 | 流量购买/兑换 | `api/traffic.py`（`/api/user`，3 条）＋`traffic_quota.py`、`traffic_gate.py`、`line_quota.py`：时间换流量是**包型**（半月包扣 15 天抵 50% 当月配额、整月包扣 30 天抵 100%，从已用记录扣除让剩余恢复）；余额购流量自由输入 GB＋预览＋快捷 chips | POST 2/GET 1 | `user_subscriptions`（配额字段）、`wallet_ledger`、用量记录（第 5 步流量面已对齐读口径） | — |
| B11 | 自动续订 | `auto_renew.py`＋`background_tasks.py` 调度：余额自动续订**不开**（定版）——现行只有到期提醒与扣款前通知类任务，实施时以代码实查为准，不许把「续订」做成自动扣款 | 后台 | `user_subscriptions`、`subscription_reminders` | 通知渠道（§2E） |
| B12 | 观看结算 | `emby_server/watch_settle.py`：Stopped 触发奖励结算（幂等键 `rewards_settled_at`）；第 5 步只搬了触发＋幂等标记，**入账本体在此** | 后台（协议面触发） | `wallet_ledger`、`emby_playback_sessions`（结算标记列） | — |
| B13 | 经济管理端 | `api/admin_economy.py`（19 条，GET 12/PUT 7：套餐/费率/汇率/门槛等配置）＋`api/admin_wallet.py`（8 条）＋`api/orders_admin.py`（3 条：关单/退款）＋`api/admin.py` 经济段 | 管理 30 | 全部经济表＋`system_configs` | — |
| B14 | 订阅提醒 | `reminders.py`＋`api/reminders_admin.py`（3 条） | 管理 3＋后台 | `subscription_reminders` | 通知渠道 |

#### 2B-2 钱相关写路径全列（账目对拍的操作样本来源）

用户侧写（动余额/订阅/配额）：
`POST /api/user/wallet/redeem`（兑换码兑现）、`POST /api/user/wallet/pay-subscription`（余额购订阅）、`POST /api/user/wallet/gift-codes`（礼品码生成，花余额）、`POST /api/user/wallet/topup/orders`（建充值单）、易支付 **notify 回调**（充值到账入账）、`POST /api/user/economy/payment/order`（订阅支付单）、`POST /api/user/economy/payment/coupon/quote`（券核价，写 `coupon_usages` 预占以代码实查为准）、`POST /api/user/traffic/exchange`（时间换流量包型抵扣）、`POST /api/user/traffic/buy-balance`（余额购流量）、`POST /api/user/teams/purchase`（团队购买）、`POST /api/user/teams/members`（建成员子账户）、`POST /api/user/agent/purchase`（代理进货）、`POST /api/user/invite/trial-codes/claim`（体验码领取发放）、`POST /api/user/sub-accounts`（家庭子账号建号，权益写）。

管理侧写（动账/动配置）：`POST /api/admin/economy/wallet/adjust`（人工调账）、`POST /api/admin/economy/orders/{id}/refund`（退款回钱包）、`POST /api/admin/economy/orders/{id}/close`、`POST /api/admin/agents/{id}/balance`（代理余额调整）、`POST /api/admin/agents` 及等级 CRUD、`POST /api/admin/registration-codes/generate`（批量生码）、`POST /api/admin/economy/coupons` 及 CRUD、`PUT /api/admin/economy/*` 配置族（费率/手续费/汇率缓冲/福利门槛/流量单价）、`PUT /api/admin/teams/config`＋`POST /api/admin/teams/{id}/activate`、返利冲正 `POST /api/admin/economy/wallet/rebate-reversals/{id}/retry|waive`、A9 管理员直发订阅。

后台写：`_grant_subscription` 全部调用点（购买/兑换/代理核销/团队开通/管理员直发/体验码）、`watch_settle` 结算入账、返利计提（充值/订阅付费触发）、自动到期处理（订阅过期状态推进）。

### 2C. 求片与 MP 对接

| 编号 | 面 | 现行实现 | 路由 | 数据表 | 外部依赖 |
|---|---|---|---|---|---|
| C1 | 求片反馈（用户端＋管理端） | `api/store_requests.py`（user `/api/user/store`＋admin `/api/admin/store`，4 条）＋`media_seek.py`（1246 行：按作品组织、5 种类型、先搜 TMDB 再发、同片汇聚、加权附议 `weighted_votes_for`（`weight_snapshot` 列在读）、管理员回复保留） | POST 1/GET 3 | `movie_requests`、`movie_request_supplements`、`movie_request_votes` | TMDB 搜索 |
| C2 | 求片推送 MP | `servers.py:705 push_media_seek`（本体不写求片行、管理端端点才写 push 字段）＋`api/servers.py`（`/api/admin/servers`，15 条） | 管理 15 | `remote_servers`、`movie_requests`（push 字段） | MoviePilot API（X-API-Key） |
| C3 | 外部服务管理 | `api/servers.py`＋`servers.py`（822 行）：remote_servers id 2＝MP（api_token 32 字符、is_active/is_enabled/last_check_ok）；添加只填地址＋密钥（key-only 已落地） | 同 C2 | `remote_servers` | MP 健康检查 |
| C4 | MP 客户端与手动面 | `moviepilot.py`（233 行）＋`mp_manual.py`（管理端手动搜索/订阅干预） | 随 C2 管理面 | — | MoviePilot API |
| C5 | 到货盯梢衔接 | `media_seek.sync_seek_library_row`（到货工人共用同一条同步行）；站内求片状态随入库推进 | 后台衔接点 | `movie_requests` | 第 4 步扫描工人（已 Go） |
| C6 | 缺集面（邻接） | `missing_episodes.py`＋`api/admin_missing_episodes.py`（4 条）；用户端缺集展示随媒体面（第 2/5 步已覆盖读面） | 管理 4 | 缺集表（第 4 步工人写） | MP 补集（C4） |

注：`media_requests` 表也在 models 清单中（与 `movie_requests` 并存）——两表关系（历史遗留/别名/另一功能）本单未逐行核，列入 §11 未知项，S3 开工前查清，不许盘错表。

### 2D. 插件体系

| 编号 | 面 | 现行实现 | 路由/形态 | 数据表 |
|---|---|---|---|---|
| D1 | 宿主框架 | `plugins/`：`manifest.py`（清单校验）、`registry.py`（467 行，注册与生命周期状态机含墓碑）、`host.py`（403 行，宿主契约＋dispatch）、`events.py`（进程内事件总线）、`scheduler.py`、`packages.py`（Ed25519 验签安装）、`core_api.py`（348 行，`ctx.core` 门面） | 进程内 | `plugin_registry`、`plugin_kv` |
| D2 | 常驻分发路由 | `api/plugin_dispatch.py`：插件路由不进 FastAPI 路由表；用户侧 `ALL /api/plugins/{plugin_id}/{path:path}`、管理侧 `ALL /api/admin/plugins/{plugin_id}/ext/{path:path}`；宿主先鉴权、未启用/未登记/无路由一律 404；管理侧分发写审计 | 全捕获 2 条 | `admin_logs`（审计） |
| D3 | 插件管理端 | `api/admin_plugins.py`（`/api/admin/plugins`，10 条：列表/安装/启停/卸载/配置） | GET 3/POST 5/PUT 1/DELETE 1 | `plugin_registry` |
| D4 | 内置插件·工单 | `plugins/builtin/tickets.py`（批 1 已从核心搬入） | 经 D2 分发 | `tickets`、`ticket_messages`（表仍在核心 models） |
| D5 | 内置插件·求片 | **未搬**：批 2 只做解耦（`#583`），批 3 搬家未派工；现行求片本体仍在 C1 核心面 | — | 同 C1 |
| D6 | 内置插件·其余 | `proactive_notify.py`（主动通知）、`tg_rankpush.py`、`tg_updatedigest.py`（与 §2E 的 tg_bot 同名功能双落点，见风险 R-9）、`meta_bangumi.py` | 经 D2/事件总线 | `plugin_kv`、`tg_update_digest_sent`、`tg_proactive_notices` |
| D7 | 插件调度/事件消费 | `plugins/scheduler.py`＋`events.py`：入库通知、订阅到期等事件的插件侧消费 | 后台 | — |

### 2E. TG 与通知

| 编号 | 面 | 现行实现 | 形态 | 数据表/配置 |
|---|---|---|---|---|
| E1 | 通知中枢 | `notifications.py`（1291 行）：NotificationChannel 基类＋InApp/Email/SeekLiMail/Telegram/Webhook 五渠道＋第 773 行起的聚合发送面；`notify_prefs.py`（用户偏好） | 服务层 | `notification_history`、`station_messages`、`web_users` 偏好列 |
| E2 | TelegramChannel | `notifications.py:383`：Bot API sendMessage/sendPhoto/sendMediaGroup、send_rich；token 构造入参、enabled＝bool(token)；调用方从 `system_configs` 读 `telegram_bot_token`（notifications.py:743） | 出站 HTTPS | `system_configs.telegram_bot_token` |
| E3 | 入库播报 | 入库事件→TG 频道（-1004367449992 口径在配置）：消息 4096 字符上限分片（2026-11-27 事故口径：超长集号堵批，分片/截断口径逐字承接） | 事件驱动 | 同 E2 |
| E4 | 管理端人工公告 | 管理端写公告→TelegramChannel 发正式群（-1003659079847）；机器人本体玩法已删、只保留最小发送通道（2026-11-13 定版 A） | 管理端端点（随 §2F 通告/站点组） | 同 E2 |
| E5 | tg_bot 包本体 | `tg_bot/`（27 文件/9372 行，inventory §2.5）：poller 长轮询经 `background_tasks.py` TaskSpec `tg_bot_poller` 启动；handlers/callbacks/features（带插件状态门）/rankpush/updatedigest/login_token 等 | 后台进程内 | `tg_bind_codes` 等 |
| E6 | 邮件通道 | EmailChannel＋SeekLiMailChannel（seek.li 开放 API、日限 100 封、send 的 to 必须单个字符串——2026-11-25 事故口径）；验证码/找回/订阅提醒共用 | 出站 HTTPS | seek.li 凭据在配置 |
| E7 | 站内信 | InAppChannel＋`station_messages`；站内信页面已删（2026-11-18），通道与历史表仍在——去留随 S4 定（见 R-10） | 服务层 | `station_messages` |

### 2F. 管理端接口（/api/admin/* 全量，按组）

装饰器口径管理端约 380 条（含主装配前缀）。按组盘点（组内逐条路由在实施首片导出基线）：

| 编号 | 组 | 实现文件 | 条数 | 说明 |
|---|---|---|---|---|
| F1 | 仪表盘/概览 | `admin_dashboard.py`、`panel_stats.py`、`panel_feed.py`（服务层） | 1＋服务层 | 含「正在看」实时节（读 `emby_playback_sessions` 未结束行，表契约第 5 步已锁） |
| F2 | 用户与账号 | `admin.py`（2230 行，主装配）用户段、`admin_passkeys.py`、`admin_totp.py`、`admin_user_favorites.py`、`admin_people.py` | ~45 | 含删号（10 表清单）、改密、封禁 |
| F3 | 经济管理 | §2B B13 | 30 | 钱面，随账本片 |
| F4 | 媒体治理 | `admin_media_governance.py`、`admin_identify_review.py`（人工认亲任务处理端——第 4 步只保证写入形态，处理端在此）、`admin_artwork.py`、`admin_segments.py`、`admin_subtitles.py`、`library_cover.py`、`library_order.py` | ~30 | 与第 4 步工人写面衔接 |
| F5 | 扫描/刮削治理 | `admin_scrape.py`（55 条，本组最大）、`admin_search.py`、`admin_tasks.py`、`admin_services.py` | ~68 | 含 D-S4-10 挂账：`scan_queue` 的 cancel 与 snapshot/live_payload API 读面仍在 Python（第 4 步规格挂账第 6 步） |
| F6 | 播放治理 | `playback_admin.py`（11 条）、`admin_player_blacklist.py`（黑名单配置写面，执法在第 5 步 S6/S7）、`admin_probe_4k.py`、`admin_watch_together.py` | ~18 | 黑名单写面与第 5 步执法点口径必须同源 |
| F7 | 配置与站点 | `admin.py` 配置段、`capabilities_admin.py`、`admin_landing.py`、`admin_site_drawer.py`、`admin_privacy.py`、`homepage_sections.py`、`admin_softdecode.py`、`admin_login_lockout.py`、`admin_alerts.py`（`system_alerts_enabled` 关着保值） | ~30 | 配置写走 `config_service`＋schema 校验＋自愈补种，三件套整体搬 |
| F8 | 订阅外围 | `admin_invitation.py`（9 条）、`welfare_admin.py`、`reminders_admin.py`、`admin_series_follows.py` | ~16 | 随经济簇 |
| F9 | 团队/代理管理 | `admin_teams.py`、`agents_admin.py` | 18 | 随经济簇 |
| F10 | 外部服务/节点 | `servers.py`（C2/C3）、`emby_servers.py`、`realms.py`（13 条）、`admin_license.py`（授权站对接） | ~36 | realms 与第 5 步 DV-23 口径衔接 |
| F11 | 插件管理 | `admin_plugins.py`＋`plugin_dispatch.py` 管理侧 | 10＋全捕获 | 随插件片 |
| F12 | 审计与治理 | `admin_audit.py`、`admin_ops.py`（32 条）、`governance_admin.py`、`governance_report.py` 管理侧、`admin_readonly.py` | ~48 | governance（举报/治理）归属见 R-11 |
| F13 | 杂项 | `setup.py`（初始化）、`admin_danmaku.py`、`admin_danmu_api.py`、`install_app.py` 管理侧、`guide` 管理面 | ~15 | 弹幕归属见 R-12 |
| F14 | 告警 | `admin_alerts.py`＋`system_alerts.py`、`health_report.py`、`governance_report.py` 服务层 | ~7 | 巡检/审计口径第 7 步更新，本步只搬面 |

### 2G. 邻接面与业务背景作业

| 编号 | 面 | 现行实现 | 归属口径 |
|---|---|---|---|
| G1 | 一起看 WS 本体 | `watch_together.py`＋`websocket.py`（`websocket_router` 在 main.py 装配）：房间只传控制信号、房主独控、服务端拒成员信号（第 5 步已对拍签发判定点，WS 通道本体在此） | 本步（S2 或 S5 附带，见切片） |
| G2 | 设备管理端点本体 | `devices.py` 端点段（登记/touch 已随第 5 步 S6 消费，列表/踢除端点在此） | 随 A3 |
| G3 | 站点公开面 | `api/site.py`（`/api/site`，10 条全 GET）、`api/guide.py`、`integrations/`（branding/landing_content/privacy_policy/store/site_drawer/geoip/mail/proxy/community） | 随 F7；geoip 与 DV-17/DV-35 同源（登录日志 region），一并核 |
| G4 | 面板 v4（探险家日志） | `api/panel.py`（`/api/panel`，9 条，`PANEL_V4_ENABLED` 默认开） | 存疑：前端探险游戏壳已删（2026-11-18），API 仍在——见 R-13 |
| G5 | 治理/举报（用户侧） | `api/governance_report.py`（user＋admin 双侧 10 条）＋`governance.py` | 见 R-11 |
| G6 | 弹幕 | `api/danmaku.py`（用户 2 条）、`api/danmu_api.py`（9 条，含公开 token 面）、协议面 A14（第 5 步挂账） | 见 R-12 |
| G7 | 业务背景作业 | `background_tasks.py` 内业务类 TaskSpec：auto_renew 链、订阅提醒、tg_bot_poller（E5）、求片到货盯梢衔接（C5）等；扫描/刮削类已 Go 化不重盘 | 随各所属片 |
| G8 | 健康/自检面 | `main.py` `/api/health(/detailed)`、`health_report.py` | 第 7 步部署收口，本步只登记 |
| G9 | 许可/授权站对接 | `license_client.py`、`api/admin_license.py`、capabilities（`capabilities_admin.py`＋`realms.py` 邻接） | 随 F10；DV-31（license 畸形令牌边角）在此收口 |
| G10 | 播放状态/偏好小面 | `api/play_status.py`（1 条）、`api/player_prefs.py`（2 条）、`player_prefs.py` | 随 S2 附带 |

### 2H. 数据表清单（本步相关，models.py 实查）

账号：`web_users`、`admin_users`、`admin_roles`、`admin_logs`、`user_web_sessions`、`revoked_jwt`、`revoked_token_families`、`password_reset_tokens`、`email_verification_codes`、`admin_magic_links`、`admin_magic_exchange_codes`、`user_devices`、`login_logs`、`user_totp`、`user_passkeys`、`user_platform_api_keys`、`api_keys`、`tg_bind_codes`。
经济：`subscription_plans`、`user_subscriptions`、`subscription_orders`、`subscription_reminders`、`user_wallet_balances`、`wallet_ledger`、`wallet_topup_orders`、`registration_codes`、`code_redemptions`、`code_batch_claims`、`exchange_discount_credits`、`coupon_codes`、`coupon_usages`、`invitation_codes`、`invitation_records`、`invite_rebate_accruals`、`invite_promoter_profiles`、`invite_trial_codes`、`invite_trial_grants`、`agent_levels`、`agents`、`agent_balance_logs`、`agent_purchases`、`agent_sales`、`teams`、`team_members`、`team_orders`、`user_play_lines`（线路/配额邻接）。
求片：`movie_requests`、`movie_request_supplements`、`movie_request_votes`、`media_requests`（关系未核，§11）、`remote_servers`。
插件/通知/TG：`plugin_registry`、`plugin_kv`、`tickets`、`ticket_messages`、`notification_history`、`station_messages`、`announcements`、`tg_update_digest_sent`、`tg_proactive_notices`。
治理/杂项：`governance_reports`、`governance_review_votes`、`governance_suspensions`、`governance_audit_logs`、`governance_freezes`、`alert_rules`、`alerts`、`system_metrics`、`danmu_api_tokens`、`panel_activity`、`probe_4k_results`、`share_guard_events`、`ai_usage`、`whitelist_serials`、`server_realms`、`server_realm_lines`、`emby_servers`、`plan_server_relations`、`user_emby_accounts`、`emby_sessions`、`movie_bookmarks`、`reviews`。
配置：`system_configs`（全步共用，§5 灰度键亦走此表＋config_schema 注册）。

## 3. 与已迁面的边界（汇总）

| 已迁面 | 本步接触点 | 口径 |
|---|---|---|
| 第 1 步 relay | 无业务接触（字节面独立） | — |
| 第 2 步 readapi | DV-22：详情面 `playEligibleTeam` SQL 列名 bug（`t.owner_user_id` 应为 `owner_id`）恒 False——S6 团队资格实现落地时**统一资格实现**一并修，修法走 cedar 小 PR＋Go 同步，不在本步大片里顺手改 | 见 R-4 |
| 第 3/4 步 workers/scan | F5 的 scan_queue API 读面（D-S4-10 挂账）；C5 到货同步行共用函数；F4 人工认亲处理端 | 随 S5/S3 |
| 第 5 步 proto | JWT 三接触点收敛（§2A）；B12 结算入账本体；E3 触发点；DV-25 inline 执行接线、DV-26 transfer 深格对拍、DV-39 凭据面、DV-40 oauth 收回钩子（§10 逐条） | 随 S7/S4 |
| 插件批 0/1/2（Python 侧） | 框架＋工单已插件化、求片已解耦未搬家（批 3） | 与 S1/S3 合流，见 R-2 |

## 4. 切片顺序（先稳妥后核心、管钱压轴；每片独立上线、可单独回滚）

| 片 | 范围（盘点编号） | 风险 | 一句话 |
|---|---|---|---|
| **S1** | 插件体系：D1–D4、D6、D7、F11 | 低 | 隔离最干净的一块（inventory 评价：对 emby_server 直接 import 为 0），作本步试点；工单随插件走 |
| **S2** | 账号与门户会话：A1–A10、G1、G2、G10、DV-40 附带 | 中高 | JWT 签发/校验本体收口，第 5 步三接触点收敛到同一实现；一起看 WS 本体随此片 |
| **S3** | 求片与 MP 对接：C1–C6、D5（插件批 3 合流） | 中 | 求片本体＋外部服务＋MP 客户端；D5 的搬家形态见 R-2 |
| **S4** | TG 与通知：E1–E7 | 中 | 全渠道＋TelegramChannel＋入库播报；tg_bot 本体去留先定（R-9）再动 |
| **S5** | 管理端非经济面：F1、F2、F4、F5、F6、F7、F10、F12、F13、F14、G3（含 D-S4-10 挂账、配置三件套地基） | 中（量大） | 约 300 条 CRUD 为主，分 S5a（媒体/扫描/播放治理）与 S5b（用户/配置/站点/审计）两批交 |
| **S6** | 经济读面＋配置写：B1–B10 全部读面、B13 配置 PUT 族、F8/F9 读面 | 中 | 只读与「改数字不落账」的配置写先行，为账本片探路并冻结口径 |
| **S7** | 账本核心写面：§2B-2 全列＋B11、B12、DV-26 深格 | **最高** | 管钱压轴；账目对拍硬门（§6.2），不过不许切换 |

顺序理由：S1 试点验证本步的对拍/灰度/接线全套打法且零钱风险；S2 收口鉴权横切（后面每片都依赖同一 JWT 校验）；S3/S4 是外部依赖面（MP/TG/邮件），出站夹具先行；S5 量大但多为 CRUD，放在方法成熟后；经济面拆 S6（读＋配置）/S7（写账）两片，写账最后且单独灰度族（§5）。

## 5. 灰度开关设计（与既有键族同构）

既有形态（`config_schema.py` 实查）：`go_relay_*`、`go_readapi_*` 两族均为 `enabled(bool) / percent(int 0–100) / allowlist_users(raw) / allowlist_paths(raw, readapi) 或 allowlist_items(raw, relay) / base_url(raw)`，读取唯一实现在 cedar 侧接线模块（热读）。`go_proto_*` 族由第 5 步 §12.3 在 Go 侧定义读取口径、cedar 闸门照其 §10 清单。本步照此办理：

- 通用族 `go_biz_*`：`go_biz_enabled`、`go_biz_percent`、`go_biz_allowlist_users`、`go_biz_allowlist_paths`、`go_biz_base_url`，外加**分面启用键**（bool，默认关）：`go_biz_plugins_enabled`、`go_biz_account_enabled`、`go_biz_seek_enabled`、`go_biz_notify_enabled`、`go_biz_admin_enabled`、`go_biz_econ_enabled`。分面键与 percent 叠加口径：面未启用→全走 Python；启用后按 percent＋白名单分桶（分桶键与 readapi 同法，用户 id 稳定哈希）。
- 账本族 `go_ledger_*`（S7 专用，**不设 percent**）：只有 `go_ledger_enabled`（bool）＋`go_ledger_allowlist_users`（灰度期只许白名单用户整面切换）。理由：账目写路径不许同一用户双边混写（两边各写一半流水必然对不上账），切换粒度＝用户整面；全量切换后 percent 概念作废、只留 enabled 做总回滚。
- 影子模式（S7 前置）：`go_ledger_shadow`（bool）——开启时写请求仍由 Python 落账，Go 侧对同一请求在隔离库（或同库影子 schema）演算并产出对拍差异报告；连续无差异才许翻 `go_ledger_enabled`。影子演算不许碰生产账本表。
- 回滚口径（全片通用）：关对应面键即整面回 Python（≤60 秒热生效，store 热读 TTL 口径）；S7 回滚额外要求：切换后产生的 Go 侧流水不删不改，回滚只改路由，账本以流水为准对账（两边同表同写口本是同构移植，流水格式逐字一致是对拍内容之一）。
- cedar 侧配套：`config_schema.py` 注册两族全键（照 `GO_RELAY_CONFIG_SCHEMA` 形态、管理端可见可改）、接线模块 `backend/go_biz.py`（照 `emby_server/go_readapi.py` 形态，转发＋分桶＋回落）、新键同步 `env.example` 与配置文档。Go 进程形态照 proto/readapi 先例（独立进程内网端口不发布），S1 实施时定。

## 6. 对拍判据

### 6.1 通则（非账面）

照第 5 步 §6.1：同种子夹具库＋同请求脚本双跑，比对状态码＋响应体（JSON 深比，时间/随机字段按归一化清单处理）＋终态 DB 快照（涉及表全行比对）。出站依赖（MP/TG/seek.li/易支付/汇率）一律以本地录制桩（recorded stub）应答，两边喂同一份录制响应；真实出站只在接灰度时以生产同口径小流量复验（DV-38 同源处置）。不一致即 bug，除 §9/§10 登记项外零容忍。

### 6.2 账目对拍（S7 硬门，本步验收总门的落地形态）

夹具设计（`tools/biz-parity/`，S6 先行搭骨架、S7 补全操作集）：

1. **双库同种子**：两套独立 PG（Python 侧、Go 侧各一），同一份种子 SQL 建：用户（含主/子账号、代理、团长/成员）、套餐 2 档、兑换码 3 批（余额/订阅/已部分兑换）、券、团队配置、代理等级、配置键全集（含关着的键按生产口径置关）。时间为**冻结时钟**（两边注入同一 now，续期/到期计算逐秒可比）；自增 id 两边同序；UUID/码值由种子预置或以计数器生成，比对时按映射表归一（码值本身即种子给定，不归一）。
2. **操作脚本**（有序、对 §2B-2 逐条覆盖，约 45 个操作）：注册→充值建单→易支付回调重放（同 payload 重放两次验幂等，只入账一次）→余额购订阅（新购/顺延两格）→兑换码兑现（余额码/订阅码/同批二次拒绝/并发同批 ×10 只成一单）→礼品码生成与兑现→券 quote＋用券购订阅→流量包型抵扣（半月/整月两格）＋余额购流量→团队 preview/purchase/建成员/开通→代理进货/核销归属/余额调整→邀请返利计提（$50 分界两侧各一格）＋冲正 retry/waive→体验码发放/领取→管理员直发订阅/人工调账/退款回钱包/关单→`watch_settle` 结算触发入账（同 session 重放验幂等）→订阅到期推进→transfer 深格组（DV-26：failed 重触发预算/waiver 用尽/done 重建/CROSS_PROVIDER_DISABLED 穿透）。
3. **终态逐字段比对**（任一格 diff＝整片不过）：`user_wallet_balances`（余额逐分）；`wallet_ledger` 全行（用户/增减额/事后余额/类型/引用类型与引用 id/备注，逐行逐列）；`user_subscriptions`（用户/套餐/起止逐秒/状态/配额与已用）；`subscription_orders`、`wallet_topup_orders`（状态/金额分/汇率快照/手续费）；`code_redemptions`＋`code_batch_claims`；`invite_rebate_accruals`（金额/状态/分界口径）；`agent_balance_logs`＋`agent_purchases`＋`agent_sales`；`teams`＋`team_members`＋`team_orders`；`coupon_usages`；`invite_trial_grants`。
4. **并发格**：同批兑换并发、双击购买、回调与购买并发——两边终态一致且余额不为负、流水不重不漏。
5. 影子期判据（§5）：生产影子演算连续 7 天或满 500 笔差异为 0（取先到者由 parent 定），才许翻 `go_ledger_enabled`。

### 6.3 分片判据（要点）

- S1：分发路由状态/体全等（未启用/墓碑/无路由 404 口径）、registry 状态机终态、工单全端点经分发对拍、验签安装正/负样本。
- S2：JWT 向量对拍（签发载荷逐字段＋校验正/负/吊销/过期/token_version bump 全格）、web 会话终态、改密全量吊销格、免登录链接一次性与审计行。
- S3：求片行终态（汇聚/附议权重/状态推进）、MP 出站请求逐字比对（方法/路径/X-API-Key 头/体）喂录制桩、推送字段写点口径（本体不写、管理端写）。
- S4：出站请求拦截对拍（TG 方法与体、4096 分片边界、seek.li to 单字符串口径）、发送失败口径（诚实报错不假装成功）。
- S5：管理端逐组 CRUD 对拍＋审计行（`admin_logs`）逐行比对；配置写后热读生效口径。
- S6：读面全量对拍（分页/排序/筛选逐格）＋配置 PUT 后 S7 影子演算口径不变。

## 7. 基准方法

照前步：同夹具同请求，Python 与 Go 比 p50/p95 与 RSS。必测：门户登录（A1）、JWT 校验热路径、钱包余额＋流水读（B2）、购订阅操作（S7 影子期测演算耗时）、管理端列表页（F2/F5 各一）、插件分发（D2）、求片列表（C1）。账本写基准只比演算段，不比外部回调段（易支付/汇率出站以录制桩归一）。

## 8. 强化小阶段（每片对拍过后、同片内完成；只做 Python 做不动的事）

- S1：插件 dispatch 进程内直调（省 HTTP 跳）＋事件总线扇出用 errgroup 限并发。
- S2：JWT 校验进程内 JWKS 式缓存＋吊销表增量同步（DV-33 的 5 秒上界在收敛时以增量同步压到亚秒，口径变更须登记）。
- S3：MP 搜索触发防抖合并（同订阅短时多次触发合一，口径与 MP 巡检 6 小时防抖不冲突）、求片列表投影缓存（照第 3 步 list 投影工人形态）。
- S4：通知扇出有界 goroutine 池＋渠道级限流（seek.li 日限 100 以计数器硬闸）、TG 分片发送队列化。
- S5：管理端列表统一服务端分页＋进程内配置缓存（单一带缓存 reader，R-18）。
- S7：账本写以 PG 行锁＋幂等键串行化（替代 Python 事务侥幸）、返利计提批量扇出、影子演算本身即 Go 侧独有能力。

## 9. 风险与未决清单（R-6-*）

| 编号 | 事项 | 处置建议 | 谁定 |
|---|---|---|---|
| R-1 | DV-37（HEAD 全片 405/200）未定：本步新面（/api/*）的 HEAD 口径会被同一问题放大 | 建议随 S1 开工前一次定清，全仓一套口径 | **parent 定**（第 5 步挂账） |
| R-2 | 插件批 3（求片搬家）与 S3 合流形态：①先平移核心本体再插件化 ②直接以 Go 插件形态落地求片 | 建议 ②（少搬一次）；但工单批 1 的 Python 侧经验是先核心后搬家，② 需 S1 框架先行——切片顺序已满足（S1 在 S3 前） | **parent 定** |
| R-3 | MP key-only 口径 | 已定版，照办即可 | 施工自决 |
| R-4 | DV-22（readapi 团队资格列名 bug）修法路径 | 建议独立 cedar 小修＋Go 同步，不等 S6；S6 的团队资格实现与门禁统一走同一份 | parent 排期 |
| R-5 | TG token 在 `system_configs`、Go 侧读取 | 走 core 单一带缓存 reader（inventory 口径），不许各包直查表 | 施工自决 |
| R-6 | 生产关着的键（`chat_points_enabled`/`altmeta_enabled`/`system_alerts_enabled`）在 schema 默认值迁移时被误开的风险 | 种子与 schema 移植时逐键核默认值，夹具含「关态断言」用例 | 施工自决（定版照办） |
| R-7 | 180 天令牌去向（用户已问两次未裁定、本单不重问）：若其口径涉及门户 JWT 有效期，S2 的 TTL 口径会受影响 | S2 开工前由 parent 一次确认与 JWT 无关/有关 | **需用户拍板**（parent 择时） |
| R-8 | 易支付商户三键与回调验签细节未逐行核（§12） | S7 开工前逐行核 `payment_gateway.py`＋回调路由，夹具用测试商户键 | 施工自决 |
| R-9 | tg_bot 本体去留：2026-11-13 定版「机器人本体删除、只保留 TelegramChannel 最小通道」，但现行代码 `tg_bot/` 27 文件仍在且 `background_tasks` 起 `tg_bot_poller`（生产实际是否在跑未核）；且榜单/摘要功能在 tg_bot 与内置插件（D6）双落点 | S4 开工前只读核生产运行态；若本体实际未跑→判不搬、第 7 步删码；若在跑→按现状盘点补全再定 | **parent 定**（可能需用户确认） |
| R-10 | 站内信（E7）：页面已删、通道与表仍在 | 建议保留通道（通知中枢一环、他渠道失败时的落点），不恢复页面 | parent 确认 |
| R-11 | governance 治理面（G5/F12）归属与冻结写口径 | 建议随 S5 搬，冻结/暂停类写按账面同级做终态对拍 | parent 定归属 |
| R-12 | 弹幕面（G6＋协议面 A14）归属 | 建议随 S5 杂项组搬；公开 token 面（danmu_api）加安全对拍格 | parent 定归属 |
| R-13 | panel v4（G4）：前端壳已删、API 默认开仍在 | 先只读核生产调用量，无量→判不搬、第 7 步删；有量→随 S5 搬 | **parent 定**（与删壳定版同源，可能需用户确认） |
| R-14 | `media_requests` 与 `movie_requests` 双表关系未核 | S3 开工前查清（§12），不许盘错表 | 施工自决 |
| R-15 | EA 进程是否挂 /api 面（第 5 步 §11 未知 6 同源） | S2 接线前只读核两进程路由表 | 施工自决 |
| R-16 | 支付回调公网入口切换（S7）：切换期 notify 由谁接 | 必须单边接收＋幂等（夹具已含重放格）；切换窗口选低峰、回调 URL 不变（同域同径由接线层分发） | parent 审 |
| R-17 | DV-25/26/39/40 承接 | 见 §10 逐条 | 按 §10 |
| R-18 | 配置三件套（`config_service`/`config_schema`/`config_self_heal`）整体搬＋Go 侧只许一个带缓存的 reader | 作 S5 前置地基（S1 若先用可提前抽） | 施工自决 |
| R-19 | 一起看 WS 本体（G1）归属片 | 已定随 S2（同属连接/会话面）；若 S2 超载可移 S5，parent 调度 | parent 调度 |
| R-20 | 自动续订边界（B11）：定版为不开自动扣款 | 现行 `auto_renew.py` 真实行为以代码实查为准（§12），只搬提醒/通知类，不许搬出自动扣款 | 施工自决（定版照办） |
| R-21 | 第 5 步灰度未接（go_proto 只入仓）：本步各片接线不得假设 proto 已在生产承接 JWT 校验 | S2 收敛以「两边各自实现、行为对拍全等」为准，生产切换顺序由 parent 按步序排 | parent 排期 |

## 10. 第 5 步 DV 承接核查（§16/§17/§18 标注留第 6 步者，逐条）

| DV | 内容（原登记） | 状态核查（2026-12-01） | 本步处置建议 |
|---|---|---|---|
| DV-24 | ensure_user_copy_public 未移植（S5 登记） | **已关闭**：S7（第 5 步）§18.5 收口——已落地 mountcreds 解封＋Drive permissions 直调，失败路 F04 已对拍；成功路夹具不可达（DV-38） | 无第 6 步动作；成功路随生产同口径复验（parent 灰度清单） |
| DV-25 | maybe_run_play_inline 当场执行核心（claim_and_execute_inline）未移植，Go 侧 preparing 保持至工人处理 | 仍开口；工人执行本体已在 Go（第 3/4 步转存工人） | 归 **S3 与 S7 之间的独立小片**（parent 排期）：接线当场执行＋终态对拍，不塞进账本片 |
| DV-26 | transfer 门禁深格未逐格对拍（failed 重触发预算/waiver 用尽/done 重建/CROSS_PROVIDER_DISABLED） | 仍开口；第 5 步 §18.5 明示「留第 6 步账目对拍」 | 归 **S7**：深格组已写入 §6.2 操作脚本第 2 条末项 |
| DV-39 | 115/139 活解析未移植（Go 侧响亮 MountError）＋115 绑定账号一档与明文行顺带密封写副作用未移植 | 仍开口；生产现行无 115/139 挂载（已下线） | 建议**判不搬**：保留响亮报错，Python 活路随第 7 步下线删；**parent 定** |
| DV-40 | drive_oauth 刷新失败的收回分享两钩子（revoke_user_copy_sharing/mark_share_revoke_pending）未移植 | 仍开口；第 5 步 §18.5 明示「第 6 步补」 | 归 **S2 附带**（用户绑定/凭据面）：补两钩子＋失败路对拍 |
| DV-18 | stream_limits.release（Stopped 提前释放）未移植，租约靠 TTL 收敛（第 5 步 §18.5 复核） | 仍开口；释放点在会话/Stopped 链，与 B12 结算同链 | 归 **S7 附带复核**：与结算同批对拍 Stopped 链终态（租约释放＋结算入账一起验） |
| DV-22 | readapi 详情面团队资格 SQL 列名 bug | 见 R-4 | 独立小修（parent 排期） |
| DV-17/35 | geoip 未移植、登录日志 region 恒 NULL；接灰度前须核生产 geoip 配置 | 仍开口（parent 挂账） | 随 **S4/S5**：G3 geoip 面在本步范围内，核生产配置后决定移植或接受 NULL 口径 |
| DV-23 | realms 无服时 Go 只读近似、Python 建默认服行兜底 | 生产恒有服行未触发 | 归 **S5（F10）**：补齐 ensure_default_realm 建行行为 |
| DV-31 | license 畸形令牌边角 reason 可能不同 | 正常令牌不触发 | 归 **S5（F10/G9）**顺手收口 |
| DV-33 | 令牌校验 5 秒正结论缓存（吊销可见延迟上界） | 第 5 步登记「灰度观察后定」 | 归 **S2**：收敛校验实现时按 §8 强化处置，结果回写登记 |
| DV-37 | HEAD 框架级偏差 | 见 R-1 | **已收口（2026-12-02，proto 侧对齐小 PR）**：取证——cedar 锁版 fastapi 0.162.0/starlette 1.10.0 下 FastAPI GET 路由对 HEAD 回 405（框架探针实测：`@get`、`api_route(methods=["GET"])` 均 405；显式含 HEAD 才 200；裸 Starlette Route 仍自动 HEAD、但协议面无此注册形态）；运行期有效路由表 EA 277 条/EM 350 条 methods 零 HEAD。逐族结论：emby_router 全部族（api/compat/media/search/node/panel）＋三 installer 替换族（image/session/mount，均 `router.get` 注册）＋stream 族（stream/File/字幕/HLS）＋PlayPreflight，GET 与 GET+POST 混合面 HEAD 全 405，无一族保留 HEAD（image handler 内 `method in (GET, HEAD)` 是路由层 405 之前的旧宽容、现行不可达）。biz 侧已于 S1 落地（§13.1）；proto 侧本片落地：`getOnly()` 去 HEAD＋Ping/AuthenticateByName/Policy/IntroMarkers/DisplayPreferences 五处显式方法集去 HEAD，方法检查在鉴权前、回 FastAPI 形 405；对拍新增 X 轮 18 例（s7-cases-head.json）覆盖静态/登录/用户读/会话/播放/流/字幕/File/Download 各族＋HEAD 后 GET 不受影响对照。**新发现（同问题残面）**：readapi（第 2 步）同样 GET+HEAD 并行（readapi.go 方法闸含 HEAD、images.go 有 HEAD 专门处理，条目图片面在此）——不在本片红线内，登记 DV-85 待 parent 另开小片对齐 |
| DV-85 | readapi HEAD 口径同 DV-37 未对齐（GET+HEAD 并行、条目图片面含 HEAD 专门处理） | DV-37 对齐片取证顺带发现（2026-12-02） | **已对齐（2026-12-02，readapi HEAD 对齐小片）**：改动点——①`internal/readapi/readapi.go` routeHandler 方法闸去 HEAD（只放行 GET，HEAD 与其余方法一律 FastAPI 形 405），20 条路由（×/emby 与裸路径双注册，含图片三条）全经此闸、HEAD 全变 405；②`internal/readapi/images.go` emitImage 删三处 HEAD 专门处理（304 条件中的 HEAD 分支、ServeContent 注释、正文写出前的 HEAD 抑制），删后 GET 行为逐字不变（ServeContent 内部 HEAD 分支随方法闸拦截已不可达）。不动点：`cmd/readapi` 的 `GET /api/health`（标准库 ServeMux 自动含 HEAD，运维面，与 proto 侧 parent 裁定同性质）保持不动。回归：新增 head405_test.go（先红后绿：HEAD 普通路由＋图片路由 405、GET 不受影响、emitImage GET 304/正文回归）；readapi 全包测试＋build＋vet 绿；第 2 步对拍新增 5 条 HEAD 用例（head-views/head-items/head-detail/head-latest/head-image-primary）全过、全量 32/35（3 条 detail 仅差各自 base 的 host:port，深比对 4/4 全等，与 2026-11-29 基线同形）、图片专项 24/24。relay 侧核查：无 HEAD 方法闸/放行点（grep MethodHead/"HEAD" 零命中，仅 upstream 出站 GET），无同类问题 |
| DV-38 | 活路径夹具不可达（Drive/fast302/exists） | 本步同类问题（MP/TG/支付出站） | 全步统一：录制桩对拍＋接灰度生产同口径复验 |
| DV-41 | playback_risk redirect_302 计数器未移植（仅风险统计、无响应面） | 仍开口 | 建议接受不搬、随 **S5** 登记关闭 |
| DV-27/28/29/30/32/34/36/42 | 已接受/文档性/边角类 | 第 5 步已处置 | 本步不重开；S2 不复议 DV-32（限流逐字复刻为准） |

另：第 4 步规格挂账 **D-S4-10**（scan_queue cancel 与 snapshot/live_payload API 读面未移植）已入 F5，随 S5 处理。

## 11. cedar-stack 配套闸门需求清单（实施期逐片开 cedar PR，形态照第 5 步 §10）

1. `config_schema.py` 注册 `go_biz` 通用族＋分面键＋`go_ledger` 族全键（§5），管理端可见可改。
2. `backend/go_biz.py` 接线模块（转发＋分桶＋回落，照 `emby_server/go_readapi.py` 形态）；/api 面只在主 app 进程，接线点逐片在各 handler 顶部（鉴权依赖之后）。
3. S7 专用：支付回调接线点单独评审（R-16），回调分发不许带 percent 分桶。
4. 新键同步 `env.example` 与配置文档（r44 envdoc 门禁口径）；Go 业务进程部署产物照第 2 步 §19 形态补 compose 与 env 文件（内网端口不发布）。
5. Python 侧冻结纪律：本步各片对应的 Python 面自该片开工起只修 P0/P1 且两边同步（GOAL.md 总纪律）；经济面自 S6 开工起全冻（只修保命级且 parent 点头）。

## 12. 未查 / 未知项

1. ~~`media_requests` 与 `movie_requests` 两表的关系与各自读写点未逐行核（R-14）。~~ **已查清（S3 开工核查，2026-12-01，消项）**：`media_requests` 是已废弃的历史表——`models.py` 的 `MediaRequest` 类 docstring 明写 deprecated（求片已统一走 `movie_requests`，本表不再写入，保留模型仅为兼容历史数据）；全仓除该类定义外零引用；生产实查 0 行。`movie_requests` 是唯一活表（生产 6 行），media_seek / store_requests / servers / 工人全走它。Go 侧两表此前均无引用，S3 只迁 `movie_requests`。
2. ~~`auto_renew.py` 现行真实行为（是否含任何自动扣款路径）未逐行核（R-20）。~~ **已查清（S7 开工前核，2026-12-02，结论与 R-20 假设相反，登记 DV-82）**：`auto_renew.py` **含真实自动扣款路径**——总闸 `wallet_auto_renew_enabled`（代码默认开）＋`wallet_enabled` 双开、且用户在订阅行自开 `auto_renew`（默认关）时，引擎在到期前 24h 至过期后 3 天窗口内按「当前套餐＋上次购买月数」从钱包余额自动扣款续期：价格按月口径（12 个月＝11×月价）、不叠券/抵扣；扣款走 wallet debit kind="subscription_purchase"、幂等键 `auto-renew-{order_id}`、订单号 `AR{订阅id}-{到期时刻%Y%m%d%H%M}` 唯一；建 SubscriptionOrder（payment_method="auto_renew"）后走 economy `_fulfill_order` 履约；余额不足落 closed 订单＋站内信、开关保持开；每条订阅独立事务。调度与到期提醒同线（reminders 调度循环每轮顺带跑）。S7 按 1:1 对拍原则如实迁移该引擎（生产在跑、用户自愿开启的行为），R-20 的「只搬提醒/通知类」定版与代码实情不符，待 parent 定夺（见 §20 DV-82）。
3. ~~支付回调现行公网路径、验签算法与订单状态机未逐行核（R-8，S7 前必核）。~~ **已查清（S7 开工前核，2026-12-02，消项）**：签名全站唯一实现 `economy._yipay_sign`——过滤值为 None/"" 的参数及 sign/sign_type 键→键 ASCII 升序→`k=v` 以 & 拼（值用原始字符串、不做 URL 编码）→末尾直拼商户 key（不加 &）→MD5 小写 hex（UTF-8）；验签 `_verify_yipay_notify` 用 hmac.compare_digest（两侧 lower 后比）。密钥来源 system_configs 三键 `payment_partner_key`/`payment_partner_id`/`payment_gateway_url`（economy._get_config：env 摘面板开关优先、再 DB）。订阅 notify（GET+POST `/api/user/economy/payment/notify`）：raw＝query 参数＋POST form 覆盖（仅 str 值）；key 空→"fail"；验签失败→"fail"；trade_status 不在 {TRADE_SUCCESS, TRADE_FINISHED}→回 "success" 不履约；订单不存在→"fail"；金额核对：回调带 money 时须与订单 amount（Decimal 量化 0.01 HALF_UP）相等，不符→"fail" 不发货，money 缺失/不可解析→记日志照常发货；履约靠 `_claim_order` 条件 UPDATE 幂等（重复回调只入账一次、再回 "success"）；应答纯文本 success/fail；通知在 commit 后发送。充值 notify（GET+POST `/api/user/wallet/topup/notify`）同验签，金额＝订单 amount_cny_fen/100 量化比对，claim WalletTopupOrder 后 wallet credit kind="recharge"（ref_id 与幂等键均＝order_no）。payment/return（GET）无验签、回 JSON `{success, order_id, redirect}`。Go 侧 1:1 复刻（见 §20）。
4. ~~优惠券 quote 端点是否产生预占写（`coupon_usages` 写入时点）未核。~~ **已查清（S6 开工核查，2026-12-02，消项）**：`coupons.quote()` 纯读（validate 只计数校验、零写入），预占写在下单路径 `reserve()`（S7 范围）。POST /api/user/economy/payment/coupon/quote 已按读面纳入 S6 并对拍（见 §19）。
5. tg_bot 在生产的实际运行态（poller 是否真在跑、功能开关现值）未核（R-9，本单不接生产）。
6. panel v4 生产调用量未核（R-13）。
7. EA 进程是否挂载 /api 路由未核（R-15）。
8. 管理端主装配文件（`admin.py` 等标「主装配」者）的逐条有效路由未从运行期导出——S1/S5 首片照第 5 步 S1 法导出全表做基线后回写本规格。
9. `movie_request_votes.weight_snapshot` 的全部读写点未逐行核（删列收口教训：动它前先对实施清单）；本步只确认 C1 在读。
10. ~~汇率服务的缓存价落点与手填覆盖键名未逐行核（S6 前核）。~~ **已查清（S6 开工前核，2026-12-02，消项）**：缓存价落 `system_configs` 两机器内部键 `wallet_topup_rate_auto`＋`wallet_topup_rate_fetched_at`（naive 本地 ISO 时刻），经 store.write_values 落库；TTL 3600 秒懒刷新；不进管理面板/config_schema。手填覆盖：开关 `wallet_topup_rate_manual_override`（默认 False，摘面板开关、env `WALLET_TOPUP_RATE_MANUAL_OVERRIDE` 接管），手填价键 `wallet_topup_cny_rate`（默认 7.2），缓冲键 `wallet_topup_rate_buffer_pct`（默认 2）。解析序：覆盖开→手填价；有缓存→用缓存（过期懒刷新一次、失败沿用旧缓存）；从未抓到→当场抓（主源 Frankfurter、备源 open.er-api.com，超时 3 秒）；全失败→手填价兜底。生效价＝市场价×(1＋缓冲%)，量化 6 位小数 ROUND_HALF_UP。Go 侧已按此实现并对拍（新鲜缓存＋手填覆盖两路；过期刷新分支见 DV-81）。

## 13. S1 实现记录（插件体系试点片，2026-12-01）

### 13.1 落地范围与包结构

- `internal/biz`：biz HTTP 框架（标准库 net/http＋显式路由表，后续 S2–S7 共用）。方法语义按 parent 裁定对齐 Python 实测：只登记 GET 的路由收到 HEAD 回 405（DV-37 的 biz 侧落地；proto 侧同口径另开小 PR，不在本片）。含门户 JWT 鉴权（HS256＋freshness，S2 收敛三接触点按既定安排）、D2 常驻分发路由（用户侧 ALL `/api/plugins/{plugin_id}/{path}`、管理侧 ALL `/api/admin/plugins/{plugin_id}/ext/{path}`，管理侧分发写审计 `plugin_admin_dispatch`）、D3 插件管理端 10 条、Body 端点 422 三形状（CPython 兼容 JSON 解析器复刻错误位置/消息）。
- `internal/plugins`：宿主框架全量（manifest 校验、registry 生命周期状态机含墓碑、host 四类契约＋dispatch、events 进程内总线、scheduler、packages Ed25519 验签安装）。
- `internal/bizcore`：ctx.core 门面。S1 实际消费面（users.brief、notify.staff、notify.user_event、audit.write）做实；其余子门面为占位，调用响亮报 CoreCapabilityUnavailable，随消费片落地。红线保持：插件只走门面，框架对核心表无直接 import（工单等内置插件经门面/自有表读写）。
- `internal/bizcfg`：system_configs 单一带缓存 reader（R-18 地基最小形态：TTL 60s 进程内缓存读＋直查读两口径），biz/tgbot/builtin 共用，不许各包直查表。
- `internal/tgbot`：sender（Bot API 出站口径）＋proactive 本体（入队 claim/合并窗口/冲刷退避/失败分级）移植；`internal/plugins/builtin`：五内置插件——tickets 全 11 端点经分发、proactive_notify 适配（事件订阅＋flush 调度＋管理路由）、tg_rankpush/tg_updatedigest 适配（见 DV-44）、meta_bangumi 接第 4 步 `workers/altmeta`。
- `cmd/biz`：装配与启动（bootstrap 按角色 start_tasks，对齐 main.py API 角色口径）。

### 13.2 对拍结果（tools/biz-parity）

同构种子双库＋Python 基准 harness（cedar-ref 本机进程，只挂分发与管理端路由）与 Go 双跑，状态码＋响应体＋终态 DB 快照深比：

- 用例 74 个全等：A 鉴权/分发基础 16、B 工单写路径 11（含分发审计落行轮询）、C 插件管理端 21、D 验签安装 14（正样本/篡改/错钥/非 zip/装后篡改再启用/卸载＋DV-43 活插件三格）、E 事件与 proactive 8（TG 桩录制请求比对）、F 墓碑跨重启 4（卸载→双侧重启→不复活→重装）。
- 终态快照 7 表全等：plugin_registry、plugin_kv、tickets、ticket_messages、station_messages、admin_logs、tg_proactive_notices。
- §6.3 S1 判据逐项落格：分发 404 三口径（未启用/墓碑/无路由）、registry 状态机终态、工单全端点经分发、验签正/负样本、管理端 10 条＋审计行、HEAD 405 用例（A15）。

### 13.3 基准（§7 插件分发 D2）

同机同夹具，GET `/api/plugins/aetrix.tickets/tickets`（用户列表），预热 20 后 n=300 串行：

| | mean | p50 | p95 | 吞吐 |
|---|---|---|---|---|
| Python | 9.868 ms | 9.046 ms | 14.127 ms | 101.3 req/s |
| Go | 1.273 ms | 1.076 ms | 1.852 ms | 785.3 req/s |

Go 约 7.8×（mean）。RSS 未测（夹具进程短命，留灰度期补）。

### 13.4 强化（§8 S1 两项，已落地）

- dispatch 进程内直调：宿主 Dispatch 为进程内函数调用，分发路由不经二次 HTTP；事件发布方透传会话时顺序投递、无透传时扇出。
- 事件扇出 errgroup 限并发（上限 8）：无会话透传的 publish 走 errgroup.SetLimit(8) 并发投递，单 handler panic/error 隔离走 error_hook 记插件错误计数。

### 13.5 偏差登记（DV-43 起）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-43 | 包插件的 Python 代码在 Go 宿主不可执行：验签/安装/启停/卸载状态机全等，但装载时以「装载失败」记 error_count/last_error，其路由 dispatch 回 404「插件路由不存在」（Python 侧可装载执行并正常服务）。内置插件全部原生移植、不受影响。对拍 D9–D12 钉住两侧各自形态 | 接受（Go 宿主不嵌 Python 解释器为既定形态）；包插件生态若恢复，另行评估 subprocess runtime |
| DV-44 | tg_rankpush / tg_updatedigest 的 tick 本体（tg_bot.rankpush/playrank/updatedigest）未随 S1 移植：适配层（every 60s 登记＋status 管理路由）已落，tick 被触发时响亮报错走宿主 error_hook 记账，不静默假装执行 | 本体归 S4（与 R-9 tg_bot 本体去留判定一并处置） |
| DV-45 | **Python 现行真 bug**：registry.purge_data 按 data_scope 声明序删表，tickets 先于 ticket_messages 撞 FK（ticket_messages.ticket_id），有消息存在时必 500（对拍实证，生产同路径同 FK）。Go 同序同失败（回干净 JSON 500；Python 为未捕获异常 500，响应体形态不同） | **已修，待合并**（双边同步小修）：两侧同规则——按 FK 依赖图推导删除序（子表先于父表、无依赖保持声明序、成环退回声明序；Python 由表 metadata 推导、Go 由 information_schema 推导），purge 改为先解析全部表再按推导序删。Python 侧补回归测试（独立引擎开 FK 约束复现，未修红、修后绿）；对拍 C20 已改回全等比对。双边 PR 号待 parent 填 |
| DV-46 | 405 响应的 Allow 头顺序不同：Starlette 为其内部序（如 `PATCH, GET, DELETE, POST, PUT`），Go biz 路由回字母序。集合相同、语义等价 | 接受，不逐字对齐 |
| DV-47 | 事件订阅去重形态不同：Python 按 handler 对象身份去重；Go 函数无身份可比，subscribe 不去重，靠宿主「重登记前先全清该插件订阅」（clearPlugin→UnsubscribePlugin）保同一不变量。对拍订阅表快照全等 | 接受 |

### 13.6 对拍抓到的 Go 侧真分歧（已修，不入 DV）

工单用户回复的事务序：Go 初版先插消息、后做条件 UPDATE reopen，关单回复回滚时白烧 ticket_messages 序列号（快照 id 漂移实证）。Python 为先 UPDATE 抢行再插消息。已按 Python 序修正并由对拍钉住。

### 13.7 未决 / 移交

- DV-44 的 tick 本体与 R-9（tg_bot 生产运行态）归 S4 前处置。
- DV-45 已双边同步修复（见 §13.5），待 parent 走 PR 链合并。
- proto 侧 HEAD 口径（DV-37 另一半）不在本片，仍挂 parent 灰度清单。
- 元数据 bangumi 真实出站未进对拍（DV-38 口径：录制桩/生产复验归灰度期）；本片只对拍未登记来源与门禁关断两格。

## 14. S2 实现记录（账号与门户会话，2026-12-01）

### 14.1 落地范围与包结构

- `internal/webauth`：JWT 签发/校验本体（security.py 口径逐字：载荷 sub/tv/fid/jti、exp 与类型、freshness 执法、jti/fid 吊销）、滑动窗口限流与登录失败锁定（ratelimit.py）、get_client_ip 全口径、密码哈希口径的**唯一** Go 实现。第 5 步 readapi/proto 与本步 biz 三方的 JWT/限流/锁定/client_ip 接触点已收敛至此（原三处各自实现删除），imageops 限流同源。
- `internal/biz`：A1 门户 auth（登录/注册/登出/刷新/会话列表与锁定改名）＋A10 找回密码（令牌哈希＋30 分钟＋防枚举统一应答）、A2 用户自助（资料/改密/设备/删号）、A3 账号安全（TOTP、Passkey 注册/登录断言、平台 API Key）、A4 管理端登录＋管理员 CRUD＋角色、A5 免登录链接（哈希存密钥、60 秒一次性交换码、审计）、A6 登录锁定管理面、A7 TG 绑定＋bot 一键登录令牌、A8 子账号（上限随套餐、禁经济动作）、A9 管理端授权发放；G1 一起看 WebSocket＋watch-together hub（房主独控口径）、G2 设备与网络信息、G10 播放状态与播放器偏好。
- DV-40 附带（proto 侧）：`internal/proto/s7_share_revoke.go` 两钩子（revoke_user_copy_sharing / mark_share_revoke_pending）移植并接线 `applyRefreshFailure`（expired/auth_error 落态＋收回＋登记，throttled 全无动作）。
- 对拍专用端点（TG 登录令牌签发探针、子账号禁经济动作探针）只在 `BIZ_PARITY=1` 时注册，不进生产路由面。

### 14.2 对拍结果（tools/biz-parity-s2）

同构种子双库＋Python 基准 harness（cedar-ref 本机进程，挂 auth/account_security/admin_login_lockout/sub_accounts 等真实 router）与 Go cmd/biz 双跑同一 driver 序列，状态码＋响应体＋派生事实＋终态 DB 快照深比：

- **165/165 全等**（含终态快照伪用例）：注册/登录/JWT 跨侧互认/刷新/改密/找回 37、TOTP/Passkey/平台 Key 21、管理端登录与管理员 CRUD 19、登录锁定配置＋锁定格＋IP 限流 17、免登录链接 9、子账号 8、TG 绑定与一键登录 9、设备/网络/会话 9、一起看 WS 与房间事件 11、播放状态/偏好 12、其余自助面 13。
- 跨侧互认格：py 签发的 access token 在 go 侧 /me 校验通过、反向亦然（签发口径逐字对齐的直接证据）；harness 时序注记：go 轮前须把 py 库重种子回初态，否则跨侧校验撞 token_version 推进假阳性（run.sh 已固化）。
- DV-40 失败路补跑（tools/proto-parity/run-dv40-parity.sh）：已过期存量令牌的绑定行跑 _apply_refresh_failure 双侧比对——expired 格（落 invalid/expired 态＋收回整批跳过＋待收回登记落行，既有 revoked/pending 行逐字不变）与 throttled 格（全无动作）**两格全等**。
- 回归（本片动了 proto/readapi 收敛点）：proto-parity **S6 八轮 77 用例全绿**；**S4 五轮全绿**（首轮抓到 1 处真分歧，见 §14.6 第 4 条，修后五轮复跑全过）。

### 14.3 基准（§7 关键端点）

同机（本机 1.5 核）同夹具、预热 10 后串行计时，XFF 逐请求轮换避开限流计数：

| 端点 | | mean | p50 | p95 |
|---|---|---|---|---|
| POST /api/user/auth/login（n=60） | Python | 765.0 ms | 772.5 ms | 812.0 ms |
| | Go | 461.9 ms | 444.5 ms | 640.6 ms |
| GET /api/user/auth/me（n=300） | Python | 35.4 ms | 24.6 ms | 75.0 ms |
| | Go | 1.06 ms | 0.99 ms | 1.58 ms |

登录约 1.7×（两侧同口径密码哈希成本占大头，差值在框架/DB 往返）；会话校验约 33×。RSS 未测（夹具进程短命，留灰度期补，同 §13.3 口径）。

### 14.4 强化（§8 S2，已落地）

- JWT 校验进程内解码缓存（签名已验载荷复用，时间/新鲜度检查每次重跑）＋吊销表增量同步（200ms 轮询水位）：DV-33 的 5 秒可见上界在 JWT 侧压到亚秒（DV-48）；同步不健康时回落逐次查库＝Python 即时口径。
- readapi 的 Emby 令牌 5 秒正结论缓存（DV-33 本体）保留，但补同进程写路径淘汰：本进程吊销令牌后按 digest 淘汰缓存（proto logout 接线），同进程吊销即时可见（§14.6 第 4 条）。

### 14.5 偏差登记（DV-48 起）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-48 | webauth 强化偏差（即 DV-33 的 S2 处置）：JWT 解码缓存＋吊销增量同步使吊销/停用的可见延迟上界为亚秒级（200ms 轮询水位＋同步间隔），Python 为每请求查库即时可见。同步健康时内存负结论权威；同步失败回落逐次查库 | 接受（DV-33 就此收口：5 秒上界压到亚秒，不为零延迟放弃缓存收益）；灰度期观察同步健康度 |
| DV-49/50/51 | 实现期预留给三处对拍分歧（子账号创建、Passkey 注册、TG 一键登录），定性后均为 Go 侧真 bug、已修（§14.6），不构成口径偏差 | 编号留空，不补登记 |
| DV-52 | Passkey attestation 三格式（android-key / android-safetynet / tpm）未移植：Go 侧校验恒失败回「Passkey 注册校验未通过」；Python 对合法凭据可验过。none/packed/fido-u2f 已全等对拍（生产注册默认走 none/packed） | 接受残余；三格式真实注册需求出现时另开小片补齐 |
| DV-53 | **Python 现行偏差**：PUT /api/admin/login-lockout/config 在五键无存量行（首次保存）时，响应回**默认值**而非刚写入值——cedar SessionLocal 为 autoflush=False，save_config 新增行尚 pending，_payload 的查询看不见未 flush 的插入；更新存量行时走 identity map 回新值。写入本身正常落库，后续 GET 与登录守卫读到的都是新值，仅 PUT 响应读回带此偏差（对拍实证：PUT account_max_failures=3 响应回 10、守卫却按 3 锁定）。Go 已逐形复刻（按写前存在性拼响应：不存在的键回写前生效值、已存键回新值；审计 details.enabled 同步取响应值，与 Python 用 payload["enabled"] 一致） | 登记；建议 parent 排双边修（Python _payload 前 flush 会话＋Go 去复刻），修后本格对拍仍应全等 |

### 14.6 对拍/回归抓到的真分歧（已修，不入 DV）

1. 子账号创建恒 500：Go INSERT 漏 `is_staff`——夹具/生产 schema 该列无库级默认，Python 靠 ORM default=False。Go 显式写 false（与注册路径同口径）。
2. Passkey 注册恒 400：自研 CBOR 解析把正整数键解为 uint64、负整数为 int64，`cborMap.get` 用 int64 查 COSE 正数键（1=kty、3=alg）永不命中。get 做数值键跨形态归一。
3. TG 一键登录恒 401（连带会话/登录日志快照缺行）：biz 的 `pyIntLoose` 别名直委托 webauth，而 biz JSON 层的数字形态是 PyNum（webauth 不认），凡经 ParsePyJSON/内存 payload 取到的数字都被判非法。别名处先解 PyNum 再委托，一处收口覆盖全部同类调用点（tg.go 的 from.id 等同受益）。
4. S4 回归 logout-twice（第 5 步遗留、本片回归抓到）：proto 的 Sessions/Logout 直写库吊销令牌，未淘汰 readapi 正结论缓存，二次登出在 5 秒窗口内被缓存放行回 200（Python 回 401）。authPosCache 补 evict、bridge 补 EvictAuthTokenDigest，logout 落库后按 digest 淘汰；S4 五轮复跑全绿。该分歧自 S6 auth_full 落地后即存在，S4 此后未复跑故未被发现——分片回归须按「动了哪片的共享面就复跑哪片」执行，本片已补跑 S6/S4。

### 14.7 未决 / 移交

- DV-53 双边修待 parent 排期（Python 修＋Go 去复刻须同批，防对拍假红）。
- DV-52 三 attestation 格式补齐与否，待真实注册需求出现再定。
- proto-parity 的 S4/S5 脚本仍是测试机时代硬编码路径（/data/home/*），本片以本机适配副本跑通（env 换 .parity-s7/env.sh、venv 换 .s7venv、便携 Redis 16399、/data/home/smoke-venv 符号链接、proto_parity 库整库重置）；脚本本机化改造建议随后续回归片一并做，避免每片重复适配。
- bench 仅延迟口径；RSS 与并发口径留灰度期补（同 §13.3）。

## 15. S3 实现记录（求片与外部服务，2026-12-01）

### 15.1 落地范围与包结构

- C 簇全 44 条端点：用户端求片 14（`/api/user/media-seek/*`）、管理端求片 7（`/api/admin/media-seek*`）、想看商店面 4（`/api/user/store/requests*`、`/api/admin/store/requests`）、外部服务管理 15（`/api/admin/servers*`）、缺集管理面 4（`/api/admin/missing-episodes*`）。
- 领域逻辑唯一实现在 `internal/seeksvc`（biz 规范路由与插件 dispatch 共用，不经 Host.Dispatch 转发规范路由）；外部服务客户端在 `internal/extsvc`（MoviePilot 只用 X-API-Key，无用户名/密码换 JWT 路径；qBittorrent 登录探活/加种；MP 手动下载通道 MpClient）。
- 落地形态按 parent 裁定 R-2：登记内置插件 `aetrix.seek-center`（`internal/plugins/builtin/seekcenter.go`），dispatch 面镜像规范路由的 media-seek 端点集（用户面 14＋管理面 7）；想看商店面在 biz 侧另有 storeFaceOK 闸（StoreEnabled && PluginFaceEnabled(aetrix.seek-center)，先于鉴权 404）。
- 扫描完成到货扫尾（Python `tg_bot.proactive.sync_arrived_requests`，S1 移植时预告「随 S3/S4 落地」）本片落地：`internal/tgbot` 新增 `SyncArrivedRequests`/`MaybeSyncStoreArrivals`，触发点接 `internal/workers/scanqueue` 的 `OnScanSuccess` 钩子，`cmd/worker` 装配注入（插件启用面＋求片插件面双门控）。
- §12 第 1 条双表结论已消项（`media_requests` 废弃、生产 0 行；只迁 `movie_requests`）。

### 15.2 对拍结果（tools/biz-parity-s3）

- 同构种子双库＋Python 基准 harness（内挂假 MP/qB/EA/Emby/TMDB，假服务请求经 engine 写日志表做载荷断言）与 Go cmd/biz 双跑同一 132 例：**127 例逐形全等；5 例差异全部归因 DV-55**（ops-scan 的 derived 沉降标记、store 三面与终态快照中两条 chase 行的状态）——Python 单体在扫描成功后进程内异步扫尾把 req6/req16 翻 completed，biz-only harness 观察不到 Go worker 侧扫尾。扫尾本体已同种子隔离验证：Go `SyncArrivedRequests` 在种子库上 changed=1（仅 chase 行 req6 翻转、缺集行与无匹配行不动、通知入队与 Python 同为空集），与 Python 语义逐项一致；验证中抓到并修复一处真 bug（emby_items.tmdb_id 为 text 列、初版绑 int64 参数使 pgx 编码失败整轮中止，改绑字符串原形）。
- dispatch 面 Go-only smoke（tools/biz-parity-s3/dispatch_smoke.py）13/13：用户面/管理面读面、vote toggle、插件禁用→dispatch 404→启用恢复全过（Python 无此面，不入对拍）。
- 回归：S2 对拍 165/165 全等；第 5 步 proto-parity S6 片 77 例全轮通过；S4 片五轮全过（本机适配副本：env 换 .parity-s7、DATABASE_URL 剥 +psycopg2、/data/home/smoke-venv 与 gate-shell-repo 符号链接、便携 Redis 16399 由 redislite 自带 redis-server 6.2.14 拉起、proto_parity 整库重置——同 §14.7 适配法）。`go build ./...`、`go vet` 相关包、`go test -count=1` 相关包全绿。

### 15.3 对拍抓到的 Go 侧真分歧（已修，不入 DV）

1. vote toggle 后 handler 二次提交事务（ToggleVote 内部已 Commit、outcome 未置标志）→ 500「tx is closed」。成功 outcome 置已提交标志。
2. servers summary 的 kinds 形态：Python 是按 kind 键控的 dict、active_name/active_url 无当前时回 ""，初版回了数组/null。按 registry.summary 逐形重做。
3. servers test 探活结果缺字段：MP 需 can_query/can_subscribe/subscribe_count/version，qB 成功需 version/torrent_count、失败只回 {ok, message}（Python probe 在 version() 失败时原样返回）。逐分支补齐。
4. overview 的 identity 口径：无探活时 Python 回空 dict {}（非 null）；探活成功时 node_key/node_name/realm_name/filtering 取 payload.node、realm_slug/claimed/libraries 取 payload 顶层（初版混入顶层 node_key 与面板登记值）。逐字段对正；totals.warnings 只计行级警告（初版多计服级一条）。
5. overview lines 的 is_active 恒 false：`server_realm_lines.is_active` 只有 Python 侧 ORM default=True、PG 无 server_default，Go INSERT 漏填落 NULL。ensureRealmLines 补 is_active=true。
6. TMDB 搜索结果 rating 全空：workers tmdb client 的 hit 中 vote_average 是 json.Number，seeksvc floatOf 未覆盖该形态。补 json.Number 与 string 分支。
7. my-list 状态过滤参数名：Python 端点参数是 `status_filter`（driver 传 status 时 Python 根本不绑、不过滤），初版读 status 真过滤。两面（biz＋builtin）统一改读 status_filter。
8. 422 错误 type 两处：字符串解析 int 失败 pydantic 发 int_parsing（pyvalidate kindInt 对 string 输入改发 int_parsing）；batch-approve 的 ids 元素非法须整请求 422（逐元素校验、loc 带下标），初版放行到业务层回 200。
9. rclone.conf 校验文案：Python 用真 configparser（RawConfigParser, strict=False），MissingSectionHeaderError/ParsingError 的文案格式（含行号与 repr 引号）逐字复刻。
10. store 创建 410 文案对正（「求片登记已合并到许愿池，请到许愿池里投心愿」）；server activate 非 EA 时 mounts_health 回 null。
11. 审核/标记入库通知缺 related_id 与 from_admin_id：Python notify 带 related_id=request_id、from_admin_id=admin.id，初版两面适配器都传 nil。deps.NotifyUserEvent 签名补 fromAdminID 并全链透传；batch-approve/approve-all 审计 target_type 补 "media_seek"（初版空串）。

### 15.4 偏差登记（DV-54 起）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-54 | seek-center dispatch 面差异：Python 侧尚未登记 `aetrix.seek-center` 插件（批 3 前），Go 按 R-2 已登记并提供 dispatch 面（`/api/plugins/aetrix.seek-center/*` 与 `/api/admin/plugins/aetrix.seek-center/ext/*`）。后果：插件被禁用时该面 404（已 smoke 实证），Python 无对应行为可比 | R-2 既定形态，接受；Python 侧插件登记随批 3 推进时再对齐 |
| DV-55 | 扫描完成到货扫尾的触发面差异：Python 单体在 scan_queue 任务成功（result ∈ success/partial）后进程内异步跑 sync_arrived_requests；Go 分工下扫尾本体在 tgbot、触发点在 worker 的 scanqueue 成功收尾（本片已接线），biz 进程内不触发。biz-only 对拍 harness 因此观察不到翻转（5/132 例差异均源于此，已逐项核对）。另注：Go scanqueue 只有 success/failed 两态，Python 的 partial 结果无对应（Go 扫描器不产出 partial） | 接受（架构分工）；扫尾本体已经同种子隔离验证与 Python 一致；生产灰度时以 worker 在跑为前提复验一次 |
| DV-56 | 无 Redis 时 ops/scan 的本地执行差异：Python scan_queue 在无 Redis 桥时进程内真执行扫描（任务会跑完进 history）；Go biz 的进程内记录型队列只对齐响应契约、不执行扫描（执行归 worker）。有 Redis 时两边同键同载荷入共享队列、无差异 | 接受（Go 分工口径）；ops snapshot/history 的终态面在无 Redis 部署下与 Python 不等，生产口径（Redis 开）不受影响 |

### 15.5 未决 / 移交

- DV-55 的生产口径复验（worker 在跑＋真实扫描成功后 chase 行翻转）随 S3 灰度一并做。
- bench 延迟口径未单独跑（biz-parity-s3 未带 bench 脚本）；如需数字随灰度期补（同 §13.3 口径）。
- fill-config 审计 details.keys 的顺序源于 pydantic model_fields_set（集合迭代序、Python 进程级不确定），对拍在 driver 快照层归一化排序后比对——非 Go 侧偏差，不入 DV。

## 16. S4 实现记录（TG 与通知，2026-12-01）

### 16.1 落地范围与包结构

- E1 通知中枢：`internal/notify`——NotificationService 聚合发送面（channels 缺省 ["in_app"]、未知渠道 warning＋false、渠道内顺序执行保 notification_history 落库序）＋五渠道：InApp（station_messages 落行＋WS 推 station.{message_type}）、Email（SMTP，MIMEText 字节口径逐字对齐 Python）、SeekLiMail（**日限 100 以 DB 当日 sent 计数硬闸**，超限记 failed 历史且零出站；to 恒单个字符串；非 200 回 `HTTP {code}: {text 前 200 码点}` 诚实报错）、Telegram（sendMessage Markdown 口径＋SendRich：sendPhoto/sendMediaGroup、caption 1024 码点截断含未闭合标签修补、发图失败降级文本）、Webhook（SSRF 守卫含 Python ipaddress 的保留段全集、HMAC-SHA256 签名头、2xx 才成功）。另含 admin.go（AdminEvent 常量全集＋NotifyAdminEvent/Quiet/StaffUsers/PersistBroadcastMessages）与 fanout.go（有界 goroutine 池＋channel 背压＋单任务 panic recover 隔离，规格 §8 S4 强化行）。
- E2 TelegramChannel：token 构造入参、enabled＝bool(token)；调用方从 system_configs 读 telegram_bot_token 的口径照搬（bizcfg 直读）。
- E3 入库播报：`internal/notify/newmedia.go`（MaybeNotifyNewMedia 异步面＋同步对拍面）；接线经 `internal/workers/scanqueue` 新增可选钩子 `OnLibraryScanned`——扫描成功收尾回读 emby_libraries 行、status∈(success, partial) 才触发，`cmd/worker` 装配 notify.Service 挂钩。消息 4000 码点上限逐行丢尾口径（2026-11-27 超长集号堵批事故口径）逐字承接；投递按 staff 顺序逐个发（与 Python `_send_to_staff` 同形）。
- E4 管理端人工公告：发送面落 `internal/tgbot/announce.go`（目标＝rankpush.target_group_id、3500 字符截断＋尾 "…"、parse_mode=None、失败只记日志回 false）；管理端端点本体归 S5b（见 DV-61）。
- E5 tg_bot 本体：`internal/tgbot` 全量——poller（getUpdates 长轮询、offset 水位、4 worker 有界队列、心跳/错误键、命令域注册）、router 分发全序、handlers/callbacks/inline/features 插件状态门、rankpush（海报/文本双路＋pin）、playrank、updatedigest（水位＋已播表＋分片发送）、login_token（Redis 优先＋内存兜底、一次性消费、限流）、proactive（S1 既有）、海报绘制（posterkit/poster_rank/poster_play）。**DV-44 就此消项**：builtin 的 tg_rankpush/tg_updatedigest tick 已接 Bot 真本体（同 tick 内 rankpush→playrank 串行、异常只记日志不外抛，镜像 cedar 插件适配层）。
- E6 邮件：见 E1 两邮件渠道；验证码/找回/订阅提醒共用此面（biz/mail.go 是 S2 既有面，本片不动）。
- E7 站内信：按 R-10 保留 InAppChannel 与 station_messages 表，不恢复页面。
  **2026-12-19 退役（与 Python 侧的有意分歧）**：用户拍板清理站内信/in_app 死通道——用户端早已移除站内消息入口，该通道只剩后台空跑。Go 侧删除 InAppChannel、四条 /api/user/messages HTTP 面、admin POST /users/{id}/messages、未读/已读/列表查询与 station WS 推送；一切 in_app 写入（共享守卫、bizcore Notify.Staff/UserEvent、工单 TG 追问、到期提醒等）改走实际在用的渠道（Telegram 私聊/状态卡、email、webhook）或移除；通知缺省渠道与告警规则里的存量 in_app 收敛为 telegram。**数据库表 station_messages 与 schema 不动**，历史行原样保留。
- 横切件：`internal/pathalias`（path_alias 规则构建＋文本改写，notify 与 tgbot 共用）、`internal/bizcfg`（Reader 直读/批量读/写后失效＋摘面板开关 env 表）。接线：biz.New 组装 Bot（PluginFaceEnabled/SeekEnabled/SeekCreate/LocalizeImage 四注入面，其中 SeekCreate 直连 seeksvc）与 notify.Service（Push＝WS 推送面）；Bootstrap 在 startTasks 时才拉 poller（API 角色不拉，防双进程双拉 getUpdates）。

### 16.2 对拍结果（tools/biz-parity-s4）

- 同构种子双库＋Python 基准 harness（内挂假 TG API/假 seek.li/假 webhook/假 SMTP 四面拦截，httpx 三形态改道；冻结时刻＋脚本化 getUpdates 序列双侧同胶水）与 Go cmd/biz 双跑同一 41 例：**41/41 逐形全等**。覆盖：通知 n01–n15（in_app 缺省、telegram 成功/未绑定、seek.li 成功/to 单字符串/500 诚实失败/日限硬闸零出站、聚合多渠道＋未知渠道、send_rich 纯文本/单图/组图/长 caption 截断、webhook＋签名、SMTP 成功/拒收、seek.li mailbox 回退解析）；分发 t01–t12（start 已绑/未绑、绑定码成功/错码 5 次锁定、群 start、非白名单群静默、未知命令、/me、callback、群绑定码作废、匿名身份命令、私聊限定回卡）；poller p01/p02（offset 推进、绑定码落行、心跳键、getUpdates HTTP 500 错误落键）；rankpush/playrank r01–r04（日榜海报/文本双路＋重复 tick 幂等）；digest d01–d03（推送＋水位推进、重复 tick 间隔门、**4096 恰满 1 条 / 4097 切 2 条分片边界**）；入库播报 m01/m02（电影库/剧集库）；公告 a01/a02（短文、3500 截断）；登录令牌 l01（创建＋一次性消费＋二次消费为空）。
- 回归：S3 对拍 127/132＋5 例 DV-55 既有基线（无新增差异）；S2 对拍 165/165 全等；第 5 步 proto-parity S6 片 77/77 全轮通过。`go build./...`、`go vet./...`、`go test -count=1`（notify/biz 等相关包）全绿、本片文件 gofmt 干净。notify 包另有单测 5 例（caption 截断、webhook SSRF、orderedJSON 键序、HTML 转义、码点截断）。

### 16.3 对拍抓到的真分歧（已修，不入 DV）

1. 入库播报汇总查错表名（media_items，实为 emby_items）→ 整面静默无出站（panic 兜底吞掉只剩 WARN 日志）。改对表名；教训：recover 兜底的路径必须有对拍覆盖，否则失败不可见。
2. notify.Service 字面构造时 fanout 池为 nil → 投递 panic。改懒初始化（fanoutPool()）。
3. sender payload 的 typed-nil map 装进 any 使 `reply_markup: null` 出站（Python None 时不带键）。setMarkup 统一守卫 7 处构造点。
4. GROUP_BIND_CODE_TEXT 漏「」三字。逐字对正。
5. getUpdates 的 allowed_updates 初版发 JSON 串；Python httpx 的 list 参数是重复 query 参数。改重复参数逐个带。
6. 入库播报初版 fanout 并发投递，出站序与 Python 顺序投递不一致。改顺序投递（fanout 池保留在批量站内信推送面，那里 Python 本就无出站序）。
7. 对拍 harness 侧三件（非产品代码）：冻结时刻须 ParseInLocation 本地时区（UTC 解析使 tick 时间帧错位 8 小时）；cedar 模块以 `backend.` 别名重复加载，冻结须两份都打；同步 httpx 调用必须下放线程池，否则与同进程假服务死锁。

### 16.4 偏差登记（DV-57 起）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-57 | 摘面板开关 env 名表单一事实源在 Python integrations/store；Go 侧现有三份副本（bizcfg.PanelRemovedSwitches、biz、seeksvc 各一份，内容逐字一致） | 接受现状（各切片独立落地惯例）；收敛到 bizcfg 一份留 S6/S7 顺手做，改表时三处同改并以本条为索引 |
| DV-58 | biz/tg.go 的 buildLoginURL 产 `/api/user/auth/tg-login?token=`，与 Python login_token 的 `{site_url}/tg-login?token=` 不一致；全仓无消费方（死代码）。S4 按 Python 形态在 tgbot/logintoken 落地（site_url 口径） | 建议 S5/S6 顺手删 biz 侧死代码或对齐；bot 登录链以 tgbot 实现为准 |
| DV-59 | 海报 PNG 字节跨渲染器不可比（Go 标准库绘制 vs PIL）：对拍只比尺寸/caption/调用序列；playrank 辉光 PIL GaussianBlur(130) 以 box blur 近似、rank 印章旋转以双线性近似 BICUBIC | 接受；生产灰度时以真图目检一次为准，视觉差不回滚代码 |
| DV-60 | 海报字体与品牌图不 vendor 进仓：经 AETRIX_TG_FONT_DIR / AETRIX_TG_ASSETS_DIR 环境指定（coverrotation 先例同型），缺失时回落系统默认（Python 缺字体回落 PIL load_default，同型降级） | 接受；生产部署 env 须带两键，S7 收口前决定是否把 assets 落仓 |
| DV-61 | E4 管理端公告端点本体（POST/PUT /api/admin/announcements 等，§2F）归 S5b；本片只落发送面（tgbot.SendAnnouncementToTGGroup，3500 截断口径已对拍 a01/a02） | S5b 落端点时直接接此发送面，不另写 |
| DV-62 | Bot.ReadCfg/GetCfg 走 bizcfg 直读，无 Python store.get_value 的 60 秒 TTL 缓存：配置变更在 Go 侧即时可见（Python 最长延迟 60 秒）。tg_bot 的 Python 消费方本身多走 read_value 直读，两面实际口径接近 | 接受（更新鲜无害）；若灰度期发现配置抖动类问题再议加缓存 |
| DV-63 | governance 最小面（封禁/解封/审计）在 tgbot/gov.go 内建；bizcore.Governance 仍是占位（属 S5 管理面） | S5 落管理面时收敛到 bizcore，tgbot 改调同一实现 |
| DV-64 | poller 对拍胶水的 error_recorded 是单次调用内局部量：生产 poll_forever 的「出错下一轮清旧错」在胶水口径下不复现（双侧同胶水、行为一致） | harness 工件，接受；生产清错路径靠灰度期日志复核 |
| DV-65 | SMTP 失败的 error_message 落字形态不同：Go 为 `*net.OpError: …` 式、Python 为异常类名式（`ConnectionRefusedError: …`）；notification_history.error_message 因此不等。对拍以 ok＋has_error 归一 | 接受现状；若 S5 管理面要展示错误原文给管理员，再议逐字复刻 Python 异常类名映射 |
| DV-66 | webhook 渠道 _config_loaded 标志边角：配置含 NULL 值时 Python 与 Go 的内部标志可能不同，仅影响内部状态、无出站行为差异 | 接受，不处理 |

### 16.5 未决 / 移交

- S4 强化项已随片落地（fanout 有界池、seek.li 日限 DB 计数硬闸、TG 分片队列化走 tick 串行、panic recover 隔离、context 贯通、slog）；基准延迟未单独跑（biz-parity-s4 未带 bench 脚本），随灰度期补（同 §15.5 口径）。
- 生产灰度前须确认：worker/biz 进程 env 带 AETRIX_TG_FONT_DIR 与 AETRIX_TG_ASSETS_DIR（DV-60）；poller 只许单进程拉起（biz Bootstrap 已按 startTasks 门控，扩容多副本时须另加选举，留 S7 收口清单）。
- notify_prefs 的 TG 私聊偏好（tg_notify_seek/tg_notify_expiry）由 proactive 面消费（S2 对拍已覆盖），NotificationService.send 本身不查偏好——与 Python 同口径，§2E 的「偏好过滤」以此为准。

## 17. S5a 实现记录（管理端非经济面：媒体/扫描/播放治理，2026-12-02）

### 17.1 落地范围与包结构

- 全部落在 `internal/biz`（路由在 biz.go Handler() 显式登记，灰度键 `go_biz_admin_enabled` 照 §5 形态：分面由 Python 网关侧调度，biz 只登记 `/api/admin/...` 路由）：
  - F1 仪表盘：`admindash.go`（overview 10 part 并行采集＋20s 进程内缓存）、`adminpanel.go`（GET /api/panel/server；R-13 裁定：panel 其余路由 today/pulse/feed/home/privacy 前端已删、生产零调用，不搬，第 7 步随 Python 删）。
  - F4 媒体治理：`adminsegments.go`（片段四端点＋播放器黑名单，黑名单写面与第 5 步 proto 执法点同源同键 `player_blacklist_rules`）、`adminwt.go`（字幕盘点、一起看管理）、`adminartwork.go`（media-library 六端点）、`admincover.go`（封面 preview/render/regenerate，渲染走第 4 步 coverrotation）、`admingov.go`（条目可见性治理＋库扫描预设）、`adminidentify.go`（人工认亲五端点，写形态与第 4 步工人写面一致，含 metadata_locked 语义）、`adminbind.go`（tmdb-preview/bind/lock/unlock/search）。
  - F5 扫描/刮削治理：`adminscrape.go`（chase/auto-scan/douban/altmeta/missing/items/unidentified）、`adminenrich.go`（enrich-tuning/episode-night/episode-fields/none-stats/progress/probe reset·pause·resume）、`adminscanqueue.go`（scan-queue 快照/cancel、scan-live、rescrape——D-S4-10 挂账就此落面）、`adminsearch.go`、`admintasks.go`（tasks overview 六卡＋transfer-jobs/decision-rounds/drive-error-summary）、`adminsvc.go`（services status＋observability 探针）、`admintmdb.go`（TMDB 密钥池/镜像/语言/冷却五组）、`adminmeta.go`（多源 meta-sources 全套）、`adminlibraries.go`（库列表/排序/servers/realms/reachability）。
  - F6 播放治理：`adminplay.go`（11 条：lines/policy/risk/session 吊销/stream-path-limits 等）。
  - 横切：`adminembyaudit.go`（emby 写审计中间件，ACTION_TABLE 19 条，管理端写端点审计落行逐条对拍）、`admincommon.go`/`adminscrapehelpers.go`。
- R-18 配置地基缺口补齐：`internal/bizcfg/schema.go`（写侧 Normalize 校验引擎＋播放器黑名单 Coerce/Normalize/DumpPyJSONRules）、`seed.go`（Reader.SaveConfig/SeedMissing＋S5aSeedDefaults 补种表；R-6 硬约束断言在 seed_test.go：chat_points_enabled/altmeta_enabled/system_alerts_enabled 永不补种为开、enrich_batch/db_pool_size 不在补种表）。Go 侧配置读取仍只走 bizcfg.Reader 一个带缓存 reader（R-5 不破）。

### 17.2 对拍结果（tools/biz-parity-s5a）

- 同构种子双库＋Python 基准 harness（最小 FastAPI 挂现行路由＋假 TMDB/假图＋自写 RESP 内存假 Redis——本机无 redis-server 的定案）与 Go cmd/biz 双跑同一 179 例：**179/179 逐形全等**。覆盖 F1/F4/F5/F6 全部端点组＋鉴权门（无 token/普通用户/viewer 写拒/super-only 前缀后缀）＋终态快照 zz_snapshot（admin_logs 审计落行、system_configs、emby_items/libraries/segments/identify tasks 等多表终态逐行比对）。
- 回归抽跑：S2 对拍 165/165 全等；S3 对拍 127/132＋5 例 DV-55 既有基线（无新增差异）；S4 对拍 41/41 全等；proto-parity S7 的 A 轮（本地出流＋基础门禁 33 例）33/33 通过（B–T 轮未抽跑）。`go build/vet/test ./...` 全绿、本片文件 gofmt 干净。
- 基准抽测（同夹具数据、各热身 3 次后 30 次取中位）：库列表 py 44.5ms → go 3.6ms（12.3x）；dashboard overview py 11.3ms → go 1.7ms（6.5x）；条目搜索 py 25.3ms → go 1.1ms（23.9x）；artwork 列表 py 37.9ms → go 1.2ms（33.1x）；scan-queue 快照 py 26.9ms → go 2.9ms（9.3x）。

### 17.3 对拍抓到的真分歧（已修，不入 DV）

1. biz 三处表名写错（emby_library_sources→library_sources、emby_chase_runs→chase_run、emby_chase_source_states→chase_source_state）与 emby_items 无 updated_at 列的四处误写：已按生产 create_all 真名/真列改净。
2. 校验层 strField 的 maxLen=0 被当「上限 0」：Python 语义 0/缺省＝不限（Go 侧以 -1 表不限），曾连环误伤 night/autoscan/meta/segments/bind/rescrape/probe 等一组 422，已系统性修正。
3. TMDB 客户端 JSON 解码走 UseNumber，数值助手（mFloat/RuntimeTicksFrom/pyIDText）不认 json.Number：评分/时长不落库、搜索候选 tmdb_id 为空——三助手补 json.Number 分支，候选 tmdb_id 改数字字面量形态（PyNum）。
4. CacheManager 的 `rb:` 键前缀未对齐：biz 的 probe/missing 状态读裸键永远读不到（Python 发布/读取都走 CacheManager，实际键为 `rb:aetrix:probe:status` / `rb:aetrix:missing_episodes:status`）——biz 两处读面已改；**连带抓到第 4 步遗留真 bug**：workers/missingepisodes 发布的是裸键、seeksvc/missing.go 读的也是裸键，与 Python 读面（rb: 键）实际不通，本片一并改齐 rb: 口径。
5. meta-sources 删钥序号口径：Python 为 1 起序号，Go 初版 0 起，删错钥——已改 1 起。
6. enrich episode-night / episode-fields 的 PUT 响应多带 GET 的 defaults 节：Python 保存口径只回 {success, **cfg}，已改保存后直拼。
7. metasources SPECS 两处文案缺字（omdb/tvdb ApplyHint 的 **电影**/**剧集** 加粗标记）已补回；dashboard 带类型 nil *PyObj 序列化 panic 已由 jsonx nil 守卫根治（对齐 Python None→null）。
8. bizcfg 逐源 meta_* 补种会让 Go 库多出 Python 没有的配置行（Python 只在管理员保存时落行）：已撤补种，读面以代码默认兜底（enabled=1、rate 按 SPECS、keys 空）。

### 17.4 偏差登记（DV-67 起）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-67 | 播放器黑名单写后读陈旧（复刻 Python 现行行为）：Python 全站 session autoflush=False＋store 60s TTL 缓存，PUT 响应与随后约 60 秒内的 GET 都返回**写前规则**，审计 details 也按写前 payload（rule_count/using_default）；using_default 走裸行查询（PUT 时未提交不可见、GET 时已提交）。Go 以进程级单键 TTL 缓存（blacklistRawForRead/PrimeCache）同形复刻，对拍三例全等 | 接受复刻；生产多进程下 Python 各进程陈旧窗口不一，Go biz 单进程口径反而更一致。S7 删 Python 后此怪行为自然消亡，Go 侧届时改直读 |
| DV-68 | scan-queue 快照/cancel、tasks 排队数的拓扑差：Python 是 API 进程内队列口径（snapshot/cancel/waiting 都读进程内 scan_queue）；Go biz 无进程内队列，快照 running/history 取库表＋Redis 共享真值、cancel 走 Redis 队列、waiting 取 Redis LLEN。对拍在队列为空时全等；队列有货时两边口径必然不同 | 接受——共享真值正是 D-S4-10 把队列搬 Redis 的设计意图，Go 生产口径以共享面为准 |
| DV-69 | rescrape 端点 busy 口径：Python 只看进程内队列 is_busy（永不查 Redis dedup）；Go 无进程内队列、恒 started=true，跨进程去重靠 scanqueue 入队的 SADD created 标记。端点可观察响应一致 | 接受（同 DV-68 拓扑注） |
| DV-70 | 密钥池 `current` 指针位逐运行随机：Python TMDB 客户端启动时随机选钥（反风控设计，v2.56.0 起）且运行中轮换，current 落在哪把钥匙上不可预测；对拍 compare 对该位归一化。Go 客户端 current 为确定性起点 | 接受；该位纯展示，无功能语义 |
| DV-71 | playback lines 的进程内计数维度：Python lines 视图含 API 进程内实时计数，Go biz 进程不承接播放流量、该维度恒 0，聚合面走 Redis 键（playback_risk hash 口径已对拍全等） | 接受（拓扑差）；生产看板以 Redis 聚合为准 |
| DV-72 | meta-sources write_config 怪口径（复刻）：prefer_chinese 与逐源 toggles 在 PUT 响应里回显但**不落库**（Python 现行实现只落 order/keys/rate 等），Go 同形复刻，meta_put_quirk 用例已覆盖 | 接受复刻；S7 后可议改真落库 |
| DV-73 | 未测/未核区清单（夹具未覆盖，留灰度期或 S5b/S7 顺手核）：tmdb test 的 httpx 异常类名映射为粗糙文本映射；cover 模板 {year} 占位 Python 传 None、Go 传当前年；_find_item 对含字母 GUID 的 guid OR id 匹配行为；items/search 的 ORM 软删钩子范围（**已修 2026-12-03**：亲核 Python 口径——soft_delete 全局 ORM 钩子给所有 MediaItem SELECT 自动拼 deleted_at IS NULL、merged 副本钩子不管且本端点未显式加过滤；Go queryBindSearchItems 已补 deleted_at IS NULL、未加 merged 过滤，dv73_test.go 真库钉住「软删行不在、merged 副本在」先红后绿）；bind 失败 500 的 detail 形态；observability 的 workers/api 探针在 biz 恒 ok；sa_count 的 rclone.conf 兜底未移植；activeRealmID 空库不建默认服；trend revenue 的 round 近似；InvalidateSearch 语言链简化（只删首选语言＋确切年份键）；get_progress 进程内段恒 0；douban ban 的进程内状态 | 逐项登记备查；均非对拍已覆盖面的分歧，灰度期以生产日志复核 |

### 17.5 未决 / 移交

- 灰度接线：`go_biz_admin_enabled` 的分面调度在 Python 网关侧（cedar PR），不在本片范围；本片只在 biz 登记路由与键名。S5b 开工面不变（F2/F7/F10–F14/G3/G5＋公告端点本体，DV-61）。
- 对拍 harness 的假 Redis 为自写 RESP 子集（GET/SET/DEL/HSET/HGETALL/HINCRBY/LLEN/LRANGE/RPUSH/LREM/SADD/SREM/SISMEMBER/SMEMBERS/EXPIRE/PUBLISH）：Python 侧用到 SCAN 的面（如 watch_together 房间枚举）会降级进程内存储，两边在该面以进程内口径对齐；生产真 Redis 下无此问题。

## 18. S5b 实现记录（管理端非经济面后半＋站点公开面，2026-12-02）

### 18.1 落地范围与包结构

- 全部落在 `internal/biz`（路由在 biz.go Handler() 显式登记，灰度键 `go_biz_admin_enabled` 照 §5/§17 形态：分面由 Python 网关侧调度，biz 只登记路由与键名）：
  - F2 用户与账号：`adminusers2.go`（用户列表/详情/状态/密码重置/站内消息、passkeys/totp/favorites、admin_people 人物改名/合并、操作日志、注册设置）＋公告端点本体（DV-61 落地：create/update/delete 走既有 `tgbot.Bot.SendAnnouncementToTGGroup` 发送面，未重写第二套发送逻辑；未配正式群时只落库＋WARN，与 Python 口径一致）。
  - F7 配置与站点本体：`admincap.go`＋`capability_specs.go`＋`privacy_default.go`（能力中心全量规格、landing/site-drawer/privacy/softdecode、homepage sections 排序）；bizcfg 侧补 `sitecfg.go`/`landingcfg.go`、schema 登记与 `envswitch.go` 的 `WriteValuesDesc`——写侧仍只经 bizcfg schema 校验（Normalize）＋单一 Reader（R-5/R-18 不破），capabilities 例外走 WriteValuesDesc。R-6 三关态键（chat_points_enabled/altmeta_enabled/system_alerts_enabled）种子与断言保关。
  - F10 外部服务/节点：`adminrealms.go`（realms/lines、emby_servers、license Ed25519 验签）；`seeksvc/nodeclient.go` 加导出包装 `ReadEAHealth` 复用既有 EA 体检面。MP 只用 X-API-Key（S3 口径，未复活 JWT）。含 DV-23（ensure_default_realm）、DV-31（license 畸形令牌边角）承接面。
  - F12 审计与治理：`adminops.go`/`adminops2.go`/`adminops3.go`（卡码、设备、登录日志、share/access guard、library-scope、邀请码、审计事件流、storage-bindings 只读面）；**DV-63 落地**：governance 双侧实现收敛到 `internal/bizcore/governance.go` 单一实现，`internal/tgbot/gov.go` 改薄委托、biz 侧 `admingov2.go` 同源消费（R-11 governance 双侧随 S5 落地）。
  - F13 杂项：`admindanmaku.go`（站内弹幕管理＋用户侧、danmu_api 管理/用户/公开三面，R-12 弹幕双侧落地；公开 token 面加安全对拍格：无 token/错 token 的 404 拒绝形态逐字对齐）；install_app/setup 在同文件群。
  - F14 告警：`adminalerts.go`（规则/设置/列表/确认/测试发送，发送走既有 `notify.Service.Send` 单套通知面；system_alerts_enabled 生产关态在种子与断言中保关，照 R-6）。
  - G3 站点公开面：`sitepub.go`（site config/plugins/library-stats/softdecode 等公开只读面；plugins 改直查 plugin_registry 表行，对齐 Python registry.list_rows 不合并内存内置项的口径）。

### 18.2 对拍结果（tools/biz-parity-s5b）

- 同构种子双库＋Python 基准 harness（挂全部 S5b 现行路由＋AdminWriteAuditMiddleware＋假 EA/假 Emby＋自写假 Redis）与 Go cmd/biz 双跑同一 192 例：**192/192 逐形全等**。覆盖 F2/F7/F10/F12/F13/F14/G3 全部端点组＋danmu_api 公开面安全格＋每个管理端写端点的 admin_logs 审计落行终态快照（zz_snapshot 多表逐行比对，含 system_configs 落值）。
- 回归抽跑：S5a 对拍 179/179 全等（本片对 validateFields 的 Optional 语义修正未伤 S5a）。`go build/vet/test ./...` 全绿、本片文件 gofmt 干净。
- 基准抽测（同夹具数据、各热身 3 次后 30 次取中位）：用户列表 py 25.6ms → go 1.7ms（14.7x）；操作日志 py 16.5ms → go 1.2ms（13.3x）；服列表 py 71.8ms → go 7.9ms（9.1x）；站点 library-stats py 1.8ms → go 0.6ms（2.9x）；弹幕评论列表 py 26.4ms → go 1.0ms（26.4x）。

### 18.3 对拍抓到的真分歧（已修，不入 DV）

1. **校验层 Optional 语义**：validateFields 对「Optional 且无默认」的字段缺失误报 missing，连环误伤 code PATCH、share-guard purge、library-scope、invitation、realm line 等一组 422；已改 pydantic 口径（缺省 = None），并新增 validateFieldsCollect 供 device update 聚合 query＋body 双路校验错误（对齐 FastAPI 一次返回全部错误）。
2. **表名 libraries→emby_libraries 三处**：site library-stats、library-scope 选项与存在性校验、homepage order 校验误查不存在的 `libraries` 表（全 0/空/500），已改净。
3. **审计事件流 outcome 映射查错列**：play_access 路读了不存在的 `outcome` 列；真列 `result`，映射 hit→success、denied→rejected、error→error、其余→changed，预过滤同落 result 列，已按 Python `_access_outcome` 修复。
4. **列表 500 两处**：login_logs 的 `success IS $n` 非法语法；codes/invitation 列表无过滤时 state 表达式占位符错位——改惰性拼参。
5. **EA 错误文案空格**：EA 口径「EA 返回 HTTP 404」（带空格）与节点口径「节点返回 HTTP 404」（无空格）是两套原文，nodeclient 模板加 sep 分口径。
6. **register_channel_label 用原始值查表**：label_of 拿未归一的原值（未登记值原样回显，如 "web"→"web"），归一化只作用于 register_channel 字段本身；Go 初版拿归一值查表误报「未记录」，已改。
7. **审计 ip 家族口径**：admin.py / admin_ops / realms / admin_people / governance 家族的 Python `_audit` 不传 ip（落 NULL），独立 router（passkeys/totp/capabilities/danmaku/license 等）才记 client ip；Go 初版全记，已按家族逐个对齐（终态快照逐行核验）。
8. **杂项口径**：invitation whitelist 落库空串 vs 审计 details 记 None 的双口径；scope override 的 ids 解析须认 PyNum；danmu config 的 missing 错误 input=整个 body 对象；EA 体检快照落库 JSON 键序改有序 Obj（ok/checked_at/error/playback_node/mounts）；danmaku host 正则的 RE2 不支持先行断言改显式长度校验。

### 18.4 偏差登记（DV-74 起）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-74 | 配置写后读回滞后（Python integrations/store 60s TTL 缓存）：danmaku/softdecode 等经 store 的配置，PUT 响应与随后约 60 秒内的读（含用户侧弹幕 settings、站点 softdecode 公开面、弹幕列表内嵌 settings）返回**写前值**，DB 落值正确（已实证）。Go 读 bizcfg Reader（写后失效）即时可见，不复刻滞后 | 登记为已知分歧：与 DV-67 同源（store TTL），差异在 DV-67 属播放执法面故主动复刻、本条属运营配置面（陈旧无执法语义）故不复刻；灰度期同键读面以 Go 为准（更新更快），S7 删 Python 后消亡。对拍以种子预置开态＋受影响字段 pick 排除＋终态快照核落值处理 |
| DV-75 | admin_alerts 家族审计行在 Python **永不落库**：update_alert_rule / update_alert_settings / ack_alert / send_test_alert 的 `_audit` 都在最终 `db.commit()` 之后调用、会话关闭即回滚（Python 真 bug，只登记不修）。Go 按调用点本意落库 | 修复型分歧，接受 Go 多出该家族审计行；对拍快照剔除该家族动作、Go 侧行集单独核验存在且内容对齐。S7 后以 Go 为准 |
| DV-76 | 插件内置清单差：Go 注册表启动同步含 `aetrix.seek-center`（S3/S4 求片插件内置化），Python BUILTIN_MANIFESTS 无此项（只有 registry.SEEK_CENTER_PLUGIN_ID 消费面常量、无行时消费面默认开）。全新 Python 部署 plugin_registry 无 seek-center 行、全新 Go 部署有行，/api/site/plugins 输出随之差一行 | 接受（S3/S4 既定形态）；对拍种子预置该行代表「已登记」部署现实 |
| DV-77 | 未测/未核区清单（夹具未覆盖）：EA 体检在夹具内两侧同走 404 错误路径（假 EA 挂载点与节点 base path 拼接未深究，成功路径快照形状未对拍到，两侧错误路径逐字全等）；governance_report_decide 与 save_emby_server_connection 的审计落行未被用例触发核验；danmu_api 外部线路真实拉取（dandanplay/bilibili 上游）未对拍（夹具只走本地 serve/token 面）；GET /api/admin/quota-dashboard、/stats/overview、/stats/playback 与 gdrive/sa-status、sa-rotate 规格未归组未迁（见 18.5 未决项） | 逐项登记备查；灰度期以生产日志复核 |

### 18.5 未决 / 移交

- 灰度接线：`go_biz_admin_enabled` 分面调度在 Python 网关侧（cedar PR），不在本片；本片只登记路由与键名。
- 未归组端点（留 parent 定）：GET /api/admin/quota-dashboard、/stats/overview、/stats/playback（规格未明确归 S5b/S6 哪片）；admin.py 内 gdrive/sa-status、sa-rotate（规格未归组）。本片均未迁、未登记路由。
- 不在范围（照任务书）：POST /users/{id}/subscriptions、POST /subscriptions/{id}/extend（S7 经济面）；media-seek 管理段（S3 已迁）；economy plans/orders（S6/S7）；admin_economy 的 GET /users/{id}。

## 19. S6 实现记录（经济读面＋配置写，2026-12-02）

### 19.1 落地范围与包结构

- `internal/biz/econ.go`：经济面地基——Decimal 层（big.Rat 复刻 Python Decimal 的 HALF_UP 量化/截断/规范化）、配置热读（ecfg/ecfgDirect）、钱包余额与 SHA-256 哈希链流水写入（walletCredit，供礼品卡惰性退款复用）、充值汇率全套（§12.10 核实口径）、分页钳制。
- `internal/biz/econ_user.go / econ_invite.go / econ_agent.go / econ_teams.go`：用户面 28 条——economy 读面（discount-credit、payment/methods、payment/plans、coupon/config、coupon/quote（纯读，§12.4 已核）、payment/orders）、wallet 四件（GET /wallet、ledger、gift-codes（含惰性退款写面，1:1 迁并标注）、topup/orders/{order_no}）、invite 五件（config、my-code（含无码自动生成写面，1:1 迁并标注）、records、rebates、trial-codes）、agent 中心八件、teams 三件（GET 本体/members、POST preview 试算）、traffic GET。
- `internal/biz/econ_admin.go / econ_admin2.go / econ_admin3.go / econ_admin4.go`：管理面 59 条——economy/settings GET+PUT、六组配置对 GET+PUT（hotlink / items-dedup-cache / transfer / mount-serving / delivery-plan / drive-api，真实路径无 /economy 前缀，见 19.3-1）、economy stats、users/{id}、stats/trend、economy subscriptions、admin plans/orders、wallet 五件（balance/ledger/settings GET+POST/rebate-reversals）、coupons 五件（settings GET+PUT、usages、usages by id、列表）、refunds、admin_invitation 六件（overview/rebates/promoters/promoters-export CSV/trial-codes/trial-policy）、welfare GET+PUT、reminders GET、series-follows GET、admin teams 三件、agents_admin 八件、parent 追加归组四件（quota-dashboard、stats/overview、stats/playback、gdrive/sa-status；DV-77 该项消项，sa-rotate 为写面未迁）。
- `internal/bizcfg/schema.go`：补登记 11 个配置家族 schema（economy 41 键、hotlink、items_cache、transfer 14 键、mount_serving、delivery_plan、drive_api、coupons、reminders、team、welfare 24 键），逐字对齐 config_schema.py＋config_service.py SCHEMAS。
- DV-57 落地：PanelRemovedSwitches 三份副本收敛为 bizcfg 一份（bizcfg/envswitch.go），biz/seeksvc 改委托。
- DV-58 落地：biz/tg.go 的 buildLoginURL 死代码已删（全仓 grep 零调用亲验）；createLoginToken 保留（S2 对拍探针在用）。

### 19.2 对拍结果（tools/biz-parity-s6）

- 150/150 用例全等（含终态快照：admin_logs、system_configs、web_users、user_wallet_balances、wallet_ledger（含哈希链 prev_hash/entry_hash）、registration_codes、invitation_codes、coupon_codes、teams）。
- 回归：S5b 192/192、S5a 179/179 不破；go build/vet/test ./... 全绿；本片文件 gofmt 干净。
- 基准抽测（同夹具、热身 5 次后 30 次中位）：GET /api/user/wallet py 110.00ms → go 4.91ms（22.4x）；GET /api/admin/economy/stats py 28.53ms → go 1.32ms（21.6x）；GET /api/admin/invite/promoters py 24.01ms → go 2.23ms（10.7x）；GET /api/user/invite/rebates py 17.82ms → go 1.23ms（14.5x）。

### 19.3 对拍抓到的真分歧（已修，不入 DV）

1. **六组配置对真实路径无 /economy 前缀**：admin_economy.py 的装饰器挂在 admin_router 根下，真实路径 /api/admin/hotlink-config 等；初版按 /api/admin/economy/* 登记全 404，已改（economy/settings、economy/wallet/* 等其余经济管理面确带前缀，逐条核装饰器为准）。
2. **coupon percent 语义**：value 是「应付百分比」（10＝付 10%），discount＝amount×(100−pct)/100；且 max_discount=0 视同不封顶（Python `if coupon.max_discount and ...` 的 falsy 口径）。
3. **配置 PUT 的 PyNum 原生化**：wallet settings POST / welfare PUT / economy settings PUT 把请求原始值直传 bizcfg.Normalize 时，JSON 数字（PyNum）被判「必须是整数/数字」误 400；Python 侧 pydantic 已转 int/float。已加 nativeCfgValue 还原后再落库。
4. **S6 配置审计 ip 落 NULL**：该批 Python `_audit` 均不传 ip（家族口径同 §18.3-7）；Go 初版记 client ip，已改 adminAuditSys 传 nil。
5. **promoters 默认 page_size=20**（Go 初版误写 50）。
6. **quota sa_pool.note 标点**：Python 为全角逗号（U+FF0C），已对齐。
7. **coupon/quote 错误聚合**：months 的 ge/le 错误须与字段级错误按声明序一次聚合返回（pydantic 口径），已改 validateFieldsCollect 聚合。
8. **bizcfg enum 错误文案双括号**（共享层既有 bug）：`必须是 (('none',)) 之一` 应为 Python 的 `必须是 ('none',) 之一`（格式串多套了一层括号）；已修，S5a/S5b 回归复跑全绿不受影响。
9. **配置 PUT 响应写前值（响应体部分已复刻）**：Python 会话 autoflush=False，六组中五组（除 delivery-plan，其 write_config 自带 commit）的 PUT 响应 payload 是写前状态（见 DV-79）；Go 五个 PUT 已改为返回写前 payload，DB 终态与审计与 Python 全等。
10. **夹具侧口径**：种子 wallet_topup_rate_fetched_at 须写 naive 本地 ISO（生产写入格式），tz-aware ISO 会让 Python `_is_stale` 的减法抛 TypeError 被吞、usd2cny 变 null。

### 19.4 偏差登记（DV-78 起）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-78 | 既有分歧（S2 遗留）：biz/accounts.go 的 getUserTeam 与 Python get_user_team 口径不同——Python owned＝owner_id 本人、status!='dissolved'、id DESC 首行，成员行取 first、团队 dissolved 不算；Go 既有版 id ASC 且无 status 过滤。S6 的 teams/traffic 端点已用本地 econGetUserTeam/econPlayEligibleTeam 按 Python 口径实现，未动 S2 消费点 | **已回改（2026-12-02）**：parent 裁定回改，accounts.go getUserTeam 已按 Python 两步法同形落地（团长 status!='dissolved'＋id DESC；成员先取成员行再查团队、仅 dissolved 拒绝），与 econGetUserTeam 同口径，签名与调用方不变。回归 internal/biz/dv78_test.go 钉 7 场景，真库自证已跑：本机 /tmp 全隔离 PG（uid 65534）下旧码 ①②③ 红、新码 7/7 绿（先红后绿坐实）；CI 无 PG 环境时该用例自动 skip，待 CI/他机有 PG 时复跑 |
| DV-79 | 配置写后读回滞后（与 DV-74 同源，经济配置面）：Python autoflush=False＋store 60s TTL 回填旧值，六组配置 PUT 后约 60 秒内 GET 读面仍回写前值；Go PUT 响应体已复刻写前 payload（19.3-9），但 GET 读面写后即时可见新值、不复刻滞后窗口 | 登记为已知分歧：DB 终态＋审计逐行全等（快照已核）；灰度期同键读面以 Go 为准（更新更快），S7 删 Python 后消亡 |
| DV-80 | quota-dashboard 的 user_disks 逐行配额探针：Python 经 Drive about 探针成功时回真实 limit/usage/free 且行 status=ok；Go 无 about 探针，行恒 status=unknown＋三数 null（与 Python 探针失败时口径一致）。夹具内两侧同走失败口径全等 | **已修 2026-12-03**：Go 侧补齐 Drive about 探针——本体在 internal/proto（userDriveAboutQuota＋跨包入口 BindingAboutQuota，凭据解封/令牌刷新/401 重试全程复用既有令牌口 userDriveShareClient/getBindingDriveAccessTokenForce，不另起第二套凭据读取；parseAboutQuota 对齐 about_storage 的 _to_int 与 free=limit-usage 口径，有纯解析单测）；biz 侧 econ_quota_probe.go 做进程内缓存与逐行降级组装（缓存为 parent 裁定的 Go 侧强化：成功 600s/失败负缓存 60s，形态对齐本包 admindanmaku 外部源缓存先例；Python 现状无缓存、逐行现查）。行级口径与 Python 一致：成功 ok＋三数（测不到为 null）、失败只降级本行 unknown。quota-dashboard 路径自此可进 econ 面 allowlist |
| DV-81 | 充值汇率「过期缓存懒刷新」分支未对拍：新鲜缓存与手填覆盖两路已对拍全等；缓存过期时 Python 会当场外呼 Frankfurter/open.er-api 刷新（成功换新价、失败沿用旧缓存），Go 已逐行同口径实现，但夹具沙箱外呼不确定、未触发该分支 | 未知项登记：灰度期以生产日志复核该分支实际行为 |
| DV-87 | 站内信 HTTP 面四条（GET /api/user/messages、unread-count、POST {id}/read、read-all）与 panel notify-prefs 两条（GET/PUT /api/panel/notify-prefs）在 Go biz 无同形路由：S4 只落了 internal/notify 服务层（InApp 落库/GetUnreadCount/MarkAsRead/GetMessages），HTTP 读/已读面从未迁；G8-4 notify 接线（cedar #612）因此只接 notifications 三条 | **已补（2026-12-03）**：biz 新增 usermessages.go 六个 handler＋路由注册，notify 服务层补 MarkAllAsRead（批量 UPDATE＋未读数 0 回推，与单条已读的 Push 形态同）。逐条对齐 cedar 现行实现（亲核 main aa3d3bdb 与参照克隆在六条上零差异）：鉴权 currentUser 三态文案；列表 created_at DESC、unread_only 过滤、limit 缺省 50 且 handler 层夹 [1,200]（夹非报错）、非整数 422 int_parsing、from_user 批量回查 username（无发送者/行不存在 → null）、created_at 走 pyISO；单条已读幂等（已读再标仍 200、read_at 刷新）、不存在/他人 404「消息不存在」；notify-prefs 信封 {code:0,msg:"ok",data:{seek,expiry}}、PUT 只改非 null 类别（lax bool 沿仓内 validateFields 口径）、两列直查回读（对齐 db.refresh）。回归 internal/biz/dv87_test.go：无 DB 段钉路由/405/鉴权前置/panel 守卫，真库段（MB_TEST_DATABASE_URL 门控）经 New＋Handler＋真 JWT 全链逐格验六条端点，本机 /tmp 全隔离 PG 实跑全过。已知边角（与 Python 的顺序差、与 Go 既定形态一致、不另立口径）：①panel 守卫先行于鉴权（Python 是依赖先行，关态＋未登录时 Python 回 401、Go 回 403）——hPanelServer 既定形态同此；②路径参数解析在鉴权之后（仓内全部 handler 同形态）。接线（cedar go_biz 分面）另行：站内信四条归 notify 面、notify-prefs 两条归 panel 所属面，待接线片处置 |

### 19.5 未决 / 移交

- 边界待 parent 定（本片未迁）：PUT /api/admin/teams/config、PUT /api/admin/invite/trial-policy、PUT /api/admin/invite/promoters/{user_id}、PUT /api/admin/economy/expiry-reminders/settings 与 POST /api/admin/economy/expiry-reminders/run（均属「改数字不落账」的配置写形态，但牵涉团队计价/试用政策/推广者费率/提醒阈值的业务口径，待裁定归 S6 补片还是 S7）。
- S7 写账面（本片未迁）：全部 POST 动钱端点（充值下单/订阅购买/流量购买与兑换/团队 purchase 与 members 写操作/代理进货与余额调整等）、支付 notify/return 回调、券码 CRUD、订单 close/refund/mark-paid、返利 retry/waive/settle、wallet adjust、邀请 POST 三件、series-follows cancel、sa-rotate、plans POST/PUT/DELETE。
- 灰度接线：同前片，`go_biz_*` 分面调度在 Python 网关侧（cedar PR），不在本片。

## 20. S7 实现记录（账本核心写面，2026-12-02）

### 20.1 开工前核结论（写代码前逐行核 cedar 现行 main d67b3aed）

1. **auto_renew 含真实自动扣款**（§12.2 已回写，登记 DV-82）：与 R-20「定版为不开自动扣款、只搬提醒/通知类」的假设相反。处置：按 1:1 对拍如实迁移引擎本体（总闸默认开＋用户自开开关才扣），是否在灰度期关总闸由 parent/用户定，不在本片自作主张改行为。
2. **支付回调验签**（§12.3 已回写，消项）：签名/验签/金额校验/幂等口径见 §12.3；对拍含伪造签名被拒、重复 notify 幂等两类用例（§20.2）。
3. **§12 其余未决项与 S7 写面的关系**：第 5 项（tg_bot 生产运行态）属 S4 面、第 6 项（panel v4 调用量，R-13 已裁定不搬）与第 7 项（EA 是否挂 /api）属接线层、第 9 项（weight_snapshot 读写点）属求片读面——均不涉及 S7 写面，无本片消项动作。
4. **watch_settle 入账本体实为空转**（登记 DV-83）：`emby_server/watch_settle.py` 三条奖励腿均已下线（活力/能量 2026-11-13、观影 XP 2026-11-14），`settle_session_rewards` 现为空函数，结算只剩 `rewards_settled_at` 幂等标记。§6.2 操作脚本第 2 条末项「watch_settle 结算触发入账」无账可入——Go 侧第 5 步已迁的标记口径即全量行为，本片无新增实现，仅在 §20.5 登记关闭。
5. **DV-26 transfer 深格**：属第 5 步协议面（转存工人/门禁），不在 biz 写面内；本片范围是 biz 路由差集 178 条中的第 6 步部分（见 20.3），DV-26 仍归其原定处置（S3 与 S7 之间的独立小片口径见 §10 DV-25 相邻行），本片不承接、不假装关闭。
6. **路由差集机械对盘**：Python 运行期导出 926 条路由 vs Go biz 已登记 490 条，差集 178 条；其中属第 6 步者为本片范围（20.3），其余（/api/admin/emby/* 基础设施 CRUD、/api/panel/*、/api/user/emby/*、/api/user/media-library/*、/api/danmu/*、/api/user/messages＋announcements＋home/summary、/api/admin/api-keys、/api/admin/tg-bot/status、/api/admin/playback/play-start-stats、/api/user/probe-4k/result）属第 5 步协议面/其他步，非本片未迁欠账。

### 20.2 落地范围与包结构

新增路由约 57 条（biz.go S7 路由块，登记在 parity 段之前），差集内第 6 步端点全部收尽，未迁清单为空（差集余量均为第 5 步协议面/其他步，见 20.1 第 6 条）。实现文件（internal/biz/）：

- `econ_ledger.go`：唯一写账入口 `walletApply`（credit/debit/admin_adjust 三形态、SHA-256 哈希链、幂等回放、行锁）＋订阅发放 `grantSubscription`/`grantMembershipDays`。原 econ.go 的 `walletCredit` 改为薄包装转调同一入口，横切只许一套。
- `econ_rebate.go`：返利计提/入账/结算（tiered/flat/promoter override、欠账标记）。
- `econ_coupons_write.go`：券 reserve/consume/release＋过期预留清理 sweep。
- `econ_codes.go`：兑换码 preview/redeem/classify 全量重写（蜜罐封号、批次一人一码、指名、折扣权益）。
- `econ_pay.go`：易支付下单/notify/return（验签 `_yipay_sign` 1:1 复刻）＋订单履约 `fulfillOrder`（claim 幂等、订阅发放、返利、券核销、通知组装）。
- `econ_pay_wallet.go`：钱包购订阅、钱包兑换口、礼品码生成、充值下单/notify。
- `econ_orders_admin.go`：钱包 adjust、订单 close/refund/mark-paid、返利欠账 retry/waive、返利结算、套餐 CRUD（权益严格校验）、管理员直发/延期订阅。
- `econ_coupons_admin.go`：优惠券 CRUD。
- `econ_agents_write.go`：代理指定/更新/余额调整/等级 CRUD、代理进货。
- `econ_teams_write.go`：团队购买（switch credit 抵扣）、成员建/删、改名、管理端开通与团队配置保存。
- `econ_invite_write.go`：福利试用码生成/领取、邀请码重生成、推广者档案与试用政策保存。
- `econ_traffic_write.go`：时间换流量、余额购流量。
- `econ_user_subs.go`：我的订阅/记录/取消/自动续费开关、公开套餐列表、会员兑换与预览。
- `econ_misc_write.go`：追剧订阅用户三口＋管理端取消。
- `econ_engines.go`：到期提醒引擎、管理端提醒设置/手动跑、自动续费引擎、账本调度器（提醒→券 sweep→自动续费，与 Python 同线；仅 BIZ_START_TASKS=1 起）。
- `econ_sarotate.go`：管理端 SA 轮换（rclone.conf 改写＋状态文件，configparser 规范化口径）。
- 影子模式：`shadow.go`＋`cmd/ledger-shadow`（见 20.3）。

实现中确认的口径差异（与 Python 的事务/时序细节，行为等价）：

- 白名单设备码回填 `ensureWhitelistSerials` 在 Python 位于兑换事务内调用，Go 侧为池级实现，改为兑换事务提交后调用并吞错（失败不回滚已落盘的核销；Python 侧该调用异常同样被其内部 try 吞掉）。
- 团队删成员：Python 在一个事务内禁用子账号＋删成员行；Go 复用既有池级 `disableSubAccount`（自带事务）后另起事务删行，两事务口径——中间态仅在进程崩溃窗口可见，终态一致。
- 充值 notify 若钱包入账撞幂等键唯一约束（并发同单），Go 回 "fail" 靠易支付重试收口（Python 同路径靠整事务回滚后由 `_claim_order` 幂等回放返回 success）；终态一致，收口路径不同。
- 自动续费无 HTTP 面（纯调度引擎），对拍面为代码逐行对核＋调度接线，无夹具用例（见 20.6）。

### 20.3 对拍结果（tools/biz-parity-s7）

- 阶段一/二（同构种子双库、149 例全量用例＋终态快照 28 表逐行核）：**PARITY OK：149/149 cases equal**。用例含伪造签名 notify 被拒、金额不符被拒、重复 notify 幂等、购订阅回放、兑换码全错误码族、蜜罐封号（置于用例序末尾）、团队成员冲突 500（DV-84）等。
- 阶段三（影子模式夹具证明）：Python 侧先行执行 14 条精选写账 ops 并记录请求，`ledger-shadow` 以同一批请求重放至隔离影子库，28 张账本表逐行 diff（时间列日粒度）：**total_diff=0（SHADOW OK）**。钱包流水哈希链在影子重放下逐行全等（含 prev_hash/record_hash）——阶段一/二快照中运行时流水的哈希因订单号随机只能掩码比对（种子 4 行哈希逐字全等），运行时链的真比对由阶段三承担。
- 回归：S6 150/150、S5b 192/192、S5a 179/179 全绿（各 harness 原样复跑）；`go build/vet/test ./...` 全绿；本片文件 gofmt 干净。
- 基准（同夹具同数据、热态单请求往返中位数，py→go）：钱包 adjust 20.60ms→1.72ms（12.0×）；返利结算 settle 16.91ms→1.05ms（16.1×）；余额购流量 1.69ms→0.39ms（4.3×）；易支付订阅下单 26.25ms→0.90ms（29.2×）。

### 20.4 对拍抓到的真分歧（已修，不入 DV）

1. 返利计提在履约路径全失败：种子行 `invite_rebate_accruals.reversal_owed` 为 NULL 时 Go 扫描进 bool 报错（Python ORM 以 None 当 falsy）。修：扫描改可空读、NULL 归 false；新建计提行显式写 reversal_owed=false（对齐 ORM 默认）。
2. `classifyInvalidCode` 返回序与 Python 相反（应为 message, error_code），致限流回退路径 detail/error_code 互换。已正序。
3. 多处字符串字段 maxLen 误写 0（应 -1 不限），造成一批写面端点误报 422。已逐处改正。
4. 优惠券更新的 `changed` 审计集：Go 把未传字段（realm_id/valid_from/valid_until 的材料化默认值）也记入并落库。已按 Python「is not None 才改」口径收口（plan_id 仍按 fields_set 口径）。
5. 代理 PATCH 在 note 未传时把备注覆写为 NULL（字段材料化默认值误判为已传）。已加非空门。
6. 退款审计 details 的 rebate_reversed 金额格式：Go 输出 "6"，Python 为 Decimal 文本 "6.00"。已按两位金额文本输出。
7. 推广者更新审计 details 键名：应为 `rebate_percent_override`（非 `override`）。已正名。
8. 支付下单响应金额字段应为 JSON 数字（Go 误发字符串）。已改 decFloat 口径。
9. 团队成员创建响应缺 id/public_id/joined_at：成员行 id 改 RETURNING 取得、新用户按 models.new_public_id 口径生成 public_id（10 位去混淆字母表、查库防碰撞）。
10. 代理进货码与礼品码行缺 ORM 默认值（balance_value/discount_pct 应为 0）。已显式写入。
11. 兑换记录 code_redemptions.created_at 未写（Python ORM 默认 now）。已补。
12. 邀请码自助生成行 max_uses 应为 100（ORM 默认），且生成后响应曾回 null。已修。
13. SA 轮换状态文件 JSON 分隔符须对齐 Python json.dumps（`", "`/`": "` 全量）。已改 ReplaceAll。
14. 夹具侧（非实现分歧）：种子显式 id 后须推进 PG 序列（setval），否则两侧运行时 INSERT 同撞 pkey；sub2 起始日拉长使 switch credit 比例对秒级漂移不敏感；快照对随机订单号/生成码做掩码、对 500 响应体按状态归一（框架形态差异，见 DV-84）。

### 20.5 偏差登记（DV-82 起）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-82 | **规格假设与代码实情不符**：R-20/§9 记「自动续订定版为不开自动扣款、只搬提醒/通知类」，但 cedar 现行 `auto_renew.py` 含完整自动扣款引擎且在生产调度线上运行（总闸 `wallet_auto_renew_enabled` 代码默认开，用户自开订阅行 `auto_renew` 后到期前自动扣钱包续期） | Go 侧 1:1 如实迁移（含扣款）；灰度翻 `go_ledger_enabled` 前请 parent 确认：保持现状（用户自愿开启才扣）或借切换关总闸。代码行为不由施工方擅改 |
| DV-83 | §6.2 判据预设的 watch_settle「结算触发入账」在现行 Python 已无入账本体（三条奖励腿全下线，settle 为空转＋幂等标记） | 该判据项以「标记口径已在第 5 步对拍」关闭；如未来恢复任何观影奖励腿，须按新写面重新立片对拍 |
| DV-84 | **Python 侧真 bug**：已是他人团队成员的用户购买团队套餐时，Python 在建团后插入本人成员行撞 `uq_team_member_user` 唯一约束，未捕获 → 500（无业务错误码）。Go 同路径同为 500（约束同在），但响应体为框架 JSON 形态，与 FastAPI 纯文本 500 不同 | 对拍以「两侧同为 500＋终态快照一致」认定等价（harness 对 500 响应体按状态归一）；是否给该路径补业务错误（如 403 已加入团队）属产品行为变更，交 parent 定夺，本片不擅改 |

### 20.6 未决 / 移交

- **影子模式生产长跑**：本片交付管线＋diff 工具＋夹具零差异证明；生产以 `go_ledger_shadow` 开关启用后连续 7 天或满 500 笔差异 0 才许翻 `go_ledger_enabled`（任务书口径），长跑与翻闸属灰度阶段，不在本片。
- **自动续费引擎无对拍用例**：纯调度逻辑无 HTTP 面，本片以逐行对核落地（扣款规格/订单号/幂等键/失败通知文案均按 §20.1 口径）；建议灰度期在影子模式下以构造到期订阅的夹具另行验证，或在生产翻闸前以测试号实跑一轮。
- **S6 对拍 harness 的空比对观察（移交 parent）**：S6 的 s6_seed.py 用 ins() 静默过滤不存在的列名，种子传的 `entry_hash` 被丢弃（真列名为 `record_hash`，种子行恒 NULL），且 S6 driver 快照 SQL 选了不存在的 `entry_hash` 列、两侧同为报错串判等——即 S6 §19.2 所述 wallet_ledger 哈希链比对对该表实际为空比对。S6 产品代码无误（其 walletCredit 按 models.py 写 record_hash 正确）；S7 harness 已用真列名＋种子真哈希链比对（种子 4 行逐字全等＋影子重放全链全等），该缺口由本片兜住，是否回补 S6 harness 由 parent 定。
- **推广者 note 空值口径未验**：PUT promoters 以空 note 保存时，Python 存 strip 后空串、Go 存 NULL 的可能差异存在（DTO 层均以 `note or ""` 呈现、响应不可见）；本片对拍用例为非空 note，该分支未覆盖，列为已知未知项。
- **promoter 档案 upsert 的 updated_at 语义**、topup notify 并发收口路径差异（20.2）均为行为等价项，无待办。

## 21. 第 4 步补修登记（2026-12-03，扫描线）

| 编号 | 内容 | 处置 |
|---|---|---|
| DV-88 | **Go 移植缺口（第 4 步扫描）**：Python `scanner.py:2871` 有定向扫描空来源豁免（`check_empty = not prefixes`，定向轮来源 0 产出正常、不判不可用），Go `internal/scan/scanner.go` 的空来源判定丢了这条豁免——drive-changes 定向轮里不在变更范围内的来源 walkRels 为空、返回 (0, nil)，被误判 failed root → 整轮 partial。生产留存 83 条中招 run 全为 drive-changes 触发、全量扫描 0 条；被点名来源（含 mount://2 下 81,074 条记录的大来源）全是健康的、rcd 未被要求列举它们；无数据损失（定向轮本就不跑清理），危害为误报噪音＋「来源不可用」文案误导排障。次要项同源：Python 的定向来源合并只进库行 stats（`_write_scan_state`），流水记本轮自己的结果（`_merge_targeted_sources` docstring 明示）；Go `finishScan` 把合并后的同一份 JSON 同时写库行与流水，旧轮点名失败文案被继承进后续成功轮的 stats 来源条目（生产 run 1597 实证） | **已修**：①空来源判定抽为 `guardEmptySource` 并加精确豁免 `targetedOutOfScope`（只豁免完全不在定向范围内的来源——`targetedLocalRoots` 裁为空切片；比 Python 的整轮豁免更严：范围内来源本轮真走过、0 产出仍照常判定，保护不削弱，此为有意口径差）；②`finishScan` stats 分家（流水写本轮原始 stats、库行写合并后 stats）。回归双向钉死：`empty_source_guard_test.go`（假 querier 驱动判定：范围外不判定/全量仍判定/范围内仍判定/真空不判定/计数失败放行＋谓词全分支表）与 `finish_targeted_stats_test.go`（真库门控 MB_TEST_DATABASE_URL：流水不继承旧条目、库行仍合并），均先红后绿 |
