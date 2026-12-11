// Package covermirror 是第 3 步轻工人族的图床镜像工人。
//
// 逐项对齐 Python backend/emby_server/cover_mirror.py 的工人部分
// （claim_due_rows / process_row / process_mirror_batch /
// start_mirror_daemon，规格 §13.4）：总闸关一律不动；pending 全认领、
// failed 只认领过了下次时间的（逐行 UPDATE + 行数 guard，抢单并发下
// 不重复认领）；取源字节顺序 = hint 文件（指纹校验，不对 →
// source_changed，绝不将错就错）→ Images 路由 guid 解析（先按库
// guid 查 cover_path、再按条目 guid 查 poster_path）→ http(s)
// 远端下载（跟随跳转、15 秒超时、8MB 上限）；原子落盘（临时文件 +
// fsync + rename）；失败记账 attempts+1、达上限进 dead、否则 failed
// + next_attempt_at = now + 指数退避（60s 起翻倍、上限 3600s）；
// 单轮最多 20 行、每 60 秒一轮、并发数走配置（默认 1）。
//
// 与 Python 的明示差异（见规格 §13.8）：并发 >1 时 Go 用 errgroup +
// SetLimit 在共享 pgxpool 上扇出（Python 每行另开 SQLAlchemy
// session；连接池上限同为 2，背压等价）；HTTP 总超时 15s（Python
// httpx timeout=15 是分段超时，Go 是整请求上限，更严）；读口
// （apply_mirror / enqueue_mirror / classify_enqueue /
// mirror_stats / retry_mirror）属 API 层，不在本批。
package covermirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// 常量与 Python 模块常量同值。
const (
	MaxMirrorBytes     = 8 * 1024 * 1024 // 单张图上限
	DownloadTimeoutSec = 15              // 远端下载超时
	WorkerIntervalSec  = 60              // 工人轮次间隔
	WorkerBatch        = 20              // 单轮最多行数
	BackoffBaseSec     = 60              // 退避起点
	BackoffMaxSec      = 3600            // 退避上限
	MirrorDirName      = "cover-mirrors" // image_dir 下的子目录
)

// Config 是本工人的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	Enabled     bool   // COVER_MIRROR_ENABLED，默认关
	RetryMax    int    // COVER_MIRROR_RETRY_MAX，默认 3，钳 0-10
	Concurrency int    // COVER_MIRROR_WORKER_CONCURRENCY，默认 1，钳 1-4
	ImageDir    string // EMBY_IMAGE_DIR / EMBY_CACHE_DIR 派生
}

func envInt(cfg *config.Config, key string, def, min, max int) int {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
		}
	}
	if v < min {
		v = min
	}
	if max > 0 && v > max {
		v = max
	}
	return v
}

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	imageDir := strings.TrimSpace(cfg.Get("EMBY_IMAGE_DIR", ""))
	if imageDir == "" {
		base := strings.TrimSpace(cfg.Get("EMBY_CACHE_DIR", ""))
		if base == "" {
			base = "/tmp/aetrix_cache"
		}
		imageDir = filepath.Join(base, "images")
	}
	return Config{
		Enabled:     envInt(cfg, "COVER_MIRROR_ENABLED", 0, 0, 1) == 1,
		RetryMax:    envInt(cfg, "COVER_MIRROR_RETRY_MAX", 3, 0, 10),
		Concurrency: envInt(cfg, "COVER_MIRROR_WORKER_CONCURRENCY", 1, 1, 4),
		ImageDir:    imageDir,
	}
}

// Row 是一行镜像台账。
type Row struct {
	SourceHash    string
	SourceURL     string
	Source        string
	Backend       string
	Status        string
	MirrorRel     *string
	ContentType   *string
	LocalPathHint *string
	Attempts      int
	LastErrorKind *string
	NextAttemptAt *time.Time
	CreatedAt     time.Time
}

// Stats 是一轮处理统计（与 Python process_mirror_batch 的返回同键）。
type Stats struct {
	Claimed int
	Success int
	Failed  int
	Skipped int
}

// Store 是本工人对 PG + 文件系统 + HTTP 的全部需求。
type Store interface {
	// ClaimDueRows 认领到期行（pending 全认领；failed 只认领过了
	// 下次时间的；逐行 CAS，抢单并发下不重复认领）。
	ClaimDueRows(ctx context.Context, limit int) ([]Row, error)
	// ProcessRow 处理一行，返回 success / failed / skipped。
	ProcessRow(ctx context.Context, row Row) (string, error)
}

// Runner 是 cover_mirror 工人。
type Runner struct {
	cfg      Config
	store    Store
	log      *slog.Logger
	counters *workers.Counters
}

// New 建工人。
func New(cfg Config, store Store, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{
		cfg:      cfg,
		store:    store,
		log:      log.With("runner", "cover_mirror"),
		counters: workers.NewCounters(),
	}
}

func (r *Runner) Name() string                { return "cover_mirror" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunBatch(ctx)
	return err
}

// Run 是守护循环：每 60 秒一轮（总闸关时空转等待）。
func (r *Runner) Run(ctx context.Context) error {
	for {
		if _, err := r.RunBatch(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("cover mirror round failed", "error", err)
			r.counters.Inc("round_errors")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(WorkerIntervalSec * time.Second):
		}
	}
}

// RunBatch 跑一轮；失败只记日志、不抛。
func (r *Runner) RunBatch(ctx context.Context) (Stats, error) {
	var res Stats
	r.counters.Inc("rounds")
	if !r.cfg.Enabled {
		return res, nil
	}
	rows, err := r.store.ClaimDueRows(ctx, WorkerBatch)
	if err != nil {
		r.log.Warn("cover mirror claim failed", "error", err)
		return res, nil
	}
	if len(rows) == 0 {
		return res, nil
	}
	res.Claimed = len(rows)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(r.cfg.Concurrency)
	outcomes := make([]string, len(rows))
	for i, row := range rows {
		i, row := i, row
		g.Go(func() error {
			outcome, err := r.store.ProcessRow(gctx, row)
			if err != nil {
				r.log.Warn("cover mirror row failed",
					"source_hash", row.SourceHash, "error", err)
				outcome = "failed"
			}
			outcomes[i] = outcome
			return nil
		})
	}
	_ = g.Wait()
	for _, o := range outcomes {
		switch o {
		case "success":
			res.Success++
		case "failed":
			res.Failed++
		case "skipped":
			res.Skipped++
		}
	}
	r.counters.Add("claimed", int64(res.Claimed))
	r.counters.Add("success", int64(res.Success))
	r.counters.Add("failed", int64(res.Failed))
	r.log.Info("cover mirror round",
		"claimed", res.Claimed, "success", res.Success,
		"failed", res.Failed, "skipped", res.Skipped)
	return res, nil
}

// ---- 纯函数：指纹 / 扩展名 / 退避（与 Python 逐字同口径） ----

// SourceFingerprint 复刻 source_fingerprint：本地文件在 → 大小+mtime；
// 否则 URL 本身。
func SourceFingerprint(url, localPath string) string {
	if localPath != "" {
		if st, err := os.Stat(localPath); err == nil {
			return fmt.Sprintf("local:%d:%d", st.Size(), st.ModTime().UnixNano())
		}
	}
	return "url:" + url
}

// SourceHash 复刻 source_hash：指纹的 SHA-256。
func SourceHash(url, localPath string) string {
	sum := sha256.Sum256([]byte(SourceFingerprint(url, localPath)))
	return hex.EncodeToString(sum[:])
}

// IsMirrorable 复刻 is_mirrorable：svg/none 永不；borrow 只认 http(s)
// 远端且子开关开；render/uploaded/collage 有 URL 即可。
func IsMirrorable(source, url string, borrowOK bool) bool {
	if url == "" {
		return false
	}
	switch source {
	case "render", "uploaded", "collage":
		return true
	case "borrow":
		if !borrowOK {
			return false
		}
		lowered := strings.ToLower(url)
		return strings.HasPrefix(lowered, "https://") || strings.HasPrefix(lowered, "http://")
	}
	return false
}

var contentTypeToExt = map[string]string{
	"image/jpeg":    ".jpg",
	"image/png":     ".png",
	"image/webp":    ".webp",
	"image/gif":     ".gif",
	"image/svg+xml": ".svg",
}

var extToContentType = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".gif":  "image/gif",
	".svg":  "image/svg+xml",
}

var knownExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true,
	".webp": true, ".gif": true, ".svg": true,
}

// SniffExt 复刻 _sniff_ext：按文件头猜扩展名。
func SniffExt(data []byte) string {
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return ".jpg"
	}
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return ".png"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return ".webp"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return ".gif"
	}
	return ""
}

// ExtFor 复刻 _ext_for：本地文件取后缀（须在已知集内），远端取
// content-type 映射，都没有则按文件头猜；猜不出返回 ""（调用方记
// unknown_type）。
func ExtFor(data []byte, contentType, localPath string) string {
	if localPath != "" {
		ext := strings.ToLower(filepath.Ext(localPath))
		if knownExts[ext] {
			return ext
		}
	}
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if mapped, ok := contentTypeToExt[ct]; ok {
		return mapped
	}
	return SniffExt(data)
}

// ContentTypeForExt 是 _EXT_TO_CONTENT_TYPE 的查表。
func ContentTypeForExt(ext string) string { return extToContentType[ext] }

// BackoffSec 复刻 _backoff_sec：60s 起，翻倍，上限 3600s。
// attempts 是记账后的新计数。
func BackoffSec(attempts int) int {
	if attempts < 1 {
		attempts = 1
	}
	sec := BackoffBaseSec
	for i := 1; i < attempts; i++ {
		sec *= 2
		if sec >= BackoffMaxSec {
			return BackoffMaxSec
		}
	}
	if sec > BackoffMaxSec {
		sec = BackoffMaxSec
	}
	return sec
}

var imagesRouteRe = regexp.MustCompile(`^/emby/Items/([^/]+)/Images/Primary$`)

// ImagesRouteGUID 复刻 _IMAGES_ROUTE_RE：Images 路由形态返回 guid，否则 ""。
func ImagesRouteGUID(url string) string {
	m := imagesRouteRe.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return ""
	}
	return m[1]
}

// NewHTTPClient 建远端下载客户端（15 秒总超时、跟随跳转）。
func NewHTTPClient() *http.Client {
	return &http.Client{Timeout: DownloadTimeoutSec * time.Second}
}
