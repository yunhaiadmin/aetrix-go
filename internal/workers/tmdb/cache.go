package tmdb

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/singleflight"
)

// diskCache 是 tmdb_cache.py 的 Go 移植：信封与 Python 共读
// （{"at","v","hits","raw"}，sha1 分片键），故 Go/Python 切换后
// 缓存不冷启动。TTL：search 7 天、阴性 24h、详情 30 天；
// 单条 raw 上限 64KB（超限存截断标记）；巡检：写入量累计 32MB
// 或距上次 ≥5 分钟时删过期＋容量淘汰到 80%。
type diskCache struct {
	cfg *config.Config

	mu                sync.Mutex
	disabled          bool
	warned            bool
	writtenSincePrune int64
	lastPrune         time.Time
}

func newDiskCache(cfg *config.Config) *diskCache {
	return &diskCache{cfg: cfg}
}

func (d *diskCache) enabled() bool {
	if d.disabled {
		return false
	}
	return envx.Flag(d.cfg.Get("EMBY_TMDB_CACHE", "1"), true)
}

func (d *diskCache) dir() string {
	if v := strings.TrimSpace(d.cfg.Get("EMBY_TMDB_CACHE_DIR", "")); v != "" {
		return v
	}
	base := strings.TrimSpace(d.cfg.Get("EMBY_CACHE_DIR", ""))
	if base == "" {
		base = "/tmp/aetrix_cache"
	}
	return filepath.Join(base, "tmdb")
}

func (d *diskCache) maxBytes() int64 {
	mb := envx.IntClampDef(d.cfg.Get("EMBY_TMDB_CACHE_MB", ""), 256, 0, 0)
	if mb < 0 {
		mb = 0
	}
	return int64(mb) * 1024 * 1024
}

func (d *diskCache) ttlSearch() time.Duration {
	return time.Duration(envx.IntClampDef(d.cfg.Get("EMBY_TMDB_TTL_SEARCH", ""), 7*86400, 60, 0)) * time.Second
}

func (d *diskCache) ttlNegative() time.Duration {
	return time.Duration(envx.IntClampDef(d.cfg.Get("EMBY_TMDB_TTL_NEGATIVE", ""), 86400, 60, 0)) * time.Second
}

func (d *diskCache) ttlDetails() time.Duration {
	return time.Duration(envx.IntClampDef(d.cfg.Get("EMBY_TMDB_TTL_DETAILS", ""), 30*86400, 60, 0)) * time.Second
}

func (d *diskCache) rawMaxBytes() int64 {
	return int64(envx.IntClampDef(d.cfg.Get("EMBY_TMDB_CACHE_RAW_MAX_KB", ""), 64, 0, 0)) * 1024
}

func (d *diskCache) warnOnce(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.warned {
		d.warned = true
		// 只记一次：磁盘不可用时降级为每次都真的请求。
		_ = reason
	}
}

// keyPath 复刻 _key_path：sha1("{endpoint}|{ident}|{year}|{lang}")，前 2 位分片。
func (d *diskCache) keyPath(endpoint, ident string, year int, lang string) string {
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%d|%s", endpoint, ident, year, lang)))
	digest := hex.EncodeToString(sum[:])
	return filepath.Join(d.dir(), digest[:2], digest+".json")
}

type envelope struct {
	At   float64 `json:"at"`
	V    any     `json:"v"`
	Hits int     `json:"hits"`
	Raw  any     `json:"raw,omitempty"`
}

func (d *diskCache) loadEnvelope(path string, ttlFor func(v any) time.Duration) (bool, *envelope) {
	if !d.enabled() {
		return false, nil
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		return false, nil
	}
	var env envelope
	dec := json.NewDecoder(strings.NewReader(string(blob)))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		_ = os.Remove(path)
		return false, nil
	}
	age := time.Since(time.Unix(0, int64(env.At*1e9)))
	if age > ttlFor(env.V) {
		_ = os.Remove(path)
		return false, nil
	}
	env.Hits++
	// 命中计数写回（尽力而为）：保留 at 不动，mtime 顺带刷新（容量淘汰按 mtime）。
	d.bumpEntryHits(path, &env)
	return true, &env
}

func (d *diskCache) bumpEntryHits(path string, env *envelope) {
	blob, err := json.Marshal(env)
	if err != nil {
		return
	}
	tmp := cacheTmpPath(path)
	if err := os.WriteFile(tmp, blob, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func (d *diskCache) load(path string, ttlFor func(v any) time.Duration) (bool, any) {
	hit, env := d.loadEnvelope(path, ttlFor)
	if !hit {
		return false, nil
	}
	return true, env.V
}

func (d *diskCache) capRaw(raw any) any {
	if raw == nil {
		return nil
	}
	capBytes := d.rawMaxBytes()
	if capBytes <= 0 {
		return nil
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	if int64(len(blob)) <= capBytes {
		return raw
	}
	head := string(blob)
	if len(head) > 2048 {
		head = head[:2048]
	}
	return map[string]any{"_truncated": true, "_bytes": len(blob), "head": head}
}

func (d *diskCache) save(path string, payload any, raw any) bool {
	if !d.enabled() {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		d.mu.Lock()
		d.disabled = true
		d.mu.Unlock()
		return false
	}
	env := envelope{At: float64(time.Now().UnixNano()) / 1e9, V: payload, Hits: 0}
	if capped := d.capRaw(raw); capped != nil {
		env.Raw = capped
	}
	blob, err := json.Marshal(env)
	if err != nil {
		return false
	}
	tmp := cacheTmpPath(path)
	if err := os.WriteFile(tmp, blob, 0o644); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	d.mu.Lock()
	d.writtenSincePrune += int64(len(blob))
	due := d.writtenSincePrune >= 32*1024*1024 || time.Since(d.lastPrune) >= 300*time.Second
	d.mu.Unlock()
	if due {
		d.prune()
	}
	return true
}

// LoadSearch 读搜索缓存：hit=True 时 results 可能是 []（阴性命中）。
func (d *diskCache) LoadSearch(endpoint, normQuery string, year int, lang string) (bool, []any) {
	hit, v := d.load(d.keyPath(endpoint, normQuery, year, lang), func(v any) time.Duration {
		if v == nil {
			return d.ttlNegative()
		}
		if arr, ok := v.([]any); ok && len(arr) == 0 {
			return d.ttlNegative()
		}
		return d.ttlSearch()
	})
	if !hit {
		return false, nil
	}
	if arr, ok := v.([]any); ok {
		return true, arr
	}
	return true, []any{}
}

// SaveSearch 写搜索缓存；空列表（阴性）同样落盘，读时用更短的 TTL。
func (d *diskCache) SaveSearch(endpoint, normQuery string, year int, results []any, lang string, raw any) bool {
	if results == nil {
		results = []any{}
	}
	return d.save(d.keyPath(endpoint, normQuery, year, lang), results, raw)
}

// IsDetailsNegative 判断详情载荷是不是「坏 id」阴性标记（哨兵键 _negative）。
func IsDetailsNegative(data any) bool {
	m, ok := data.(map[string]any)
	if !ok {
		return false
	}
	b, _ := m["_negative"].(bool)
	return b
}

func isDetailsNegative(data any) bool { return IsDetailsNegative(data) }

func (d *diskCache) ttlForDetails(v any) time.Duration {
	if v == nil || IsDetailsNegative(v) {
		return d.ttlNegative()
	}
	return d.ttlDetails()
}

// LoadDetails 读详情缓存：data 可能是阴性标记。
func (d *diskCache) LoadDetails(endpoint, tmdbID, lang string) (bool, any) {
	return d.load(d.keyPath(endpoint, tmdbID, 0, lang), d.ttlForDetails)
}

// SaveDetails 写详情缓存：data 为空 = 请求失败，不落盘。
func (d *diskCache) SaveDetails(endpoint, tmdbID string, data any, lang string, raw any) bool {
	if data == nil {
		return false
	}
	return d.save(d.keyPath(endpoint, tmdbID, 0, lang), data, raw)
}

// SaveDetailsNegative 写详情阴性标记（只由真实 HTTP 404 触发）。
func (d *diskCache) SaveDetailsNegative(endpoint, tmdbID, lang string) bool {
	return d.save(d.keyPath(endpoint, tmdbID, 0, lang), map[string]any{"_negative": true}, nil)
}

// fetchSF 是全进程共享的 TMDB 回源单飞组（包级，不按 Client
// 实例隔离）：同键并发只发一次请求，等待者共享同一结果与同一
// 错误。旧 diskCache.singleFlight 只让等待者等 leader 填好缓存
// 后二次检查——leader 失败（未填缓存）时等待者群发重试，且每
// 个 Client 一份 flight 表、跨实例不合并；两点一并根治。
// 键须带端点前缀（details|/season_episodes|/…）防跨端点串味，
// 且须含生效语言等影响载荷的维度（跨实例共享结果的前提）。
var fetchSF singleflight.Group

// tmdbFlightTimeout 是单飞执行者回源的总时长上限：剥离取消
// 后也不能无限挂住等待者与单飞键，120 秒足够覆盖多 key 轮换
// 重试的正常回源，超限以瞬态错误共享给全部等待者。
const tmdbFlightTimeout = 120 * time.Second

// flightCtx 给单飞闭包派生执行上下文：WithoutCancel 剥离
// leader（首个请求方）的取消——leader 断开/超时不连累同键
// 等待者，值（如请求上下文）保留；再叠 120 秒总上限防回源
// 挂死。每个 fetchSF/searchSF 闭包第一行必须调它并 defer
// cancel，闭包内一切 ctx 使用走派生值。
func flightCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), tmdbFlightTimeout)
}

// cacheTmpSeq 给磁盘缓存写临时文件编号：tmp 名只有 pid 时，
// 同进程并发写同一键（单飞等待者齐写 episode_groups 缓存、
// 命中计数写回与保存相撞）会共用同一 tmp 文件互相截断。
var cacheTmpSeq atomic.Uint64

func cacheTmpPath(path string) string {
	return fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), cacheTmpSeq.Add(1))
}

// prune 复刻 tmdb_cache.prune：删过期（mtime 超三 TTL 最大值）＋
// 超容量按 mtime 从旧到新淘汰到 80%；残留写临时文件超 1 小时清掉。
// 限频：距上次 <5 分钟直接返回（_save 只在写满 32MB 或 ≥5 分钟时调）。
func (d *diskCache) prune() {
	if !d.enabled() {
		return
	}
	dir := d.dir()
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return
	}
	d.mu.Lock()
	if time.Since(d.lastPrune) < 300*time.Second {
		d.mu.Unlock()
		return
	}
	d.lastPrune = time.Now()
	d.writtenSincePrune = 0
	d.mu.Unlock()

	maxTTL := d.ttlSearch()
	if d.ttlNegative() > maxTTL {
		maxTTL = d.ttlNegative()
	}
	if d.ttlDetails() > maxTTL {
		maxTTL = d.ttlDetails()
	}
	maxBytes := d.maxBytes()
	type entry struct {
		path  string
		size  int64
		mtime time.Time
	}
	var kept []entry
	var total int64
	now := time.Now()
	_ = filepath.WalkDir(dir, func(path string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return nil
		}
		info, err := de.Info()
		if err != nil {
			return nil
		}
		if !strings.HasSuffix(de.Name(), ".json") {
			// 残留的写临时文件：超过 1 小时就是孤儿，清掉。
			if now.Sub(info.ModTime()) > time.Hour {
				_ = os.Remove(path)
			}
			return nil
		}
		if now.Sub(info.ModTime()) > maxTTL {
			_ = os.Remove(path)
			return nil
		}
		kept = append(kept, entry{path: path, size: info.Size(), mtime: info.ModTime()})
		total += info.Size()
		return nil
	})
	if maxBytes > 0 && total > maxBytes {
		sort.Slice(kept, func(i, j int) bool { return kept[i].mtime.Before(kept[j].mtime) })
		limit := maxBytes * 80 / 100
		for _, e := range kept {
			if total <= limit {
				break
			}
			if err := os.Remove(e.path); err == nil {
				total -= e.size
			}
		}
	}
}
