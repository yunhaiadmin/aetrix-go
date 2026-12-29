# 第 2 步规格：图片与只读高频接口（readapi-spec）

> 状态：实现依据（第 2 步前半段）。来源：cedar-stack `47fc5cb4`（#586 合并后 main tip）的
> `backend/emby_server/api.py`、`media_routes.py`、`image_routes.py`、`image_store.py`、
> `backend/library_scope.py`、`backend/emby_server/{auth,identity_gate,soft_delete,dedup,search,facets,query_params,fastjson,public_url,playback_gate,play_sign,media_segments,title_beautify,filename_meta,subtitles}.py`、
> `backend/{subscriptions,teams,sub_accounts,realms,ratelimit}.py`、`user_frontend/src/api/emby.ts`。
> 体例同 `relay-spec.md`：与 Python 不一致即 bug，判定清单见 §15。
> 本步只做**读**：不部署、不灰度（后半段另行派工）、不带任何写路径（写副作用偏差见 §14）。

## 1. 范围：高频面清单（由前端 `embyApi` 调用面 + 路由表实测圈定）

用户端前端 `user_frontend/src/api/emby.ts` 的全部读调用都走 EA 面 Emby 协议端点
（`GET /emby/...`，双注册裸路径 `/Users/...`、`/Items/...` 同处理）。本步核心清单：

| # | 端点（均含 `/emby` 前缀与裸路径双注册） | Python 锚点 |
|---|---|---|
| 1 | `GET /Users/{uid}/Views`（含 `/emby/Users/{uid}/Views`） | api.py `user_views` |
| 2 | `GET /Users/{uid}/Items`、`/Items` | api.py `get_items`/`_query_items` |
| 3 | `GET /Items/{id}`、`/Users/{uid}/Items/{id}` | api.py `get_item_detail` |
| 4 | `GET /Shows/{id}/Seasons` | api.py `get_seasons` |
| 5 | `GET /Shows/{id}/Episodes` | api.py `get_episodes` |
| 6 | `GET /Users/{uid}/Items/Resume` | api.py `get_resume_items` |
| 7 | `GET /Users/{uid}/Items/Latest`（**裸数组**） | api.py `get_latest_items` |
| 8 | `GET /Shows/NextUp` | api.py `get_next_up` |
| 9 | `GET /Users/{uid}/FavoriteItems` | api.py `get_favorite_items` |
| 10 | `GET /Users/{uid}/PlayedItems`（同族顺带） | api.py `get_played_items` |
| 11 | `GET /Items/Filters`、`/Items/Filters2` | api.py `get_filters` |
| 12 | `GET /Items/Counts`（同族顺带） | api.py `get_counts` |
| 13 | `GET /Items/Intros`（恒空集，同族顺带） | api.py `get_item_intros` |
| 14 | `GET /Items/{id}/Images/{type}`、`/Items/{id}/Images/{type}/{index}` | media_routes.py `item_image` + image_routes 条件请求包装 |
| 15 | `GET /Persons/{name}/Images/{type}` | media_routes.py `person_image` |

清单外（明确不做，理由）：
- `portal.py` 的 `/api/user/emby/*`（server/resume/favorites/people/calendar/stats 等站内聚合面）：
  属站内门户口径、非 Emby 协议高频面，本步不做，后续步骤按需。
- `api/media_library.py` 的 L1/L5/L6/L9 新口：生产开关默认关（关时 404），不做。
- `GET /Shows/{id}/MissingEpisodes`：依赖 TMDB 缺集现算（含缓存写），非纯读组装，不做。
- 全部写端点（进度上报、收藏、播放取流、字幕下发等）：不在本步。

入口形态：**独立服务 `cmd/readapi`**（与 `cmd/relay` 同形态），路由同时注册 `/emby/...` 与裸路径；
健康端点 `/api/health` 与既有服务同口径。只连同一 PostgreSQL（只读查询）与图片目录（只读＋
内容寻址缓存变体落盘，见 §11 注）。

## 2. 响应序列化总则

- JSON 端点（§1 的 2/3/4/5/6/8/13）走 Python `json_route`＝orjson：UTF-8 不转义、紧凑分隔符、
  浮点最短表示、`NaN→null`。Go 侧以 `encoding/json` 且 `SetEscapeHTML(false)` 输出，语义比对为准
  （浮点 `0.0` 与 `0` 语义相等）。其余端点走 FastAPI 默认 JSONResponse，形状相同。
- 错误形状恒为 `{"detail": "..."}`，状态码与文案逐字对齐（各节注明）。
- 未知路径 404 `{"detail":"Not Found"}`；方法不符 405（FastAPI 口径，Go 侧 net/http 需自备）。

## 3. 参数钳制（query_params.py）

- `qint`：缺失/空串/非整数 → default；整数钳制 `[lo, hi]`（下界缺省不钳、上界缺省不钳）。
- `qlimit(q, default, hi=200)`＝`qint("Limit", default, 1, hi)`；`qstart`＝`qint("StartIndex", 0, 0, 100000)`。
- 各端点：Items `qlimit(default=100, hi=500)`；Resume `qlimit(12)`；Latest `qlimit(16)`；
  NextUp `qlimit(20)`；Seasons/Episodes/Favorites/Played `qlimit(100)`（hi=200）＋qstart。
- 真值解析：`EnableTotalRecordCount` 等按小写 ∈ {false,0,no,off} 为假、缺失为真（Items 的
  `EnableTotalRecordCount` 缺省真；`IsPlayed` 单参为 Filters 并入项，见 §7）。

## 4. 令牌校验（auth.py，与现行逐字一致；不自立第二套）

候选令牌按序尝试，**首个命中可用令牌行者胜**（`get_emby_user` 的 Bearer 优先＋`resolve_token` 回退链的净效果）：
1. `Authorization: Bearer <t>`（scheme 大小写不敏感）；
2. `X-Emby-Token` 头，其次 `X-MediaBrowser-Token` 头；
3. `X-Emby-Authorization` 头里 `Token="..."` 字段（逗号分段、首段剥 `MediaBrowser ` 前缀、键大小写不敏感、值去成对引号）；
4. `api_key` 查询参数。

令牌行查 `emby_api_tokens`：`token = sha256_hex(原文)`、`is_revoked = false`、
`play_sign.token_is_usable`（未吊销且 `expires_at` 为空或 > 当前时刻；时刻口径＝进程本地墙钟，与 Python `datetime.now()` 一致）；
用户（`web_users`）须存在且 `is_active`。全败 → 401 `{"detail":"Invalid access token"}`。
JWT 回退已于 2026-10-25 删除，只认 Emby 令牌。
图片专用 `optional_emby_user`：**完全无凭据 → 匿名（user=None）**；带了凭据但无效 → 401 不降级；有效 → 同上。
路径参数 `{user_id}` **不校验归属**（Views/Items 等按路径 uid 不做属主校验，以代码为准）。

## 5. 可见范围（library_scope.py）

配置键（`system_configs`，60 秒热读）：`library_scope_default_enabled`（默认 `"0"`）、
`library_scope_default_libraries`（默认 `"[]"`）、`library_scope_user_overrides`（默认 `"{}"`）。
`effective_ids(user)`：
- user 为 None → None（不过滤）；`is_staff` → None；
- 用户覆盖：JSON 对象 `{uid: {"enabled": bool(缺省 true), "libraries": [ids]}}`，enabled 且
  解析（只保留仍存在的库 id、保序、上限 500）后非空 → 该集合；
- 否则默认策略 enabled（`"1"/"true"/"yes"/"on"` 不分大小写、去空白）且解析非空 → 该集合；
- 否则 None。
`effective_ids_safe`：读失败 fail-closed 返回**空集**（staff 仍 None）。列表/详情/图片均以 safe 口径。
`library_publicly_visible(library_id)`（匿名图片门用）：id 空/异常 → False；默认策略 enabled 且名单非空
且不含该库 → False；任一 enabled 用户覆盖解析非空且不含该库 → False；否则 True。

## 6. 横切过滤口径

- **软删**：env `MEDIA_SOFT_DELETE` 默认开；开时条目查询滤 `deleted_at IS NULL`（ORM 钩子只作用于
  最外层 FROM，Python 在 JOIN/子查询处显式补条件——Go 按各端点实际口径逐处显式加，见各节）。
- **身份门**（identity_gate.py，案 A）：三开关 env 启动读一次：`IDENTITY_SHELF_GATE`（默认 1）、
  `IDENTITY_SHELF_PHASE2_ENABLED`（默认 1，须与总门同开）、`IDENTITY_SHELF_PHASE3_ENABLED`（默认 1，同上），
  值钳 [0,1]、非法回默认。`identity_clause` 已物化为只读 `emby_items.has_identity` 列：
  `(item_type IN (movie,series,season,episode) AND has_identity IS TRUE) OR item_type NOT IN 四类`
  （NULL 按未通过）。
- **案 A 挂载条件**（Items）：身份门仅在**无 Ids、无 SearchTerm、无 AnyProviderId 命中**时挂载
  （搜索宽、直达放行）；Resume/Favorites/Played 用 phase2 口径；Latest/Views 计数用总门口径（见各节）。

## 7. Items 列表（get_items/_query_items）

路由四注册：`/emby/Users/{uid}/Items`、`/Users/{uid}/Items`、`/emby/Items`、`/Items`（json_route）。
响应恒 `{Items: [...], TotalRecordCount: N, StartIndex: start}`；仅当 `EnableTotalRecordCount` 为假时
多带 `HasMore: bool` 且 TotalRecordCount 回本页条数。

参数与过滤（顺序即 Python 口径）：
- 基底：`is_hidden = false`、软删过滤。
- `Ids`（可重复参数＋逗号分隔，guid IN）：给定时**跳过**身份门与合并过滤。
- 无 Ids 时滤 episode 的 `merged_into_id IS NULL`（movie/series 合并行不滤、走去重层）。
- `ParentId`：
  - 命中 series 条目 → `(series_id IN 同去重键全部 series id OR id IN 同集)`（find_duplicate_ids，§10）；
  - 命中 season 条目 → `(parent_id = 季 OR id = 季)`；
  - 命中 Library（emby_libraries.guid）→ allowed 外 404 `{"detail":"Not found"}`；
    虚拟库：总开关 `ENABLE_VIRTUAL_LIBRARIES`（默认开）关或库停用 → 404；成员条件 platform
    （facets 就绪走 ItemFacet 条件，否则 `platforms ILIKE '%<platform>%'`；platform 空 → 空集）；
    动态库：总开关 `ENABLE_DYNAMIC_LIBRARIES`（默认开）关或停用 → 404；成员＝
    `emby_dynamic_library_items` 当前代（MAX(generation)）join，未给 SortBy 时按 `(rank, id)` 排序；
    普通库：`library_id = 库`，未显式类型时只 movie/series；
  - 未命中条目/库 → 合成 Id 还原（§7.1），再否则 `guid = ParentId`。
- 无 ParentId 且非 Recursive 且未显式类型 → 只 movie/series；搜索且无 ParentId 且未显式类型 → 只 movie/series。
- 可见范围恒挂（allowed 非 None 时 `library_id IN allowed`）。
- 类型：`IncludeItemTypes`/`ExcludeItemTypes`（逗号，Emby 名映射 movie/series/season/episode，其余忽略）。
- 搜索 `SearchTerm`（去空白后非空）：预筛变体（原样、繁→简、简→繁（zhconv 口径）、strip_noise 核心词
  同三形、纯 ASCII 字母（含空格）追加去空格小写拼音变体；去重截 6）对
  `name/original_title/sort_name/aliases/pinyin_full/pinyin_initials` 六列 `ILIKE '%v%'` OR。
- 分类筛选 Genres/Tags（`|` 分隔）/Years（逗号）/OfficialRatings（逗号）：facets 就绪
  （`system_configs.item_facets_backfill_max_id` ≥ MAX(emby_items.id)）走 ItemFacet 全等/包含
  （大小写不敏感）条件、无命中即空结果；未就绪回退文本列 `ILIKE '%name%'` OR（Years/Ratings 走专列）。
  `GenreIds/StudioIds/Years` 参数可为合成 Id（§7.1 还原为名字后同上）。
- `AnyProviderIdEquals`（`Tmdb.x,Imdb.y`，只认 tmdb/imdb 专列；episode 经命中 series 的 series_id 继承）；
  `HasAnyProviderId=true` → tmdb 或 imdb 非空。
- `Filters`（逗号）＋单参 `IsFavorite` 并入：IsFavorite/IsPlayed/IsUnplayed/IsResumable 需
  LEFT JOIN `emby_user_media_data`（本用户）：IsPlayed `played IS TRUE`；IsUnplayed `played IS NOT TRUE`；
  IsResumable `playback_position_ticks > 0`；IsFavorite `is_favorite IS TRUE`。
- `Fields` 含 MediaSources/MediaStreams 时，分页后逐条按详情面同口径补 MediaSources（仅 movie/episode）。

### 7.1 合成 Id（_synthetic_lookup）
`md5("{kind}:{name}")`（kind ∈ genre/studio/year），名字来源：facets `kind_values`（该 kind 全部值）
或文本列/ production_year distinct。命中 → 还原为对应名字筛选（genre→Genres、studio→Studios、
year→Years）；未命中 → None（ParentId 走 guid 兜底；参数位则该参数不产生筛选）。

### 7.2 排序
`SortBy`（逗号多键，同一 `SortOrder` 只取首段判 desc，缺省 Ascending）键映射：
SortName→`sort_name`、Name→`name`、DateCreated→`date_added`、ProductionYear→`production_year`、
PremiereDate→`premiere_date`、CommunityRating→`community_rating`、
DateLastContentAdded→`COALESCE(last_content_added_at, (SELECT MAX(child.date_added) FROM emby_items child WHERE child.series_id = emby_items.id AND child.deleted_at IS NULL), date_added)`、
DatePlayed→UMD `last_played_at`、PlayCount→UMD `play_count`（后两者 NULL 排首：asc 时 `col IS NULL` 先行、
desc 时 `col IS NULL` 后行——PG 默认 NULLS 语义与 SQLAlchemy 一致）、Random→§7.4。
未知键丢弃；全丢回 `sort_name ASC`。非搜索非随机时末尾恒加 `id ASC` 决胜（PG 的 NULL 排序、
字符串排序按数据库 collation，与 Python 同库同结果）。

### 7.3 去重（列表口径，dedup.py + api.py）
分页前对候选全集求 keep 集（语义基准 `_dedup_primary_ids` 全量实现；Python 的 dropped 下推/缓存为
性能层、结果等价，Go 直算）：
- `dedup_key`（仅 movie/series）：tmdb（strip 非空）→ `(library_id, type, "tmdb", tmdb)`；
  否则 `(library_id, type, "name", normalize_name(name), year or 0)`；normalize_name 为空 → None（不参与、恒保留）。
  `normalize_name`：NFKC、小写、先剥行尾未闭合年份后缀 `[(（\[【［]\s*(19|20)\d{2}\s*$`、再去全部非字母数字字符。
- episode 键：`("episode", 所属 series 的 dedup_key 或 ("__raw__", series_id or 0), season or 0, episode or 0)`；
  其它类型 `("__raw__", id)`。
- 选主优先级：**有海报（poster_path 或 primary_image_url）＞ 有 tmdb ＞ 有简介 ＞ id 最小**。
- N4-3 门控：`merge_same` 关的库（Library.merge_same is not False 为开；查不到按 (开, 关) 缺省；
  解析失败 fail-open 空集），其**未物理合并行强制保留、已合并行照样剔除**：
  `keep = (keep − merged_off) | unmerged_off`。
- want_total 时 TotalRecordCount = keep 数；否则多探一行定 HasMore。

### 7.4 搜索精排与随机
- 搜索分支：先 COUNT 预筛全命中为 total（**TotalRecordCount 用此数**，注意与精排后条数可不同——
  折叠后 total 再减候选池内折叠数，见下）；coarse 排序（任一变体对 name/original_title/sort_name
  精确 ILIKE 全等 =0 / 前缀 =1 / 其余 =2，次 `sort_name`）取 500 候选；`rank_items` 精排
  （score_item 分层：标题族 name＞original_title＞sort_name 的完全 100/前缀 90/词边界前缀 80/包含 70、
  紧凑形 −2；别名完全 65/包含 55；tags 包含 55（完全走 META 40——以 search.py 元组原值为准）；
  拼音完全 52/前缀 50/包含 45；genres/studios 命中 40；difflib ratio ≥0.72 兜底 25；score ≤0 剔除；
  normalize＝NFKC＋strip_noise＋标点转空格＋繁→简＋压空白＋小写）；
  排序键 `(−score, season or 0, episode or 0, len(name)（Unicode 码点数）, guid)`；
  `deduplicate_search_items` 跨库折叠（键＝dedup_key 去 library_id；先剔 merged 行；
  pick_primary 选主：file_path 有＞海报＞tmdb＞简介＞id，phase3 开时先只在已绑定成员里选；
  组占首次出现位）；total 减候选池内折叠数；分页。
- 随机分支（SortBy 含 Random）：跳过去重。want_total=false → `ORDER BY random()` 取 limit+1 探 HasMore；
  否则 COUNT 后以 `row_number() OVER (ORDER BY id)` 随机抽样＋内存 shuffle。

## 8. DTO（_item_dto，字段逐字对齐）

列表 full=False、详情 full=True。**恒发**：Name（episode 走 title_beautify 美化、余原名）、
SortName（sort_name 或 name 或 ""）、Id=guid、ServerId（env `EMBY_SERVER_ID`，缺省 `aetrix-emby-server`）、
Etag（`md5(guid|name|sort_name|date_added|overview|poster_path|duration_ticks|size)` hex，None→""、datetime→isoformat）、
Type（movie/series/season/episode→Movie/Series/Season/Episode，余回落 "Movie"）、IsFolder（series/season）、
MediaType "Video"、LocationType "FileSystem"、IsHidden False、CanDelete False、
CanDownload/SupportsContentDownloading（§8.3）、SupportsSync False、LockData False、LockedFields []、
Genres（自身 genres 逗号切分（不去空白、去空段），episode 空时继承 series）、GenreItems []、
Tags（逗号切分去空）、Taglines []、Studios（`[{Name, Id}]` 同值）、Countries/Languages（逗号切分去空）、
People（§8.1）、RemoteTrailers []、ExternalUrls（§8.2）、Subviews []、
BackdropImageTags（有 backdrop_path/url 或 episode/season 回退链有图 → ["1"]，回退链口径同 _image_chain）、
ImageTags（同口径 Primary → {"Primary":"1"}）、ImageBlurHashes（自身 poster/backdrop_blur_hash；
episode/season 自身无图的那类按 parent→series 回退）、ProviderIds（专列 tmdb/imdb 优先、
external_ids JSON 补其余，键映射 tmdb→Tmdb、imdb→Imdb、tvdb→Tvdb、tvmaze→TvMaze、douban→Douban、
bangumi→Bangumi、anilist→AniList；episode 缺键从 series 继承）、UserData（§8.4）、
MediaSources（列表恒 []）、PrimaryImageAspectRatio 0.6666667、SyncStatus "Synced"；
series 另发 Status "Continuing"。
**有值才发**：ProductionYear、CommunityRating、OfficialRating、Overview（列表截 300 字、full 全文）、
PremiereDate/DateCreated（_iso：isoformat 后小数秒恰 6 位补 0 成 7 位、无时区补 Z、微秒 0 时无小数部）、
Bitrate、Width、Height、VideoCodec、AudioCodec、OriginalTitle、ChildCount、RecursiveItemCount。
**恒发** RunTimeTicks（duration_ticks→metadata_runtime_ticks→episode 回退 series 的 metadata_runtime_ticks→0）、
Container（container 或 ""）、IsHD（height ≥ 720）。
ChildCount/RecursiveItemCount 仅 series/season：series ChildCount＝季数（可见集 distinct season_number ∪
季行有效季号，两皆空但有集时 0）、RecursiveItemCount＝可见集数；season 两者同为其名下可见集数
（parent_id＝季、merged 空、软删过滤）；0 → 不发。
series 的 UserData.UnplayedItemCount 恒发（含 0）：episode、merged 空、软删过滤、UMD played 非 True 计数。
episode 追加 SeriesId/SeriesName/SeasonId/SeasonName（取 series/parent 行 guid/name，**缺失时键在、值为 null**）、
ParentIndexNumber=season_number、IndexNumber=episode_number（均可 null）；season 追加
SeriesId/SeriesName/IndexNumber=有效季号（§12）。
full 时：MediaSources＝主源 [_media_source]（§8.5，恒在 [0]）＋同组其他有效版本依次追加＋MediaSourceCount
（= len(MediaSources)）；托管行（movie/episode 无 file_path）→ MediaSources []、count 0；可播条目的源都补
DirectPlayUrl/DirectStreamUrl（§8.6，with_sign 由 §8.3 的 sign_allowed 判定）；Chapters（§8.7，取 MediaSources[0].Chapters、空则 []）；
movie/episode 的 Versions（三来源合并去重按 id、按码率降序稳定排序，>1 才发否则 []；来源：
同库同目录同主文件名的 _version_siblings（库 merge_same 关则空）、物理合并 alternate versions、
跨库 _version_group_items；条目本身被合并时先定位主记录）。
**2026-12-22 Go 侧偏差（修正 Emby 原生客户端多版本丢失）**：Python 原先只发 1 条主源、其他版本仅进
非标准字段 Versions，Forward/Rex/Infuse 在详情页与 `Fields=MediaSources` 列表里永远只看到 1 个版本。
现 Go 侧将同组其他有效版本（跳过自身、空 FilePath、用户无权限库；Versions 同口径过滤不泄露）追加为
额外 MediaSource：Id=副本 GUID、Name=`名称 · 版本标签`、流/章节取副本自身、字幕与直链凭据按副本 GUID
签发，口径与 PlaybackInfo 的 copyVersionSources 一致；列表预取 prefetchFull 同步批量预取副本的流与片段（无 N+1）。

### 8.1 People（_people_dto）
`emby_people` 按 (sort_order, id)：`{Name, Id: str(行 id), Role, Type: "Actor"}`，有 image 才加
PrimaryImageTag=str(行 id)；episode/season 自身无演员时回退 series 的演员表。

### 8.2 ExternalUrls（_external_urls）
TMDB（有 tmdb_id：series/season/episode 走 `/tv/`、余 `/movie/`）、IMDb（有 imdb_id）；
Douban：MediaItem 无 douban_id 列故恒走搜索入口分支——无 douban 且 (is_series 或
metadata_source=="douban") 且 name 非空 → `https://search.douban.com/movie/subject_search?search_text={quote(name)}`。

### 8.3 播放/下载授权判定（详情签 URL 用）
- `sign_allowed_for_item`：user_id 空 → False；`has_play_grant` → True；否则 False（binding_required 现行恒 True）。
- `has_play_grant(user)`：`subscriptions.view_grant(user)` 或经 `sub_accounts.effective_user_id`
  （parent_user_id 非空取主账号）解析后 view_grant(主账号)。
- `view_grant`：`has_active_subscription`（user_subscriptions status='active' 且 end_date>now()，
  realm 口径：process realm（进程解析器）优先、否则 active realm（system_configs 活动服），target 非空才 filter）
  或 `teams.play_eligible_team`（本人团长或成员、team.status='active'、plan_expires_at 非空且 >now()）。
- `_download_ok`：SystemConfig `allow_download`（空/缺省→True、"true"→True、余 False）；全局关→False；
  否则 realm 下载策略（realms.download_policy_of：该服 allow_download 可空）非 None 用它、否则 True。

### 8.4 UserData（_user_data_dto）
永不为 null。缺省 `{PlaybackPositionTicks:0, PlayCount:0, Played:false, IsFavorite:false, PlayedPercentage:0.0}`；
有 UMD 行时填 position/play_count/played/is_favorite，PlayedPercentage＝pos>0 且 runtime 有值时
`min(100, max(0, pos/runtime*100))`，last_played_at 有 → LastPlayedDate（_iso）。item_id 非空恒加
ItemId 与 Key（均＝guid）。

### 8.5 MediaSource / MediaStream（_media_source/_stream_dto，整体 _strip_nulls 递归去 None）
MediaSource 恒发：Id=guid、Name、Path（env `EMBY_HIDE_MEDIA_PATH` 默认开 → None 被 strip）、
Protocol "File"、Type "Default"、Container（item.container 优先、否则 file_path 扩展名映射：
.mp4/.m4v→mp4、.mkv→mkv、.avi→avi、.mov→mov、.ts→ts、.m2ts/.mts→m2ts、.webm→webm、.flv→flv、
.wmv→wmv、.mpg/.mpeg→mpeg、.iso→iso）、Size、RunTimeTicks（恒在）、Bitrate（item.bitrate 优先，
否则 size*8*10^7//duration_ticks 推导，无则 strip）、SupportsDirectPlay/DirectStream True、
SupportsTranscoding False、IsRemote False、ReadAtNativeFramerate/IgnoreDts/IgnoreIndex/GenPtsInput/
IsInfiniteStream/UseMostCompatibleTranscodingProfile/RequiresOpening/RequiresClosing False、
SupportsProbing True、HasSegments False、Formats []、MediaAttachments []、RequiredHttpHeaders {}、
DefaultSubtitleStreamIndex（首个文本字幕轨 Index、无则 strip）、MediaStreams（item.streams 按库内序）、
DefaultAudioStreamIndex（IsDefault 音轨优先、否则第一条音轨、无则 strip）、Chapters（§8.7）、
VideoCodec/AudioCodec（item 级有值才发）。
synthesize=True（仅详情面）且无 video/audio 流时用 _synthetic_streams 按文件名解析拼最小轨
（filename_meta 模式表逐字移植：分辨率/编码/来源；Index 从 0/1 起避占用；AspectRatio 按 gcd 约分）。
_stream_dto：Index/Type/Codec/Language/DisplayTitle（display_title 或 language）/Title/IsDefault/
IsForced/IsExternal/Channels/BitRate（video 缺时回退 item.bitrate）；FrameRate/Level 经 _emby_num
转数字（分数串按除法、保留 3 位小数、整数回 int、转不动不发）；video 轨补 Width/Height 与
AspectRatio（gcd 约分，流自带 aspect_ratio 时不覆盖）；subtitle 文本轨（codec ∈
{subrip,srt,ass,ssa,mov_text,webvtt,text,vtt,smi,sami,ttml} 或空、且非图像轨
{hdmv_pgs_subtitle,pgssub,dvd_subtitle,dvdsub,dvb_subtitle,xsub}）给 IsTextSubtitleStream/
SupportsExternalStream True、DeliveryMethod "External"、DeliveryUrl＝
`{base}/emby/Videos/{guid}/{guid}/Subtitles/{index}/Stream.vtt?{auth_qs 或 api_key=...}`。

### 8.6 签名 URL（_signed_local_stream_url，唯一构造点）
`{base}/emby/Videos/{guid}/stream{后缀}?static=true&MediaSourceId={guid}`＋api_key 回显
（仅 Emby 令牌；能被 JWT 解析的凭据返回 ""——本步只读面不签 JWT，出现 JWT 凭据时按 Python
resolve_jwt_user_id 口径判空）＋play_sign 签名串 `&uid=&exp=&sign=`（with_sign 时；
TTL 按片长，复用第 1 步 `internal/playsign`）。后缀白名单：mkv/mp4/avi/mov/ts/m2ts/webm/flv/wmv/mpeg。
base＝public_url.client_base_url：env `EMBY_PUBLIC_URL`（http(s)、去默认端口）优先；否则仅当对端在
TRUSTED_PROXIES/FORWARDED_ALLOW_IPS 名单（或 Cloudflare real_ip 标记）时采信 X-Forwarded-Proto/Host 首段；
否则请求 base（去尾斜杠、去默认端口）。
详情的 auth_qs（_url_auth_qs）：有 api_key → `api_key=...`；否则现签 `uid&exp&sign`（**无条件签**，
不看 sign_allowed；sign_allowed 只管 §8.6 的 with_sign）。

### 8.7 Chapters（media_segments.build_chapters_dto）
chapters_json 解析（坏 JSON→[]）逐条 `{Name（空→"Chapter {i+1}"）, StartPositionTicks, MarkerType:"Chapter"}`；
`media_segments_enabled`（SystemConfig、默认开、读失败回默认开）时加胜出片段：emby_media_segments 按
item_id、跳 is_suppressed、每类型按来源秩 (manual＞fixed＞chapter＞theintrodb＞introdb＞fingerprint)
取最优、按类型序 (intro, recap, outro, preview, commercial) 输出：intro→IntroStart＋（end 非空）IntroEnd、
outro→CreditsStart；最后按 StartPositionTicks 排序。

## 9. Views（user_views）

路由 `/emby/Users/{uid}/Views` 与 `/Users/{uid}/Views`（普通 JSONResponse）。user_id 路径参数不校验归属。
查 `is_enabled` 库；任一库 sort_order 非零时内存排序（已设序在前按 sort_order 升序、未设序（0）在后按 id）；
allowed 外的库不列；虚拟库须总开关＋库开才列；动态库须 `ENABLE_DYNAMIC_LIBRARIES` 才列。
每库 entry：Name、ServerId、Id=guid、Etag＝`md5("{guid}|{name}|{cover_tag}|{child_count}")`、
Type "CollectionFolder"、MediaType "Unknown"、SortName=name、LocationType "FileSystem"、IsFolder True、
CanDelete False、CanDownload（§8.3）、Tags []、ImageTags（有 cover_path → {"Primary": cover_tag}，
cover_tag＝封面文件 mtime 秒、无文件/无路径回 "1"；虚拟/动态无 cover_path 时派生 borrow/fallback →
{"Primary": 派生 tag}、svg → 同；无 → {}）、BackdropImageTags []、ImageBlurHashes {}、
DisplayPreferencesId=guid、UserData（零值＋ItemId/Key=guid）、ChildCount、DateCreated 恒发
（lib.created_at → 库内最早 movie/series 条目 date_added → 固定回退 2020-01-01T00:00:00Z，_iso 输出）；
CollectionType 有值才发（虚拟库恒 "mixed"）；PrimaryImageAspectRatio 有 Primary 图才发
（真实库有 cover_path 时 0.6666667；派生 borrow/fallback 0.6666667、svg 800/450）。
ChildCount：虚拟库 count_virtual_items（platform 空→0；is_hidden 滤、movie/series、身份门开加 clause；
facets 就绪走 ItemFacet platform 条件、否则 platforms ILIKE）；动态库 `int(lib.item_count or 0)`；
其余 _library_item_count：身份门开 → 实时计数（count_visible＋identity_clause＋merged 空、只 movie/series）；
关 → lib.item_count 非空用它、否则 count_visible 同口径（merged 空）。
（Python 的 list_projection 投影路径为性能层，结果等价，Go 按现算实现。）
响应 `{Items: [...], TotalRecordCount: len, StartIndex: 0}`。

## 10. find_duplicate_ids（ParentId/Seasons/Episodes 共用）
同库同类型、deleted_at 空；有 tmdb → tmdb 相等；无 tmdb → production_year ±1 粗筛＋
normalize_name 精确相等＋年份双方有值时 |Δ|≤1 收紧。

## 11. 详情（get_item_detail）
json_route 四路径。item_id 纯数字 → 先查 EmbyPerson 行，命中返回 _person_item_dto
（{Name, Id: str(id), ServerId, Type "Person", IsFolder False, MediaType "Unknown",
ImageTags（本人或同名任一行有 image → {"Primary": pid} 否则 {}）, BackdropImageTags [],
ImageBlurHashes {}, Genres/Tags/People/Studios [], ProviderIds（person_tmdb_id 纯数字 → {"Tmdb": 它} 否则 {}）,
UserData 零值＋ItemId/Key=pid}）。
否则 _require_visible_item：guid 查不到 404 `{"detail":"Item not found"}`；可见范围不过 403
`{"detail":"Library not accessible"}`。返回 _item_dto(full=True, api_key=_api_key_for, auth_qs=_url_auth_qs)。

## 12. Seasons / Episodes
- Seasons：_require_visible_item 后，series 时 series_ids＝{item.id} ∪ find_duplicate_ids ∪ 家族集
  （沿 merged_into_id 上行到露面行（防环、深度 8、环退回入口为根）、再反向 BFS 子行，准入＝与露面行
  同库且（tmdb 非空相等或 normalize_name 相等），只对露面行判定）；非 series 只 {item.id}。
  季行：series_id IN、type=season、merged 空、按 id 序。按有效季号分组（有效季号：
  season_number → 名字解析（`第\s*(\d+)\s*季`、`Season\s*(\d+)`、`^S(\d+)$`、`^第\s*(\d+)\s*$`）
  → 名下集 season_number 众数（并列取小））；None 各自成组。代表选取键：
  (season_number 非空优先, −名下集数, 有图优先, id 小)。dto 批量；多行组代表 dto 的
  ChildCount/RecursiveItemCount 改为组内集数合计（>0 时）。桶 B 虚拟季：有可见集
  （(series_id IN 或 parent_id=item.id)、episode、merged 空）但无可见季行的季号 → _virtual_season_dto
  （Id＝"vseason-{剧 db id}-{季号}"、Name＝"第 {n} 季"、Etag＝md5("vseason|{guid}|{n}|{ep_count}")、
  Type Season、ProviderIds 取父剧、UserData 零值、ChildCount/RecursiveItemCount＝该季集数、
  有 ProductionYear 才发、图片键空）；与真季按 (有效季号, id) 混合排序（虚拟季同号次序键 id=+∞）。
  qstart/qlimit(100) 分页，`{Items, TotalRecordCount: 全量, StartIndex}`。
- Episodes：_require_visible_item；series_ids 同上。基础集＝_episode_base_filters。
  SeasonId 参数：按 guid 查季行——属本剧（season 时 id 相等、series 时 season.series_id==show.id；
  或家族季 series_id ∈ series_ids）→ 按 parent_id 过滤（同家族同有效季号全部季行 >1 时 parent_id IN）；
  不属本剧 → 试虚拟季（前缀 vseason-、rsplit('-',1) 两段 int、db_id>0、num≥0；剧 id ∈ series_ids
  且该季号真有可见集 → 按 season_number 过滤）；都失败 → **忽略 SeasonId 返回全剧集**。
  排序 (season_number, episode_number)（PG NULL 升序口径）。集去重：按 (season or 0, episode or 0) 分组、
  组内按 _effective_bitrate 降序稳定取首、组间保首次出现序。分页同上。DTO：Fields 含 MediaSources
  （大小写不敏感）时 full=True 并逐条带 auth_qs，否则 full=False、auth_qs=""。

## 13. Resume / Latest / NextUp / Favorites / Played / Counts / Filters / Intros
- Resume：UMD join 条目（user 本人、position>0、played=false、hide_from_resume=false、
  类型 movie/series/episode、is_hidden=false、deleted_at 空、merged 空；phase2 开加 identity_clause；
  可见范围过滤），按 UMD.last_played_at desc 取 limit(12)。episode 按 series_id 折叠成 series
  （series 须过可见范围＋未合并＋is_hidden=false，phase2 时 series 也过 identity_clause；
  查不到丢弃；同剧只留最近一条）；movie/series 原样。再 deduplicate_items（§13.1）折叠。
  `{Items, TotalRecordCount: len, StartIndex: 0}`。
- Latest：裸数组。movie/series、is_hidden=false、merged 空；总门开加 identity_clause；
  ParentId 命中 Library guid 时 filter library_id（未命中不加）；可见范围；date_added desc 取
  limit(16)*3；deduplicate_items 折叠后截 limit。
- §13.1 deduplicate_items：先剔 merged 行；按 dedup_key（§7.3，带 switches 时 merge_same 关的条目
  key=None 逐条展示；None→("__raw__", guid)）分组；pick_primary 选主（file_path＞海报＞tmdb＞简介＞id，
  phase3 开先滤已绑定成员（is_bound_row：tmdb/imdb strip 非空或 external_ids 七键任一非空）再评分）；
  保序（组占首次出现位）。
- NextUp：SeriesId 点名分支：按 guid 查 series（phase2 开加 identity_clause）、查不到或 allowed 外 →
  空集；下一集＝该 series 的 episode（is_hidden=false、merged 空、NOT watched
  （EXISTS UMD played 或 position>0 或 play_count>0））按 (season asc nullslast, episode asc nullslast, id asc)
  首条；TotalRecordCount 1。主分支：watched＝本人全部 UMD 中 played/position>0/play_count>0 的
  (item_id, last_played_at)；ep_series＝有 watched 的 episode 的 (id, series_id)（可见范围过滤）；
  phase2 开只留 identity_clause 命中的 series；每剧 max(last_played_at) 按 recent desc
  （并列 series_id 升序）分批（batch=max(limit*2,32)）用 ROW_NUMBER 分区取每剧首个未看集凑齐；
  user_nextup_dismissals：当前下一集 guid 恰等于被关 guid 的剧剔除（只主分支）；
  分页 start/limit(20)；TotalRecordCount＝全量。
- Favorites/PlayedItems（普通 JSONResponse，**未挂可见范围过滤**，以代码为准）：UMD join，
  is_favorite=true（按 UMD.updated_at desc）/played=true（按 last_played_at desc）；deleted_at 空、
  is_hidden=false 显式带；phase2 开加 identity_clause；total＝去 order 后 count；offset/limit 分页。
- Counts：按 item_type GROUP BY（is_hidden=false、可见范围、身份门开加 clause；软删口径）；
  phase3 开时 movie/series 改代表组数：COUNT(DISTINCT 库|trim(tmdb))＋COUNT(DISTINCT 库|trim(imdb)
  （仅 tmdb 空白行）)，总数＝组数＋episode 行数＋其它类型行数。载荷 {MovieCount, SeriesCount,
  EpisodeCount, ItemCount, 其余 Album/Song/Artist/AlbumArtist/MusicVideo/Trailer/BoxSet/BookCount 恒 0}。
- Filters/Filters2：`{Genres: sorted, Tags: sorted, OfficialRatings: sorted, Years: sorted desc}`。
  facets 就绪时 Genres/Tags 走 kind_values_visible（身份门开时只留至少一条货架可见条目在用的值：
  join 条目套 identity_clause＋显式排除软删；门关＝kind_values 全量 distinct）；未就绪回退文本列
  split（is_hidden=false＋门 clause）。Ratings/Years 走 distinct 单列（is_hidden=false、非空、门 clause）。
  （Python 进程级缓存为性能层，Go 直算、结果等价。）
- Intros：恒 `{Items: [], TotalRecordCount: 0, StartIndex: 0}`。

## 14. 图片下发（media_routes.py + image_routes.py + image_store.py）

路由由 image_routes.install_image_routes 替换注册：item_image / item_image_index（四路径）包
条件请求；person_image 未包。图片类型参数 {type} 即 Primary/Backdrop/…（路径段本身）。

### 14.1 条件请求（仅 item_image 两路由）
仅 GET/HEAD、响应 200 且有 ETag 时：If-None-Match（逗号分段、"*"、精确、W/ 前缀）命中 → 304
（透传 etag/last-modified/cache-control/accept-ranges/content-type）；否则 If-Modified-Since ≥
Last-Modified → 304。person_image 无条件请求处理。

### 14.2 item_image 外层收敛
user=None（无凭据）时 impl 抛的 HTTPException 除 429 外一律收敛 404 `{"detail":"Image not found"}`（F5-C）；
带凭据原样抛出。

### 14.3 impl 流程
- ew/eh＝pick_dim(maxWidth)/pick_dim(maxHeight)（取首个合法值：int 解析失败/≤0→None、
  上限 env `EMBY_THUMB_MAX_DIM` 默认 4096、最小 64）。
- img_fmt：format 非空时仅 "webp"（strip 小写）为真；否则 Accept 分段去 ; 参数后含 "image/webp"
  才真（`*/*`、`image/*` 不算）→ webp，否则 jpg。
- 无凭据封顶（F5-D-lite）：Primary 600、Backdrop 1280（ew 取 min、None 时直接设封顶值）。
- **库封面分支（仅 Primary）**：guid 命中 Library → 无凭据先过匿名门（library_id=lib.id）；
  带凭据 allowed 外 403 `{"detail":"Library not accessible"}`。cover_path 有：相对路径按 image_dir()
  解析、文件在 → _serve_sized、文件不在 → 404 "Image not found"。无 cover_path：虚拟库
  resolve_virtual_library_cover、动态库 resolve_dynamic_library_cover（borrow/fallback → 借条目继续
  主流程；svg → 直接回 SVG_PLACEHOLDER_BYTES（library_covers.py 固定字节）＋Content-Type
  image/svg+xml＋Cache-Control `private, max-age=86400`）。
  虚拟库成员口径：platform 空→[]；is_hidden=false、movie/series；facets 就绪走 ItemFacet 条件、
  否则 platforms ILIKE；id 升序。代表规则：已绑定（tmdb/imdb 任一 trim 非空）行按身份键
  （tmdb 优先、次 imdb、再回退 external_ids、仍无按 item:<id>）留最低 id、再取 id 最大且有海报者
  ＝borrow；无代表 → fallback（id 升序首个有海报成员、不限绑定）；都无 → svg。
  tag 公式：borrow "vb-"、fallback "vf-"＋md5("{guid}|{poster_key}")[:12]（poster_key：本地缓存图
  且文件在 → "file:{mtime int}"、否则 "url:{remote}"）；svg "vs-"＋md5(SVG 字节)[:8]；
  动态 "vd-"＋md5("dyn{gen}|{guid}|{poster_key}")[:12]（gen＝当前代 MAX(generation)，
  成员按 rank 升序首个 poster_path/primary_image_url 非空者）。
- **条目解析**：guid 查 MediaItem（软删口径）；查不到且 Primary＋纯数字 id → EmbyPerson 行 id 出
  演员图（无凭据 401；按 name 查第一条 image 非空行（ORDER BY id），image 须 http(s)，
  localize/landed 命中且文件在 → _serve_sized，否则 404；**不代理**）。再查不到 → 虚拟季
  vseason- 回退父剧（限定 item_type=series 行）；仍无 → 404 "Item not found"。
- 可见性：带凭据 _item_visible 不过 → 403；无凭据 _anon_image_gate（类型须 Primary/Backdrop、
  library_publicly_visible、IP 限流 600/分钟（ratelimit 同一套桶、键 `image-anon:{client_ip}`）
  超限 429 `{"detail":"Too many requests"}`、余皆 401 "Invalid access token"——外层收敛 404）。
- image_type 不在 (Primary, Backdrop, Art, Thumb, Logo) → 404 "Image not found"；
  kind 归一：Primary→"Primary"、其余→"Backdrop"。
- **源链 _image_chain**：L2 人工覆盖（env `ITEM_ARTWORK_OVERRIDE_ENABLED` 默认**关**；开且
  emby_item_artwork_overrides 有 (item_id, kind) 行且 image_url http(s) → 排首位、后接原链）；
  自身 srcs：Primary 用 (primary_image_url remote, poster_path local)、Backdrop 用
  (backdrop_image_url, backdrop_path)；local 是缓存路径（在 image_dir 下）且文件在 → [local, remote]、
  否则 [remote, local]；episode/season 追加 parent_id 父行（须未软删）与 series 行的 srcs（去重保序）；
  过滤空串。_first_image 取首项。
- **远程源**：先 localize（见 §14.4 的 Go 口径）→ 命中已落盘 → _serve_sized。未命中 →
  _proxy_remote_image（SSRF 守卫 outbound_http.verify_outbound_url 逐跳：scheme http/https、
  无 userinfo、主机非空、字面 IP 直接判私网/回环/保留、域名解析复验（含非十进制写法）、
  端口默认 80/443；手动跟随重定向 ≤5 跳、共享客户端超时 10 秒）；被拦截/失败 → 404 "Image not found"；
  代理成功回字节、Content-Type 取上游（缺省 image/jpeg）、Cache-Control `private, max-age=86400`、
  无 ETag（不 304）；无凭据时先 shrink_image_bytes 内存缩图封顶（宽 > ew 才缩、失败回原字节、
  成功换 media_type 为 webp/jpeg）。
- **本地源**：文件不在 → 404 "Image not found"；在 → _serve_sized。

### 14.4 _serve_sized / localize / 落盘口径
- _serve_sized：有尺寸且源文件在 → resized_variant（宽度吸附：clamp 后就近取 ≥ 请求的最小配置档、
  超最大档取最大档；档位 env `EMBY_THUMB_WIDTHS` 默认 160,320,600,640,1280；高度只 clamp；
  变体路径：缓存内图 digest＝文件名去扩展、缓存外图 digest＝sha1("{abspath}|{mtime int}|{size}")、
  tag `_w{n}`/`_h{n}`、后缀 .jpg/.webp、落 image_dir 根；只缩不放、>25MP 拒、生成失败回原图、
  webp 生成失败回退同尺寸 jpg 变体）→ 命中变体走 serve_thumbnail（ETag `"{int(mtime)}-{size}"`、
  Last-Modified、Cache-Control `private, max-age=86400`、Vary: Accept、media_type 按 .webp 后缀判）；
  非变体走 serve_image（ETag/Last-Modified 同 _file_validators 口径、Cache-Control
  `private, max-age=86400`、Accept-Ranges: bytes、media_type 按扩展 .jpg/.jpeg→jpeg、.png→png、
  .webp→webp、余 octet-stream；文件不在 404 "Image not found"）。**关键回退口径**（对拍实证）：
  _serve_sized 只在变体文件名命中 is_thumb_variant（`^[0-9a-f]{8,}(_[wh]\d+)+$`）时才走
  serve_thumbnail；变体已生成但源文件名不是摘要名（如人工命名的本地图）时，**回退发原图
  src 本身**（不是变体文件）——Go 侧同口径。对拍夹具中人命名海报 maxWidth=320 两边均回
  600x900 原图、摘要名人物图 maxWidth=100 两边均回 160x160 变体，即为此口径。
- localize（Python 写侧）：总开关 `EMBY_LOCALIZE_IMAGES` 关 → 恒空；开 → 下载落盘
  local_path（sha1(url)[:24]＋ext、image_dir/<前 2 位>/<digest><ext>；WebP 开时存 .webp 兄弟路径）。
  **Go 口径**：读侧只走 landed_path 只读命中（序：local_path、webp_local_path、legacy 平铺、
  legacy webp 兄弟，文件在且 size>0）；未命中走代理腿（§14.3），**不下载落盘、不写库**
  （_remember_local_image / _queue_image_repair 均跳过，见 §15 偏差）。

### 14.5 person_image 路由
须 get_emby_user 登录（无凭据 401）。name 按 URL 解码后查行出图（口径同 §14.3 演员图）。

## 15. 配置键与默认值汇总
- env：EMBY_SERVER_ID（缺省 aetrix-emby-server）、EMBY_PUBLIC_URL、EMBY_HIDE_MEDIA_PATH（默认开）、
  EMBY_IMAGE_DIR（image_store.image_dir，缺省见 image_store 原文）、EMBY_LOCALIZE_IMAGES、
  EMBY_IMAGE_WEBP（默认开）、EMBY_IMAGE_WEBP_QUALITY（默认 85）、EMBY_THUMB_WIDTHS（160,320,600,640,1280）、
  EMBY_THUMB_MAX_DIM（4096）、MEDIA_SOFT_DELETE（默认开）、IDENTITY_SHELF_GATE/PHASE2/PHASE3（默认 1）、
  ENABLE_VIRTUAL_LIBRARIES（默认开）、ENABLE_DYNAMIC_LIBRARIES（默认开）、ITEM_ARTWORK_OVERRIDE_ENABLED（默认关）。
- SystemConfig（60 秒热读）：library_scope_* 三键、allow_download、media_segments_enabled（默认开）、
  item_facets_backfill_max_id（facets 就绪判定）。

## 16. 已知偏差（Go 只读口径，均为有意决定）
1. **写副作用全跳过**：令牌 touch_device / last_used_at 节流写、热搜计数 record_search_term、
   first_play 预热 spawn、详情的 probe 入队/转存预取、图片 _remember_local_image 写库、
   _queue_image_repair 入队、facets ensure_ready 的回填写、localize 下载落盘（§14.4）。
   影响：计数/预热/自愈类后台状态不由 Go 推进；读结果本身不变（facets 未就绪时走 ILIKE 回退、结果等价）。
2. **图片变体编码字节**：resized_variant 的 JPEG/WebP 编码器实现不同（Pillow/libvips vs Go），
   变体字节不可能逐字节一致；对拍按状态码/Content-Type/解码后宽高/缓存头比对。原图与已落盘文件
   响应字节级一致。Go 侧 WebP 编码走 nativewebp（纯 Go），已实测可生成可解码的 WebP 变体；
   编码失败时回退同尺寸 jpg 变体（与 Python 的 webp 失败回退同口径）。
3. **令牌/订阅的时刻比较**：以进程本地墙钟与库内 naive 时间戳比对，与 Python `datetime.now()` 同口径；
   部署时 Go 进程时区须与 Python 一致（生产同机同 TZ）。
4. **随机排序**：Random 分支结果本身随机，对拍只验形状与集合（want_total=false 的 HasMore 语义）。
5. **unicode 数字 item_id**：Python `str.isdigit()` 对部分 Unicode 数字为真，Go 按 ASCII 数字判定
   （guid/演员 id 均为 ASCII，实际无差异）。
6. **图片缓存头与 Vary（2026-12-29，图片加载慢治本）**：图片响应不再一律写死
   `private, max-age=86400`。
   - 公开媒体（`library_publicly_visible` 为真——匿名访客本可经 `anon_image_gate` 取到的公开库）：
     条目图（含远程代理/本地变体）、库封面、虚拟/动态库 SVG 占位下发 `Cache-Control: public, max-age=86400`；
   - 受限库条目图、人物图（`/Persons/...` 路由要求登录）、厂牌 Logo（匿名 fail-closed）保持
     `private, max-age=86400`，不因 URL 带 `api_key` 而被 CDN 串给别人；
   - 请求未带非空 `format` 参数时响应依赖 `Accept` 协商 webp/jpg → 带 `Vary: Accept`（200/304 均带）；
     显式 `format=webp` / `format=jpg` 时输出格式已钉死（`wants_webp` 只看 `format` 字面），不发 Vary，
     供 Cloudflare 等共享缓存安全命中。

## 17. 「不一致即 bug」判定清单
1. 任一端点状态码/错误 detail 文案与 Python 不一致。
2. DTO 字段缺失、多发、空值口径（null vs 缺键 vs 0）不一致；UserData 永不为 null 被破坏。
3. Items 的身份门挂载条件（Ids/SearchTerm/ProviderId 直达放行）被改动；可见范围 fail-closed 口径被改动。
4. 去重选主优先级、N4-3 门控、搜索精排分层与折叠口径与 §7 不一致。
5. 分页 TotalRecordCount/HasMore/StartIndex 语义不一致（含 EnableTotalRecordCount=false 分支）。
6. 图片：协商（format 优先于 Accept、`*/*` 不算 webp）、无凭据封顶 600/1280、回退链顺序、
   库封面派生 tag 公式、缓存头（private, max-age=86400）、ETag 公式、304 规则不一致。
7. 匿名图片门：非公开库 401→外层 404、限流 429 不被收敛，两点任一被改动。
8. 签名 URL 构造（后缀白名单、api_key 回显规则、auth_qs 无条件签、sign_allowed 才签主 URL）不一致。
9. Latest 裸数组、Views/Resume 的 {Items,...} 包裹形状被改动。
10. 任何写路径混入只读服务（DB 写、队列写、落盘写——§14.4 的变体缓存落盘除外，其为内容寻址
    派生缓存、与 Python resized_variant 同性质）。

## 18. 对拍验证记录（2026-11-29，muse 本地夹具）

- 环境：pg-repro 容器新建夹具库 readapi_parity（pg_trgm 已开）；Python 侧
  smoke-venv + 最小 harness（emby_router + media/image 路由，端口 18090）；
  Go 侧 cmd/readapi（端口 18082）；两边同 DATABASE_URL / SECRET_KEY /
  EMBY_IMAGE_DIR。种子与跑法见 tools/parity/harness/README.md 第 2 步节。
- JSON 对拍（tools/parity/readapi-cases.json，27 例）：24 例直接 PASS；
  3 例详情（M1/M3/EP1）仅 DirectPlayUrl/DirectStreamUrl/DeliveryUrl 中
  各自 base 的 host:port 不同（服务自报地址，属预期差异），经
  readapi_deep_compare.py 归一化后 M1/M3/EP1/S1 四个详情逐字段全等。
- 图片对拍（readapi_image_check.sh，16 项）：全 PASS——原图/背景图/
  集回退图/人物图字节级一致、ETag 值一致、If-None-Match 304、匿名门
  两形、缺图 404 同文案、Range 206、变体两形（人命名源图回原图、
  摘要名源图出吸附档变体，解码宽高一致）。
- 对拍中发现并已修的 Go 侧真 bug（均已回归到上述全绿）：libraryCols
  漏 cover_title 列；NextUp 窗口子查询的 deleted_at 条件挂错作用域；
  emby_media_streams 无 width/height 列（画面尺寸取条目级）；
  streamDTO 的 typed-nil 指针泄漏为 JSON null；MediaSource.Container
  空串未 strip；PlayedItems 路由误挂 Items 段（Python 实际路径为
  /Users/{uid}/PlayedItems）；Etag 拼接的 None 语义；IMDb 外链尾斜杠；
  豆瓣搜索 quote 口径（%20 非 +）；_serve_sized 非摘要名变体回原图口径；
  emitImage 提前 WriteHeader 压掉 Range 206。
- 未覆盖：远程图代理成功路径（SSRF 守卫拦回环/私网、桩上游不可达，
  与第 1 步同口径靠单元测试 + 代码等价）；随机排序分支只验形状；
  库级语言/动态库/虚拟库封面派生在夹具内未设数据（由单元测试与
  代码走读覆盖，生产灰度阶段再验）。

- 路由迁移（2026-11-30，审计 5b）：readapi 自研线性路由（readapi.go
  的 router 类型）换 Go 1.22+ 标准库 ServeMux；handler 签名不变
  （params map 由 PathValue 还原），路由全集不变（/emby 前缀与裸路径
  双注册）。逐条对拍零差异：JSON 对拍 30 例 27 PASS、3 失败（仍为已
  知详情 host:port 基线，PASS/FAIL 行与迁移前逐行一致）、深比对
  4/4、图片专项 24/24；另 21 条路由边缘探测（尾斜杠/方法/未知路径/
  双斜杠/HEAD/大小写/查询串/图片索引段/编码人名）新旧两版逐条一致。
- 迁移保留的旧路由口径（与标准库默认行为不同处，特意包住）：方法
  只放行 GET/HEAD、其余回 FastAPI 形状 405（标准库默认纯文本
  405）；未知路径回 FastAPI 形状 404（标准库默认纯文本 404）；尾斜
  杠不影响匹配（/Items/Counts/ 与 /Items/Counts 同路由，入口统一去
  尾斜杠；Python 侧是 307，Go 现行口径是直接 200，迁移保持 Go 口
  径）；字面段优先于 {id} 由 mux 具体度排序天然保证，注册序不再决
  定优先级（Counts/Filters/Filters2/Intros/Resume/Latest/PlayedItems
  与 {id} 同位均已对拍）。双斜杠（/emby//Items/Counts）仍为外层
  cmd/readapi 的 ServeMux cleanPath 307（迁移前后一致，不在本次改动内）。

## 19. 部署（第 2 步后半段·上定夺，2026-11-29）

### 19.1 部署形态

- Docker 容器，与主栈同 compose 项目（aetrix-portal）、独立
  compose 文件 `deploy/docker-compose.go-readapi.yml`，服务名
  `aetrix-go-readapi`，监听 :18082 只在项目内网、**不发布
  端口**。镜像 `deploy/Dockerfile.readapi`：多阶段构建静态
  二进制 + alpine 运行层（ca-certificates 供图片代理腿 https
  上游校验）。
  > 现状注记（2026-12-05）：五个 Go 服务与前端已合入全合一
  > 镜像 `deploy/Dockerfile.app`（aetrix-app，角色由容器
  > command 选择），单服务 Dockerfile 已删除；本节为当时记录。
- 本步**零用户流量**：容器只待命 + 内网对拍抽查。灰度接线
  （cedar-stack 侧开关把一部分只读请求转 Go）是后半段·下，
  须另行定夺开关家族与落点，本节不含、生产不预置任何开关行。
- 停用 = 该 compose 文件 down，不动其他服务；无开关、无写
  路径，回滚即停容器。

### 19.2 env 口径

- env 与 api 同一份 .env（EMBY_SERVER_ID / EMBY_PUBLIC_URL /
  EMBY_LOCALIZE_IMAGES / EMBY_IMAGE_WEBP 等与 Python 同值
  同义，见 §15），`environment` 覆盖 `READAPI_GO_ADDR=:18082`
  与 `EMBY_IMAGE_DIR=/data/images` 两键。
- **compose 注入键（.env 里没有，漏了必错）**：DATABASE_URL 与
  EMBY_IMAGE_DIR 在生产 .env 里都不存在（后者只有一行注释掉
  的示例），都是主栈 docker-compose.yml 用 `environment:` 给
  api 单独注入的。readapi 必须同法补齐：DATABASE_URL 经同
  目录 `.env.go-readapi` 单独注入（从在跑的 api 容器环境提
  取、值不入仓、权限 600；缺失时容器直接退出，落地必须验
  在位）；EMBY_IMAGE_DIR 在 go-readapi 的 compose 里写死
  `/data/images`（与主栈注入逐字同值）。初版落地只补了
  DATABASE_URL、漏了 EMBY_IMAGE_DIR，即 §19.5 差异 1/2 的
  根因——Go 侧 imageDir 与 Python 同逻辑回退到
  /tmp/aetrix_cache/images，落盘图全部看不见。
- 时区：令牌/订阅时刻比较用进程本地墙钟对库内 naive 时间
  戳（§16 第 3 条），Go 容器与 api 容器同为 UTC，口径一致。

### 19.3 数据卷

- 与 api 共用 `aetrix_data:/data`：图片本地目录
  `EMBY_IMAGE_DIR=/data/images` 在卷内。Go 侧只读命中既有
  落盘图；变体派生缓存落盘为例外（内容寻址、与 Python
  resized_variant 同性质，§17 第 10 条）。不写库、不写
  队列、不下载落盘原图（§16 第 1 条）。

### 19.4 生产落地与内网对拍抽查记录

- 落地（2026-11-29）：构建基于分支 head a601245（PR #5，
  parent 审查合并前的预落地，与第 1 步同例）；镜像在 muse
  构建 `aetrix-go-readapi:step2`（ID
  sha256:17d44dc88577…，43.2MB），导入生产后镜像 ID 一致。
  /opt/aetrix-go-src 已切到 a601245；`.env.go-readapi`
  （仅 DATABASE_URL，从 api 容器环境提取，600）在位；
  容器 aetrix-go-readapi healthy（healthcheck /api/health
  通过），:18082 未发布端口，零用户流量。
- 抽查方法：给 xiaye（user 1）自签临时令牌行
  （emby_api_tokens，sha256 入库）打两侧同一批请求，验后
  删行、复查残留 0。共 12 项，结果：
  - PASS（5）：华语电影条目分页、剧集集挑选列表、条目图
    （字节级一致 124,747B、sha256 同）、三个动态库的条目
    列表 ×3。
  - 差异（7），均为 Go 侧未覆盖/口径差，不影响本步零流量
    落地，但灰度（后半段·下）前必须处理：
    1. 动态库封面：三库（15/16/17）封面图 Go 均 404，
       Python 200 webp（约 200–250KB 派生拼贴）；Views 里
       三库的 Etag 与 ImageTags.Primary 亦因此不同
       （Python 为派生 tag、Go 为占位 '1'）。即动态库封面
       派生未在 Go 实现（§18 未覆盖项，生产坐实）。
    2. 人物图：抽查演员 Python 200 webp（6,088B）、Go
       404。夹具内本地人物图曾 PASS，生产此例未命中，
       根因未定（疑与该演员图来源形态有关），待查。
    3. 详情 MediaStreams 字段缺失：电影与剧集详情里
       PixelFormat / Profile / VideoRange / BitRate /
       ChannelLayout / DisplayTitle / SampleFormat /
       SampleRate 等字段 Python 有、Go 未出（夹具种子流
       无这些探测字段，故夹具对拍未暴露）。另
       FrameRate / PlayedPercentage 有 25.0 vs 25 类 JSON
       数字表示差（语义等价）。
- 未覆盖：远程图代理成功路径（同 §18 口径）；Views 其余
  库条目未逐项穷尽比对（差异清单有条数上限，已见差异均
  集中在三个动态库条目）。

### 19.5 三项差异的根因与修复（2026-11-29，对拍差异修复轮）

§19.4 的 7 项差异归并为 3 个根因，逐项先红后绿：

1. **动态库封面（差异 1）与人物图（差异 2）：同一根因——部署
   env 漏键，与 Go 代码无关。** 生产三库都有 cover_path
   （`library-covers/*.webp` 相对路径、#582 生成落盘），
   Python 按 image_dir 解析出图；Go 容器 env 里没有
   EMBY_IMAGE_DIR（见 §19.2 更正），imageDir 回退到
   /tmp/aetrix_cache/images，封面文件 stat 不到 → Views
   tag 回占位 "1"、图片 404。人物图同理：人物图不走代理、
   只认 localize 落盘命中，落盘路径按 imageDir 计算，根
   错位后必然未命中 → 404（Python 200 的那张正是落盘图）。
   夹具复现：env 齐全时动态封面三形（cover_path 直出 /
   派生借图 / 空库 SVG）与人物图（含 WebP 兄弟落盘形态）
   24/24 全绿；另起一个不带 EMBY_IMAGE_DIR 的 Go 实例，
   dyn-cover 404、人物图 404、Views 有封面库 tag="1"，
   与生产症状逐项一致（派生库 tag 也会因 poster_key 误走
   url 分支而不同，同根因）。修法：`deploy/docker-compose.
   go-readapi.yml` 的 environment 补 `EMBY_IMAGE_DIR:
   /data/images`（与主栈给 api 的注入同值），代码不动
   （imageDir 回退逻辑与 Python 逐字同口径，不许另 invent
   默认值破坏对拍）。
2. **详情 MediaStreams 字段缺失（差异 3）：Go 代码真缺。**
   emby_media_streams 的列早已扫进 Stream 结构，但
   streamDTO 没发 VideoRange / Profile / PixelFormat /
   BitDepth / SampleRate / ChannelLayout / SampleFormat 七
   字段；另有两处同源口径差：非文本字幕轨（PGS 等）Python
   照发 IsTextSubtitleStream=false / SupportsExternalStream=
   false / DeliveryMethod="External"（仅不带 DeliveryUrl），
   Go 旧实现只给文本轨发；非视频轨 BitRate=0 时 Python 原
   样发 0，Go 旧实现吞掉。根因是夹具种子流没给探测字段、
   对拍照不出来。修法：streamDTO 逐字对齐 `_stream_dto`
   （有值才发循环 + 字幕三行恒发 + BitRate 分型口径）；
   种子给 M1/EP1 流补全探测字段并加 PGS 字幕轨，修复前
   深比对 M1/EP1 共 17 处字段差（红），修复后深比对 4/4
   全等（绿）。**附带项（生产复验抓到、夹具补回归）**：
   DisplayTitle 的 `display_title or language` 两列皆空串
   时 Python 发 ""（_strip_nulls 只去 None），Go 旧实现
   把空串也吞掉——生产电影《金鸡2》视频轨即此形态；已
   对齐（结果非 NULL 才发、空串照发）并在种子加同形态
   音频轨覆盖。
3. **数字表示差（25.0 vs 25）**：FrameRate / PlayedPercentage
   等浮点字段 Python JSON 发 25.0、Go 发 25，数值语义等
   价；深比对工具按数值比较（int/float 混比只看值），
   parity 本体对详情的差异仍只有各自 base 的 host:port
   一项（与 §18 基线同形）。此项不改代码，口径记于此。

夹具覆盖补强（本轮新增，后续回归基线）：种子加动态库三
形（有 cover_path / 无 cover_path 派生 / 空库）与成员代际
（旧代应被忽略）、人物 WebP 兄弟落盘形态；cases 加动态
库条目列表 ×3；图片专项加 dyn-cover / dyn-derive /
dyn-derive-is-borrowed / dyn-svg / person-webp-sibling 五
项。修复后全量：parity 27/30（3 失败即详情 host:port 既
有基线）、深比对 4/4、图片专项 24/24、go test 全绿。

生产复验（本轮镜像＋新 compose 更新容器后，自签临时令牌
打两侧、验后删行残留 0，共 15 项）：Views、华语电影/国产
剧条目列表、动态库 15/16/17 条目列表 ×3、HDR 全字段集
详情、另一集详情、条目图（字节级一致）、人物图按名/按
id 两路（200、字节级一致）、动态库封面 ×3（200、字节级
一致，202–254KB）全 PASS；首轮仅电影《金鸡2》详情差
DisplayTitle 空串一项（即上文附带项），补修后复跑该项
PASS，15/15 全过。

## 20. 强化小阶段（第 2 步，对拍平移后同一步内，2026-11-29）

用户定格纪律：每步对拍平移后加「强化」——只做 Python 做不动
的事、用基准数字验收。本节记录 readapi 的强化内容、缓存逐项
裁定与三口径基准。**总口径：只许加速，不许改变响应语义**；
成功路径的响应与 §1–§19 逐字一致，强化后对拍全套与生产抽查
复验见 §20.4。

### 20.1 并发扇出（internal/readapi/perf.go）

DTO 补齐环节原本是多次查库串行等待，改为有界并发扇出
（fanout/parallelFor，基于 errgroup）：

- **prefetch 五分支**（dto.go）：UMD、关系行+series 名、计数
  （series 计数与 season 计数同分支内串行——同写 counts/
  recursive 两 map 但键集不相交，归一分支免锁）、未看数、
  演员行。五分支各写自有 map，键集互不相交。错误口径与串
  行版同级：任一分支失败整体失败（fanout 回第一个错误，
  Seasons/Episodes 的失败即请求失败不变）；差别仅在失败时
  其余分支会跑完（map 更完整），成功路径逐字一致。
- **详情多版本三来源**（fill.go fillFullDTO 的 movie 分支）：
  versionSiblings / alternateVersions / versionGroupItems 互
  相独立（各自只查库、不写请求级状态），并发后仍按串行版
  顺序（siblings→alternates→group）汇合去重排序，Versions
  内容与顺序不变。
- **列表 MediaSources 补齐**（items.go fillListMediaSources）：
  逐条补齐互相独立（每条只写自己的 dto），上限 8 并发；单
  条失败口径与串行版一致（跳过该条）。dtoCtx.relation() 的
  懒加载 map 写入经 relMu 串行化，是本扇出的前置改造。
- **Views 逐库 facet**（endpoints.go）：可见库的封面派生与
  条目计数互相独立，上限 8 并发，结果按库序汇合，条目顺序
  与内容不变。

### 20.2 进程内缓存逐项裁定（短 TTL，陈旧上界 = TTL）

只收「贵且稳」：聚合昂贵、变化低频、与用户无关。失效口径统
一为 TTL 到期自然刷新（无主动失效通道；管理端改库/动态刷
新后最迟一个 TTL 生效）。**用户态数据一律不缓存**：收藏/
续播/已看/个人进度（UMD）、Resume/Latest/NextUp 列表、可
见范围（effectiveIDs 依赖用户与订阅态，串人/越权风险）、
令牌校验结果——逐项裁定不缓存，仍逐请求现查。

| 数据 | 载体 | TTL | 裁定理由 |
|---|---|---|---|
| emby_libraries 全表行 | store.libs 快照 | 30s | Views/去重开关/图片路由每请求都读；变更只经管理端编辑与动态刷新。快照 *Library 只读共享；by-id/by-guid/all 统一走快照，加载失败错误原样返回（与无缓存同口径） |
| 库去重开关（merge_same/enable_merge） | 同上快照 | 30s | 原每详情请求一条 ANY 查询，并入快照后零查库 |
| 每库 ChildCount（普通库现算 COUNT、虚拟库成员计数） | Server.libCounts | 30s | 生产 40 万条目下每 Views 请求逐库 COUNT 是最贵一项；计数随扫描漂移，30s 陈旧与 Python 侧「投影/计数缓存为性能层」同性质。动态库计数是快照行字段直读、不另缓存 |
| 动态/虚拟库派生封面 | Server.libCovers（键带解析分支位） | 60s | 派生要扫成员行借图；Views tag 与图片端借图共用同一份快照，保证同窗口内两处派生一致。成员/代际变化最迟 60s 生效 |
| 库最早 date_added（created_at 为空的库） | Server.libEarliest | 60s | MIN 聚合贵且极稳；仅缓存非空结果（空结果与旧版一致不入缓存、每次现查） |
| SystemConfig | store.cfgCache | 60s | 既有（第 1 步口径），本轮不动 |

不缓存的贵查询（明示）：条目行本身（扫描期高频变更）、演
员行（补齐期变更）、流/章节/片段（探测期变更）、Counts/
Filters 聚合（随扫描漂移且与可见范围耦合）——均逐请求现查，
只靠 §20.1 扇出与 §20.3 连接池提速。

### 20.3 连接池调参（cmd/readapi）

pgxpool 显式调参（env READAPI_POOL_MAX_CONNS /
READAPI_POOL_MIN_CONNS 可覆盖）：MaxConns=32（与 Python 侧
连接池生产值 25 同量级，两边共用同一 PostgreSQL、互不抢
占；pgxpool 默认按 CPU 数推导在生产 40 核机会到 40，显式
收敛）、MinConns=4（保热连接，削冷连接建立延迟）、
MaxConnLifetime=30min、MaxConnIdleTime=5min（回收老化/闲
置连接，防服务端重启后坏连接滞留）、HealthCheckPeriod=
30s。扇出的并发上限（8）与单请求分支数（≤5）均在池上限
内，200 并发压测无池外等待错误（见 §20.4 基准）。

### 20.4 基准与复验

（数字回填：三口径同请求集——库列表 Views、条目列表分页、
电影详情、剧集详情、条目图、人物图；夹具同库同种子；阶段
=热身 20 后 seq 200 / 并发 50×1000 / 并发 200×600（图片类
500/500）；RSS 为负载后进程 VmRSS。）

| 请求 | 阶段 | Python p50/p95/rps | Go 强化前 p50/p95/rps | Go 强化后 p50/p95/rps |
|---|---|---|---|---|
| 库列表 Views | 顺序 | 22.5/30.7/44 | 1.0/5.3/690 | 0.4/3.5/1284 |
| | 并发50 | 1578/2100/31 | 46.1/67.3/1033 | 11.7/40.5/2980 |
| | 并发200 | 2697/34625/3 ※1 | 182/211/1081 | 53.1/104/3233 |
| 条目列表分页 | 顺序 | 52.8/75.5/17 | 1.4/4.9/589 | 1.5/5.2/543 |
| | 并发50 | 1033/4068/34 ※2 | 69.7/101/685 | 46.3/74.9/1024 |
| | 并发200 | 6086/9018/33 ※2 | 276/291/713 | 205/243/945 |
| 电影详情 | 顺序 | 62.2/77.0/15 | 1.5/4.8/521 | 2.2/6.9/347 |
| | 并发50 | 3484/4666/14 | 90.9/111/557 | 59.9/83.6/813 |
| | 并发200 | 5655/37621/3 ※1 | 310/325/637 | 240/348/737 |
| 剧集详情 | 顺序 | 58.4/72.4/17 | 1.1/5.0/629 | 1.6/6.0/431 |
| | 并发50 | 3330/5556/14 | 50.0/66.2/987 | 44.1/73.0/1069 |
| | 并发200 | 5205/38210/3 ※1 | 186/219/993 | 183/240/1042 |
| 条目图 | 顺序 | 17.3/25.4/56 | 0.4/0.9/1575 | 0.3/3.0/1873 |
| | 并发50 | 1068/1803/44 | 17.6/24.8/2750 | 9.8/23.8/4161 |
| | 并发200 | 30361/30977/3 ※1 | 54.4/74.3/2843 | 37.1/51.3/4065 |
| 人物图 | 顺序 | 9.8/19.6/84 | 0.3/1.6/2191 | 0.3/1.3/1973 |
| | 并发50 | 625/1084/75 | 8.4/24.6/4330 | 8.5/17.5/5209 |
| | 并发200 | 591/30795/3 ※1 | 49.4/68.7/3565 | 42.8/56.2/3962 |

RSS（负载后 VmRSS）：Python harness 158MB；Go 强化前
52.0MB；Go 强化后 68.7MB（缓存与连接池保热的代价，仍不足
Python 的一半）。

读数要点（如实）：①Views 是强化的最大赢家——库表快照＋
计数/派生封面缓存＋逐库扇出使并发 200 吞吐 1081→3233
（约 3 倍）、顺序 p50 1.0→0.4ms。②详情/列表的并发吞吐升
1.2–1.5 倍（扇出重叠查库等待）；顺序延迟在夹具小数据下
为 1–2ms 量级噪声，详情顺序 p50 未见改善（1.5→2.2ms，
扇出编排开销与共享机抖动同量级）——扇出的收益在并发与
生产数据量下才展开，本节不宣称顺序详情变快。③图片并发
吞吐升 1.1–1.5 倍（池保热＋扇出外溢效应）。

※1 Python 并发 200 时客户端错误 409–445 个＋非 200
27–29 个（600 中仅约三成成功）：单进程 harness 的连接池
（25+10）在 200 并发下排队超时（harness 日志 QueuePool
TimeoutError 连片），p50/p95 为幸存者口径。※2 并发 50/
200 时非 200 分别 718/418 个（池排队 500），无客户端错
误。Go 两口径全部请求零错误零非 200。

复验：强化后夹具对拍全套（parity 27/30 既有基线 3 失败为
详情 host:port、深比对 4/4、图片专项 24/24）、go test 全
绿（含新增 perf 单测、-race 干净）；生产容器以新镜像更新
（仍零流量），内网抽查 15 项复验全 PASS（临时令牌验后删、
残留 0）。

未覆盖：远程图代理成功路径（同 §18 口径）；基准为夹具小
数据量（种子规模），测的是框架/查询编排开销而非生产数据
量下的绝对延迟——生产口径的相对结论以抽查的 Python 现查
延迟另行参考（见回传）。Python 夹具 harness 为单进程
uvicorn（与生产同代码路径、非生产进程拓扑），其并发数
字按同口径相对比较解读；其连接池（25+10）在 200 并发下
会出现排队超时（py 侧日志可见），是 harness/池配置口径
而非本节改动对象。
注：生产抽查第二轮曾报 detail-episode/detail-movie 两项
DIFF，定性为比对假象——DirectPlayUrl/DirectStreamUrl 的
exp/sign 是逐请求签名（同为 Python 侧两次连抓也只差这两
参），跨秒界即不一致；剥掉签名 URL 后两边详情逐字段全
等。后续生产抽查比对应先剥离签名参数再比。
