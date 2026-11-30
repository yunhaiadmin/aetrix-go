// Package drivechanges 是第 4 步 S1 的 Drive Changes 增量同步工人。
//
// 逐项对齐 Python backend/emby_server/drive_changes.py 的 poll_once
// 语义（规格 scan-scrape-spec §4 S1 / §6 对拍判据）：逐盘轮询 Drive
// Changes API，page token 存 system_configs（键 drive_changes_page_
// token_<drive_id>），只在「映射 + 入队 + 软删」全部成功后才推进；
// 变化映射成库文件路径前缀后走 Redis 扫描桥入队（scan_queue_redis
// .push_scan_request 的跨进程契约，见 redisbridge.go）；删除事件直接
// 软删标记可见条目（定向扫描恒跳清理，靠触发扫描清不掉）；每轮写
// chase_run 历史与 system_configs 心跳（drive_changes_heartbeat）。
//
// 与 Python 的结构差异（行为等价，见规格 S1 实现回填的偏差清单）：
//   - Python 在 worker 进程内调 scan_queue.enqueue_targeted（进程内
//     队列）；Go 工人是独立进程，只能走 Redis 桥。桥的现行消费者只读
//     library_id/trigger/force_full，未知键忽略 → 实际执行整库增量扫
//     （Python 自身在 enqueue_targeted 不可用时的回落口径）；载荷额外
//     携带 limit_prefixes/targeted 两键，待 S4 消费者接线后恢复定向
//     精度（D-S1-1/D-S1-2）。
//   - parents walk 按 §6 强化项并发化：同一盘内多条变化的祖先解析用
//     errgroup + SetLimit 并行、共享进程内缓存（同祖先只查一次）；
//     Python 是逐条串行 walk。产出是集合，结果与串行全等。
//   - Python 的 DRIVE_CHANGES_ENABLED 是进程内总闸；Go 侧对应框架
//     开关 GO_WORKER_DRIVE_CHANGES_ENABLED（默认关，关 = Runner 不
//     注册），pollOnce 不再重复判（口径见规格回填）。
package drivechanges

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// 常量与 Python 模块常量同值。
const (
	DefaultIntervalSec  = 300   // DRIVE_CHANGES_INTERVAL 默认
	MinIntervalSec      = 60    // DRIVE_CHANGES_INTERVAL 下限
	DefaultJitterRatio  = 0.2   // DRIVE_CHANGES_JITTER_RATIO 默认
	DefaultDeadRetrySec = 86400 // DRIVE_CHANGES_DEAD_RETRY_SEC 默认
	MinDeadRetrySec     = 3600  // DRIVE_CHANGES_DEAD_RETRY_SEC 下限

	PageTokenKeyPrefix   = "drive_changes_page_token_"
	PageTokenDescription = "Drive Changes API page token（增量发现用）"
	HeartbeatKey         = "drive_changes_heartbeat"
	HeartbeatDescription = "Drive Changes 守护线程心跳（管理后台跨进程读）"

	FolderMimeType = "application/vnd.google-apps.folder"

	GuardMaxPages = 1000  // DRIVE_PAGE_GUARD_MAX_PAGES
	GuardMaxItems = 20000 // DRIVE_PAGE_GUARD_MAX_ITEMS

	StartupDelaySec = 60 // 守护循环启动先等 60 秒（让主流程先完成）

	changesFields = "changes(fileId,removed,file(id,name,parents,mimeType,trashed)),newStartPageToken,nextPageToken"
)

// videoExts 对应 drive_changes._VIDEO_EXTS。
var videoExts = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".mov": true, ".wmv": true,
	".flv": true, ".webm": true, ".m2ts": true, ".ts": true, ".mpg": true,
	".mpeg": true, ".rmvb": true, ".rm": true, ".asf": true, ".3gp": true,
	".f4v": true, ".iso": true,
}

// IsVideoName 复刻 _is_video_name：os.path.splitext 取扩展名小写比对。
func IsVideoName(name string) bool {
	return videoExts[strings.ToLower(pythonSplitextExt(name))]
}

// pythonSplitextExt 复刻 os.path.splitext 的扩展名部分：以基名里最后
// 一个点切分，但最后一个点之前必须存在非点字符才算有扩展名
// （".mp4" 无扩展名、"a.mkv" 的扩展名是 ".mkv"）。
func pythonSplitextExt(name string) string {
	base := name
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	dot := strings.LastIndex(base, ".")
	if dot < 0 {
		return ""
	}
	for i := 0; i < dot; i++ {
		if base[i] != '.' {
			return base[dot:]
		}
	}
	return ""
}

// Config 是本工人的全部旋钮。
type Config struct {
	IntervalSec  int     // DRIVE_CHANGES_INTERVAL，默认 300，下限 60
	JitterRatio  float64 // DRIVE_CHANGES_JITTER_RATIO，默认 0.2，钳 [0, 0.5]
	DeadRetrySec int     // DRIVE_CHANGES_DEAD_RETRY_SEC，默认 86400，下限 3600
	// APIBase 是 Drive API 基址覆盖（仅对拍/测试用；空 =
	// https://www.googleapis.com），形态同 probe.DriveAPIBase。
	APIBase string
	// RcloneConf 是 discover_drives 的解析对象（与 driveauth.Config
	// .RcloneConf 同源，默认 /config/rclone/rclone.conf）。
	RcloneConf string
	// ParentConcurrency 是 parents walk 的并发上限（§6 强化项），
	// 默认 8，钳 [1, 32]。
	ParentConcurrency int

	// RandFloat 返回 [0,1) 随机数（间隔抖动用）；默认 rand/v2。
	RandFloat func() float64
	// Now 是墙钟（dead 退避与心跳/软删时间戳用）；默认 time.Now。
	Now func() time.Time
}

func envInt(cfg *config.Config, key string, def, min int) int {
	v := cfg.GetInt(key, def)
	if v < min {
		v = min
	}
	return v
}

func envFloat(cfg *config.Config, key string, def, lo, hi float64) float64 {
	raw := strings.TrimSpace(cfg.Get(key, ""))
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

// ConfigFromEnv 按 Python 口径从配置层组装 Config。rcloneConf 由调用
// 方从 driveauth.ConfigFromEnv 同源传入（MOUNT_RCLONE_CONF）。
func ConfigFromEnv(cfg *config.Config, rcloneConf string) Config {
	if rcloneConf == "" {
		rcloneConf = "/config/rclone/rclone.conf"
	}
	return Config{
		IntervalSec:       envInt(cfg, "DRIVE_CHANGES_INTERVAL", DefaultIntervalSec, MinIntervalSec),
		JitterRatio:       envFloat(cfg, "DRIVE_CHANGES_JITTER_RATIO", DefaultJitterRatio, 0, 0.5),
		DeadRetrySec:      envInt(cfg, "DRIVE_CHANGES_DEAD_RETRY_SEC", DefaultDeadRetrySec, MinDeadRetrySec),
		RcloneConf:        rcloneConf,
		ParentConcurrency: envInt(cfg, "DRIVE_CHANGES_PARENT_CONCURRENCY", 8, 1),
	}
}

func (c Config) apiBase() string {
	if strings.TrimSpace(c.APIBase) != "" {
		return strings.TrimRight(c.APIBase, "/")
	}
	return "https://www.googleapis.com"
}

func (c Config) changesTokenURL() string { return c.apiBase() + "/drive/v3/changes/startPageToken" }
func (c Config) changesListURL() string  { return c.apiBase() + "/drive/v3/changes" }
func (c Config) filesGetURL(fileID string) string {
	return c.apiBase() + "/drive/v3/files/" + fileID
}

func (c Config) parentConcurrency() int {
	if c.ParentConcurrency < 1 {
		return 8
	}
	if c.ParentConcurrency > 32 {
		return 32
	}
	return c.ParentConcurrency
}

// DriveClient 是本工人对凭据池的全部需求（*driveauth.Pool 满足）。
type DriveClient interface {
	TokenForDrive(ctx context.Context, driveID string, forceRefresh bool) (string, error)
	APIGet(ctx context.Context, token, rawURL string, params map[string]string) (map[string]any, int, error)
	SACount() int
}

// Stats 是一轮 poll 的统计（与 Python poll_once 返回同键）。
type Stats struct {
	Drives        int
	Changes       int
	Libraries     int
	Errors        int
	RemovedMarked int
}

// fileMeta 是 Drive 文件的路径构建元数据（changes 的 file 子对象或
// files.get 的返回）。
type fileMeta struct {
	ID       string
	Name     string
	Parents  []string
	MimeType string
	Trashed  bool
}

// change 是一条 Drive change（changes.list 的一项）。
type change struct {
	FileID  string
	Removed bool
	File    *fileMeta
}

func parseFileMeta(m map[string]any) *fileMeta {
	if m == nil {
		return nil
	}
	fm := &fileMeta{}
	fm.ID, _ = m["id"].(string)
	fm.Name, _ = m["name"].(string)
	fm.MimeType, _ = m["mimeType"].(string)
	fm.Trashed, _ = m["trashed"].(bool)
	if parents, ok := m["parents"].([]any); ok {
		for _, p := range parents {
			if s, ok := p.(string); ok {
				fm.Parents = append(fm.Parents, s)
			}
		}
	}
	return fm
}

func parseChange(m map[string]any) change {
	var ch change
	ch.FileID, _ = m["fileId"].(string)
	ch.Removed, _ = m["removed"].(bool)
	if f, ok := m["file"].(map[string]any); ok {
		ch.File = parseFileMeta(f)
	}
	return ch
}

// removedFileIDs 复刻 _removed_file_ids：removed 或 file.trashed 的
// fileId，去重保序。
func removedFileIDs(changes []change) []string {
	var out []string
	seen := map[string]bool{}
	for _, ch := range changes {
		trashed := ch.File != nil && ch.File.Trashed
		if !ch.Removed && !trashed {
			continue
		}
		if ch.FileID == "" || seen[ch.FileID] {
			continue
		}
		seen[ch.FileID] = true
		out = append(out, ch.FileID)
	}
	return out
}

// pageGuardError 对应 DrivePageGuardError（分页护栏停表）。
type pageGuardError struct{ msg string }

func (e *pageGuardError) Error() string { return e.msg }

// pageGuardReason 复刻 _page_guard_reason：只在还有下一页时判。
func pageGuardReason(pages, total int, requestToken, nextToken string) string {
	if nextToken == requestToken {
		return "nextPageToken 卡住（与本页请求 token 相同）"
	}
	if pages >= GuardMaxPages {
		return fmt.Sprintf("页数达到上限 %d", GuardMaxPages)
	}
	if total >= GuardMaxItems {
		return fmt.Sprintf("条数达到上限 %d", GuardMaxItems)
	}
	return ""
}

// sortKeys 是 map 键的稳定排序（Python sorted(set) 同口径）。
func sortKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// truncate500 复刻 str(exc)[:500]（按字节截，Python 按字符；错误文本
// 绝大多数为 ASCII，差异只出现在超长中文报错的尾部截断点）。
func truncate500(s string) string {
	if len(s) > 500 {
		return s[:500]
	}
	return s
}
