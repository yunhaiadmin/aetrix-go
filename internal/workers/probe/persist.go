package probe

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PersistLib 是 mediainfo_persist 的移植：探测结果落盘为
// <dir>/<guid 前两位分片>/<guid>-mediainfo.json，重启/重扫时先试
// 恢复（指纹校验 size＋mtime），零探测补回条目信息。
type PersistLib struct {
	cfg   Config
	store Store
}

// NewPersistLib 建持久化库。
func NewPersistLib(cfg Config, store Store) *PersistLib {
	return &PersistLib{cfg: cfg, store: store}
}

type persistPayload struct {
	Version   int             `json:"version"`
	ItemGUID  string          `json:"item_guid"`
	ProbedAt  string          `json:"probed_at"`
	FileMtime *float64        `json:"file_mtime"`
	FileSize  *int64          `json:"file_size"`
	Media     persistMedia    `json:"media"`
	Streams   []persistStream `json:"streams"`
	Chapters  []Chapter       `json:"chapters"`
}

type persistMedia struct {
	VideoCodec    *string `json:"video_codec"`
	AudioCodec    *string `json:"audio_codec"`
	Width         *int    `json:"width"`
	Height        *int    `json:"height"`
	Bitrate       *int64  `json:"bitrate"`
	DurationTicks *int64  `json:"duration_ticks"`
	Container     *string `json:"container"`
	MoovPosition  *string `json:"moov_position"`
}

type persistStream struct {
	StreamIndex   int     `json:"stream_index"`
	StreamType    string  `json:"stream_type"`
	Codec         *string `json:"codec"`
	Language      *string `json:"language"`
	DisplayTitle  *string `json:"display_title"`
	Title         *string `json:"title"`
	Channels      *int    `json:"channels"`
	BitRate       *int64  `json:"bit_rate"`
	FrameRate     *string `json:"frame_rate"`
	VideoRange    *string `json:"video_range"`
	Profile       *string `json:"profile"`
	Level         *string `json:"level"`
	PixelFormat   *string `json:"pixel_format"`
	AspectRatio   *string `json:"aspect_ratio"`
	BitDepth      *int    `json:"bit_depth"`
	SampleRate    *int    `json:"sample_rate"`
	ChannelLayout *string `json:"channel_layout"`
	SampleFormat  *string `json:"sample_format"`
	// 杜比/色彩元数据（2026-12-12；旧文件无这些键，恢复时为 nil）。
	CodecTag       *string `json:"codec_tag,omitempty"`
	ColorPrimaries *string `json:"color_primaries,omitempty"`
	ColorSpace     *string `json:"color_space,omitempty"`
	ColorTransfer  *string `json:"color_transfer,omitempty"`
	DvVersionMajor *int    `json:"dv_version_major,omitempty"`
	DvVersionMinor *int    `json:"dv_version_minor,omitempty"`
	DvProfile      *int    `json:"dv_profile,omitempty"`
	DvLevel        *int    `json:"dv_level,omitempty"`
	DvRpuPresent   *int    `json:"dv_rpu_present,omitempty"`
	DvElPresent    *int    `json:"dv_el_present,omitempty"`
	DvBlPresent    *int    `json:"dv_bl_present,omitempty"`
	DvBlCompatID   *int    `json:"dv_bl_compat_id,omitempty"`
	Hdr10Plus      *bool   `json:"hdr10plus,omitempty"`
}

func safeGUID(guid string) string {
	var b strings.Builder
	for _, r := range guid {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "noguid"
	}
	return b.String()
}

func (p *PersistLib) pathFor(guid string) string {
	safe := safeGUID(guid)
	shard := safe
	if len(safe) >= 2 {
		shard = safe[:2]
	}
	return filepath.Join(p.cfg.PersistDir, shard, safe+"-mediainfo.json")
}

// Serialize 对应 persist_lib.serialize：仅条目已有 video_codec 或
// width 时落盘；写 tmp 后 rename 原子替换。错误只回传，调用方
// （_finish ok 分支）仅记 debug 日志、不影响探测结果。
func (p *PersistLib) Serialize(ctx context.Context, item *ItemRow) error {
	if !p.cfg.PersistWritable() {
		return nil
	}
	if item.VideoCodec == "" && item.Width == 0 {
		return nil
	}
	rows, err := p.store.ListInternalStreams(ctx, item.ID)
	if err != nil {
		return err
	}
	payload := persistPayload{
		Version:  1,
		ItemGUID: item.GUID,
		ProbedAt: time.Now().Format("2006-01-02T15:04:05"),
		Media: persistMedia{
			VideoCodec:    strOrNil(item.VideoCodec),
			AudioCodec:    strOrNil(item.AudioCodec),
			Width:         intOrNil(item.Width),
			Height:        intOrNil(item.Height),
			Bitrate:       int64OrNil(item.Bitrate),
			DurationTicks: int64OrNil(item.DurationTicks),
			Container:     strOrNil(item.Container),
			MoovPosition:  strOrNil(item.MoovPosition),
		},
	}
	if item.HasFileMtime {
		mt := item.FileMtime
		payload.FileMtime = &mt
	}
	if item.Size != 0 {
		sz := item.Size
		payload.FileSize = &sz
	}
	for _, r := range rows {
		payload.Streams = append(payload.Streams, persistStream{
			StreamIndex: r.StreamIndex, StreamType: r.StreamType,
			Codec: r.Codec, Language: r.Language, DisplayTitle: r.DisplayTitle,
			Title: r.Title, Channels: r.Channels, BitRate: r.BitRate,
			FrameRate: r.FrameRate, VideoRange: r.VideoRange, Profile: r.Profile,
			Level: r.Level, PixelFormat: r.PixelFormat, AspectRatio: r.AspectRatio,
			BitDepth: r.BitDepth, SampleRate: r.SampleRate,
			ChannelLayout: r.ChannelLayout, SampleFormat: r.SampleFormat,
			CodecTag: r.CodecTag, ColorPrimaries: r.ColorPrimaries,
			ColorSpace: r.ColorSpace, ColorTransfer: r.ColorTransfer,
			DvVersionMajor: r.DvVersionMajor, DvVersionMinor: r.DvVersionMinor,
			DvProfile: r.DvProfile, DvLevel: r.DvLevel,
			DvRpuPresent: r.DvRpuPresent, DvElPresent: r.DvElPresent,
			DvBlPresent: r.DvBlPresent, DvBlCompatID: r.DvBlCompatID,
			Hdr10Plus: r.Hdr10Plus,
		})
	}
	if item.ChaptersJSON != "" {
		var chapters []Chapter
		if err := json.Unmarshal([]byte(item.ChaptersJSON), &chapters); err == nil {
			payload.Chapters = chapters
		}
	}
	data, err := marshalJSONNoEscape(payload)
	if err != nil {
		return err
	}
	dst := p.pathFor(item.GUID)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, []byte(data), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// TryDeserialize 对应 persist_lib.deserialize：读盘→指纹校验→只填空
// 写回。返回是否恢复成功（调用方还要再验 has_internal_streams）。
func (p *PersistLib) TryDeserialize(ctx context.Context, item *ItemRow) (bool, error) {
	if !p.cfg.PersistEnabled() {
		return false, nil
	}
	data, err := os.ReadFile(p.pathFor(item.GUID))
	if err != nil {
		return false, nil
	}
	var payload persistPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return false, nil
	}
	if payload.Version != 1 || payload.ItemGUID != item.GUID {
		return false, nil
	}
	// 指纹校验（_fingerprint_match）：以 DB 列为准（item.size /
	// item.file_mtime，非 os.stat）；size 两侧都非 0 且相等；mtime
	// 两侧都非 0 时才比对（差 ≤1s）——0 在 Python 口径里是「缺失」。
	if payload.FileSize == nil || *payload.FileSize == 0 || item.Size == 0 ||
		*payload.FileSize != item.Size {
		return false, nil
	}
	if payload.FileMtime != nil && *payload.FileMtime != 0 && item.FileMtime != 0 {
		if math.Abs(*payload.FileMtime-item.FileMtime) > 1.0 {
			return false, nil
		}
	}
	m := payload.Media
	if (m.VideoCodec == nil || *m.VideoCodec == "") && (m.Width == nil || *m.Width == 0) {
		return false, nil
	}
	media := RestoreMedia{
		VideoCodec:    strValOf(m.VideoCodec),
		AudioCodec:    strValOf(m.AudioCodec),
		Width:         intValOf(m.Width),
		Height:        intValOf(m.Height),
		Bitrate:       int64ValOf(m.Bitrate),
		DurationTicks: int64ValOf(m.DurationTicks),
		Container:     strValOf(m.Container),
		MoovPosition:  strValOf(m.MoovPosition),
	}
	var streams []StreamInfo
	for _, s := range payload.Streams {
		streams = append(streams, StreamInfo{
			StreamIndex: s.StreamIndex, StreamType: s.StreamType,
			Codec: s.Codec, Language: strValOf(s.Language),
			DisplayTitle: s.DisplayTitle, Title: s.Title,
			Channels: s.Channels, BitRate: int64ValOf(s.BitRate),
			FrameRate: s.FrameRate, VideoRange: s.VideoRange, Profile: s.Profile,
			Level: s.Level, PixelFormat: s.PixelFormat, AspectRatio: s.AspectRatio,
			BitDepth: s.BitDepth, SampleRate: s.SampleRate,
			ChannelLayout: s.ChannelLayout, SampleFormat: s.SampleFormat,
			CodecTag: s.CodecTag, ColorPrimaries: s.ColorPrimaries,
			ColorSpace: s.ColorSpace, ColorTransfer: s.ColorTransfer,
			DvVersionMajor: s.DvVersionMajor, DvVersionMinor: s.DvVersionMinor,
			DvProfile: s.DvProfile, DvLevel: s.DvLevel,
			DvRpuPresent: s.DvRpuPresent, DvElPresent: s.DvElPresent,
			DvBlPresent: s.DvBlPresent, DvBlCompatID: s.DvBlCompatID,
			Hdr10Plus: s.Hdr10Plus,
		})
	}
	if err := p.store.ApplyRestore(ctx, item.ID, media, streams, payload.Chapters); err != nil {
		return false, err
	}
	return true, nil
}

func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func intOrNil(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}

func int64OrNil(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

func strValOf(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func intValOf(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func int64ValOf(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
