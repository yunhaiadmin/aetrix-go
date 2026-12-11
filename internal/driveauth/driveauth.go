// Package driveauth 是第 4 步 S0 凭据地基：Google Drive 服务账号
// （SA）池的唯一 Go 实现，逐项对齐 Python 现行实现
// （cedar-stack 的 emby_server/drive_auth.py 与 drive_changes.py 的
// 凭据层——SA 发现/JWT 铸币/单套令牌缓存/亲和选号/配额冷却/个人盘
// OAuth/Drive API 限流重试读口）。横切只许一套：worker 与后续
// scanner/relay 都只消费本包，不另写第二套轮换/缓存/冷却。
//
// 与 Python 的结构差异（Go 惯用形态，不改外部语义）：
//   - Python 靠模块级全局状态＋锁；Go 收敛为一个 Pool 实例（进程内
//     状态、重启重置，与 Python 同口径），由 cmd/worker 建单例注入
//     各消费者。
//   - Python 的 per-SA 换取串行锁对应 Go 的 per-SA sync.Mutex；
//     singleflight 语义一致（同 SA 不并发重复换取、不同 SA 互不阻塞）。
//   - 随机抖动走可注入的 RandFloat/RandIntN（默认 math/rand/v2），
//     对拍夹具据此钉死序列；生产口径只验分布不验逐值（规格 §6）。
//   - Drive API 全局限流用自研 tokenbucket 令牌桶（批 14 剥离 x/time/rate）（Python 是自写
//     令牌桶＋等待抖动；硬上限语义一致，等待抖动不复刻，见规格
//     §10 偏差 D-S0-3）。
//
// 安全口径：SA 私钥与 token 绝不进日志（只记 SALogID 脱敏标识）；
// 凭据原文不落盘。
package driveauth

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DRIVE_HOSTS（drive_auth.DRIVE_HOSTS，host 小写比较）。
var driveHosts = map[string]bool{
	"drive.google.com":             true,
	"drive.usercontent.google.com": true,
	"docs.google.com":              true,
	"www.googleapis.com":           true,
}

// IsDriveURL 对应 drive_auth.is_drive_url。
func IsDriveURL(raw string) bool {
	if raw == "" {
		return false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	host := urlHostname(raw)
	return driveHosts[strings.ToLower(host)]
}

// SALogID 对应 drive_auth.sa_log_id：sha256(client_email) 前 8 位
// 十六进制；空邮箱回 "-"。日志里不出现 SA 邮箱全称。
func SALogID(email string) string {
	if email == "" {
		return "-"
	}
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:])[:8]
}

// SA 是一个服务账号凭据（SA JSON 文件的消费子集）。
type SA struct {
	ClientEmail  string
	PrivateKey   string // PEM 文本（PKCS8）
	PrivateKeyID string
	ProjectID    string
	Path         string // 发现来源文件路径（进程内发现时填）
}

// Config 是 driveauth 的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	// SADir 对应 RCLONE_SA_DIR（drive_changes.SA_DIR），默认
	// /sa-accounts。
	SADir string
	// RcloneConf 对应 MOUNT_RCLONE_CONF，默认 /config/rclone/rclone.conf
	// （SA 发现兜底链第 2 条与个人盘 OAuth 凭据都读它）。
	RcloneConf string
	// FallbackSADir 是发现兜底链第 3 条（Python 写死 /opt/rclone-sa）。
	FallbackSADir string
	// TokenURL 是 OAuth token 端点（drive_changes.TOKEN_URL）；
	// 生产恒为默认值，字段可覆盖只为对拍/单测指向假端点。
	TokenURL string

	// CooldownBaseSec 对应 DRIVE_SA_COOLDOWN_SECONDS，默认 600，
	// 钳 [0, 86400]（drive_auth._env_float 口径，构造时读一次）。
	CooldownBaseSec float64
	// CooldownJitterSec 对应 DRIVE_SA_COOLDOWN_JITTER_SECONDS，
	// 默认 300，钳 [0, 86400]。
	CooldownJitterSec float64

	// Now 是单调时钟读数（缓存/亲和/冷却的到期比较基准，对应
	// Python time.monotonic）。默认 time.Now；测试可注入。
	Now func() time.Time
	// WallNow 是墙钟（JWT iat/exp 与 OAuth expiry 比较用，对应
	// Python time.time）。默认 time.Now。
	WallNow func() time.Time
	// RandFloat 返回 [0,1) 随机数（抖动用）；默认 rand/v2。
	RandFloat func() float64
	// RandIntN 返回 [0,n) 随机整数（轮换步长用）；默认 rand/v2。
	RandIntN func(n int) int
	// Log 可为 nil（降级为 slog.Default）。
	Log *slog.Logger
}

// ConfigFromEnv 按 Python 口径从 getenv 组装 Config。
func ConfigFromEnv(getenv func(string) string) Config {
	cfg := Config{
		SADir:             strings.TrimSpace(getenv("RCLONE_SA_DIR")),
		RcloneConf:        strings.TrimSpace(getenv("MOUNT_RCLONE_CONF")),
		FallbackSADir:     "/opt/rclone-sa",
		TokenURL:          tokenURLDefault,
		CooldownBaseSec:   envFloat(getenv, "DRIVE_SA_COOLDOWN_SECONDS", 600, 0, 86400),
		CooldownJitterSec: envFloat(getenv, "DRIVE_SA_COOLDOWN_JITTER_SECONDS", 300, 0, 86400),
	}
	if cfg.SADir == "" {
		cfg.SADir = "/sa-accounts"
	}
	if cfg.RcloneConf == "" {
		cfg.RcloneConf = "/config/rclone/rclone.conf"
	}
	return cfg
}

// envFloat 复刻 drive_auth._env_float：缺失/非法回默认，钳 [lo,hi]，
// 永不抛。
func envFloat(getenv func(string) string, name string, def, lo, hi float64) float64 {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	if v < lo {
		v = lo
	}
	if v > hi {
		v = hi
	}
	return v
}

// Pool 是 SA 池的进程内状态全集（对应 drive_auth＋drive_changes
// 凭据层的模块级状态收敛）。构造后可并发使用。
type Pool struct {
	cfg Config
	log *slog.Logger

	// 发现（drive_changes._discover_sa_files：发现一次、永久缓存）。
	discMu    sync.Mutex
	discDone  bool
	discFiles []string

	// SA 字典快照（drive_auth._all_sa_dicts：只缓存完整非空结果）。
	dictsMu    sync.Mutex
	dictsCache []SA

	// _cache_lock 对应物：令牌缓存/亲和/冷却/铸币锁注册表。
	mu       sync.Mutex
	tokens   map[string]tokenEntry
	affinity map[string]affinityEntry
	// S0 挂账 2（S2 接线）：亲和命中/未命中计数，AffinityStats 导出。
	affinityHits   atomic.Int64
	affinityMisses atomic.Int64
	cooldownTill   map[string]time.Time
	mintLocks      map[string]*sync.Mutex

	// 轮换计数器（drive_changes._sa_index，独立锁）。
	rotMu    sync.Mutex
	rotIndex int

	// 个人盘 OAuth 缓存（drive_changes._oauth_token_cache）。
	oauthMu    sync.Mutex
	oauthCache map[string]oauthEntry

	// Drive API 全局限流（drive_changes.ApiRateLimiter）。
	limiter *apiLimiter
	// QPS 配置接线（drive_changes.refresh_api_qps：30 秒节流刷新）。
	qpsMu        sync.Mutex
	qpsProvider  func() (float64, bool)
	qpsCheckedAt time.Time
}

type tokenEntry struct {
	token  string
	expire time.Time // p.cfg.Now() 基准
}

type affinityEntry struct {
	sa     SA
	expire time.Time
}

type oauthEntry struct {
	token  string
	expire time.Time // 墙钟基准
}

// New 建 Pool。cfg 的函数字段为空时填默认值。
func New(cfg Config) *Pool {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.WallNow == nil {
		cfg.WallNow = time.Now
	}
	if cfg.RandFloat == nil || cfg.RandIntN == nil {
		rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
		var rngMu sync.Mutex
		if cfg.RandFloat == nil {
			cfg.RandFloat = func() float64 {
				rngMu.Lock()
				defer rngMu.Unlock()
				return rng.Float64()
			}
		}
		if cfg.RandIntN == nil {
			cfg.RandIntN = func(n int) int {
				rngMu.Lock()
				defer rngMu.Unlock()
				return rng.IntN(n)
			}
		}
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = tokenURLDefault
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	p := &Pool{
		cfg:          cfg,
		log:          log.With("pkg", "driveauth"),
		tokens:       map[string]tokenEntry{},
		affinity:     map[string]affinityEntry{},
		cooldownTill: map[string]time.Time{},
		mintLocks:    map[string]*sync.Mutex{},
		oauthCache:   map[string]oauthEntry{},
		limiter:      newAPILimiter(apiQPSDefault),
	}
	return p
}

// uniform 对应 Python random.uniform(a, b)。
func (p *Pool) uniform(a, b float64) float64 {
	return a + p.cfg.RandFloat()*(b-a)
}

// ------------------------------------------------------------- SA 发现

// DiscoverSAFiles 对应 drive_changes._discover_sa_files：兜底链
// ① $RCLONE_SA_DIR（及 sa/ 子目录）→ ② rclone.conf 里 type=drive
// remote 的 service_account_file → ③ /opt/rclone-sa。发现一次、
// 永久缓存（与 Python 同口径，含空结果）。
func (p *Pool) DiscoverSAFiles() []string {
	p.discMu.Lock()
	defer p.discMu.Unlock()
	if p.discDone {
		return append([]string(nil), p.discFiles...)
	}
	files := collectJSONFiles([]string{p.cfg.SADir})
	switch {
	case len(files) > 0:
		p.log.Info("driveauth: SA discovered from dir", "count", len(files), "dir", p.cfg.SADir)
	default:
		files = saFilesFromRcloneConf(p.cfg.RcloneConf)
		if len(files) > 0 {
			p.log.Info("driveauth: SA discovered from rclone.conf", "count", len(files))
		} else {
			files = collectJSONFiles([]string{p.cfg.FallbackSADir})
			if len(files) > 0 {
				p.log.Info("driveauth: SA discovered from fallback dir", "count", len(files), "dir", p.cfg.FallbackSADir)
			} else {
				p.log.Info("driveauth: 0 service accounts discovered")
			}
		}
	}
	p.discFiles = files
	p.discDone = true
	return append([]string(nil), files...)
}

// collectJSONFiles 对应 drive_changes._collect_json_files：每个基目录
// 连同其 sa/ 子目录收集 *.json（普通文件且可读），按 realpath 去重
// 后排序。
func collectJSONFiles(dirs []string) []string {
	var candidates []string
	for _, base := range dirs {
		for _, d := range []string{base, filepath.Join(base, "sa")} {
			entries, err := os.ReadDir(d)
			if err != nil {
				continue
			}
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			for _, fn := range names {
				if !strings.HasSuffix(fn, ".json") {
					continue
				}
				full := filepath.Join(d, fn)
				fi, err := os.Stat(full)
				if err != nil || !fi.Mode().IsRegular() {
					continue
				}
				if f, err := os.Open(full); err == nil {
					f.Close()
					candidates = append(candidates, full)
				}
			}
		}
	}
	seen := map[string]bool{}
	var uniq []string
	for _, c := range candidates {
		rp, err := filepath.EvalSymlinks(c)
		if err != nil {
			rp = c
		}
		if !seen[rp] {
			seen[rp] = true
			uniq = append(uniq, c)
		}
	}
	sort.Strings(uniq)
	return uniq
}

// saFilesFromRcloneConf 对应 drive_changes._sa_files_from_rclone_conf。
func saFilesFromRcloneConf(confPath string) []string {
	conf, err := parseRcloneConf(confPath)
	if err != nil {
		return nil
	}
	var paths []string
	for _, name := range conf.sectionNames() {
		sec := conf.section(name)
		if strings.ToLower(strings.TrimSpace(sec["type"])) != "drive" {
			continue
		}
		sa := strings.TrimSpace(sec["service_account_file"])
		if sa == "" || !strings.HasSuffix(sa, ".json") {
			continue
		}
		if fi, err := os.Stat(sa); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		paths = append(paths, sa)
	}
	seen := map[string]bool{}
	var uniq []string
	for _, c := range paths {
		rp, err := filepath.EvalSymlinks(c)
		if err != nil {
			rp = c
		}
		if !seen[rp] {
			seen[rp] = true
			uniq = append(uniq, c)
		}
	}
	sort.Strings(uniq)
	return uniq
}

// readSAFile 对应 drive_auth._read_sa_file：解析失败回 nil。
func readSAFile(path string) *SA {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	sa, ok := parseSAJSON(data)
	if !ok {
		return nil
	}
	sa.Path = path
	return &sa
}

// isSADict 对应 drive_auth._is_sa_dict：client_email 与 private_key
// 都非空才算可用。
func isSAValid(sa *SA) bool {
	return sa != nil && sa.ClientEmail != "" && sa.PrivateKey != ""
}

// AllSAs 对应 drive_auth._all_sa_dicts：全部可用 SA（按 client_email
// 去重）。只缓存完整非空结果（无读取失败时）；失败路径不冻结，
// 每次重试发现（与 Python 同口径）。返回副本。
func (p *Pool) AllSAs() []SA {
	p.dictsMu.Lock()
	defer p.dictsMu.Unlock()
	if p.dictsCache != nil {
		return append([]SA(nil), p.dictsCache...)
	}
	files := p.DiscoverSAFiles()
	seen := map[string]bool{}
	var result []SA
	readFailed := false
	for _, path := range files {
		sa := readSAFile(path)
		if sa == nil {
			readFailed = true
			continue
		}
		if isSAValid(sa) && !seen[sa.ClientEmail] {
			seen[sa.ClientEmail] = true
			result = append(result, *sa)
		}
	}
	if len(result) > 0 && !readFailed {
		p.dictsCache = append([]SA(nil), result...)
	}
	return result
}

// SACount 对应 drive_auth.sa_count：发现的 SA 文件数；异常回 0。
func (p *Pool) SACount() int {
	return len(p.DiscoverSAFiles())
}

// urlHostname 取 URL 的 host（解析失败回空串）。
func urlHostname(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
