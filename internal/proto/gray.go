package proto

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"strconv"
	"strings"
)

// go_proto_* 灰度键族的 Go 侧读取口径（规格 §10.1）。接线在
// cedar 侧（本批不做）：cedar 的拦截层读同一组键、按同一分桶决定
// 是否把请求转发到 cmd/proto；本文件把键名/分桶/回落口径钉成
// 两边共用的实现与测试向量，避免接线时各写一份漂移。
//
// 键（SystemConfig，热读；读不到/非法一律回默认=关/0）：
//   - go_proto_enabled：总开关，默认关（false）
//   - go_proto_percent：百分比 0-100，默认 0；可按片覆盖为
//     go_proto_percent_<slice>（片键存在且合法时优先）
//   - go_proto_allowlist：逗号分隔 user_id 白名单（命中直接进，
//     与第 1/2 步同口径）
//   - go_proto_base_url：Go 协议面地址，默认
//     http://aetrix-go-proto:18083（cedar 侧转发用，proto 本进程
//     只解析不使用）
//
// 分桶（与 go_relay/go_readapi 同数学：md5 前 8 位 hex 转 int
// % 100 < percent）：
//   - 用户片：md5("go_proto:<slice>:{user_id}")
//   - 静态片（static，无用户维度）：md5("go_proto:static:{path}")
//     按路径分桶；percent=100 即整面切换。
//
// 回落口径（规格 §10.2，接线时 cedar 侧执行）：读片（static/
// reads）转发失败或 5xx 在响应头出前回落 Python、4xx 权威透传；
// 认证片（auth）不回落；本批 S1 属 static 片。

// Slice 是灰度分片名（规格 §10.1）。
type Slice string

const (
	SliceStatic   Slice = "static"
	SliceReads    Slice = "reads"
	SliceWrites   Slice = "writes"
	SliceSession  Slice = "session"
	SlicePlayback Slice = "playback"
	SliceAuth     Slice = "auth"
	SliceStream   Slice = "stream"
)

// DefaultProtoBaseURL 是 go_proto_base_url 的默认（规格 §10.1）。
const DefaultProtoBaseURL = "http://aetrix-go-proto:18083"

// GrayConfig 是一次读到的灰度配置快照。
type GrayConfig struct {
	Enabled   bool
	Percent   int           // 全局百分比（已钳 0-100）
	BySlice   map[Slice]int // 片级覆盖（仅存合法片键）
	Allowlist map[int64]bool
	BaseURL   string
}

// bucket 是与 cedar 侧 _bucket 同数学的分桶函数。
func bucket(raw string) int {
	sum := md5.Sum([]byte(raw))
	v, _ := strconv.ParseUint(hex.EncodeToString(sum[:])[:8], 16, 32)
	return int(v % 100)
}

// BucketForUser 给用户片算分桶值。
func BucketForUser(slice Slice, userID int64) int {
	return bucket("go_proto:" + string(slice) + ":" + strconv.FormatInt(userID, 10))
}

// BucketForPath 给静态片按路径算分桶值（path 用不带 /emby 前缀的
// 逻辑路径，如 /System/Info）。
func BucketForPath(path string) int {
	return bucket("go_proto:static:" + path)
}

// Percent 取某片的有效百分比（片键优先、否则全局）。
func (g GrayConfig) PercentFor(slice Slice) int {
	if p, ok := g.BySlice[slice]; ok {
		return p
	}
	return g.Percent
}

// AllowsUser 判断某用户是否进该片灰度：总开关关 → 否；白名单
// 命中 → 是；否则分桶 < 百分比。
func (g GrayConfig) AllowsUser(slice Slice, userID int64) bool {
	if !g.Enabled {
		return false
	}
	if g.Allowlist[userID] {
		return true
	}
	return BucketForUser(slice, userID) < g.PercentFor(slice)
}

// AllowsPath 判断静态片某路径是否进灰度：总开关关 → 否；否则
// 路径分桶 < 静态片百分比。
func (g GrayConfig) AllowsPath(path string) bool {
	if !g.Enabled {
		return false
	}
	return BucketForPath(path) < g.PercentFor(SliceStatic)
}

// LoadGray 经 readapi 桥的 SystemConfig 热读缓存读 go_proto_* 键族。
func (s *Server) LoadGray(ctx context.Context) GrayConfig {
	get := func(key, def string) string { return s.shared.ConfigString(ctx, key, def) }
	g := GrayConfig{
		BySlice:   map[Slice]int{},
		Allowlist: map[int64]bool{},
		BaseURL:   DefaultProtoBaseURL,
	}
	g.Enabled = truthy(get("go_proto_enabled", ""))
	g.Percent = clampPercent(get("go_proto_percent", ""))
	for _, slice := range []Slice{SliceStatic, SliceReads, SliceWrites, SliceSession, SlicePlayback, SliceAuth, SliceStream} {
		if raw := strings.TrimSpace(get("go_proto_percent_"+string(slice), "")); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				g.BySlice[slice] = clampInt(v, 0, 100)
			}
		}
	}
	for _, part := range strings.Split(get("go_proto_allowlist", ""), ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil {
			g.Allowlist[id] = true
		}
	}
	if u := strings.TrimSpace(get("go_proto_base_url", "")); u != "" {
		g.BaseURL = u
	}
	return g
}

func clampPercent(raw string) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	return clampInt(v, 0, 100)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// truthy 与 Python 侧配置真值口径一致（1/true/yes/on，不分大小写）。
func truthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
