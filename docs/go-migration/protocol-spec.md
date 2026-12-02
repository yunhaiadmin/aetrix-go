# 第 5 步规格：Emby 协议面与播放门禁（protocol-spec）

> 立项：2026-11-30。盘点基线：cedar-stack main tip `faf17d78`（gate-shell-repo 实查）＋ aetrix-go main tip `33241277`。
> 本文件是第 5 步的**盘点＋规格**：只定范围、切片、对拍判据与闸门清单，不含实现代码。实现按 §4 切片逐单开工，每单一节回填对拍与基准结果（体例同 workers-spec）。
> 定格清单口径（GOAL.md）：第 5 步＝Emby 协议面与播放门禁（约 1 周）；第 4 步收口后自动接续，第 5 步完接第 6 步业务核心。

## 1. 范围与总原则

### 1.1 范围

把 Python 侧（cedar-stack `backend/emby_server/` 及邻接模块）的 Emby 协议面与播放门禁搬到 Go：协议端点面、令牌签发与校验、播放签名（play_sign）与防盗链、播放门禁全部执法点、播放会话写路径。字节搬运（中继）已在第 1 步搬完挂载腿，本步只收口其编排层（见 §2 A8）。

不在本步范围：

- 只读高频面（Views/Items/详情/图片等 15 个端点名）——第 2 步已迁 Go 并已全量（`go_readapi_*`），本步不动。
- 扫描与刮削——第 4 步。
- 业务核心（钱包/订阅发放本体/账号注册与门户登录 JWT 签发本体/管理端）——第 6 步。本步只承接 JWT 与协议面的接触点（§2 B5）。
- 插件面（工单/求片端点）——随第 6 步插件化批次。

### 1.2 红线（现行定版，逐字承接，实现不许漂移）

1. **播放门禁＝有有效订阅（或团队播放资格）即可播；管理员不豁免**（判定本体 `subscriptions.view_grant`，无 staff 豁免）；**已下发 play_sign 不追溯**（消费已下发链接不重复查门禁）。
2. **绑盘已下线，不许复活**：门禁判定与绑定有无无关；`has_active_binding` 只作归属/分流原语，不是门禁判定。
3. **第三方播放走中继，无 302 直链**（流端点口径；`/Items/{id}/File` 的 Drive 302 是既有独立项，见偏差 DV-1，不在本步改口径）。
4. **播放签名按条目时长签发**（时长＋缓冲、下限/上限钳制、时长未知走默认；四个旋钮走 SystemConfig）。
5. **播放器登录黑名单只拦新登录**：执法点在令牌签发入口一处；不拦已下发令牌、不拦网页端登录。现行规则在 SystemConfig `player_login_blacklist`（生产行 4 条：爆米花 / Infuse 媒体库模式 / Reflix / ai-player；行不存在时用代码默认 2 条，行存在且为空数组＝停用）。
6. **防盗链保留**：播放签名校验＋Referer 白名单检查（白名单空＝不检查、无 Referer 放行、配置读失败 fail-open）。

### 1.3 Go 最佳方案纪律（用户 2026-11-29 亲定，长期规矩）

- 不平移 Python 结构与习惯：按 Go 社区惯用形态设计——`net/http`＋ServeMux 路由（对齐第 2 步对齐 E 的口径）、有界 goroutine 池＋channel 背压、每请求 context、扇出 errgroup＋SetLimit、重试指数退避＋抖动、限流用官方 `x/time/rate`、单请求 panic recover 隔离、slog 结构化日志＋原子计数器。
- 横切能力只许一套：鉴权、门禁判定、签名、限流、配置读取在 Go 侧各只留一个实现；Python 过渡期与 Go 并存时以「同表同格式」互认（令牌表、签名算法、配置键均不另立第二套语义）。
- 每片先对拍保行为一致，同片内加「强化」小阶段（§8），用基准数字验收（§7）。

## 2. 全量盘点（cedar-stack 实查，2026-11-30）

协议面路由的组织形态（先说清，后面各表在此基础上计数）：

- 路由集中在一个 FastAPI `emby_router` 上，装饰器共 **248 处**：`api.py` 101、`compat_routes.py` 116、`media_routes.py` 16、`stream_routes.py` 15。每个逻辑端点双挂 `/emby/*` 与裸路径两套前缀，另有大小写别名（如 `authenticatebyname`、`videos` 小写流路径）。逻辑端点约 110 个。
- **有效路由表 ≠ 装饰器清单**：`main.py` 在 `include_router` 之前用三个 installer 替换部分端点的实现——`session_routes.install_session_routes`（会话上报/列表/停播）、`image_routes.install_image_routes`（条目图片，带条件 GET 缓存）、`mount_routes.install_mount_routes`（`/Items/{id}/File` 挂载感知版）。迁移对拍基线必须是替换后的有效路由表（见 §11 未知项 1）。
- **双进程同面**：同一 `emby_router` 被两个进程同时挂载——主应用（`backend/main.py`，aetrix-api）与 EA（仓库根 `emby_api/main.py`，646 行＋`asgi_middleware.py`，独立进程 :8001，另先注册 `search_router`）。第 1/2 步的灰度接线（`go_relay.py`/`go_readapi.py`）写在共享的 `backend/emby_server/` 里，两进程天然同享——本步灰度接线沿用同一形态，EA 不需单独接线（S1 开工时复核）。

### 2A. 协议端点面

| # | 端点组 | Python 入口（文件:函数/行） | 性质 | 归属 |
|---|---|---|---|---|
| A1 | 系统/品牌/兼容探活：`System/Info[/Public]`、`System/Ping`（GET/POST）、`System/Ext/ServerDomains`、`System/Endpoint`、`Branding/Configuration`、`Branding/Logo`、`Web/DefaultRoutingMap`、`swagger.json`、`quickconnect/info`（只探活、不签发令牌）、`Plugins`、`ScheduledTasks`、`Activity/Log/Entries`、`MediaBackup/Status`、`LiveTV/Channels`、`Localization/*` | `api.py`＋`compat_routes.py` 各 handler | 只读、多为常量/半常量响应 | **第 5 步 S1** |
| A2 | 认证：`POST Users/AuthenticateByName`（＋全小写别名） | `api.py:2149 authenticate_by_name` → `auth.py:72 issue_token` | 写（签发令牌行＋设备登记＋登录日志） | **第 5 步 S6（核心）** |
| A3 | 用户自读：`Users/Public`、`Users/Me`、`Users`、`Users/{id}`、`Users/{id}/Policy`（GET/POST） | `api.py`、`compat_routes.py` | 读＋Policy 写 | S1（读）/S3（Policy 写） |
| A4 | 只读高频面：Views、Items 列表/详情、Seasons、Episodes、Resume、Latest、NextUp、FavoriteItems、PlayedItems、Filters、Filters2、Counts、Intros、条目图、人物图（端点名 15 个） | handler 在 `api.py`（拦截包装 `api.py:2725`）、`media_routes.py:584`（人物图）、`image_routes.py:126/156`（条目图） | 只读 | **已迁 Go（第 2 步，`cmd/readapi`，灰度已 100%）**，本步不动 |
| A5 | 未迁只读面：`Items/{id}/Similar`（＋Movies/Shows/Trailers 变体）、`Ancestors`、`LocalTrailers`、`SpecialFeatures`、`ThemeVideos/Songs/Media`、`CriticReviews`、`Genres[/{name}]`、`Studios`、`Years`、`Tags`、`OfficialRatings`、`Persons`、`Library/MediaFolders`、`UserViews`、`Shows/{id}/MissingEpisodes`、`Users/{id}/Suggestions`、`Items/{id}/AlternateVersions`、`Items/{id}/EpisodeGroups`、`Items/{id}/ThumbnailSet`、`MediaSegments/{id}`（GET）、`Items/{id}/IntroMarkers`（GET） | `compat_routes.py`、`api.py`、`media_routes.py` | 只读 | **第 5 步 S2** |
| A6 | 条目写面：`IntroMarkers` POST/DELETE/`{id}/suppress`、`PUT Items/{id}/EpisodeGroupSelection`、`POST Library/Refresh`、`Videos/ActiveEncodings` DELETE/POST | `api.py`、`media_routes.py`、`compat_routes.py` | 写 | S3；`Library/Refresh` 是扫描触发口，与第 4 步扫描本体衔接（本步只搬端点壳，触发语义对齐第 4 步规格） |
| A7 | 用户数据写：`FavoriteItems/{id}` POST/DELETE、`PlayedItems/{id}` POST/DELETE、`Items/{id}/Rating` POST、`Items/{id}/HideFromResume` POST、`DisplayPreferences` GET/POST | `compat_routes.py`、`api.py` | 写（用户行级） | **第 5 步 S3** |
| A8 | **PlaybackInfo**：`POST/GET Items/{id}/PlaybackInfo`、`POST/GET Users/{uid}/Items/{id}/PlaybackInfo` | `api.py:6693 playback_info`（编排：可见范围→付费墙→门禁→剧级落集→delivery_plan/变体→签名下发→转存门禁→一等会话预建） | 写（编排中枢） | **第 5 步 S5（核心）** |
| A9 | 流面：`Videos/{id}/stream`、`Videos/{id}/stream.{container}`（多后缀别名）、`Videos/{id}/{transcode_path}`（转码已删：只转交 stream.*、余者 404） | `api.py:7609 video_stream`、`api.py:8879 video_stream_ext`、`api.py:8907 video_stream_bare`、`api.py:9041 video_hls`、`stream_routes.py:42 video_stream_container`；字节出口 `streaming.py`（2448 行） | 读（字节）＋全套执法 | **第 5 步 S7**；字节搬运挂载腿已迁 Go 中继（第 1 步，`api.py:8821` 处 `go_relay` 接线），Drive 腿与续段 fastpath 有意未接，本步收口时一并定夺 |
| A10 | `Items/{id}/File` | `stream_routes.py:48 item_file` 被 `mount_routes.mounted_item_file` 替换（installer） | 读（字节） | **第 5 步 S7**（含 DV-1） |
| A11 | `Items/{id}/Download` | `media_routes.py:67` | 读（字节） | **第 5 步 S7**；门槛是下载闸（§2D 注），不是播放门禁 |
| A12 | 字幕投递：`Videos/{id}/[MediaSourceId/]Subtitles/{idx}/Stream.{fmt}`（＋带 `start_ticks` 变体，共 8 个路径形态） | `stream_routes.py:118-141` → `subtitles.render_subtitle` | 读 | **第 5 步 S7**（执法口径见 DV-2） |
| A13 | 会话面：`POST Sessions/Playing[/Progress][/Stopped]`、`POST Sessions/Capabilities[/Full]`、`GET Sessions`、`DELETE Sessions/{key}`、`POST Sessions/Logout` | handler 本体 `compat_routes.py:472-560`，被 `session_routes.py` 的 `install_session_routes` 包装替换（键归一化＋权限收口） | 写（全站最热写路径）＋读/停播 | **第 5 步 S4** |
| A14 | 弹幕：`api/danmu/{item_id}[/raw]` | `compat_routes.py` | 只读 | 邻接（站内特有、非 Emby 标准面）；归属建议随 S2 或留至第 6 步，开工前定 |
| A15 | 搜索：`Search/Hints` 等（`search_router`，EA 先注册） | `emby_server/search_api.py`/`search.py` | 只读 | 未逐项核（§11 未知项 2）；Items 列表内搜索已在第 2 步迁走，本组是 Hints 类独立面 |

### 2B. 鉴权与令牌

状态载体：`emby_api_tokens` 表（`emby_server/models.py:2685 EmbyApiToken`：`token` 存 SHA256 hex、`user_id`、`device_id`、`app_name`、`app_version`、`last_ip`、`created_at`、`last_used_at`、`is_revoked`、`expires_at` 可空＝历史行永不过期）。

| # | 项 | Python 入口 | 口径（实查） | 归属 |
|---|---|---|---|---|
| B1 | 令牌签发 | `auth.py:72 issue_token` | 签发顺序：黑名单执法（顶部）→设备登记 `devices.register_device`（含设备数上限，超限抛 `DeviceLimitExceeded`）→`secrets.token_hex(20)` 明文只回一次、库里存 SHA256→`expires_at`＝`play_sign.token_expiry_default()`（默认 30 天，env `EMBY_TOKEN_TTL_DAYS`）。每次登录签新行、旧行不顶掉 | S6 |
| B2 | 登录端点 | `api.py:2149 authenticate_by_name` | 限流 10 次/分（IP＋账号桶，`ratelimit.check_rate_limit`）＋失败锁定（`login_lockout_*`，scope=`emby` 与门户分开计）；查名 `username` 或 `emby_username`（账号统一后的过渡别名，删列收口时去掉）；**只验网站密码** `password_hash`（`security.verify_password`，用户不存在时走 DUMMY 哈希抹时序）；失败 401 **空 body**（对齐官方，防 iOS 客户端解析错）；黑名单命中经 `issue_token` 抛 `PlayerLoginBlacklisted` → 403＋`BLOCK_MESSAGE`＋登录日志 `reason=player_blacklisted`；成功/失败均落 `authlog.record_event` | S6 |
| B3 | 令牌校验（协议面） | `auth.py get_emby_user` / `resolve_token` / `_token_from_request` | 候选顺序与可用性判据已在 readapi-spec §4 逐字定版（Bearer 优先→X-Emby-Token→X-MediaBrowser-Token→Authorization 头 Token 字段→api_key 参数；SHA256 比对＋未吊销＋未过期＋用户 is_active）。**写副作用在校验内**：`last_used_at` 节流写（env `EMBY_TOKEN_TOUCH_SECONDS` 默认 60s）＋`devices.touch_device`。Go readapi 已按此口径复验（只读面）；本步 S6 收敛为 Go 侧唯一实现 | S6（校验先行片可随 S2 起以共享包形态收敛） |
| B4 | 播放端点鉴权 | `auth.py get_play_user` | 签名优先：URL 带 `uid/exp/sign` 且路径有 `item_id`、防盗链开关开 → 验签，通过按 uid 取用户（不存在/禁用 401、签名无效/过期 403）；否则回落 `get_emby_user`。鉴权腿计数 Redis `aetrix:auth_legs:v1`（play_sign/emby_token/…，观测用） | S5/S7 消费，S6 收口 |
| B5 | JWT 与协议面的接触点（仅 3 处） | ①`auth.py get_admin_or_emby_user`（JWT 优先、Emby token 回落，门户/EA 混合面用）②`api.py _api_key_for/_url_auth_qs`（拼播放 URL 时：请求是 Emby token 就回显 api_key，是 JWT 就改发 play_sign，**JWT 永不进 URL**）③门户账号卡下发 web 专用令牌（B6） | JWT 本体：`backend/security.py`（`create_access_token` 载荷 `sub`＋`tv=token_version`＋`fid`、`decode_token`、`enforce_token_freshness`＝jti 吊销表 `revoked_jwt`＋token_version 比对、改密/全登出 bump）；签发端点 `POST /api/user/auth/login`（`api/emby_portal.py:547`）、管理端登录（`api/admin_auth.py`）、免登录链接（`api/admin_magic.py`）。**JWT 不被 Emby 协议面接受**（`get_emby_user` 只认 Emby 令牌，JWT 回退 2026-10-25 已删） | JWT 签发/校验本体归 **第 6 步**收口；本步只搬三个接触点的行为 |
| B6 | 门户网页专用令牌 | `auth.py rotate_web_portal_token`，调用方 `emby_server/portal.py:417` 账号卡 `GET /api/user/emby/server` | `device_id="aetrix-web-portal"` 专用行；调用方带回旧 key（`X-Web-Image-Key`）且仍可用、剩余 >24h 则原样复用，否则吊销该用户全部专用行重签。与客户端令牌同权（既定取舍，用户 2026-11-02 知情定夺）。不走 `issue_token`（不触发设备登记/黑名单） | S6 |
| B7 | 令牌生命周期 | `play_sign.purge_expired_tokens`（过期行清理，janitor 调用——已随第 3 步 janitor 迁 Go）；吊销＝`is_revoked` 翻转（改密全量吊销、管理端/用户端设备管理） | 吊销调用点未逐项核（§11 未知项 3） | 清理已迁；吊销写点随 S6 盘 |

### 2C. 播放签名与防盗链（`emby_server/play_sign.py`，378 行）

| # | 项 | 口径（实查） | 归属 |
|---|---|---|---|
| C1 | 签名算法 | `HMAC-SHA256(SECRET_KEY, "{uid}:{item_guid}:{exp}")` 取 hex 前 32 字符；密钥复用 `backend/security.SECRET_KEY`（EM/EA 两进程同值）。`issue_play_sign` 纯计算不碰 DB；`verify_play_sign`：exp 须 > 当前时刻、sign 须 32 位 ASCII、常量时间比对 | S5（签发）/S6（校验收口） |
| C2 | 有效期按时长发放 | `play_sign_ttl_for_runtime`：时长已知＝时长＋缓冲；未知＝未知默认；统一按下限/上限钳制。旋钮 SystemConfig 热读：`play_sign_ttl_buffer_seconds`（默认 900）、`play_sign_ttl_min_seconds`（1800）、`play_sign_ttl_max_seconds`（21600）、`play_sign_ttl_unknown_seconds`（3600），钳制域 60–86400。旧固定键 `play_sign_ttl_seconds`（900）不再驱动条目播放签发（保留兼容；转存 cloudpull 现铸路径以显式 `ttl_seconds` 参数覆盖，不走本口径） | S5 |
| C3 | 签发点 | ①`api.py:1923` 媒体源 URL 拼装（`with_sign` 由 `playback_gate.sign_allowed_for_item` 把门：详情/清单面未过门禁者拿不到签名轨）②`api.py:2481 _url_auth_qs`（PlaybackInfo/字幕/HLS 地址的鉴权串：有 Emby token 用 api_key、无则现签）③PlaybackInfo 经媒体源组装下发 `DirectPlayUrl` 等 ④一起看 `watch_together.py:209`（成员各自账号签发，见 §2F） | S5 |
| C4 | 消费判定 | `playback_gate._request_uses_issued_play_sign`：与 `get_play_user` 签名分支同谓词（sign/exp/uid 齐＋路径 item_id＋防盗链开关开＋验签通过）→ 门禁豁免（不追溯） | S5/S7 |
| C5 | 防盗链总开关 | `hotlink_enabled`：读 `hotlink_protection_enabled`（store 热读，**env `HOTLINK_PROTECTION_ENABLED` 覆盖优先**，2026-10-21 摘面板后的 env 治理形态，见 `integrations/store.py:79` 映射表）；默认开；读失败回落「开」（不弱化验签） | S5 |
| C6 | Referer 检查 | `check_referer`：SystemConfig `play_allowed_referers`（逗号分隔域名、归一化存）；空＝不检查；无 Referer 放行（原生客户端兼容）；命中不在白名单 403；配置读失败 fail-open。调用点：`video_stream`（路径授权之后） | S7 |
| C7 | 管理面 | `config_payload/write_config`（TTL 写走 `config_service` schema=`hotlink`；开关已摘面板不经此写）、`write_allowed_referers` | 第 6 步（管理端本体）；本步只保证读口径不变 |

### 2D. 播放门禁（两层，逐字承接，不许合并简化）

门禁是**两层**、判定与执法点分开，实现必须原样保留两层语义：

**第一层·付费墙**：`subscriptions.ensure_playback_allowed` → `can_play`。
- 判定：staff 豁免（`is_staff` 直接放行）；开关 `subscription_required`（SystemConfig，默认开，关＝全放行）；资格＝`view_grant`，或子账号经主账号判定且主账号套餐 `sub_account_limit>0`。
- 拒绝：403，文案＝`subscription_gate_message()`（SystemConfig `subscription_required_message` 可配，默认「需要有效的会员订阅才能播放，请先开通会员」）。

**第二层·资格门（判定本体）**：`playback_gate.ensure_binding_playback_allowed[_for_item]` → `has_play_grant` → `subscriptions.view_grant`。
- `view_grant`（`subscriptions.py:77`）：有效订阅（`end_date > now` 现算，含赠送/兑换等全部来源）**或**团队播放资格（`teams.play_eligible_team`）。**无 staff 豁免**（管理员不豁免的红线靠本层保证：流端点与 PlaybackInfo 两层都过，staff 在第一层豁免后仍被本层按订阅判）。
- 执法前序：授权闸 `license_client.ensure_playback_allowed`（env `AETRIX_LICENSE_ENFORCE`，自家部署默认关＝放行）；已下发 play_sign 豁免（C4，不追溯）。
- 拒绝：403，文案 `GATE_MESSAGE`＝「开通订阅后即可播放」（`playback_gate.py:54`）。
- 子账号：经 `sub_accounts.effective_user_id` 解析到主账号后按主账号判。

**执法点清单**（每个入口两层都过，顺序固定：先付费墙、后资格门）：

| 入口 | 付费墙 | 资格门 | 备注 |
|---|---|---|---|
| PlaybackInfo（`api.py:6693`） | ✓ | ✓ | 403 时旁路记 `play_access_events`（`note_play_access(entry="playback_info", action="gate_reject")`） |
| `video_stream`（`api.py:7609`） | ✓ | ✓ | 403 同样记 `note_play_access(entry="video_stream")`；fastpath 续段不重查（首播已查，见 A9） |
| `Items/{id}/File`（`stream_routes`＋`mount_routes` 两实现） | ✓ | ✓ | 另有转存门禁（下行） |
| 字幕 Stream（`stream_routes._serve_subtitle`） | ✓ | ✗ | **只有第一层**——见偏差 DV-2，原样保留 |

**签发侧把门**：`playback_gate.sign_allowed_for_item`——详情/清单面拼播放 URL 时，未过资格门者不下发签名轨（`api.py:1923`）；无签裸打流端点由流端点现场过门禁 403。一起看成员取流同走此判定（§2F）。

**相邻门（不是播放门禁，迁移时不许混同）**：

| 门 | 入口 | 口径 |
|---|---|---|
| 路径授权 `_enforce_path_access` | `video_stream`、File | 三层（条目已探活可用/库可见/路径归属），与订阅无关 |
| 并发租约 `_enforce_stream_limit` | `video_stream`（`stream_limits.py`） | 按挂载＋路径前缀限并发，超限 429；play_sign 消费免租约身份另算（`transfer_variant` 的 ses 身份） |
| 转存门禁 `transfer_variant.raise_for_transfer_gate` | PlaybackInfo、File | 首播转存中 409 / 出错 503（fail-closed）；play_sign 消费请求豁免 |
| 下载闸 `subscriptions.ensure_download_allowed` | `Download`（A11）＋`DownloadGuardMiddleware` | `allow_download` 配置＋服策略，staff 豁免；与播放两层门独立 |
| 流量/线路计量 | 流端点（`traffic_meter` ContextVar） | 计量不是门，不许做成拦截 |

### 2E. 会话与「正在看」（写路径）

状态载体：`emby_playback_sessions` 表（`models.py:906 PlaybackSession`：`session_key` unique、`server_session_id` unique 可空、`variant`、`device_id`、`lease_identity`、`awaiting_first_report`、`user_id`、`item_id`（**数值 id**）、设备/客户端/版本/远端地址、`play_method`、`start_time`、`last_update_at`、`position_ticks`、`is_paused`、`ended_at`、`rewards_settled_at`；复合索引 `(ended_at, last_update_at)`）。观看进度本体在 `emby_user_media_data`（`UserMediaData`）。

| # | 项 | Python 入口 | 口径（实查） | 归属 |
|---|---|---|---|---|
| E1 | 上报落行 | `compat_routes._upsert_session`（`:119`），经 `session_routes` 包装（键归一化 `resolve_session_key`：先 `server_session_id` 后 `session_key`，再调 compat 本体） | `session_key`＝请求 `PlaySessionId`，缺失则确定性键 `"{user.id}-{item.guid[:16]}"`；**新会话先过分享守卫**：`share_guard.note_session`（同播并发）＋`note_activity`（跨城市异地），任一 blocked → 不建行（一等预建行则置 ended 直接返回）；两守卫开关默认关（`share_guard.py` 配置节）；已结束行可复活（清 `ended_at`/`rewards_settled_at`、重置 `start_time`）；确定性键并发撞键走 savepoint＋`IntegrityError` 合并到 winner 行 | S4 |
| E2 | 写入节流 | 同上 | 材质性变化（新会话/结束/暂停切换/拖动 ≥`PROGRESS_SEEK_TICKS`）立即写；其余进度按 `PROGRESS_WRITE_SECONDS` 节流跳过 DB 写（内存游标推进）。迁移必须保留节流语义（对拍以终态为准，见 §6） | S4 |
| E3 | 进度与收尾 | `compat_routes._record_progress` / `_record_stopped` → `UserMediaData`（播放位置/已播标记）；Stopped 触发 `watch_settle` 奖励结算（幂等键 `rewards_settled_at`） | 结算本体（奖励入账）属第 6 步经济面；本步只搬「触发＋幂等标记」行为，金额对拍归第 6 步 | S4（触发） |
| E4 | 一等会话预建 | `play_session.py`（105 行）：`create_session`（PlaybackInfo 时预建：`session_key=server_session_id=token_hex(16)`、`lease_identity="ses:<id>"`、`awaiting_first_report=True`）、`resolve_session`、`end_session` | **env `PLAY_SESSION_FIRST_CLASS_ENABLED` 默认关、进程启动读一次**；生产当前取值未核（§11 未知项 4）——若生产为关，本项在 S4 按「保留代码路径、对拍以关态为准」处理 | S5 预建 / S4 消费 |
| E5 | 列表与停播 | `GET Sessions` → `session_routes.get_sessions_scoped`（staff 全量、普通用户仅自己）；`DELETE Sessions/{key}` → `stop_session_checked`（权限校验后停播） | 管理端「正在看」（仪表盘实时一节）读同表 `ended_at IS NULL` 行——读侧在管理端 API（第 6 步），表契约在本步锁定 | S4 |
| E6 | 会话回收 | janitor（过期会话 settle＋保留期裁剪） | **已随第 3 步 janitor 迁 Go**（workers-spec §22），本步不动 | 已迁 |

### 2F. 邻接面（记录归属，不在本步主体）

| 项 | 入口 | 与本步的关系 |
|---|---|---|
| 一起看 | `watch_together.py`＋`websocket_router`（`main.py`） | 红线：房间只传控制信号（房主独控、服务端拒成员控制信号）、不传流地址/令牌；成员各自用自己账号经 `sign_allowed_for_item` 取签（`watch_together.py:209`）。WS 通道本体归第 6 步；**签发判定点随 S5 一并对拍** |
| 播放编排簇 | `delivery_plan.py`、`playback_delivery.py`、`playback_strategy.py`、`playback_tune.py`、`playback_risk.py`、`playback_security.py`、`playback_source_health.py`、`first_play.py`、`stream_accel.py`、`edge_cache.py` | PlaybackInfo/流端点的内部编排（交付计划预计算、选路、预热、边缘地址推导）；随 S5/S7 以簇为粒度搬，未逐文件细盘（§11 未知项 5） |
| 设备管理 | `devices.py`（登记/上限/touch/设备列表与踢除端点在门户 API） | 登记与 touch 被 B1/B3 消费，随 S6；设备管理端点本体归第 6 步 |
| 登录限流/锁定/日志 | `ratelimit.py`、`login_lockout`（`security.py` 内）、`authlog.py` | 被 B2 消费，随 S6；横切收口在第 6 步完成（inventory 口径） |

## 3. 与已迁面的边界（汇总）

| 面 | 已在 Go | 还在 Python（本步搬） |
|---|---|---|
| 字节中继 | 挂载腿（`cmd/relay`，灰度 100%） | Drive 腿、续段 fastpath 的**接线定夺**（S7）；编排层全部（S5/S7） |
| 只读高频面 | 15 个端点名（`cmd/readapi`，灰度 100%） | 其余只读端点（S1/S2） |
| 令牌 | readapi 按 readapi-spec §4 **复验**（只读） | 签发（S6）、校验的写副作用与唯一实现收敛（S6）、门户专用令牌（S6） |
| 工人类 | janitor 含过期令牌清理、过期会话回收 | —（协议面无其他工人） |
| 播放门禁/签名 | 无 | 全部（S5 起） |

## 4. 切片顺序（先稳妥后核心；每片独立上线、可单独回滚）

| 片 | 内容 | 风险 | 理由与前置 |
|---|---|---|---|
| **S1** | 兼容静态面（A1＋A3 读＋A14 定夺后）：System/Branding/Localization/quickconnect/Plugins/ScheduledTasks/ActivityLog/MediaBackup/Web 路由表/LiveTV Channels 等 | 低 | 多为常量响应，对拍最易全等；先用它把 `cmd/proto` 进程、路由双挂（`/emby`＋裸路径）、大小写别名、EA/EM 双进程接线全链路打通，为后面各片铺路 |
| **S2** | 未迁只读面（A5）：Similar/Ancestors/主题/创作者与facet 列表/MediaSegments GET/IntroMarkers GET/ThumbnailSet/AlternateVersions/EpisodeGroups GET/MissingEpisodes/Suggestions | 低 | 与 readapi 同形态（只读、无写副作用）；可复用 readapi 的 DTO/可见范围/去重代码（同仓共享包，不另起一套）。令牌校验在此片以**共享校验包**形态被 proto 进程正式采用（仍只读复验，写副作用留 Python，见 §5） |
| **S3** | 用户数据写面（A7＋A3 Policy 写＋A6 条目写）：Favorite/Played/Rating/HideFromResume/DisplayPreferences/Policy/IntroMarkers 写/EpisodeGroupSelection/LibraryRefresh 壳 | 中 | 首批写路径：行级小写、幂等性好（收藏/已播为置位语义）、爆炸半径限于操作者本人数据；在此片立住「写面对拍＝请求响应＋DB 终态」的方法与灰度回落规则（§5） |
| **S4** | 会话写面（A13＋E1–E5）：Playing/Progress/Stopped 上报、Capabilities、Logout、Sessions 列表/停播 | 中高 | 全站最热写路径且带节流与守卫副作用；放在小写面方法成熟之后。分享守卫默认关，开关开/关两态都要对拍；Stopped 的结算触发只对拍「触发与幂等标记」，金额归第 6 步 |
| **S5** | PlaybackInfo（A8＋C1–C5 签发＋D 两层门禁判定） | 高 | 播放编排中枢：门禁判定本体在此片迁 Go（`view_grant`＋两层执法＋签发把门），签名签发同片迁。放在会话面之后是因为预建会话（E4）消费在 S4 已就位。门禁是红线项：判定矩阵对拍（§6.3）不过不许开灰度 |
| **S6** | 认证与令牌（A2＋B1–B7）：AuthenticateByName、issue_token、黑名单执法、校验唯一实现收敛、门户专用令牌轮换 | 最高 | 锁全站的门：签发非幂等（每次调用新建令牌行），灰度回落规则最严（§5）；放最后是因为它依赖的校验口径已在 readapi 与 S2 两度验证、且前面各片已把 proto 进程的稳定性证完。黑名单执法随签发同片迁，执法点仍只在签发入口一处 |
| **S7** | 流面收口（A9–A12＋C6）：video_stream 编排、File、Download、字幕投递；Drive 腿与 fastpath 接线定夺 | 高 | 字节出口最后收：编排（选路/门禁/计量/租约）迁 Go，字节继续走第 1 步中继（同进程内调用或内网转交，开工时定）；Referer 检查随本片迁。放最后是让 S5 的签名/门禁与 S6 的鉴权都已是 Go 实现，流面不再跨语言拼装 |

顺序可调项：S2 与 S3 可对调；S7 若与 S6 对调，流面将长期跨语言拼装（Python 流编排调 Go 签发），不取。

## 5. 灰度开关设计（复用第 1/2 步形态）

键族 **`go_proto_*`**（SystemConfig 家族 `go_proto`，在 cedar-stack `config_schema.py` 注册，形态照 `GO_RELAY_CONFIG_SCHEMA`/`GO_READAPI` 键族），新进程 **`cmd/proto`**（内网 :18083，不对公网发布），cedar 侧接线模块 `backend/emby_server/go_proto.py`（照 `go_relay.py`/`go_readapi.py` 写）：

| 键 | 语义 |
|---|---|
| `go_proto_enabled` | 总开关，默认关；关＝一键全量回滚点 |
| `go_proto_<slice>_enabled` / `go_proto_<slice>_percent` | 分片开关与比例（slice ∈ static/reads/writes/session/playback/auth/stream）；分桶口径沿第 2 步：`md5("go_proto:<slice>:{user_id}")` 稳定分桶；无用户上下文的端点（静态面）用路径分桶或全量切换 |
| `go_proto_allowlist_users` / `go_proto_allowlist_paths` | 双白名单（用户/路径），灰度次序：白名单 → 小比例 → 全量 |
| `go_proto_base_url` | 默认 `http://aetrix-go-proto:18083` |

**转发保真**（沿第 2 步）：`raw_path`＋query 逐字节转发、请求头除连接头外全量透传、请求体原样；响应状态码/头/体原样回传。

**回落规则按片分级**（写面与读面不同，不许一刀切）：

- 读片（S1/S2）：传输失败或 Go 5xx（响应头出前）→ 回落 Python；4xx 权威透传（同 readapi 口径）。
- 小写面（S3）：仅「未派发」可回落；已派发结果未知 → 不重发、按 Go 返回的错误形状回 502 并记结构化日志待对账（收藏/置位类可由客户端重试自愈）。
- 会话面（S4）：上报本身幂等（同键覆盖）且客户端会持续上报，允许传输失败回落 Python；但同一会话的 Playing/Stopped 不许跨实现混写造成节流游标错位——按 session_key 分桶黏住同一实现（分桶键含 session_key）。
- PlaybackInfo（S5）：无写库副作用（预建会话除外）→ 可回落；预建开启时按 S4 同款黏性规则。
- 认证（S6）：**不回落**。签发非幂等，结果未知时回落重签会多发令牌行；灰度只走白名单→全量两段（不设比例），Go 侧不可用即明确失败（客户端可重试登录，旧令牌不受影响）。
- 流面（S7）：响应头出前可回落；出字节后不可回落（同中继口径）。

**令牌校验的过渡形态**：S6 之前，proto 进程按 readapi-spec §4 口径只读复验（与 readapi 同一共享包），`last_used_at` touch 与设备 touch 的写仍由 Python 在鉴权依赖里先行完成（第 2 步既定形态：接线点在鉴权之后、handler 之前，副作用非承重）；S6 落地后 Go 侧接管 touch 写，Python 接线退场顺序在 S6 实施单里写明。

## 6. 对拍判据（协议面从严：不一致即 bug，除 §9 登记项外零容忍）

### 6.1 通则

- **真客户端口径**：对拍语料从真实客户端请求形态构造（Rex / Reflix / SenPlayer / Infuse / 网页端），不许只用手写理想请求。语料构造法沿 readapi 第 2 步：夹具 DB＋种子语料＋同请求双发（Python 基线与 Go 各发一遍比对）。
- **响应全等**：状态码全等；JSON 逐字段深比全等（字段集、值、类型）；已登记的序列化等价形（浮点 `25.0` vs `25`、URL 的 host:port 段）只许出现在 §9 登记项里，新增等价形必须先登记再放行。
- **错误体逐字**：401 空 body（B2）、403 文案（付费墙可配文案与 `GATE_MESSAGE` 两条）、429 形状与 `Retry-After`、404 形状——逐字节比对。

### 6.2 分片判据

| 片 | 判据要点 |
|---|---|
| S1/S2 | §6.1 全等；静态面逐端点比对含大小写别名与双前缀四形态 |
| S3 | 响应全等＋**DB 终态全等**（目标行逐字段比对，含时间戳的相对关系）；重复提交（连发两次）的终态与单次一致（幂等面；澄清见 DV-14：计数类端点每次调用都 +1，判据为同一请求序列→同一终态） |
| S4 | 脚本化上报序列（Playing→Progress×N→拖动→暂停→Progress→Stopped）双跑后：`emby_playback_sessions` 与 `emby_user_media_data` 终态逐字段全等（节流用冻结时钟夹具控制窗口）；守卫开/关两态各跑一遍；撞键并发序列终态一致 |
| S5 | §6.3 门禁矩阵全过＋PlaybackInfo 响应全等（DirectPlayUrl 仅 host:port 段可差，签名值因同密钥同算法必须**逐字一致**——exp 同秒夹具下比对）＋MediaSources 逐字段全等 |
| S6 | 登录矩阵：密码对/错、用户不存在、锁定中、限流中、黑名单命中（4 条生产规则＋代码默认 2 条＋空数组三态配置各一轮）、设备超限——状态码与响应体逐字全等；签发行格式与 Python 签发互认（Go 签发的令牌 Python 校验通过、反之亦然，用同一夹具 DB 双向验） |
| S7 | 播放字节：Range 各形态（全量/首段/中段/尾段/超界）响应 SHA256 全等（同第 1 步中继判据）；字幕投递字节全等；File/Download 的头与字节全等（DV-1 的 302 目标 URL 逐字全等） |

### 6.3 播放门禁判定矩阵（S5 硬门，不过不许开灰度）

用户类 × 入口 × 签名态全组合夹具，逐格比对「放行/拒绝＋状态码＋文案」：

- 用户类：无订阅、有效订阅、过期订阅、团队长（有资格）、团队成员、子账号（主账号有/无订阅两种）、staff 无订阅、staff 有订阅；开关维度：`subscription_required` 开/关、授权闸 env 开/关（关为生产态）。
- 入口：PlaybackInfo、video_stream、File、字幕（字幕只有第一层，矩阵单独一列验证 DV-2）。
- 签名态：无签名、有效已下发签名、过期签名、伪造签名、签名对应他人条目。
- 预期基线以 Python 现行为准逐格生成，Go 结果与基线逐格全等才算过；矩阵同时充当红线 §1.2 第 1/2 条的回归测试，进 CI 常驻。

## 7. 基准方法

- 方法沿第 2 步 §20 与第 3 步各节：同机同夹具数据、顺序请求中位延迟（热身 20 次、采样 200 次）＋并发扫描（10/50/200）吞吐与错误率、进程 RSS 对比；生产灰度期用自然流量复测（生产同口径数字入本文件对应片小节）。
- 分片关注点：S4 上报写路径吞吐（次/秒，含节流开销）；S5 PlaybackInfo 端到端延迟分解（门禁判定/签名/组装各段）；S6 登录延迟（含密码校验成本，两边同算法同参数比对）与令牌校验单次成本；S7 首字节时间（TTFB）与中继基线对比（不许劣于第 1 步生产基线）。
- 诚实分解纪律（第 3 步教训）：基准差必须分解到来源（密码哈希、DB 往返、序列化各占多少），不许只报总账；机器被抢占时的数字不作数，空闲复测后入档。

## 8. 强化小阶段（每片对拍过后、同片内完成；只做 Python 做不动的事）

| 片 | 强化项 |
|---|---|
| S2 | 只读面进程内缓存扩面评估：把 readapi §20 已验证的缓存形态（快照类 TTL 缓存）扩到 facet 列表类端点，逐项写明串人风险判定，不收的写明理由 |
| S4 | 进度上报合并写：同 session_key 的高频 Progress 在 Go 侧有界合并（bounded coalescing，材质性事件不合并、立即落行），DB 写次数以基准数字验收（目标：同等上报量下写次数显著低于 Python 节流口径且终态不变） |
| S5 | 门禁判定缓存：`(user, 资格面)` 判定结果进程内缓存，失效上界取订阅 `end_date` 与短 TTL 两者更早者；团队资格变更的可见延迟写明上限。签名签发为纯计算，无 DB 往返（与 Python 同为纯计算，基准验证不回退） |
| S6 | 令牌校验缓存：令牌行校验结果短 TTL 缓存＋吊销即时失效通道（吊销写点同进程直接失效；跨进程吊销的可见延迟写明上限并进 §9 登记）；登录限流用 `x/time/rate` 令牌桶替代固定窗口计数（行为对拍以「同等请求序列下放行集合一致」为准，边界差异登记） |
| S7 | 流编排与中继同进程化评估：编排迁 Go 后，挂载腿字节可走进程内直调（省一跳内网转发），以 TTFB 基准决定是否落地；不落地也要把数字写回本节 |

## 9. 偏差登记（预登记；实施中新增偏差逐条追加，格式：编号/现象/原因/处置）

| 编号 | 偏差 | 处置 |
|---|---|---|
| DV-1 | `Items/{id}/File` 对 Drive 条目返回 302 到谷歌直链（台账 L-006，P3）——与「播放走中继」红线的边界：红线管流端点主路，File 端点此分支是既存例外且近 2h 生产日志 0 命中 | S7 对拍**原样保留**（302 目标逐字全等）；改不改是产品定夺，不在迁移内顺手改 |
| DV-2 | 字幕投递只过付费墙（第一层）、不过资格门（第二层） | 原样保留；§6.3 矩阵单独验证此不对称 |
| DV-3 | 两层门 staff 口径相反：付费墙豁免 staff、资格门不豁免 | 原样保留两层；净效果＝管理员不豁免（红线），靠执法点两层都过保证 |
| DV-4 | 一等会话预建 env 默认关；若生产亦为关，该路径在生产是未启用代码 | S4/S5 对拍以关态为生产基线；开态只做夹具对拍，不在迁移中顺手开启 |
| DV-5 | 防盗链总开关的写路径已摘面板走 env、读路径是 store 热读（env 覆盖优先） | Go 侧按同一读口径实现（env 优先＋SystemConfig 热读），不恢复面板写 |

## 10. cedar-stack 配套闸门需求清单（实施期逐片开 cedar PR，形态照 #590/#593）

1. `config_schema.py` 注册 `go_proto` 家族全键（§5），管理端可见可改（照 `GO_RELAY_CONFIG_SCHEMA`）。
2. `backend/emby_server/go_proto.py` 接线模块（转发＋分桶＋回落，照 `go_readapi.py` 467 行形态），两进程（EM/EA）共用同一接线，不写第二份。
3. 分片接线点：S1/S2 在各 handler 顶部（鉴权依赖之后，照 readapi 接线位）；S3 写面 handler；S4 在 `session_routes` 包装层（键归一化之后、compat 本体之前）；S5 在 `playback_info` 顶部；S6 在 `authenticate_by_name` 顶部且 Python 侧须有「Go 已签发则不重复签发」的互斥（按 §5 不回落规则，接线只做整端点切换）；S7 在 `video_stream`/`video_hls`/`item_file`/`download`/`_serve_subtitle` 五处。
4. EA 进程复核：接线在共享包内则 EA 自动生效，S1 实施单里实测 EA :8001 同请求走 Go 并回填结果。
5. 新键同步 `env.example` 与配置文档（r44 envdoc 门禁口径）；新进程部署产物照第 2 步 §19 形态补 compose 文件与 `.env.go-proto`（内网 :18083 不发布）。
6. Python 侧冻结纪律：本步各片对应的 Python 面自该片开工起只修 P0/P1 且两边同步（GOAL.md 总纪律）。

## 11. 未查 / 未知项

1. **有效路由全清单未逐条生成**：装饰器 248 处经 installer 替换、双前缀、别名后的有效路由表未从运行期导出；inventory.md §7 已预告此项为第 5 步开工前置——S1 实施单第一步从运行中的 app 导出全表做对拍基线。
2. 搜索面（A15）未逐项核：`Search/Hints` 等的入口与 EA 先注册顺序对 EM 进程的影响未查。
3. 令牌吊销写点未逐项核：改密全量吊销、管理端踢除、用户自助登出的全部调用点只确认机制（`is_revoked` 翻转），未逐点列表。
4. 生产开关现值未核：`PLAY_SESSION_FIRST_CLASS_ENABLED`、`PLAY_VARIANTS_ENABLED` 在生产 .env 的取值（本单不动生产，未查）；S4/S5 开工前只读核一次。
5. 播放编排簇（§2F）未逐文件细盘：10 个文件的职责边界以簇为粒度，S5/S7 开工前补细盘（尤其 `delivery_plan` 的预计算失效口径）。
6. EM 与 EA 的生产流量分工未核：两进程同挂协议面，真实客户端各走哪个进程、灰度接线是否两边都要验，未查（S1 复核项）。
7. 字幕的「列表/搜索」端点未在路由 grep 中出现（只有 Stream 投递）——是否存在非装饰器注册的挂载，未查。
8. `can_play` 中子账号附加判定（主账号套餐 `sub_account_limit>0`）与 `view_grant` 子账号回落的交互矩阵未逐格推演，留待 §6.3 矩阵夹具生成时以 Python 现行为准落实。


## 12. S1 实现记录（2026-11-30）

### 12.1 前置：有效路由全清单（§11 未知 1 结案）

运行期导出（只读内省：导入 cedar-stack 现行 app，展开 FastAPI
0.162 惰性 `_IncludedRouter.original_router.routes`；installer 已
在 include 前就地替换，展开结果即有效表；生成脚本与清单在
`tools/proto-parity/`）：

- EM 350 条（emby_router 269 + search_router 4 + preflight_router
  2 + 门户面 75）、EA 277 条（emby_router 269 与 EM 逐条一致 +
  search_router 4 + 节点面 4）。
- 第 5 步协议面基线 = emby_router 269 + search 4 + preflight 2。
- S1 子集 EM/EA 各 58 条物理路由（`s1-routes-{em,ea}.json`，含
  小写别名与 GET /emby 本体；POST /Users/{user_id}/Policy 属 S3
  已剔除）。

### 12.2 实现

- 新进程 `cmd/proto`（:18083 内网，PROTO_GO_ADDR 可覆盖；连接池
  口径同 readapi；不设 WriteTimeout 同对齐批 D 裁定）。
- 新包 `internal/proto`：标准库 ServeMux、/emby+裸路径双注册、
  入口去尾斜杠（Go 现行口径，同第 2 步）、FastAPI 形状 404/405、
  JSON 紧凑无尾随换行（Starlette 形状）、DTO 字段序按 Python
  dict 插入序以结构体钉死。
- **鉴权不另立第二套**：`internal/readapi/bridge.go` 给 readapi
  Server 加导出桥（Authenticate / ClientBaseURL / ConfigString /
  ServerID），proto 复用第 2 步同一实现（令牌候选顺序、sha256
  查表、未吊销/未过期、用户须 active、全败 401
  "Invalid access token"，与 Python get_emby_user +
  token_is_usable 逐项对齐已核）。DTO 取数所需的 emby_username
  由 proto 自行按 user_id 查 web_users（只是取数，非鉴权语义）。
- 端点：A1 无鉴权 13 逻辑端点（System/Info 及 /Public、小写
  别名、Ping GET+POST 及小写别名、Ext/ServerDomains、
  Branding/Configuration 及 /branding/config 别名、LiveTV/
  Channels、Localization/Culture、Localization/countries、
  Web/DefaultRoutingMap、MediaBackup/Status、swagger.json、
  quickconnect/info、Users/Public、GET /emby 本体）；A1 需鉴权
  6 个（System/Endpoint、Localization/ParentalRatings、Plugins、
  ScheduledTasks、Activity/Log/Entries、Branding/Logo）；A14
  弹幕空兼容 2 个（/api/danmu/{item_id} 与 /raw，定夺结论：纳入
  S1——无状态、只回合法空弹幕 XML、需鉴权，与切片表「A14 定夺
  后」一致）；A3 只读 4 个（Users/Me、Users、Users/{user_id}、
  Users/{user_id}/Policy 的 GET）。POST Policy 归 S3 不在本批。
- server_display_name 回落链逐字对齐（配置行 emby_server_name
  strip 非空 > env EMBY_SERVER_NAME > "Aetrix Media Server"，
  DB 读失败回落不 500）；Localization/countries 的
  TwoLetter 原样小写 "cn" 不做规范化。

### 12.3 go_proto_* 灰度键族（Go 侧读取口径，接线在 cedar 侧）

实现于 `internal/proto/gray.go`（键名/分桶/回落口径钉成两边共用
实现 + 单元测试向量，向量由 Python hashlib 独立算出互证）：

- 键：go_proto_enabled（默认关）、go_proto_percent（默认 0，
  片级覆盖 go_proto_percent_<slice> 优先）、go_proto_allowlist
  （逗号分隔 user_id）、go_proto_base_url（默认
  http://aetrix-go-proto:18083）。均经 readapi 桥的 SystemConfig
  热读缓存（60 秒 TTL）读取，读不到/非法回默认。
- 分桶与 go_relay/go_readapi 同数学（md5 前 8 位 hex % 100 <
  percent）：用户片 md5("go_proto:<slice>:{user_id}")；静态片
  md5("go_proto:static:{path}") 按路径分桶，percent=100 即整面
  切换。slice 名：static/reads/writes/session/playback/auth/
  stream（§10.1）。
- 回落（§10.2，接线时 cedar 侧执行）：static/reads 片转发失败
  或 5xx 在响应头出前回落 Python、4xx 权威透传；auth 片不回落。
  S1 属 static 片。

### 12.4 对拍（tools/proto-parity/）

同夹具 PG（proto_parity 库）、同请求集 48 例，Python 侧为最小
harness 挂 emby_router（S1 端点全在其上；installer 替换的三组
路由不在 S1 范围）：

- P1（EMBY_PUBLIC_URL 已设 + env 服务器名）：48/48 PASS。
- P2（配置行 emby_server_name 已设）：48/48 PASS。
- P3（无 EMBY_PUBLIC_URL）：System/Info 经 host 归一化后逐字段
  全等（第 2 步 DirectPlayUrl 同口径）；/Users 按 Id 排序后逐
  字段全等（Python 无 ORDER BY，两边同口径不加排序）。
- 覆盖：四种令牌候选通道（Bearer / X-Emby-Token /
  X-Emby-Authorization 的 Token 字段 / api_key 查询参数）、过
  期/吊销/禁用用户令牌 401、非 staff 名单 403、get_user 的四种
  合法 id 形态与他人 id 403、Policy 不校验 id、Logo 的 ico 分
  支（字节比）、弹幕 XML（字节比）、405/404 形状、尾斜杠。
- 过程如实记：首跑 17 例失败全是 harness 漏导入 compat_routes
  （导入即注册），修 harness 后全过，非实现差异。

### 12.5 基准（同夹具同请求，muse load 约 24.8/8 核、并行施工
线在跑，两轮同形；绝对值带争用污染、方向稳定）

| 端点 | Python rps | Go rps | Python 中位 | Go 中位 |
|---|---|---|---|---|
| GET /emby/System/Ping | 2081–2261 | 2430–2804 | 17.0–18.0 ms | 10.9–13.2 ms |
| GET /emby/System/Info | 1041–1104 | 2581–2754 | 37.3–39.3 ms | 10.9–12.2 ms |
| GET /Users/Me（鉴权） | 98–129 | 1538–1710 | 338–483 ms | 16.9–21.7 ms |

RSS（VmHWM）：Python 约 139 MB、Go 约 44.5 MB（约 1/3）。
/Users/Me 的 Python 绝对值被争用主导（单进程 uvicorn + 同步依
赖线程池），只作方向参考，生产预期须空闲机复测。

### 12.6 偏差与边界（本批新增登记）

- DV-6：POST /Users/{user_id}/Policy（S3）在 proto 未注册，
  proto 独立形态下回 FastAPI 形状 405（Python 现行是 200 回当
  前策略）。cedar 接线时必须按方法+路径分片转发（POST Policy
  留 Python）。**S3 已落地消除（见 §14.5）**：POST Policy 已在
  proto 注册并分发，对拍 policy 家族 7/7 PASS。
- DV-7：Branding/Logo 的文件定位口径不同：Python 按源码树相对
  路径找 user_frontend/public/favicon.ico（全量部署形态命中、
  后端独立镜像不命中回 PNG）；Go 按 BRANDING_LOGO_FILE >
  工作目录相对路径解析。对拍以 BRANDING_LOGO_FILE 指同一文件
  覆盖 ico 分支；PNG 兜底分支由单元测试逐字节对 Python 常量
  钉死。生产现行 Python（后端镜像无 favicon）回 PNG，Go 无文
  件时同回 PNG，两边生产形态一致。
- 令牌 touch：Go 不写 emby_api_tokens.last_used_at（与 readapi
  同口径）；生产接线时 Python 鉴权依赖先于拦截点执行、touch
  照旧发生（第 2 步已裁定非承重）。
- EA:8001 的同请求 Go 复核属 cedar 接线项（§10.4），本批未做；
  本批已在清单层确认 EA 的 emby_router 面与 EM 逐条一致。

### 12.7 质量门

go build ./...、go vet ./...、go test -race ./... 全绿（30 个包
ok，含新增 internal/proto 与 internal/readapi 桥的既有测试）；
gofmt 无残留。本批只出草稿 PR，不接生产灰度（切换等 parent 按
步序安排，cedar 侧 §10 闸门另行施工）。


## 13. 第 5 步 S2 实现记录（2026-11-30，未迁只读面）

### 13.1 实现

沿 S1 形态：端点全部落在 `internal/proto`（`cmd/proto` 同进程），数据面复用 `internal/readapi` 新桥 `bridge_s2.go`（身份子句、条目列、门禁开关、条目查询、去重、版本组装自 readapi 包内导出，proto 不另立第二套查询）；TMDB 分集组复用 `internal/workers/tmdb` 客户端（新增 `RawGet` 与 details 磁盘缓存的导出包装，缓存目录与文件格式同 Python `tmdb_cache`、读写兼容）。

端点清单（全 GET、需鉴权、`/emby` 与裸路径双注册，与 S1 同）：

- 相似与亲属：`Items/{id}/Similar`、`Movies/{id}/Similar`、`Shows/{id}/Similar`、`Trailers/{id}/Similar`（四前缀共用 handler）、`Items/{id}/Ancestors`。
- 空集族（关系表恒空的既定行为，与 S1 的 ThemeMedia 空集同源）：`Items/{id}/LocalTrailers`、`Items/{id}/SpecialFeatures`、`Users/{uid}/Items/{id}/SpecialFeatures`、`Items/{id}/ThemeVideos`、`Items/{id}/ThemeSongs`、`Items/{id}/Intros`、`Users/{uid}/Items/{id}/Intros`。
- `Items/{id}/ThemeMedia`（全空信封）、`Items/{id}/CriticReviews`（裸数组 `[]`）、`Items/{id}/ThumbnailSet`（恒 404）。
- 菜单面：`Genres`、`Genres/{name}`、`Studios`、`Years`、`Tags`、`OfficialRatings`、`Persons`、`Library/MediaFolders`、`UserViews`。
- 剧集面：`Shows/{id}/MissingEpisodes`、`Users/{uid}/Suggestions`、`Items/{id}/AlternateVersions`、`Items/{id}/EpisodeGroups`、`EpisodeGroups/{group_id}`。
- 片段面：`MediaSegments/{item_id}`、`Items/{id}/IntroMarkers`（仅 GET）。

归类说明（§2 的 A5 未逐项点名、本轮按「只读、无副作用、无写库」判据归入 S2）：

- `Intros` 两形态：A5 未单列；与 `LocalTrailers` 同为关系表恒空的只读面，纳入。
- `Library/MediaFolders`：即 UserViews 同一 handler 的别名路由，纳入。
- 不纳入：`DisplayPreferences` 的 GET（属 A7 用户偏好面，与其 POST 在 S3 一并迁，避免读写拆分）；`Search/Hints` 与 `UnifiedSearch`（A15 未定版）；`PlayPreflight`（播放邻接，S5）；`IntroMarkers` 写面与 `EpisodeGroupSelection` 的 PUT（S3）。

### 13.2 对拍

夹具与 S1 同机同库（`proto_parity`），新增 `harness/s2_seed.py`（在 `proto_seed` 之上叠 S2 种子：四库与门禁组合、16 部电影含软删/未绑定/跨库样本、剧集与缺集样本、人物四行、片段五行、UMD 观看记录、3000 行填充电影、TMDB 磁盘缓存两件、库范围覆盖配置）。三阶段：

- 阶段 A（facets 就绪）：`s2-cases.json` 67 例——相似四前缀/去重代表/版本组、菜单六面与按名取条目、缺集三来源、建议三分支、分集组列表/详情/已选、片段开关开、门禁与库范围 403/404 形状、405/尾斜杠——**67/67 PASS**。
- 阶段 B（facets 未就绪回退）：`ensure_backfill` 为整表排干式（预算只控批大小、钉不住未就绪态），夹具库以 INSERT 触发器钉住 facet 回填恒失败制造未就绪态；`s2-cases-fallback.json` 7 例（菜单六面＋Filters 回退路径）——**7/7 PASS**。
- 阶段 C（片段开关关）：`EMBY_INTRO_SEGMENTS_ENABLED` 关，`s2-cases-segoff.json` 2 例——**2/2 PASS**。

归一化项：无新增。JSON 深比逐字段全等（键序不比、值全比）；`PlayedPercentage` 的 `0.0` 浮点形态以自定义 MarshalJSON 保 Python repr 形态，两边同形。

### 13.3 基准

`tools/proto-parity/run-proto-bench-s2.sh`（同夹具同数据，并发 50 × 2000 请求/端点）。2026-11-30 实测一轮，muse load 约 33（8 核，多条并行施工线在跑，绝对值重污染、仅作方向参考，生产预期须空闲机复测）：

| 端点 | Python rps | Go rps | Python 中位 | Go 中位 | Python P90 | Go P90 |
|---|---|---|---|---|---|---|
| GET /Items/{id}/Similar | 31.2 | 597.7 | 1592.0 ms | 72.3 ms | 1828.6 ms | 102.8 ms |
| GET /Genres | 104.4 | 2166.2 | 459.2 ms | 15.4 ms | 563.1 ms | 31.9 ms |
| GET /Persons | 81.9 | 2171.9 | 585.3 ms | 14.9 ms | 730.6 ms | 32.1 ms |
| GET /Users/{id}/Suggestions | 19.7 | 294.0 | 2510.3 ms | 162.3 ms | 2843.1 ms | 205.2 ms |
| GET /MediaSegments/{id} | 67.6 | 1699.1 | 715.1 ms | 20.5 ms | 891.2 ms | 38.9 ms |
| GET /UserViews | 37.4 | 1883.6 | 1328.1 ms | 18.6 ms | 1542.8 ms | 36.1 ms |

RSS（VmHWM）：Python 约 154 MB、Go 约 64 MB。

### 13.4 强化（§8 缓存评估结论）

收进 proto 进程内缓存（与 Python 自身进程缓存同 TTL、同失效语义）：

- `FiltersPayload`：TTL 随 `EMBY_FILTERS_CACHE_TTL`（默认 300s）。
- `kind_values` / `kind_values_visible`：TTL 600s。

两类载荷均无用户维度：`_filters_payload` 明文不叠 `library_scope`（范围只在计数查询里按人收窄，Filters 路由亦然）、`kind_values` 无库范围入参、身份门为进程级 env——全用户同值、无串人风险。

不收：`Persons`（Python 无缓存且 GROUP BY 便宜）、`Suggestions`（per-user 的 UMD 聚合）、`Similar`（per-item 且 Limit 多变）、`MediaSegments`/`IntroMarkers`（S3 写面将使其可变，先不缓存）、`UserViews`（readapi 侧 §20.2 已缓存其贵聚合）。

### 13.5 偏差登记（续 DV 序列）

- **DV-8**：`EpisodeGroups/{group_id}` 详情为 TMDB 原始 dict 透传，Go 以 map 回放、JSON 键序不保证（值逐字段全等）。其余端点的 DTO 字段序均按 Python dict 插入序钉死。
- **DV-9**：`IntroMarkers` 的 POST/DELETE/`{marker_id}/suppress` 与 `EpisodeGroups` 的 PUT `EpisodeGroupSelection` 未注册（写面属 S3）：proto 对其回 FastAPI 形状 405，Python 有端点。cedar 接线时须按方法＋路径分片，不得把这些路径的写方法切给 proto。**S3 已落地消除（见 §14.5）**：写面已在 proto 注册，对拍 seg 家族 73 例＋grp 家族 23 例全 PASS。
- **DV-10**：facets `ensure_ready` 的回填写副作用不复刻：Go 只读判 ready、未就绪走文本列回退（与第 2 步 `kind_values` 同口径）；对拍阶段 B 证明结果等价。
- **DV-11**：`EpisodeGroups` 列表在 TMDB 缓存命中时按归一后形状重建（Python 原样回放缓存 dict）。该缓存的唯一写入方即归一路径、形状恒定，两者等价；对拍已覆盖缓存命中路径。
- **DV-12**：`Suggestions` 的 popular 层同分名次在 Python 无顺序保证（中间步的 DB 返回序未定），Go 以聚合序（总播放降序、id 升序）定版；对拍种子下两边一致。

### 13.6 质量门

- `go build ./...`、`go vet ./...` 通过；`go test -race ./...` 全绿（`internal/proto` 新增纯函数单测：include_types 归一、guid 锚点、pyFloat 形态、qint/pyInt 容错、缺集构造）；gofmt 改动面无残留。
- 对拍三阶段全 PASS（67＋7＋2）。

## 14. 第 5 步 S3 实现记录（2026-11-30，用户数据小写面）

### 14.1 实现

沿 S1/S2 形态：端点全部落在 `internal/proto`（`cmd/proto` 同进程，:18083），鉴权复用 readapi `Authenticate`，可见性复用 readapi `RequireVisibleItem`，DTO 字段序按 Python dict 插入序钉死；写 SQL 走 proto 自己的 pgx pool（readapi 包维持只读，S3 不动它）；`cmd/proto/main.go` 头注释"只读"已改。readapi 补丁：`User` 加 `AdminRole *string`（`userByID` 的 SELECT 同步加列）、bridge 导出 `IsoZ`/`NowWall`/`InvalidateConfig`（写配置后立即失效 60s 热读缓存）。

端点清单（全部需鉴权、`/emby` 与裸路径双注册）：

- 收藏/已看：`POST/DELETE Users/{user_id}/FavoriteItems/{item_id}`、`POST/DELETE Users/{user_id}/PlayedItems/{item_id}`。
- 评分：`POST Users/{user_id}/Items/{item_id}/Rating`。
- 隐藏：`POST Users/{user_id}/Items/{item_id}/HideFromResume`。
- 偏好（不持久化，与 Python 同）：`GET/POST DisplayPreferences/users`、`GET/POST DisplayPreferences/{pref_id}`。
- 策略写：`POST Users/{user_id}/Policy`（忽略 body，直接回当前策略 DTO；DV-6 消除）。
- 片段写：`POST Items/{item_id}/IntroMarkers`、`DELETE Items/{item_id}/IntroMarkers/{segment_id}`（仅 manual 源可删）、`POST Items/{item_id}/IntroMarkers/{segment_id}/suppress`；`PUT Items/{item_id}/EpisodeGroupSelection`（DV-9 消除）。
- 库刷新壳：`POST Library/Refresh`（staff＋写角色检查后逐库 `PushScanRequestWhole`，复用 workers/drivechanges 扫描桥；桥失败 → 500 纯文本，与 Python 的 `push_scan_request` 在 Redis 为 None 时 RuntimeError → 500 同口径）。
- 转码空壳：`DELETE Videos/ActiveEncodings`、`POST Videos/ActiveEncodings/Delete`（204 空体）。

路由合并注意：Go ServeMux 同一 pattern 注册两次会 panic——S1 已注册的 `GET Users/{user_id}/Policy` 与 S2 已注册的 `GET Items/{item_id}/IntroMarkers`，S3 的写方法并进同一条路由按方法分发（`handleUserPolicy`、`handleIntroMarkers`）。

归类说明（§4 的 S3 切片未逐项点名、本轮按「用户数据写面、非播放门禁、非认证」判据归入 S3）：

- `DisplayPreferences` 的 GET 与 POST 同片迁（S2 已言明避免读写拆分）。
- `POST Users/{user_id}/Policy`：A3 Policy 写，DV-6 的消除项。
- `Library/Refresh`：触发语义对齐第 4 步规格（逐库入队、Redis 桥去重），端点壳属 S3、扫描执行仍在第 4 步工人侧。
- 不纳入：S4 会话写面（Playing/Progress/Stopped/Capabilities/Logout/Sessions）、S5 PlaybackInfo＋门禁＋签名、S6 认证与令牌——本片一律未碰。

### 14.2 对拍

夹具与 S1/S2 同机同库（`proto_parity`）＋同 Redis（127.0.0.1:16399），新增 `harness/s3_seed.py`（在 proto_seed＋s2_seed 之上叠 S3 种子：用户 5/6/7＝super/operator/viewer＋对应令牌；UMD 4 行、片段 5 行、剧集组配置 `tmdb_episode_group_3001=g1`、库范围覆盖配置）。驱动 `harness/s3_parity.py`（写面专用，S1/S2 的 `cmd/parity` 只读驱动不适用）：每用例先重置（s3_seed.py：UMD 全清重插、片段全清重插、剧集组配置复位、Redis 扫描桥三键清掉），再先后打旧/新两边，比较响应（状态码＋体，JSON 深比）与写后 DB 终态（目标行逐字段比，时间戳字段按"新鲜度桶"比：双方都在距现在 600 秒内且互差 <60 秒即等；行有无必须一致；Redis 载荷只比 library_id/trigger/force_full）。

`s3-cases.json` 187 例——**187/187 PASS**（`run-proto-parity-s3.sh` 一键跑；首轮 176/187，5 例失败＝4 类实现差异＋1 例用例夹具错误＋1 处驱动缺陷，修后重跑全绿，见 14.5/14.6）：

| 家族 | 例数 | 覆盖要点 |
|---|---|---|
| 收藏 fav | 14 | 增/删/重复/已有行/404/403（库范围）/401/405/user_id 忽略/双前缀 |
| 已看 played | 11 | 增/重复＋1/删/无行删/剧集级联（季＋集、软删集不动）/404/403/401/405 |
| 评分 rating | 32 | 双键/空体/非法 JSON/数字·布尔·null 体/数组·字符串含键 TypeError/大小写敏感/404 优先于 TypeError/text/plain 与无 Content-Type/401/405 |
| 隐藏 hide | 8 | 基本/剧集级联（仅集、软删集不动）/重复/404/403/401/405 |
| 偏好 dp | 7 | users 与按 id 两组 GET/POST、垃圾体、401/405 |
| 策略 policy | 7 | 基本/staff/super/垃圾体/401/405/GET 回归 |
| 片段 seg | 73 | 创建 upsert/空 end/字符串·浮点·布尔 ticks/各类 400/角色矩阵/422 全形（缺体/坏 JSON/数组/字符串/数字/null/表单/纯文本/大写 JSON/vnd+json/无头）/超大整数/NaN/Infinity/删除（非 manual→400、错条目→404、+5/007/-3/1.5/超大/abc）/suppress（默认 True、0→False、"false"→True、manual 可禁用、abc＋无体双错、abc＋坏 JSON 仅 json_invalid） |
| 剧集组 grp | 23 | 空体/{}/非字符串/数组·数字·null 体/坏 JSON/坏令牌＋坏 JSON→422/角色矩阵/无 tmdb→400/404/401/405/表单/纯文本/无头/vnd+json/大写 JSON/多余键 |
| 库刷新 refresh | 7 | 基本（库序 [3,2,1] 无 ORDER BY＋Redis 快照）/repeat 全 already/角色矩阵/401/405 |
| 转码 enc | 5 | DELETE/POST 各 204、裸路径、401/405 |

归一化项（逐项说明）：

- `LastPlayedDate`：只验存在＋新鲜度（双方在 600 秒内且互差 <60 秒），不逐字比——两值取自各自请求时刻的墙钟。
- `last_played_at`/`updated_at`/`created_at`：同上按"新鲜度桶"比（双方都在距现在 600 秒内即等），否则逐字比。
- `PlayedPercentage`：`pyFloat` 保 `0.0` 浮点形态（S2 同口径）；极小值（<1e-4）的 Python repr 指数形态与 Go 'f' 格式在原始字节上不同，解析后 float64 相同——对拍按解析后语义比。
- Redis 扫描载荷：只比 `library_id`/`trigger`/`force_full`，`enqueued_at` 是墙钟浮点不比；dedup 集按集合比。
- 时间戳种子行：`s3_seed.py` 每次重置都重插 UMD/片段行，`updated_at` 取重置时刻——双方都在新鲜度桶内，不逐字比。
- 尾斜杠：不含尾斜杠用例（Python 307 vs Go 直接命中是 S1/S2 已接受的既存分歧）。

### 14.3 基准

`tools/proto-parity/run-proto-bench-s3.sh`（同夹具同数据：顺序热身 20＋采样 200 报中位/P90；并发 10/50/200 各 500 次报吞吐与非 200 数；RSS 取 VmHWM）。2026-11-30 实测一轮，muse load 约 24–29（8 核，多条并行施工线在跑，绝对值重污染、仅作方向参考，生产预期须空闲机复测）：

| 端点 | Python 顺序中位 | Go 顺序中位 | Python P90 | Go P90 | Python c10/c50/c200 rps | Go c10/c50/c200 rps | 非 200 |
|---|---|---|---|---|---|---|---|
| POST fav | 17.58 ms | 0.80 ms | 25.45 ms | 1.75 ms | 45.1 / 37.3 / 37.9 | 1110.2 / 752.7 / 457.6 | 0 |
| POST played | 22.57 ms | 0.64 ms | 30.28 ms | 1.01 ms | 40.8 / 42.3 / 39.1 | 1053.6 / 950.7 / 493.0 | 0 |
| POST rating | 21.33 ms | 0.85 ms | 30.34 ms | 1.13 ms | 41.3 / 40.8 / 39.6 | 1074.8 / 877.3 / 518.6 | 0 |
| POST dispprefs | 8.06 ms | 0.35 ms | 14.36 ms | 0.48 ms | 119.7 / 113.3 / 95.3 | 2330.5 / 1192.7 / 477.6 | 0 |
| POST policy | 7.91 ms | 0.32 ms | 13.95 ms | 0.46 ms | 114.3 / 107.2 / 92.7 | 1809.5 / 1235.2 / 587.8 | 0 |
| POST marker | 21.06 ms | 0.67 ms | 28.67 ms | 0.89 ms | 41.1 / 38.2 / 36.7 | 1034.0 / 935.9 / 429.6 | 0 |
| DELETE encodings | 8.42 ms | 0.31 ms | 14.08 ms | 0.42 ms | 114.5 / 111.7 / 84.1 | 1776.1 / 1253.5 / 473.3 | 0 |
| POST refresh | 13.93 ms | 1.29 ms | 19.69 ms | 3.90 ms | 76.5 / 69.4 / 60.9 | 778.2 / 858.3 / 452.3 | 0 |

RSS（VmHWM）：Python 约 150 MB、Go 约 54 MB。

注：refresh 第二次起走 Redis 去重分支（already），表中为去重态稳态值；首刷入队代价另计（对拍 refresh-basic 已覆盖入队终态）。

### 14.4 强化（§8：并发写原子化——Python 做不动的事）

Go 写面全部用单条 `INSERT ... ON CONFLICT ... DO UPDATE`（play_count 原子 `COALESCE+1`、片段/配置 upsert 同口径）；Python 的 ORM 是先查后写，并发下会丢更新或报唯一冲突 500。对照证据（`run-concurrency-s3.sh`，10 并发对同一 UMD 行打 mark_played，各侧跑前重置，2026-11-30 两轮复现一致）：

| 侧 | 状态码 | play_count 增量 |
|---|---|---|
| Python | 4×200、6×500（唯一冲突） | +4（丢 6 次） |
| Go | 10×200 | +10 |

顺序行为全等（对拍 187 例覆盖），并发行为是刻意改进，登记为 DV-13。

### 14.5 偏差登记（续 DV 序列；DV-6/DV-9 消除）

- **DV-6 已消除**：`POST Users/{user_id}/Policy` 已在 proto 注册并分发（与 S1 的 GET 同路由），对拍 policy 家族 7/7 PASS。§12.6 的 DV-6 条目同步改写为已消除。
- **DV-9 已消除**：`IntroMarkers` 写面（POST/DELETE/suppress）与 `PUT EpisodeGroupSelection` 已在 proto 注册，对拍 seg 家族 73 例＋grp 家族 23 例全 PASS。§13.5 的 DV-9 条目同步改写为已消除。
- **DV-13**：并发写口径刻意不同（见 14.4）：Go 用原子 upsert（最后写者胜、无 500），Python 的 ORM 先查后写在并发下可能丢更新或报唯一冲突 500。顺序行为全等；cedar 接线时 S3 写面切给 proto 即取 Go 口径，不回落。
- **DV-14**：`mark_played` 与 rating `Played=true` 每次调用 play_count 都 +1（非幂等）：§6.2 的"重复提交终态与单次一致"对计数类端点不成立——判据应为"同一请求序列→同一终态"。置位类（收藏/取消收藏/取消已看/仅 IsFavorite 的评分/隐藏/禁用/剧集组选择/片段创建）连发两次终态与单次一致。§6.2 同步加注澄清。
- **DV-15**：无 Content-Type 的请求体不按 JSON 解析（FastAPI 0.162 的 `strict_content_type` 默认 True）：group 的 embed 字段取默认 ""、markers/suppress 的 dict 字段报 dict_type；rating 因在函数内 `request.json()`（不看 Content-Type）不受影响。L2 待办结案：http.client 真无头实测确认（grp-put-no-ctype、seg-create-no-ctype、seg-sup-no-ctype 均 PASS）。
- **DV-16**：`Library/Refresh` 的库遍历无 ORDER BY（Python 堆序，夹具下为 [3,2,1]）：Go 用同样无序查询对上顺序；生产库堆序变化时两边同查同序，结果一致。

勘误（实施中发现的旧记录错误，随本片更正，不另编号）：

- 摘要转述"group 数字/布尔/null 体→422 string_type"有误：实测 Python 对 5/true/null/"g2"/["g2"] 五种非对象体一律报 `missing`（loc ["body","group_id"]）；string_type 只发生在对象内 `{"group_id": 123}`。Go 实现与对拍均按实测为准（grp-put-number-body / grp-put-null-body / grp-put-nonstring 全 PASS）。
- 摘要转述"无 Content-Type 头→按 JSON 解析"有误：FastAPI 0.162 的 strict 默认 True，无头体按原始字节处理（见 DV-15）。Go 的 `isJSONContentType` 已按实测修正，旧单测期望同步改。

### 14.6 质量门

- `go build ./...`、`go vet ./...` 通过；`go test -race ./internal/proto/ ./internal/readapi/` 全绿（新增纯函数单测：pyJSONDecode 错误表 43 条、pyBool、pyIntCoerce/pyIntBig、pyStrOrEmpty、路径 segment_id 解析、角色口径、validateSegment 含超大整数、ratingKeys、isJSONContentType、DTO 字段序）；gofmt 改动面无残留。
- 对拍 187/187 PASS（首轮 176/187：5 例失败＝4 类实现差异：① upsertPlayed 的 INSERT 分支 max_position_ticks 写 NULL（Python 两 ticks 清 0）；② rating 数字/布尔/null 体的 500 应在可见性之后（空体/语法错才在之前）；③ 片段超大 start_ticks 的比较应在 Python 大整数域做（end<=start → 400，写盘才因超 int64 而 500）；④ 无 Content-Type 的体不按 JSON 解析；另 1 例用例夹具错误（seg-create-upsert-existing 预插行撞唯一键，种子已有 manual intro 行）＋1 处驱动缺陷（diff 格式化时 tuple 键崩溃）；修后重跑全绿）。
- 基准见 14.3，并发对照见 14.4。
- 本批只出草稿 PR，不接生产灰度（切换等 parent 按步序安排，cedar 侧 §10 闸门另行施工）。
## 15. 第 5 步 S4 实现记录（2026-12-01，会话写面）

### 15.1 实现

覆盖端点（/emby 前缀与裸路径双注册，全部需鉴权）：`POST Sessions/Playing`、`POST Sessions/Playing/Progress`、`POST Sessions/Playing/Stopped`、`POST Sessions/Capabilities`、`POST Sessions/Capabilities/Full`、`GET Sessions`、`DELETE Sessions/{key}`、`POST Sessions/Logout`。

对齐来源：`compat_routes.py`（_upsert_session、_record_playing/_record_progress/_record_stopped）、`session_routes.py`（键归一化 HMAC 派生、列表作用域、停播权限收口）、`play_session.py`（一等预建行消费，DV-4 关态基线）、`share_guard.py`（同播/跨城市两守卫）、`panel_feed.py`（播放 feed）、`transfer_cleanup.py`（转存副本回写）、`watch_settle.py`（只搬触发＋rewards_settled_at 幂等标记，结算本体归第 6 步，见 E3）。

事务结构逐字镜像 Python 的 commit 点位（upsert 一事务、Progress 的 UMD 第二事务、Stopped 的结算标记第三个独立 commit；节流跳过路径回滚 UMD 事务），否则终态对不上（细节见 s4.go 文件头）。S4 内 500 一律纯文本 Internal Server Error（Starlette ServerErrorMiddleware 形），不用 S3 的 JSON 形 fail500。

对拍基线修正（harness 侧，不动端点行为）：py_proto_harness 自 S4 起先调 install_session_routes 再 include_router——生产里会话面本就由该包装替换，旧 harness 基线与生产有效行为不一致；S1–S3 用例集不含会话路径，S3 全量复跑 187/187 验证无影响（见 15.6）。run-proto-parity-s3.sh 的 seed() 首步加 s4_preclean（S4 对拍残留的会话行会挡 s2_seed 清 emby_items 的外键，只清夹具态）。

令牌 touch（touch_device / last_used_at 节流写）不写，沿 readapi 既定口径（S1/S2 已定，非承重）。

### 15.2 对拍

驱动 tools/proto-parity/harness/s4_parity.py（写面专用：每用例先 s4_seed 重置 S4 可变态→打旧→快照→重置→打新→快照；多步响应状态码＋体深比，写后 DB 终态逐字段比：会话行/UMD/守卫事件/站内信/feed/转存变体/令牌吊销态；时间戳按新鲜度桶比）。守卫配置是运行级（60 秒 TTL 缓存），五轮轮间重启服务：

| 轮 | 配置 | 用例 | 结果 |
|---|---|---|---|
| guard-off | 守卫全关、权益关 | s4-cases.json 137 | PASS |
| guard-enforce | 同播 enforce 上限 2＋权益开 | s4-cases-guard.json 7 | PASS |
| guard-record | 同播 record | s4-cases-guard-record.json 2 | PASS |
| guard-alert | 同播 alert | s4-cases-guard-alert.json 1 | PASS |
| guard-travel | 跨城市 record（geoip 未配，travel 恒 no-op） | s4-cases-guard-travel.json 2 | PASS |

合计 149/149 PASS。一键脚本 run-proto-parity-s4.sh。

首轮 136/137：progress-runtime-long 失败，抓到 Go 真 bug——applyPlayProgressTx 的 CASE WHEN $1 THEN 0 ELSE $2 END 里整数字面量让 PG 把 $2 推断为 int4，pos 超 int4（43.2e9 ticks）时 pgx 编码失败回 500；Python 在内存里先按 finished 清零再写盘、同场景回 200。修法：CASE 字面量钉 0::bigint（列本身是 bigint，纯参数推断问题）。修后复跑 149/149。

并发对照（run-concurrency-s4.sh）：10 并发同键 Playing 两边均 10×200、会话行恰 1 行（撞键合并）；10 并发同体 Progress 两边终态一致（umd pos=100）。

### 15.3 基准

同夹具同请求（run-proto-bench-s4.sh；muse load 约 25、8 核多线争抢，绝对值带污染、仅作方向参考，两边同条件）：

| 端点 | Python 顺序中位 | Go 顺序中位 | Python 并发 50 | Go 并发 50 |
|---|---|---|---|---|
| POST Playing（新会话） | 42.11 ms | 1.91 ms | 32.1 rps | 722.2 rps |
| POST Progress（拖动） | 33.95 ms | 1.65 ms | 25.9 rps | 369.5 rps |
| POST Progress（节流内） | 27.34 ms | 0.89 ms | 32.2 rps | 877.5 rps |
| GET Sessions | 20.51 ms | 0.95 ms | 39.5 rps | 755.5 rps |
| POST Capabilities | 8.30 ms | 0.33 ms | 98.8 rps | 1128.9 rps |
| POST Stopped（新会话） | 58.63 ms | 2.59 ms | 20.9 rps | 492.3 rps |
| DELETE Sessions/{key} | 13.06 ms | 0.84 ms | 57.0 rps | 765.0 rps |

非 200 计数两边全 0。RSS（VmHWM）：Python 约 159 MB、Go 约 59 MB。

写次数验收（§8）：200 并发单调 Progress burst——会话行 UPDATE 次数 Python +631 vs Go +13；UMD UPDATE +175 vs +3；umd_max 终态两边同为 8e10（期望值）。终态 pos 因并发落点顺序不同而不同（两边同理），基准只钉 max 与写次数。

### 15.4 强化（§8：Progress 有界合并）

progressCoalescer：同 session_key 的 in-flight Progress 在 Go 侧有界合并（等待者折叠进 leader 的当前值，材质性事件不合并、立即落行）；顺序行为与 Python 逐字一致。验收数字见 15.3 写次数（同等上报量下 DB 写次数降约 1/50–1/60，终态不变）。并发线性化边界登记为 DV-20。

### 15.5 偏差登记（续 DV 序列）

- **DV-17**：geoip 已配时的跨城市（travel）判定未移植——城市解析走 tencent/mmdb 外部查询，Go 侧城市恒按未知处理（travel 守卫不触发）。夹具与本片对拍基线均为 geoip 未配（travel 恒 no-op，两边一致）。处置：S4 接 cedar 灰度前只读核生产 geoip 配置；若生产已配，须先补齐城市判定或该配置下不切 Go。
- **DV-18**：stream_limits.release 未移植（Stopped 时提前释放 Redis 播放租约）；租约靠 TTL 自然收敛，无同步终态影响。处置：接受，S7 流面接线时复核租约口径。
- **DV-19**：剧集预热后台线程未移植（仅 finished 时触发的异步预热，无同步终态影响）。处置：接受。
- **DV-20**：合并写线性化边界：并发下同一 flight 内非单调 pattern（如 seek-back 穿插）的落盘线性化顺序可与 Python 的串行化顺序不同；§6.2 的并发判据以同体/单调负载验收（已过）。顺序请求永不触发合并，行为逐字一致。处置：接受并登记，cedar 接线时 S4 按 session_key 分桶黏性（§5）进一步收敛混写面。
- **DV-21**：SECRET_KEY 未配时口径不同：Python 进程随机生成、Go 以空密钥做 HMAC 派生——会话键派生结果两边不一致。生产恒配 SECRET_KEY（对拍夹具亦配），不触发。处置：接受；proto 进程部署清单须含 SECRET_KEY 必填校验。

### 15.6 质量门

- go build ./...、go vet ./... 通过；go test -race ./... 全量 37 包 ok、0 失败（2026-12-01 接手复跑；新增单测 13 个：会话键派生向量、PositionTicks 解析、finishedFor、守卫档位/节流、seek 判定、登出令牌来源、foldPending、pyFloatRepr、proxyClientHost、PlayMethod 强转等）；gofmt 改动面（cmd/proto、internal/proto）干净。
- S4 对拍 149/149（首轮 136/137，抓修 int4 推断 bug 后复跑全过，见 15.2）；并发对照终态一致；基准见 15.3。
- S3 回归：harness 基线修正（install_session_routes）与 s3 脚本加 preclean 后，S3 对拍复跑 187/187 PASS，S3 已落地端点行为未动。
- 本批只出草稿 PR，不接生产灰度（切换等 parent 按步序安排，cedar 侧 §10 闸门另行施工；接线前须核 DV-17 的生产 geoip 配置）。

## 16. 第 5 步 S5 实现记录（2026-12-01，PlaybackInfo＋播放门禁＋play_sign 签发）

### 16.1 实现

覆盖端点（/emby 前缀与裸路径双注册，需鉴权）：`POST/GET /Items/{item_id}/PlaybackInfo`、`POST/GET /Users/{user_id}/Items/{item_id}/PlaybackInfo`。鉴权复用 readapi 的 get_emby_user 口径（不另立第二套鉴权）；path user_id 不校验与令牌用户一致（与 Python 逐字一致）。

对齐来源：`api.py` playback_info 全编排（6693–7261＋转存/流量尾段）、`subscriptions.py`（第一层付费墙 can_play/ensure_playback_allowed）、`playback_gate.py`（第二层资格门 has_play_grant/ensure_binding_*、raise_for_transfer_gate）、`teams.py` play_eligible_team（团长占位口径）、`sub_accounts.py` effective_user_id（parent 一跳＋_root_id 沿链）、`license_client.py`（授权闸状态机＋Ed25519 验签）、`play_sign.py`（HMAC 前 32 hex、时长 TTL 四旋钮、hotlink store＋env 读口径）、`play_variants.py`（9 变体表/list_variants/build_media_sources/descriptors）、`transfer_variant.py`（门禁机＋建单/节流/决策留痕）、`traffic_gate.py`＋`traffic_quota.py`（周期/抵扣/团队池）、`probe_worker.maybe_enqueue`、`delivery_plan`（三腿＋legacy、spawn 去重）、`play_session`（一等会话，DV-4 关态基线）、`play_access_events`（10 秒节流旁路记）、`stream_accel/stream_nodes`（统一改写）、`source_health`、用户副本 quota 探针簇（transfer_variant 内）。

对拍抓到的 Python 真实口径（与早期调研笔记有出入、以原文为准，已全部对齐）：

- playback_info 调第二层门禁时**不传 request**——已下发签名消费豁免在 PlaybackInfo **不生效**（豁免只在传 request 的取流端点，即 S7 面）；Go 初版误加豁免，E 轮抓出后对齐。此点同时意味着：签名互验的执法面在 get_play_user 与取流端点，决策级对拍覆盖（16.2）。
- Supports 三件套是覆盖式赋值：SupportsDirectPlay 恒 True、SupportsTranscoding 恒 False、SupportsDirectStream = eff 非空且 0 < eff ≤ max_bitrate（缺码率条目恒 False）。max_bitrate 只看 body（MaxStreamingBitrate → DeviceProfile.MaxStreamingBitrate → 120_000_000），无 query 口径。
- 签名三件套与 api_key 回显**并存**：SignedStreamURL 恒带 uid/exp/sign（门禁已过时），字幕 DeliveryUrl 补尾按 api_key 优先、否则三件套；副本源用副本自己的 exp/sign 补尾，且同设 DirectPlayUrl。
- license `_parse_iso` 只认 `"%Y-%m-%dT%H:%M:%SZ"` 一种格式；Go 初版多认两种布局，已收紧到同口径。
- 流量日账实表名 `user_traffic_usage_daily` / `user_traffic_exchange_logs`（非 traffic_* 前缀）。
- ORM 客户端默认列在 Go INSERT 必须显式给值：transfer_decision_rounds.created_at、drive_play_access_events.created_at、emby_playback_sessions.start_time/last_update_at、emby_transfer_jobs.attempts/reschedule_count/created_at/updated_at——缺列分别表现为静默失败（留痕/事件）与 NOT NULL 报错（建单）。
- PlaybackVariants 键仅当变体列表非空时出现；descriptors 在变体数 ≥1 时即构建；流量门描述子按 kind 独立过滤（源未摘也过滤）。

### 16.2 对拍

HTTP 驱动 tools/proto-parity/harness/s5_parity.py（逐用例重置→打旧→快照→重置→打新→快照；响应归一化：PlaySessionId 归一＋一切 URL 三件套先以共享 SECRET_KEY 重算 HMAC 验签、验过再归一——验签通过本身即跨实现签发等价证明；快照比取用事件/一等会话/转存任务/决策轮（含 policy_hash 逐字）/交付计划/条目 probe 字段/直链台账/Redis 基础体缓存）。配置是轮级（store 60 秒 TTL＋进程 env），六轮轮间重启双服务：

| 轮 | 配置 | 用例 | 结果 |
|---|---|---|---|
| A default | 基线（变体关、转存关、一等关、授权关） | s5-cases.json 28 | PASS |
| B variants | PLAY_VARIANTS_ENABLED=1＋中继开 | s5-cases-variants.json 10 | PASS |
| C first-class | PLAY_SESSION_FIRST_CLASS_ENABLED=1 | s5-cases-session.json 3 | PASS |
| D license | AETRIX_LICENSE_ENFORCE=1 ×（none/code/token/expired） | 2+2+2+1 | PASS |
| E suboff | subscription_required=false＋签名交叉消费 | s5-cases-suboff.json 5 | PASS |
| F transfer | TRANSFER_VARIANT_ENABLED=1 | s5-cases-transfer.json 8 | PASS |

合计 61/61 PASS。一键脚本 run-proto-parity-s5.sh。

决策级对拍（run-s5-gate-parity.sh）：harness/s5_gate_export.py 在 cedar 环境内调真实 Python 函数（can_play、ensure_playback_allowed、ensure_binding_playback_allowed_for_item 含伪造 request 的签名消费谓词、raise_for_transfer_gate、get_play_user、play_sign 向量），Go 侧 internal/proto/s5_gateprobe_test.go 同构导出，四轮配置（默认/suboff/授权 token/授权 expired）逐格深比全等。每轮格数：15 用户 ×（can_play＋ensure1＋gate2 七态）＋transfer raise 10 格＋get_play_user 7 格＋签名向量 5 项。签名互验三重证据：①固定向量（uid=102、guid=s5-501、exp=1893456000）两边签发逐字一致；②HTTP 驱动对每条响应 URL 三件套重算 HMAC 验签全过；③E 轮 xverify 交叉消费（旧签新消费／新签旧消费）终态一致（PlaybackInfo 两边同为不豁免，见 16.1）。

首轮 A 24/28，抓修 4 处（PI 恒签三件套、UMD 实表名 emby_user_media_data、决策轮 created_at、Supports 覆盖口径）后全轮通过；B 轮抓修流量实表名与描述子独立过滤；D 轮抓修 license ISO 格式口径（种子与 Go 解析双向对齐）；F 轮抓修转存建单 NOT NULL 列。

### 16.3 基准

同夹具同请求（run-proto-bench-s5.sh；muse load 约 25、8 核多租户争抢，绝对值带污染、仅作方向参考，两边同条件；每侧跑前复位种子＋清 PI 缓存，热身后稳态采样）：

| 端点 | Python 顺序中位 | Go 顺序中位 | Python 并发 50 | Go 并发 50 |
|---|---|---|---|---|
| PI 本地片 501（全编排） | 51.07 ms | 2.55 ms | 19 rps | 675 rps |
| PI 挂载片 502 | 48.08 ms | 1.79 ms | 23 rps | 755 rps |
| PI 门禁拒绝（101 打 501） | 23.78 ms | 0.55 ms | 39 rps | 1096 rps |
| PI 剧级落集 504 | 90.38 ms | 7.38 ms | 11 rps | 329 rps |

非 200 计数两边全 0。RSS（VmHWM）：Python 约 219 MB、Go 约 56 MB。Go 侧 PI 504 在并发 200 档掉到 13 rps（同轮机器 load 26，疑为夹具 DB 连接争抢，未单独复测，数字存疑只登记不作结论）。

### 16.4 强化（§8：门禁判定进程内缓存＋签名纯计算）

门禁缓存（s5_gate.go gateCache）：键＝层（canplay/playgrant）＋用户指纹（id/is_staff/parent_user_id），值带失效上界＝min（15 秒短 TTL，资格 horizon）——can_play 的 horizon 取本人（或子账号根账号）最近到期订阅的 end_date，playgrant 另并入团队 plan_expires_at；拒绝结论只按短 TTL 缓存（订阅/团队状态变化最长 15 秒可见，写明上限）；签名消费豁免不进缓存（逐请求验签，纯计算无 DB）。并发下缓存按用户指纹隔离、不串人（决策级对拍 15 用户同进程逐格验证）。签名签发/校验为纯 HMAC 计算（TTL 四旋钮走 store 热读，与 Python 同口径），无 DB 往返。验收数字见 16.3 门禁拒绝行（中位 0.55 ms，含缓存命中路径）。

### 16.5 偏差登记（续 DV 序列）

- **DV-22**：readapi 详情面（S2 既有）playEligibleTeam 的 SQL 列名 bug：写 `t.owner_user_id`，teams 实列为 `owner_id`——该函数恒报错恒 False；且其「owner 或 member 任一命中」口径与 Python 团长占位口径不等价。S5 门禁自实现（未复用该函数），行为对齐 Python；详情面团队用户拿不到签名轨的问题在 S2 面仍在。处置：登记，建议单独开修（详情面＋S5 门禁统一走同一资格实现）。
- **DV-23**：realms 无服时口径差：Python active_realm 走 ensure_default_realm **建默认服行**兜底，Go scopedRealmID 为只读近似（config 指向→active 服→最小 id 服→无行回 nil 不过滤）。夹具预置 realm 1/2 对齐；生产恒有服行，不触发。沿 S2 既有登记口径，处置：接受。
- **DV-24**：ensure_user_copy_public 未移植：用户副本 anyone-reader 授权依赖密封凭据解封＋Drive API，Go proto 无凭据解封面，恒回 False（与 Python 在凭据不可用时的终态一致）；_apply_usercopy_direct 因此不触发。凭据可用环境下用户副本直链改道行为两边不同。处置：登记，第 6 步/工人凭据面接管后补齐，S7 流面收口前复核。
- **DV-25**：maybe_run_play_inline 的当场执行核心（claim_and_execute_inline，工人执行面：密封凭据＋Drive copy）未移植：Go 侧 preparing 保持至工人处理，不当场办结。夹具以 play_inline_transfer_enabled=false 配置对齐两边。处置：登记，工人面已有执行本体，后续接线时对齐。
- **DV-26**：transfer 门禁深格未逐格对拍：建单/已有 pending/ready 变体/no_matching_binding/byos/跨 provider 建单已过（F 轮）；failed 行重触发预算、节流豁免（waiver）用尽、done 行重建、CROSS_PROVIDER_DISABLED 穿透等深格已按 Python impl 移植但未逐格对拍。处置：登记，第 6 步账目对拍或 S7 前补格。
- **DV-27**：播放预热后台线程（_spawn_playback_warmup / first_play 预热）只保留 spawn 点，线程本体未移植；无同步终态影响。处置：接受。
- **DV-28**：internal/playsign 既有注释「hotlink 读侧仍读 SystemConfig」与 store.py 原文不符（实口径＝env 接管优先＋store 热读）；S5 行为按 store 口径实现（bridge ExactConfigValue），注释属文档性偏差。处置：登记，后续顺手修注释。
- **DV-29**：CacheManager 内存回退差异：Python 在 Redis 不可用时进程内 dict 回退，Go 只走 Redis（quota 探针裁决/复用缓存同）。夹具与生产 Redis 恒在线。处置：接受。
- **DV-30**：两处边角口径：①多节点 stream 改写的权重随机为本质非确定性（夹具/生产默认单节点下确定）；②LIBRARY_SOURCE_HEALTH_ENABLED Python 严格 `=="1"`、Go envOnS5 为「不在假值集即开」——该键两边均未启用，不触发。处置：登记。
- **DV-31**：license 边角：payload code/grace_days 为非字符串/非 int 的畸形令牌下，Python 部分路径先抛错后被上层吞、Go 走容错回落，终态同为 blocked 但 reason 可能不同；正常令牌不触发。处置：登记。

### 16.6 质量门

- go build ./...、go vet ./... 通过；go test -race ./... 全量 37 包 ok、0 失败（2026-12-01 定稿复跑）；gofmt 改动面干净。新增单测 7 个（门禁缓存隔离/到期界、gateHorizon、canonicalJSON、raiseForTransferGate、license 域名归一、periodBounds、classifySource）＋决策级探针测试 1 个（env-gated）。
- S5 对拍定稿复跑：HTTP 六轮 61/61（单次全量）＋决策级四轮全等；基准见 16.3。
- S4 回归 149/149（五轮全过）——S5 未动 S1–S4 已落地端点行为。对拍基线修正（harness 侧）：run-proto-parity-s4.sh 与 run-proto-parity-s3.sh 的 seed() 首步加 s5 preclean（S5 种子的媒体流/转存行引用 emby_items，不清会挡 s2_seed 的清理外键；与 S4 当年给 S3 加 s4_preclean 同口径）。
- 本批只出草稿 PR，不接生产灰度（切换等 parent 按步序安排，cedar 侧 §10 闸门另行施工）。

## 17. 第 5 步 S6 实现记录（2026-12-01，认证与令牌：登录面＋全保真校验收敛）

本批原成品随 InstaBox 测试机停机（用户决定不续费）锁死在远端磁盘，2026-12-01 用户亲令重写；本节即重写记录。施工在本机完成（worktree + 官方 Go 1.27.1 工具链），对拍环境亦在本机重建（见 17.2）。

### 17.1 实现

覆盖端点：`POST /Users/AuthenticateByName`（含全小写别名 `/Users/authenticatebyname`，/emby 前缀与裸路径双注册）。GET/HEAD 在 Python 侧未注册在登录路径上、按路径匹配落到 get_user——Go 同口径：handler 内先过同一鉴权、再以路径末段为 user_id 委托 handleGetUser。

阶段 1（internal/readapi，全保真校验收敛为唯一实现）：

- `password.go` VerifyPassword 与 security.py 逐字对齐：`$bcrypt-sha256$` 前缀先 sha256 十六进制再 bcrypt、旧式明文 UTF-8 前 72 字节（按字节截断）、非 ASCII 哈希回 False、一切 bcrypt 错误回 False；DUMMY 哈希常量同值。向量测试 22 条由本机 Python bcrypt 按同公式生成（含第 72 字节切开多字节字符的截断等价例）。
- `auth_full.go`：get_emby_user 全保真——令牌候选顺序「第一个命中来源定生死」（X-Emby-Token 空串才落 X-MediaBrowser-Token → Authorization 头 Py 版解析的 Token 键（大小写敏感）→ bearer 前缀 → api_key 参数）；两段式（Bearer 腿不 touch_device、令牌腿 touch）；last_used_at 节流写（EMBY_TOKEN_TOUCH_SECONDS）；令牌校验 5 秒正结论缓存（只存正结论、上限 10000 条满清，DV-33）；JWT 接触点（HS256、exp/nbf/iat 按 jose 口径、tv 新鲜度、revoked_jwt/revoked_token_families 吊销且查库失败 fail-closed）；rotate_web_portal_token 口径（专用行复用条件＋24h 余量、否则事务内全吊销重签）。
- `bridge.Authenticate` 切全保真（S1–S5 桥统一受益）；panelRemovedEnv 补 `login_lockout_enabled` → `LOGIN_LOCKOUT_ENABLED`（store.switch_env_value 的 env 接管口径）。

阶段 2a（internal/proto/s6.go）：登录编排与 api.authenticate_by_name 逐项同序——body 解析（FastAPI 0.162 形状，见下）→ 凭据提取 → 滑动窗口限流（10/60s，IP+小写用户名桶）→ 失败锁定检查 → 查名（emby_username OR username，大小写敏感，LIMIT 1）→ 失败支（DUMMY 抹时序、统一 401 空 body、锁定记账＋失败日志）→ issue_token → 成功日志 → 防共享轨迹（复用 S4 的 noteActivity）→ 锁定清零 → 成功响应（User DTO 复用 S1 dtoFor、SessionInfo.Id = sha256(明文)[:16]）。

- issue_token：黑名单执法只在顶部一处（凭据校验在前——密码错 401、密码对＋命中 403 带 player_blacklisted 日志、已下发令牌不拦）；配置键 `player_login_blacklist` 四态（无行/纯空白＝代码默认 2 条、生产行 4 条、空数组＝停用、坏 JSON＝fail-open 空名单＋warning）；坏条目逐条 coerce（非 dict 跳过、match/exclude 含非字符串整字段回空、label 按 Python str() 化）。
- 限流/锁定：滑动窗口与失败锁定均逐字复刻 ratelimit.py 的进程内单例语义（Retry-After 按最老条目/锁定到期算、锁定中不累加不续期、成功只清账号维度）；锁定 5 键配置直查 DB（不走热读缓存）、enabled 叠 env 接管。不换令牌桶（DV-32）。
- 设备上限（devices.register_device）：封禁拒、上限拒（staff 豁免、上限 0＝关闭）、auto_evict 踢最久未用并连带吊销其令牌；配置直查 DB（_config_int/_config_bool 口径，含 NULL 值走 str(None) 的边角）。
- 登录日志（authlog.record_event）：字段按 (值 or "")[:n] or None 码点截断、空落 NULL；region 恒 NULL（DV-35）；写失败冒泡 500（同 Python）。
- 畸形 body 全形状（先以 CPython 3.12 + FastAPI 0.162 routing.py 原文核定）：空 body 422 missing；JSON 语法错 422 json_invalid（loc 偏移是**解码后字符串的字符位**，Go 侧字节偏移按 rune 换算）；非 dict 422 dict_type；非法 UTF-8 按 Content-Type 分流（JSON 路径 400 parsing body、原始字节路径在错误序列化期 500 纯文本）；UTF-8 BOM 剥除；Username/Pw 真值非字符串在各自崩点 500（Username 提取处、用户不存在走 DUMMY 前、哈希非空校验时）、假值折叠 401（禁用用户＋Pw 非字符串因短路只 401）。

对拍抓到的真实口径（与施工前调研笔记有出入、以实证为准）：

- **uvicorn 改写模型**：ProxyHeadersMiddleware 的 get_trusted_client_address 是「XFF 自右向左首个不在信任集（默认仅 127.0.0.1）的主机」，旧 port（readapi 与 proto 两处）误作「XFF 首项」——单项 XFF 时两口径等价，S1–S5 用例未覆盖多段才未暴露；S6 的 a-xff-logip（XFF "203.0.113.9, 70.0.0.1"）以 Python 侧令牌 last_ip 终态抓出（Python 落 70.0.0.1）。两处同名实现已同步修正为真算法，S4 旧单测期望同步改正。生产链对端是容器 IP、不触发改写，两边同口径（DV-36）。
- 403/429 手工 Response 的 body 是 json.dumps 默认分隔符（带空格）形态，与 FastAPI JSONResponse 的紧凑形态不同——writeErrorMessage/writeTooMany 按字面字节对齐。

### 17.2 对拍

环境在本机重建（原 muse 夹具随停机丢失）：便携 PostgreSQL 16.16（zonky 嵌入式二进制，用户命名空间内运行，127.0.0.1:54399/proto_parity＋pg_trgm）、cedar-stack GitHub main 克隆作 CEDAR_REF、venv 按 backend/requirements.lock 装齐（FastAPI 0.162.0 与 harness 基线同版）。驱动 harness/s6_parity.py（逐例重置夹具→打旧→五面快照→重置→打新→快照；响应用状态码＋Content-Type＋Retry-After ±2s＋JSON 深比/字节比；签发断言 AccessToken 40hex、SessionInfo.Id == sha256(明文)[:16]、库内 token 列只存 64 位 SHA256；五面终态＝令牌/设备/登录日志/全员 is_active/防共享事件）。种子 harness/s6_seed.py（六类用户，密码经 cedar 自身 hash_password 生成＋四枚既有令牌）。轮间重启双服务（限流/锁定是进程内状态）；进程内桶以用例独立 XFF 隔离。一键脚本 run-proto-parity-s6.sh（路径经 PARITY_PY/CEDAR_REF/PARITY_PG/GO 环境变量可换）。

| 轮 | 配置 | 用例 | 结果 |
|---|---|---|---|
| A 默认 | 无配置行（黑名单代码默认 2 条） | s6-cases.json 52 | PASS |
| B 生产规则 | player_login_blacklist = 生产 4 条 | s6-cases-prod.json 6 | PASS |
| C 空名单 | player_login_blacklist = [] | s6-cases-empty.json 2 | PASS |
| D 坏 JSON | player_login_blacklist = 坏 JSON | s6-cases-badjson.json 1 | PASS |
| W 坏条目 | 混合坏条目 coerce | s6-cases-mixed.json 3 | PASS |
| E 设备上限 | device_limit_per_user / auto_evict 组合 | s6-cases-devices.json 5 | PASS |
| F 失败锁定 | login_lockout_* 低阈值组合 | s6-cases-lockout.json 5 | PASS |
| G 限流 | 锁定停用、纯限流桶 | s6-cases-ratelimit.json 3 | PASS |

合计 77/77 PASS。A 轮覆盖：成功/别名/子账号/staff/双密码字段/错密/禁用/黑名单默认 2 条＋exclude 豁免＋UA 命中＋X-Emby-Client 命中、畸形 body 21 例、令牌校验矩阵（有效/过期/吊销/api_key/JWT/X-MediaBrowser-Token 回落）、重登不顶旧令牌、GET 登录路径、XFF 落日志、跨实现互验（旧签→新验、新签→旧验，xverify）。首跑 A 轮 51/52，唯一失败即上文 uvicorn 改写模型，修正后全轮 77/77 复跑通过。

未决（沿原施工记录）：原对拍曾观察到并发登录裸 500、查清为共享夹具 PG 连接饱和伪影（max_connections=100 与另一租户基准进程共用）；本次未做并发登录压测，建议灰度前以隔离 PG 复核并发登录。

### 17.3 基准

本机（1.5 核/6G）与原 muse（8 核）环境差异过大、数字不可比，本批未复测。原成品在 muse 的参考值登记在案：登录 p50 Python 265.3ms → Go 236.4ms；/Users/Me p50 8.1ms → 0.4ms；并发 100 档 79 → 1086 rps；RSS 144MB → 39MB。后续在正式对拍机上按 run-proto-bench 同口径补测。

### 17.4 强化（§8：校验收敛＋热路径缓存）

- 全保真校验收敛为唯一实现：S1–S5 桥与 S6 登录面共用 readapi 的 get_emby_user 全保真口径（候选顺序/两段式/节流写/JWT 接触点），横切只许一套——S1–S5 既有桥口径的近似（小写化解析、单段校验）在本批一并消除，回归由全量单测＋本批对拍（令牌矩阵/JWT/xverify）覆盖。
- 令牌校验 5 秒正结论缓存：热路径每令牌 5 秒至多一次 DB 往返（上限 10000 条、满清防膨胀），代价是吊销/停用可见延迟上界 5 秒（DV-33 写明上限）。
- 限流/锁定/黑名单均进程内或直查口径与 Python 同构（单例语义、配置直查），不引入外部依赖；登录日志/令牌/设备写路径保持单事务边界（register_device 行锁 FOR UPDATE 与 Python lock_user_row 同口径）。

### 17.5 偏差登记（续 DV 序列）

- **DV-32**：登录限流不按 §8 换令牌桶。滑动窗口逐字复刻 Python（放行集合、Retry-After 按最老条目算）；换桶会改变放行集合与 Retry-After 数值、撞 §6.2 逐字全等硬门。处置：接受，逐字复刻为准。
- **DV-33**：令牌校验 5 秒正结论缓存 → 吊销/停用/过期推进的可见延迟上界 5 秒（Python 侧每请求查库、无此延迟）。写路径（rotate/吊销）成功后按成功腿 digest 刷新快照，但跨进程/外部直改库的吊销仍受 5 秒上界约束。处置：登记，灰度观察后定是否保留。
- **DV-34**：登录 body 的 UTF-16/32 编码 JSON 不处理：CPython json.loads 对 bytes 会按 BOM 探测 UTF-16/32 解码，Go 侧只剥 UTF-8 BOM；UTF-16/32 体在 Go 侧走非法 UTF-8/语法错分支（400/422），偏移与消息可能与 Python 不同。UTF-8 BOM 已对齐。处置：登记，真实客户端不发此形态。
- **DV-35**：登录日志 region 恒 NULL：geoip 解析未移植（与 S4 的 DV-17 同源）；Python 未配 geoip 时同样为空，配了 geoip 的生产环境两边日志 region 会不同（仅日志列，不影响登录裁决与防共享判定——后者 cityOf 同样未移植、S4 已登记）。处置：登记，随 DV-17 一并在接灰度前核生产 geoip 配置。
- **DV-36**：uvicorn 信任集建模边界：Go 按 CLI 默认 forwarded-allow-ips = "127.0.0.1" 建模改写；生产 main.py 经 domain_guard.uvicorn_proxy_kwargs 构造（兜底 "127.0.0.1,::1"）——对端为 ::1 时两边改写结果可能不同。生产链对端是 web 容器 IP（不触发改写、cedar 口径直接取 XFF 首项），不影响生产；夹具/直连回环场景以 CLI 默认对齐。处置：登记。

### 17.6 质量门

- go build ./...、go vet ./... 通过；go test ./... 全量 37 包 ok、0 失败；go test -race ./internal/proto/ ./internal/readapi/ 通过；gofmt 改动面干净（2026-12-01 本机定稿复跑，官方 Go 1.27.1）。
- 新增单测：readapi password 向量 22 条；proto s6 纯逻辑 9 个测试函数（滑动窗口/窗口过期、锁定双维度与键归一、黑名单 coerce 与匹配、body 全形状与 CPython 偏移、凭据提取折叠、429/403 字面体）；S4 TestProxyClientHost 期望按 uvicorn 真算法修正 1 处。
- S6 对拍定稿复跑：八轮 77/77（单次全量，见 17.2）。
- 工具链注记：本机既有 ~/workspace/tools/go 的源码树损坏（src/internal/abi 混入官方 1.27.1 没有的 4 个 map_* 文件、任何编译报 redeclaration），本批改用从 dl.google.com 下载的官方 go1.27.1（~/workspace/tools/go1.27.1）完成全部构建/测试/对拍。
- 本批只出草稿 PR，不接生产灰度（切换等 parent 按步序安排）。

## 18. 第 5 步 S7 实现记录（2026-12-01，流面收口：视频流全链＋字幕＋File/Download）

第 5 步最后一片。施工在本机完成（worktree + 官方 Go 1.27.1），对拍环境在本机（便携 PG/Redis，见 18.2）。本片只出草稿 PR 的料，不接生产灰度。

### 18.1 实现

覆盖端点（/emby 前缀与裸路径双注册，GET 形）：

- 视频流：`/Videos/{id}/stream`（大写主路由）、显式后缀组 `stream.{mkv|mp4|strm|avi|mov|ts|m2ts|webm|flv|wmv|mpeg}`（仅 /emby 系，大小写各一份）、通用 `stream.{container}`、裸流 `/videos/{id}/stream`（容器未知 404）、HLS 全捕获 `/Videos|videos/{id}/{transcode_path:path}`（`stream.` 前缀委派主流、其余先鉴权后 404「服务端转码已移除，请使用直连播放」）。
- 字幕：`{media_source_id}/Subtitles/{idx}/Stream.{fmt}`、`subtitles/{idx}/Stream.{fmt}` 及各自 `{start_ticks}` 变体共 8 形态（ticks 被忽略、投完整字幕）。
- `/Items/{id}/File`、`/Items/{id}/Download`；外加 §2A 未列的 mangled 播放地址修复路由 `/emby{scheme}://{embedded}`（嵌回主机在已签发名单内才 302 还原）。

实现文件（internal/proto/s7*.go、internal/workers/redismini_s7.go；relay 仅加 OnFinalURL 捕获钩子供描述符落存）：

- `s7_stream.go`：video_stream 全链逐序移植——fastpath 续段（描述符＋sign/grant 复核）→ 付费墙 → 资格门（403 先记 gate_reject）→ path_auth → referer → stream_limits → 源健康 → 变体解析（mismatch 404／未知 404／不可用 409）→ Drive 选路与交付计划腿 → 转存门禁段（配额探测/改道/409 族）→ shared_quota_pace → 显式变体（byos direct/relay、usercopy relay）→ byos:// 路径中继 → 共享 Drive 中继（QuotaPageError 处置、502/403 换线）→ 挂载直读 → fast302（exists 复核＋副本对账）→ _play_target 回落＋变体不变量 → url/local 出流。流量门两口径分开：egress 替换按归属用户、起播拦截按请求用户本人。
- `s7_target.go`：mounts 解析面全移植（能力门、解析缓存与 .strm 剥/挂 Bearer、身份锚、playback_security 三校验、local/rclone/drive 提供者、mount_serving 直读、cdn.cache_control_for）。
- `s7_serve.go`：serve_file（手工 Range 口径：`bytes=(\d*)-(\d*)` match 取首段、50MiB 默认窗、同文件 3 路租约、FUSE 去 Content-Length）与 Starlette 1.10 FileResponse 全语义（md5 ETag、多段合并 multipart、If-Range、400/416 纯文本形）；中继出口进程内直调 relay.Relay（见 18.4）＋ egress 403 替换与分腿计量。
- `s7_subtitles.go`：render_subtitle 全移植（decode_text 编码链、srt/vtt/ass 转换、外挂三来源序、内封 ffmpeg 抽取＋缓存、PGS 415）；只过付费墙第一层（DV-2 口径保留，G 轮矩阵单独验）。
- `s7_gates.go`：check_referer（直查配置行）、path_auth 三层、stream_limits（表优先 60 秒缓存＋Redis Lua 租约、fail-open）、shared_quota_pace（Redis/内存双实现同序）、play_start/watch/traffic 三计量面（异步批量落库与 Python 同节拍）。
- `s7_drive.go`/`s7_oauth.go`/`s7_transfer2.go`：exists 双层缓存＋rapid-retry、drive_oauth 令牌面（解封/刷新/落态）、ensure_user_copy_public（DV-24 收口，见 18.5）、quota signal/decision、stream-resolve 描述符存取、download_allowed。

对拍抓到的真实口径（与施工前调研笔记有出入、以实证为准）：

- **media_type 只认原始 container 列**（api.py:7740 `video/{item.container}` 或 `video/mp4`）；扩展名推导只用于裸流后缀判定，不进 media_type（A10 实测：无 container 的 mkv 文件 Python 回 video/mp4）。
- **File/Download 的 302 是裸 RedirectResponse**：不带 video_stream 直链出口的 DIRECT_REDIRECT_HEADERS（A28 实测 Python 无 Cache-Control 头）。
- **Starlette FileResponse 的 400/416 是独立 PlainTextResponse**：不带 FileResponse 的 stat 头（ETag/Last-Modified/Accept-Ranges/Content-Disposition 全无，A23 实测）。
- **download_allowed 的全局开关 Python 直查 DB 无缓存**（subscriptions._config_value）；Go 若走 readapi 60 秒配置缓存会漏检刚改的开关——本片改为直查（A26 实测抓出）。
- **_play_target 自带 resolve 事件**：无 user_id；错误 kind 三分（auth/mount_unavailable/resolve_error）；成功时 mount_relay/local_file 变体按变体名记 method。video_stream/File/Download 共用此收口（D/E 轮事件面实测）。
- **REDIS_ENABLED=true 是 cedar 的 Redis 总闸**（database.py，缺省关）：夹具不开则 Python 侧 get_redis() 恒 None——stream_limits fail-open、pace 走内存、CacheManager 走内存回退，与生产口径不符；S7 运行脚本对 Python 进程显式开启（C 轮首跑抓出）。
- **HLS 是 {transcode_path:path} 全捕获**：字幕形态不合的路径在 FastAPI 里是「路由未命中」落 HLS（先鉴权后转码 404），Go 侧字幕分发失败同口径回落、并以 {transcode_path...} 多段通配等价实现全捕获（G16/A34 实测）。
- 夹具工程两条：种子媒体文件只写一次（mtime 派生 ETag/Last-Modified，重写即假阳性）；流量面是 30 秒批落库＋跨例 pending 串扰面，只在自成一轮的 snap_traffic 用例里比（T 轮）。

### 18.2 对拍

环境：便携 PostgreSQL 16.15（deb 解包、用户命名空间 nobody 运行，127.0.0.1:54399/proto_parity＋pg_trgm）、便携 Redis 7.0.15（16399）、venv（cedar backend/requirements，FastAPI 0.165.0/Starlette 1.10.0）、CEDAR_REF = cedar-stack GitHub main 克隆（ac17feb9）。假上游 harness/fake_upstream.py（rcd 形态：单 Range 206/416、重定向链、.strm 侧车、确定性字节 s7_media）。驱动 harness/s7_parity.py：逐例进程内重跑 s7_seed 回基线＋用例 config/sql/redis 覆盖 → 同请求序打旧/新 → 比对状态码＋关键头子集（Content-Type/Range/Accept-Ranges/Length/ETag/Last-Modified/Cache-Control/Disposition/Location/X-Error-Code/X-Accel-Buffering；Retry-After ±2s；multipart boundary 归一化）＋体（JSON 深比/字节比）＋六面终态快照（play_start 事件、play_access 事件、watch 活动、流量日账、转存变体、转存工单；时间戳/毫秒列剔除，detail JSON 解析后深比）。轮间重启双服务。一键脚本 run-proto-parity-s7.sh。

| 轮 | 范围 | 用例 | 结果 |
|---|---|---|---|
| A | 本地 serve_file Range 矩阵＋File/Download＋基础门禁＋HLS | s7-cases.json 33 | PASS |
| B | referer 白名单＋path_auth 三层 | s7-cases-gates.json 7 | PASS |
| C | stream_limits 目录租约（1 路上限＋异设备拒绝） | s7-cases-limits.json 2 | PASS |
| D | 挂载中继（全量/区间/后缀/超界/上游 404/直读/strm/停用挂载） | s7-cases-relay.json 10 | PASS |
| E | Drive 确定性子集（direct 关：凭据 503/变体形/byos/usercopy/转存中） | s7-cases-drive.json 9 | PASS |
| F | Drive（direct 开：fast302 exists 503/显式中继/byos 直链公开失败） | s7-cases-direct.json 4 | PASS |
| G | 字幕（格式×目标 fmt 矩阵/GBK/内封抽取/PGS/别名/ticks/DV-2 格） | s7-cases-subs.json 16 | PASS |
| H | 源健康隐藏（LIBRARY_SOURCE_HEALTH_ENABLED=1） | s7-cases-health.json 2 | PASS |
| I | fastpath 描述符续段（植入 drive_final：命中/sign 拒/无 grant） | s7-cases-fastpath.json 3 | PASS |
| T | 流量计量面（erin 非起播区间字节落账） | s7-cases-traffic.json 1 | PASS |

合计 87/87 PASS（定稿单次全量复跑）。A 轮首跑 11/33，失败全为实证口径差（见 18.1 实证清单）与夹具伪影（mtime/配置残留/流量串扰），逐项修正后全轮通过；其间另抓到两个 Go 真 bug：buildProvider 的 derived 自引用设在值副本上（strm 读文本恒 404）、downloadAllowed 误走缓存（均已修并由对应用例钉住）。

回归抽查（同夹具）：S6 A 轮 52/52、S5 A 轮 28/28（S5 脚本为 muse 时代硬编码路径，本机以路径适配副本运行，仅环境适配、未改仓库脚本）。

未覆盖（夹具无真 Google/115/139，代码逐字移植、登记 DV-38/DV-39）：Drive 中继字节成功路、fast302 的 302 成功路、usercopy 公开授权成功路、115/139 活解析路；DV-2 的「过第一层、不过第二层」深格以 dave 字幕 200＋bob 403 覆盖可构造面，资格门专属拒绝态（play_sign/grant 组合）在夹具内不可构造，未逐格验。

### 18.3 基准

本机夹具（1.5 核，假 rcd 本地字节源；热身 20＋采样 200，TTFB 中位/P90，run-proto-bench-s7.sh / harness/bench_s7.py）：

| 用例 | Python TTFB 中位 | Go TTFB 中位 | Go P90 |
|---|---|---|---|
| local-range（本地区间读） | 41.1ms | 1.5ms | 2.4ms |
| relay-range（挂载区间读） | 79.9ms | 48.9ms | 501ms |
| relay-start（bytes=0- 起播） | 114.9ms | 503ms | 510ms |
| relay-full（bytes=0- 读满） | 107.3ms | 505ms | 519ms |

异常定位（A/B 实证）：relay 开区间慢的全部增量来自第 1 步中继的起播合并等待（AwaitSegments）——同环境以 RELAY_HOT_CACHE_STARTUP_WAIT_MS=0 复测：relay-range 47.0ms（P90 58.6ms）、relay-start 86.4ms、relay-full 86.1ms，Go 四项全快于 Python 链。夹具文件 1.5MB 的尾段（第 1 段、非整段）在等待判定里恒呈「在途→缺口」形态，每次开区间起播吃满 400ms 宽限才 fail-open 透传；该等待是第 1 步已上线机制（生产实测冷门 2160p 起播总时长 5.03s、热态 0.66s，PR #40），本片不改中继内部。§7 判据锚点是第 1 步生产基线：S7 未动中继本体、且把编排→中继的调用改成进程内直调（灰度拓扑下省一跳内网转发），不劣于基线；尾段落盘/等待形态建议第 1 步侧另行复核（见回传未决项）。

### 18.4 强化（§8：流编排与中继同进程化）

- proto 进程内持有 relay.Relay 实例：挂载腿/Drive 腿字节由编排层直调 ServeMount/ServeDrive，不再经内网 HTTP 转发到独立中继进程；热缓存、起播取数、SA failover 全部复用第 1 步同一实现，横切只许一套。
- 量化：同夹具同请求，编排＋出流全程单进程——local-range TTFB 41.1→1.5ms；relay-range（等待关口径）79.9→47.0ms；等待开的默认口径见 18.3（增量属中继既有等待机制、非同进程化引入）。
- 本片新增面遵循 Go 最佳实践口径：请求 context 全程透传（抽取 900 秒超时、刷新 30 秒超时等各自有界）、事件/计量走有界 channel＋单 flusher goroutine（满丢弃、不阻塞起播）、note 类钩子 panic recover 隔离、Redis 操作每次有界连接；未引入重型框架。

### 18.5 偏差登记（续 DV 序列）

- **DV-37**：HEAD 语义框架级偏差（S1 起既有、S7 对拍发现）：Starlette 1.10 的 FastAPI GET 路由对 HEAD 回 405（不再自动补 HEAD），Go 侧 getOnly 含 HEAD 回 200——全部切片共有，非 S7 引入。本片按既有 Go 口径保留、A 轮 HEAD 用例撤下。处置：登记，待 parent 定是否全片统一改 405（改 getOnly 影响 S1–S6 既有行为，须全片回归）。**收口（2026-12-02）**：parent 裁定 R-1 全仓统一 Python 口径（405）；biz 侧已于第 6 步 S1 落地，proto 侧由灰度前置对齐小 PR 落地（getOnly 与五处显式方法集去 HEAD＋对拍 X 轮 18 例），取证与逐族结论见 business-spec §10 DV-37 行；readapi 残面另登记 DV-85。**DV-85 已于 2026-12-02 对齐收口**（readapi 方法闸去 HEAD＋emitImage 删三处 HEAD 处理，/api/health 运维面不动），详见 business-spec §10 DV-85 行。
- **DV-38**：Drive 活路径夹具不可达：中继字节成功路、fast302 的 302 成功路、exists 实查成功路均需真 Google，夹具内只能对到状态码＋确定性文案（如「媒体来源暂不可用：无可用 Drive 凭据」）；_ensure_drive_file_playable 的其余失败文案后缀是底层 httpx 异常原文、跨机不可复现，不做逐字对拍。处置：登记，代码逐字移植，接灰度时以生产同口径复验。
- **DV-39**：115/139 活解析未移植：Pan115Client 活 API（目录步行＋pickcode＋直链）与 139 sidecar 换链在 Go 侧回响亮 MountError（不静默当空库）；连带 115 媒体库绑定账号一档与「旧明文行顺带密封」写副作用未移植。生产现行无 115/139 挂载（已下线）。处置：登记，随第 6 步凭据/工人面一并定。
- **DV-40**：drive_oauth 刷新失败的收回分享两钩子（revoke_user_copy_sharing / mark_share_revoke_pending）未移植：Go 侧只落绑定/凭据状态本身。处置：登记，第 6 步补。
- **DV-41**：playback_risk 的 redirect_302 计数器未移植（302 出口的流量 plays 记次已落 traffic 面，两边 T/A 轮一致）；该计数器只入风险统计、无响应面影响。处置：登记。
- **DV-42**：MIME 推断口径差：FileResponse 的 Content-Type 与字幕 MIME 在 Python 侧走 mimetypes 平台表，Go 侧用 mime.TypeByExtension＋固定表对齐常用媒体/字幕类型（夹具覆盖形态全等）；冷门扩展名两边可能不同。处置：登记，灰度期如遇冷门容器再补表。
- **DV-24 收口**：ensure_user_copy_public 已在 S7 落地（mountcreds 解封＋本人令牌＋Drive permissions API 直调＋缓存回核），DV-24 关闭；失败路已对拍（F04：公开授权未完成 503 定式文案），成功路夹具不可达（DV-38）。
- **DV-18 复核**：stream_limits.release（Stopped 提前释放）仍未移植——释放点在会话/Stopped 面、不在 S7 路由集内；租约靠 TTL 收敛的口径不变，C 轮租约占/拒/刷新已验。
- **DV-25/DV-26 状态**：maybe_run_play_inline 沿 S5 口径（不当场执行、夹具以 play_inline_transfer_enabled=false 对齐，E09 已验等流＋409）；transfer 深格（failed 重触发预算/waiver 用尽/done 重建等）仍未逐格对拍，留第 6 步账目对拍。

### 18.6 质量门

- go build ./...、go vet ./... 通过；go test ./... 全量通过、0 失败；go test -race ./internal/proto/ ./internal/relay/ ./internal/workers/ 通过；gofmt 本片改动面干净（基线既有的 s5_transfer.go 等未格式化文件非本片引入、未动）。
- S7 对拍定稿复跑：十轮 87/87；回归抽查 S6 A 52/52、S5 A 28/28。
- 本片只出草稿 PR，不接生产灰度（切换等 parent 按步序安排）。
