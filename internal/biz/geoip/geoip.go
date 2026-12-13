package geoip

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
	"github.com/yunhaiadmin/aetrix-go/internal/mmdb"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// Package geoip 是 integrations/geoip.py（能力：IP 与地理位置）的
// Go 移植。提供方 none（默认）/ tencent / mmdb；结果进程内缓存
// （包级，与 Python 模块级缓存同形态）：成功按 geoip_cache_hours，
// 失败 TTL 钳 300s，缓存 ≥5000 整体清空——逐条对齐 Python。
//
// 配置读走调用方传入的 Config（biz 侧传 bizcfg.Reader，即沿用其热读
// 缓存；Python geoip 侧 TTL 30s、bizcfg 为 60s，陈旧窗口差见规格
// §14）。本包不 import biz：只认 Config 接口。

// Config 是配置读取面（biz 侧传 bizcfg.Reader）。
type Config interface {
	GetString(ctx context.Context, key, def string) string
}

// Result 是一次归属地查询的结果（字段与 Python lookup 的字典同形；
// 失败时 OK=false、Message 为给人看的原因）。
type Result struct {
	OK      bool
	Region  string
	Country string
	ISP     string
	Source  string
	Message string
	// Detail 对齐 Python lookup 结果的 detail（tencent 为
	// {"location": ...}，mmdb 为 {}）；S5b 能力中心测试用。
	Detail any
	// Cached 对齐 lookup 的 cached 标记（缓存命中为 true）。
	Cached bool
}

type cacheEntry struct {
	at     time.Time
	result Result
	ttl    time.Duration
}

var (
	geoipCacheMu sync.Mutex
	geoipCache   = map[string]cacheEntry{}
)

func value(cfg Config, ctx context.Context, key, def string) string {
	return strings.TrimSpace(cfg.GetString(ctx, key, def))
}

// geoipProvider 对齐 geoip.provider。
func Provider(ctx context.Context, cfg Config) string {
	name := strings.ToLower(value(cfg, ctx, "geoip_provider", "none"))
	if name == "tencent" || name == "mmdb" {
		return name
	}
	return "none"
}

func cacheTTL(cfg Config, ctx context.Context) time.Duration {
	raw := value(cfg, ctx, "geoip_cache_hours", "24")
	hours := int64(24)
	if raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			hours = n
		}
	}
	if hours < 0 {
		hours = 0
	}
	return time.Duration(hours) * time.Hour
}

// geoipLookup 对齐 geoip.lookup（带缓存）。
func Lookup(ctx context.Context, cfg Config, ip string) Result {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return Result{Message: "没有 IP"}
	}
	provider := Provider(ctx, cfg)
	if provider == "none" {
		return Result{Message: "未配置 IP 归属地提供方"}
	}
	now := time.Now()
	geoipCacheMu.Lock()
	if hit, ok := geoipCache[ip]; ok && now.Sub(hit.at) < hit.ttl {
		res := hit.result
		res.Cached = true
		geoipCacheMu.Unlock()
		return res
	}
	geoipCacheMu.Unlock()

	var result Result
	if provider == "tencent" {
		result = fromTencent(ctx, cfg, ip)
	} else {
		result = fromMMDB(ctx, cfg, ip)
	}
	ttl := cacheTTL(cfg, ctx)
	if !result.OK && ttl > 300*time.Second {
		ttl = 300 * time.Second
	}
	geoipCacheMu.Lock()
	if len(geoipCache) >= 5000 {
		geoipCache = map[string]cacheEntry{}
	}
	geoipCache[ip] = cacheEntry{at: now, result: result, ttl: ttl}
	geoipCacheMu.Unlock()
	return result
}

// geoipRegionOf 对齐 geoip.region_of（查不到回空串）。
func RegionOf(ctx context.Context, cfg Config, ip string) string {
	res := Lookup(ctx, cfg, ip)
	if res.OK {
		return res.Region
	}
	return ""
}

func fromTencent(ctx context.Context, cfg Config, ip string) Result {
	key := value(cfg, ctx, "geoip_tencent_key", "")
	if key == "" {
		return Result{Message: "未配置腾讯地图 Key"}
	}
	u := "https://apis.map.qq.com/ws/location/v1/ip?ip=" +
		url.QueryEscape(ip) + "&key=" + url.QueryEscape(key)
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return Result{Message: fmt.Sprintf("腾讯地图不可达：%T: %v", err, err)}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Result{Message: fmt.Sprintf("腾讯地图不可达：%T: %v", err, err)}
	}
	defer resp.Body.Close()
	body := map[string]any{}
	var rawBody []byte
	if resp.StatusCode == 200 {
		rawBody, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err := json.Unmarshal(rawBody, &body); err != nil {
			return Result{Message: fmt.Sprintf("腾讯地图不可达：%T: %v", err, err)}
		}
	}
	status, _ := body["status"].(float64)
	if status != 0 {
		msg, _ := body["message"].(string)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return Result{Message: "定位失败：" + msg}
	}
	result, _ := body["result"].(map[string]any)
	// detail = {"location": result.location}（原始 JSON 子树）。
	detail := pyjson.New()
	if parsed, perr := pyjson.Parse(rawBody); perr == nil {
		if po, isObj := parsed.(*pyjson.Obj); isObj {
			if rv, has := po.Get("result"); has {
				if ro, isObj2 := rv.(*pyjson.Obj); isObj2 {
					if lv, has2 := ro.Get("location"); has2 {
						detail.Set("location", lv)
					}
				}
			}
		}
	}
	adInfo, _ := result["ad_info"].(map[string]any)
	country := strings.TrimSpace(pyAnyStr(adInfo["nation"]))
	var parts []string
	for _, k := range []string{"nation", "province", "city", "district"} {
		p := adInfo[k]
		if p == nil {
			continue
		}
		str := pyAnyStr(p)
		if !webauth.Falsy(p) && str != "中国" {
			parts = append(parts, str)
		}
	}
	region := strings.Join(parts, " ")
	if region == "" {
		region = "未知"
	}
	return Result{
		OK: true, Region: region, Country: country,
		ISP: pyAnyStr(adInfo["isp"]), Source: "tencent",
		Detail: detail,
	}
}

// pyAnyStr 对齐 Python str(v)（None → "None"；geoip 消费点只在
// 值非空时取用，None 已在上层过滤）。
func pyAnyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return pyjson.FloatStr(t)
	case bool:
		if t {
			return "True"
		}
		return "False"
	}
	return fmt.Sprintf("%v", v)
}

func fromMMDB(ctx context.Context, cfg Config, ip string) Result {
	path := value(cfg, ctx, "geoip_mmdb_path", "")
	if path == "" {
		return Result{Message: "未配置 MMDB 文件路径"}
	}
	reader, err := mmdb.Open(path)
	if err != nil {
		return Result{Message: "库文件不存在：" + path}
	}
	defer reader.Close()
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return Result{Message: "查询失败：invalid IP"}
	}
	var record map[string]any
	if err := reader.Lookup(parsed, &record); err != nil {
		return Result{Message: fmt.Sprintf("查询失败：%T: %v", err, err)}
	}
	nameOf := func(node any) string {
		m, _ := node.(map[string]any)
		names, _ := m["names"].(map[string]any)
		if v, ok := names["zh-CN"].(string); ok && v != "" {
			return v
		}
		if v, ok := names["en"].(string); ok {
			return v
		}
		return ""
	}
	country := nameOf(record["country"])
	var parts []string
	if country != "" {
		parts = append(parts, country)
	}
	if subs, ok := record["subdivisions"].([]any); ok && len(subs) > 0 {
		if n := nameOf(subs[0]); n != "" {
			parts = append(parts, n)
		}
	}
	if n := nameOf(record["city"]); n != "" {
		parts = append(parts, n)
	}
	region := strings.Join(parts, " ")
	if region == "" {
		region = "未知"
	}
	return Result{OK: true, Region: region, Country: country, Source: "mmdb", Detail: pyjson.New()}
}

// LookupFresh 对齐 lookup(use_cache=False)：不读不写缓存。
func LookupFresh(ctx context.Context, cfg Config, ip string) Result {
	if ip == "" {
		return Result{Message: "没有 IP"}
	}
	switch Provider(ctx, cfg) {
	case "tencent":
		return fromTencent(ctx, cfg, ip)
	case "mmdb":
		return fromMMDB(ctx, cfg, ip)
	}
	return Result{Message: "未配置 IP 归属地提供方"}
}

// ResetCache 清空进程内缓存（Python 侧 geoip 能力 apply 时同口径：
// 换提供方/换配置后必须让旧结果失效）。
func ResetCache() {
	geoipCacheMu.Lock()
	geoipCache = map[string]cacheEntry{}
	geoipCacheMu.Unlock()
}
