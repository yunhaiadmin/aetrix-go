package readapi

import "time"

// 本文件是 cedar-stack backend/emby_server/models.py 中与只读面相关表的
// Go 映射（表结构不动，只读查询）。列集合以 models.py 原文为准。

// Item 对应 emby_items。
type Item struct {
	ID                   int64      `db:"id"`
	GUID                 string     `db:"guid"`
	LibraryID            *int64     `db:"library_id"`
	ItemType             string     `db:"item_type"`
	Name                 *string    `db:"name"`
	OriginalTitle        *string    `db:"original_title"`
	SortName             *string    `db:"sort_name"`
	FilePath             *string    `db:"file_path"`
	DriveFileID          *string    `db:"drive_file_id"`
	Size                 *int64     `db:"size"`
	Container            *string    `db:"container"`
	DurationTicks        *int64     `db:"duration_ticks"`
	MetadataRuntimeTicks *int64     `db:"metadata_runtime_ticks"`
	Bitrate              *int64     `db:"bitrate"`
	Width                *int64     `db:"width"`
	Height               *int64     `db:"height"`
	VideoCodec           *string    `db:"video_codec"`
	AudioCodec           *string    `db:"audio_codec"`
	VideoResolution      *string    `db:"video_resolution"`
	MediaSource          *string    `db:"media_source"`
	ProductionYear       *int64     `db:"production_year"`
	PremiereDate         *time.Time `db:"premiere_date"`
	DateAdded            *time.Time `db:"date_added"`
	CommunityRating      *float64   `db:"community_rating"`
	OfficialRating       *string    `db:"official_rating"`
	Overview             *string    `db:"overview"`
	Genres               *string    `db:"genres"`
	Tags                 *string    `db:"tags"`
	Studios              *string    `db:"studios"`
	Countries            *string    `db:"countries"`
	Languages            *string    `db:"languages"`
	Aliases              *string    `db:"aliases"`
	PinyinFull           *string    `db:"pinyin_full"`
	PinyinInitials       *string    `db:"pinyin_initials"`
	PinyinInitialsVariants *string  `db:"pinyin_initials_variants"`
	Platforms            *string    `db:"platforms"`
	PosterPath           *string    `db:"poster_path"`
	PrimaryImageURL      *string    `db:"primary_image_url"`
	BackdropPath         *string    `db:"backdrop_path"`
	BackdropImageURL     *string    `db:"backdrop_image_url"`
	PosterBlurHash       *string    `db:"poster_blur_hash"`
	BackdropBlurHash     *string    `db:"backdrop_blur_hash"`
	SeriesID             *int64     `db:"series_id"`
	ParentID             *int64     `db:"parent_id"`
	SeasonNumber         *int64     `db:"season_number"`
	EpisodeNumber        *int64     `db:"episode_number"`
	TmdbID               *string    `db:"tmdb_id"`
	ImdbID               *string    `db:"imdb_id"`
	ExternalIDs          *string    `db:"external_ids"`
	MetadataSource       *string    `db:"metadata_source"`
	ChaptersJSON         *string    `db:"chapters_json"`
	IsHidden             bool       `db:"is_hidden"`
	HasIdentity          *bool      `db:"has_identity"`
	MergedIntoID         *int64     `db:"merged_into_id"`
	DeletedAt            *time.Time `db:"deleted_at"`
	LastContentAddedAt   *time.Time `db:"last_content_added_at"`
}

// itemCols 是条目全列（与 Item 结构一一对应，显式列名不用 SELECT *）。
const itemCols = `id, guid, library_id, item_type, name, original_title, sort_name,
file_path, drive_file_id, size, container, duration_ticks, metadata_runtime_ticks,
bitrate, width, height, video_codec, audio_codec, video_resolution, media_source,
production_year, premiere_date, date_added, community_rating, official_rating,
overview, genres, tags, studios, countries, languages, aliases, pinyin_full,
pinyin_initials, pinyin_initials_variants, platforms, poster_path, primary_image_url, backdrop_path,
backdrop_image_url, poster_blur_hash, backdrop_blur_hash, series_id, parent_id,
season_number, episode_number, tmdb_id, imdb_id, external_ids, metadata_source,
chapters_json, is_hidden, has_identity, merged_into_id, deleted_at, last_content_added_at`

// candRow 是普通分支一期候选查询的窄行：只带排序（SQL 侧完成）
// 之后进程内去重分组所需的输入——去重键（library_id/item_type/
// tmdb_id/name/production_year）与剧集归组（series_id/season/
// episode_number）。保留优选输入（has_poster/has_overview）一期
// 不取：overview 存在性表达式要逐行 detoast 简介文本（生产实测
// 32.6 万候选行光这一项约 1s），而优选只在多成员组内才有意义
// ——dedupPrimaryIDs 分组后只对多成员组的成员二期回取（见
// fillWinnerInputs）。episode 的 name 去重键用不到，一期置 NULL
// 省回传。宽列一律不取：全量宽行物化是片库列表 p95 8.7s 的
// 根因。二期按页（≤ Limit）以 id 集回取全行。
type candRow struct {
	ID             int64   `db:"id"`
	LibraryID      *int64  `db:"library_id"`
	ItemType       string  `db:"item_type"`
	Name           *string `db:"name"`
	ProductionYear *int64  `db:"production_year"`
	TmdbID         *string `db:"tmdb_id"`
	HasPoster      bool    `db:"has_poster"`
	HasOverview    bool    `db:"has_overview"`
	SeriesID       *int64  `db:"series_id"`
	SeasonNumber   *int64  `db:"season_number"`
	EpisodeNumber  *int64  `db:"episode_number"`
}

// candColsAliased 生成一期候选查询的带别名列清单。has_poster/
// has_overview 一期恒 false 占位（二期 fillWinnerInputs 只对多
// 成员组回填真值，单成员组优选不看这两项，结果逐字不变）。
func candColsAliased(alias string) string {
	a := alias + "."
	return a + "id, " + a + "library_id, " + a + "item_type, " +
		"(CASE WHEN " + a + "item_type = 'episode' THEN NULL ELSE " + a + "name END) AS name, " +
		a + "production_year, " + a + "tmdb_id, " +
		"false AS has_poster, false AS has_overview, " + a + "series_id, " +
		a + "season_number, " + a + "episode_number"
}

// Library 对应 emby_libraries（只读面用到的列）。
type Library struct {
	ID             int64      `db:"id"`
	GUID           string     `db:"guid"`
	Name           string     `db:"name"`
	CollectionType *string    `db:"collection_type"`
	IsEnabled      bool       `db:"is_enabled"`
	IsVirtual      bool       `db:"is_virtual"`
	Platform       *string    `db:"platform"`
	Kind           string     `db:"kind"`
	CoverPath      *string    `db:"cover_path"`
	CoverTemplate  *string    `db:"cover_template"`
	CoverTitle     *string    `db:"cover_title"`
	CoverSubtitle  *string    `db:"cover_subtitle"`
	ItemCount      *int64     `db:"item_count"`
	SortOrder      int64      `db:"sort_order"`
	MergeSame      *bool      `db:"merge_same"`
	EnableMerge    bool       `db:"enable_merge"`
	CreatedAt      *time.Time `db:"created_at"`
}

const libraryCols = `id, guid, name, collection_type, is_enabled, is_virtual,
platform, kind, cover_path, cover_template, cover_title, cover_subtitle, item_count,
sort_order, merge_same, enable_merge, created_at`

// Person 对应 emby_people。
type Person struct {
	ID           int64   `db:"id"`
	ItemID       int64   `db:"item_id"`
	Name         *string `db:"name"`
	Role         *string `db:"role"`
	Image        *string `db:"image"`
	SortOrder    int64   `db:"sort_order"`
	PersonTmdbID *string `db:"person_tmdb_id"`
}

// Stream 对应 emby_media_streams。
type Stream struct {
	ID            int64   `db:"id"`
	ItemID        int64   `db:"item_id"`
	StreamIndex   int64   `db:"stream_index"`
	StreamType    string  `db:"stream_type"`
	Codec         *string `db:"codec"`
	Language      *string `db:"language"`
	DisplayTitle  *string `db:"display_title"`
	Title         *string `db:"title"`
	IsDefault     bool    `db:"is_default"`
	IsForced      bool    `db:"is_forced"`
	IsExternal    bool    `db:"is_external"`
	ExternalPath  *string `db:"external_path"`
	Channels      *int64  `db:"channels"`
	BitRate       *int64  `db:"bit_rate"`
	FrameRate     *string `db:"frame_rate"`
	VideoRange    *string `db:"video_range"`
	Profile       *string `db:"profile"`
	Level         *string `db:"level"`
	PixelFormat   *string `db:"pixel_format"`
	AspectRatio   *string `db:"aspect_ratio"`
	BitDepth      *int64  `db:"bit_depth"`
	SampleRate    *int64  `db:"sample_rate"`
	ChannelLayout *string `db:"channel_layout"`
	SampleFormat  *string `db:"sample_format"`
	// 杜比/色彩元数据列（2026-12-12 杜比参数全链）。
	CodecTag       *string `db:"codec_tag"`
	ColorPrimaries *string `db:"color_primaries"`
	ColorSpace     *string `db:"color_space"`
	ColorTransfer  *string `db:"color_transfer"`
	DvVersionMajor *int64  `db:"dv_version_major"`
	DvVersionMinor *int64  `db:"dv_version_minor"`
	DvProfile      *int64  `db:"dv_profile"`
	DvLevel        *int64  `db:"dv_level"`
	DvRpuPresent   *int64  `db:"dv_rpu_present"`
	DvElPresent    *int64  `db:"dv_el_present"`
	DvBlPresent    *int64  `db:"dv_bl_present"`
	DvBlCompatID   *int64  `db:"dv_bl_compat_id"`
	Hdr10Plus      *bool   `db:"hdr10plus"`
}

const streamCols = `id, item_id, stream_index, stream_type, codec, language,
display_title, title, is_default, is_forced, is_external, external_path,
channels, bit_rate, frame_rate, video_range, profile, level, pixel_format,
aspect_ratio, bit_depth, sample_rate, channel_layout, sample_format,
codec_tag, color_primaries, color_space, color_transfer,
dv_version_major, dv_version_minor, dv_profile, dv_level,
dv_rpu_present, dv_el_present, dv_bl_present, dv_bl_compat_id, hdr10plus`

// UMD 对应 emby_user_media_data。
type UMD struct {
	ID                    int64      `db:"id"`
	UserID                int64      `db:"user_id"`
	ItemID                int64      `db:"item_id"`
	PlaybackPositionTicks int64      `db:"playback_position_ticks"`
	MaxPositionTicks      *int64     `db:"max_position_ticks"`
	PlayCount             int64      `db:"play_count"`
	Played                bool       `db:"played"`
	IsFavorite            bool       `db:"is_favorite"`
	HideFromResume        bool       `db:"hide_from_resume"`
	LastPlayedAt          *time.Time `db:"last_played_at"`
	UpdatedAt             *time.Time `db:"updated_at"`
}

const umdCols = `id, user_id, item_id, playback_position_ticks, max_position_ticks,
play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at`

// User 对应 web_users（只读面用到的列）。
type User struct {
	ID           int64  `db:"id"`
	Username     string `db:"username"`
	IsActive     bool   `db:"is_active"`
	IsStaff      bool   `db:"is_staff"`
	ParentUserID *int64 `db:"parent_user_id"`
	// AdminRole 是 web_users.admin_role（S3 角色口径用；NULL/未知
	// 值一律按 viewer 处理，见 proto 的 normalizeRole）。
	AdminRole *string `db:"admin_role"`
}

// Segment 对应 emby_media_segments。
type Segment struct {
	ID           int64   `db:"id"`
	ItemID       int64   `db:"item_id"`
	SegmentType  string  `db:"segment_type"`
	StartTicks   *int64  `db:"start_ticks"`
	EndTicks     *int64  `db:"end_ticks"`
	Source       *string `db:"source"`
	IsSuppressed bool    `db:"is_suppressed"`
}

// 指针取值小工具（对齐 Python 的 getattr(...) or 默认 口径时用）。
func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func intVal(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func strPtr(s string) *string { return &s }

func intPtr(v int64) *int64 { return &v }
