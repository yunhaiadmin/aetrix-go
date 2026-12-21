package scan

// provider.go —— 本机/rclone 两类来源提供者（mounts.py + mount_rclone.py
// 的提供者面移植；Drive 形态的生产挂载不存在，drive 来源在 sources.go
// 里以 S0 driveauth 客户端单独承接）。
//
// 口径要点（与 Python 对齐）：
//   - 本机 .strm 读内容当直链（local_play_target）；
//   - rclone 列目录只用 RC POST /operations/list，fs 取挂载 path 去
//     rclone: 前缀、回落 config fs/remote；rc_url 取 config、回落全局 env；
//   - 哈希偏好 md5>sha-1>sha-256（RC 模式实测一般为空，照原样透传）；
//   - walk 子目录失败收集后统一报错、根目录失败直接报错
//     （RemoteMount.walk_media 口径）；目录遍历剪原盘子树（disc_filter）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// VideoExts 是 scanner.VIDEO_EXTS（媒体扩展名集合，小写带点）。
var VideoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".wmv": true,
	".flv": true, ".webm": true, ".m4v": true, ".mpg": true, ".mpeg": true,
	".ts": true, ".m2ts": true, ".mts": true, ".rmvb": true, ".rm": true,
	".3gp": true, ".iso": true, ".strm": true, ".vob": true, ".m2v": true,
	".f4v": true, ".asf": true, ".divx": true, ".ogv": true, ".xvid": true,
}

// IsVideoExt 判断扩展名（带点）是否媒体文件。
func IsVideoExt(ext string) bool { return VideoExts[strings.ToLower(ext)] }

// 原盘结构目录（disc_filter.DISC_STRUCTURE_DIRS）。
var discStructureDirs = map[string]bool{
	"BDMV": true, "VIDEO_TS": true, "CERTIFICATE": true, "AUXDATA": true, "SSIF": true,
}

// IsDiscSubtreeDir 目录名本身就是原盘结构的一层。
func IsDiscSubtreeDir(name string) bool {
	return discStructureDirs[strings.ToUpper(strings.TrimSpace(name))]
}

// IsDiscSubtreeRel 路径任意一段目录（最后一段是文件名不算）是原盘结构。
func IsDiscSubtreeRel(rel string) bool {
	if rel == "" {
		return false
	}
	parts := strings.FieldsFunc(strings.ReplaceAll(rel, "\\", "/"), func(r rune) bool { return r == '/' })
	if len(parts) <= 1 {
		return false
	}
	for _, p := range parts[:len(parts)-1] {
		if IsDiscSubtreeDir(p) {
			return true
		}
	}
	return false
}

// StrmContainer 直链里能看出真实容器就用它，否则 "strm"
// （mounts.strm_container，候选集 REMOTE_MEDIA_EXTS≈VIDEO_EXTS）。
func StrmContainer(rawurl string) string {
	suffix := ""
	if u, err := url.Parse(rawurl); err == nil {
		suffix = strings.TrimPrefix(strings.ToLower(path.Ext(u.Path)), ".")
	}
	if suffix != "" && suffix != "strm" && VideoExts["."+suffix] {
		return suffix
	}
	return "strm"
}

var driveIDPatterns = []*regexp.Regexp{
	regexp.MustCompile(`/file/d/([A-Za-z0-9_-]{10,})`),
	regexp.MustCompile(`[?&]id=([A-Za-z0-9_-]{10,})`),
	regexp.MustCompile(`/d/([A-Za-z0-9_-]{10,})`),
}

// DriveFileIDFromURL 从 Drive 直链里提取 file id（_drive_file_id_from_url）。
func DriveFileIDFromURL(rawurl string) string {
	for _, re := range driveIDPatterns {
		if m := re.FindStringSubmatch(rawurl); m != nil {
			return m[1]
		}
	}
	return ""
}

// StrmURL 取 .strm 内容里的第一条可用直链（strm_url）。
func StrmURL(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
			return line
		}
	}
	return ""
}

// LocalPlayTarget 本机文件的播放目标；.strm 读内容当直链。
func LocalPlayTarget(p string) (PlayTarget, error) {
	if strings.EqualFold(filepath.Ext(p), ".strm") {
		b, err := os.ReadFile(p)
		if err != nil {
			return PlayTarget{}, fmt.Errorf("读取 STRM 文件失败: %s (%v)", p, err)
		}
		u := StrmURL(string(b))
		if u == "" {
			return PlayTarget{}, fmt.Errorf("STRM 文件里没有可用的直链: %s", p)
		}
		return PlayTarget{Value: u, Headers: map[string]string{}}, nil
	}
	return PlayTarget{Value: p}, nil
}

// ParseMountPath 解析 mount://<id>/<rel>（mounts.parse_mount_path）。
func ParseMountPath(p string) (int64, string, bool) {
	const prefix = "mount://"
	if !strings.HasPrefix(p, prefix) {
		return 0, "", false
	}
	rest := p[len(prefix):]
	idPart, rel, _ := strings.Cut(rest, "/")
	if idPart == "" {
		return 0, "", false
	}
	for _, r := range idPart {
		if r < '0' || r > '9' {
			return 0, "", false
		}
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil {
		return 0, "", false
	}
	if rel == "" {
		rel = "/"
	} else {
		rel = "/" + rel
	}
	return id, rel, true
}

// MountPathStr mount://<id>/<rel>（mounts.mount_path）。
func MountPathStr(mountID int64, rel string) string {
	return fmt.Sprintf("mount://%d/%s", mountID, strings.Trim(rel, "/"))
}

// ---------------- 本机提供者 ----------------

// LocalProvider 本机目录提供者。
type LocalProvider struct {
	Root string
}

// LocalRoot 返回根目录。
func (p *LocalProvider) LocalRoot() string { return p.Root }

// ListDir 列一层目录。rel 相对 Root（"" 或 "/" = 根）。
// 本机列举是快速系统调用，ctx 只做入口检查。
func (p *LocalProvider) ListDir(ctx context.Context, rel string) ([]MountEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := p.Root
	if rel != "" && rel != "/" {
		dir = filepath.Join(p.Root, filepath.FromSlash(strings.TrimPrefix(rel, "/")))
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]MountEntry, 0, len(ents))
	for _, e := range ents {
		var size int64
		var modTS float64
		if info, ierr := e.Info(); ierr == nil {
			size = info.Size()
			modTS = float64(info.ModTime().UnixNano()) / 1e9
		}
		out = append(out, MountEntry{Name: e.Name(), IsDir: e.IsDir(), Size: size, ModTS: modTS})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// WalkMedia 递归收集媒体文件（剪原盘子树）。
func (p *LocalProvider) WalkMedia(subpath string) ([]MountFile, error) {
	base := p.Root
	if subpath != "" && subpath != "/" {
		base = filepath.Join(p.Root, filepath.FromSlash(strings.TrimPrefix(subpath, "/")))
	}
	var out []MountFile
	err := filepath.WalkDir(base, func(fp string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if fp != base && IsDiscSubtreeDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !IsVideoExt(filepath.Ext(d.Name())) {
			return nil
		}
		rel, rerr := filepath.Rel(p.Root, fp)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		var size int64
		var modTS float64
		if info, ierr := d.Info(); ierr == nil {
			size = info.Size()
			modTS = float64(info.ModTime().UnixNano()) / 1e9
		}
		out = append(out, MountFile{Rel: rel, Name: d.Name(), Entry: MountEntry{
			Name: d.Name(), Size: size, ModTS: modTS,
		}})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}

// ResolveFinal 本机路径直接即最终目标（.strm 走 LocalPlayTarget）。
// rel 为相对 Root 的路径或绝对路径。
func (p *LocalProvider) ResolveFinal(rel string) (PlayTarget, error) {
	fp := rel
	if !filepath.IsAbs(fp) {
		fp = filepath.Join(p.Root, filepath.FromSlash(strings.TrimPrefix(rel, "/")))
	}
	return LocalPlayTarget(fp)
}

// ReadText 读文本文件。rel 为相对 Root 的路径或绝对路径。
func (p *LocalProvider) ReadText(rel string) (string, error) {
	fp := rel
	if !filepath.IsAbs(fp) {
		fp = filepath.Join(p.Root, filepath.FromSlash(strings.TrimPrefix(rel, "/")))
	}
	b, err := os.ReadFile(fp)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ---------------- rclone RC 提供者 ----------------

type rcloneCfg struct {
	FS       string
	Remote   string
	RCURL    string
	ServeURL string
	RCUser   string
	RCPass   string
}

func parseRcloneCfg(m *StorageMount) rcloneCfg {
	cfg := rcloneCfg{}
	var raw map[string]any
	if m != nil && strings.TrimSpace(m.Config) != "" {
		_ = json.Unmarshal([]byte(m.Config), &raw)
	}
	get := func(k string) string {
		if raw == nil {
			return ""
		}
		if v, ok := raw[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	cfg.FS = get("fs")
	cfg.Remote = get("remote")
	cfg.RCURL = get("rc_url")
	cfg.ServeURL = get("serve_url")
	cfg.RCUser = get("rc_user")
	cfg.RCPass = get("rc_pass")
	if cfg.FS == "" && m != nil {
		cfg.FS = strings.TrimPrefix(strings.TrimSpace(m.Path), "rclone:")
	}
	if cfg.FS == "" {
		cfg.FS = cfg.Remote
	}
	if cfg.RCURL == "" {
		cfg.RCURL = strings.TrimSpace(os.Getenv("MOUNT_RCLONE_RC_URL"))
	}
	return cfg
}

// RcloneProvider 走 rclone RC 的远程挂载提供者。
type RcloneProvider struct {
	Mount *StorageMount
	cfg   rcloneCfg
	http  *http.Client
	lists atomic.Int64

	// 列举超时策略（2026-12-19 大目录超时修复）：NewRcloneProvider
	// 从环境读默认值，测试可直改字段。首次尝试 listBase（
	// SCAN_LIST_TIMEOUT_SEC，缺省 60s），超时后分级重试 listRetries
	// 次（SCAN_LIST_RETRIES，缺省 2）且单次预算翻倍，封顶
	// listMaxTimeout（SCAN_LIST_TIMEOUT_MAX_SEC，缺省 300s）。
	listBase       time.Duration
	listRetries    int
	listMaxTimeout time.Duration

	// OnList 单次列举成功回调（rel 为挂载根相对路径、已 trim）。
	// 扫描主流程在 walk 期间挂上它，把已列目录回填 ScanContext 的
	// 目录缓存，免 prepare 阶段对同一目录二次列举；可空。
	OnList func(rel string, entries []MountEntry)
}

// ListTimeout 单次列目录调用的基础超时（SCAN_LIST_TIMEOUT_SEC，
// 默认 60 秒，钳 5–600）。生产实测 rcd 列举普通目录 3–5 秒；
// 单个目录卡死时靠它把「无限拖住整轮」变成「有限的子目录错误」，
// 不再重演 run 1598 式僵死。
// 2026-12-19 起它只是首次尝试的预算：大目录（如「影库」9,389 条
// 扁平目录，rcd/Drive 分页加序列化超 60 秒）由 ListDir 按
// 「预算翻倍 + 分级重试」兜底，不再一次超时就判来源不可用。
func ListTimeout() time.Duration {
	return time.Duration(envx.Int(os.Getenv("SCAN_LIST_TIMEOUT_SEC"), 60, 5, 600)) * time.Second
}

// listRetryCount 超时后的重试次数（SCAN_LIST_RETRIES，默认 2，钳 0–4）。
func listRetryCount() int {
	return envx.Int(os.Getenv("SCAN_LIST_RETRIES"), 2, 0, 4)
}

// listTimeoutCap 单次尝试超时的上限（SCAN_LIST_TIMEOUT_MAX_SEC，
// 默认 300 秒，钳 5–1800）；实际取值不低于基础超时。
func listTimeoutCap() time.Duration {
	return time.Duration(envx.Int(os.Getenv("SCAN_LIST_TIMEOUT_MAX_SEC"), 300, 5, 1800)) * time.Second
}

// NewRcloneProvider 构造。HTTP 客户端不设全局 Timeout：每次请求都
// 有 ctx 截止时间（ListDir 分级预算、ReadText 有界），全局 120 秒
// 会把重试预算（>120 秒）提前切断。
func NewRcloneProvider(m *StorageMount) *RcloneProvider {
	base := ListTimeout()
	maxT := listTimeoutCap()
	if maxT < base {
		maxT = base
	}
	return &RcloneProvider{
		Mount:          m,
		cfg:            parseRcloneCfg(m),
		http:           &http.Client{},
		listBase:       base,
		listRetries:    listRetryCount(),
		listMaxTimeout: maxT,
	}
}

// LocalRoot rclone 挂载无本机根（本机可读形态由 LocalProvider 承接）。
func (p *RcloneProvider) LocalRoot() string { return "" }

// ListCallCount 累计 RC 列举次数（Go 侧统计用；stats 的 walk_list_calls
// 按 Python 口径只有 Drive 提供者计数，rclone 不计入，见 scanner）。
func (p *RcloneProvider) ListCallCount() int { return int(p.lists.Load()) }

type rcListEntry struct {
	Path     string            `json:"Path"`
	Name     string            `json:"Name"`
	Size     int64             `json:"Size"`
	MimeType string            `json:"MimeType"`
	ModTime  string            `json:"ModTime"`
	IsDir    bool              `json:"IsDir"`
	Hashes   map[string]string `json:"Hashes"`
	ID       string            `json:"ID"`
}

type rcListResp struct {
	List []rcListEntry `json:"list"`
}

// rcStatusError 是 rclone RC 非 200 响应（带状态码，供区分
// 「旧版 rclone 无此接口」的 404 回退）。
type rcStatusError struct {
	Endpoint string
	Status   int
	Body     string
}

func (e *rcStatusError) Error() string {
	return fmt.Sprintf("rclone rc %s 返回 %d: %s", e.Endpoint, e.Status, e.Body)
}

func (p *RcloneProvider) rcPost(ctx context.Context, endpoint string, body any, out any) error {
	if p.cfg.RCURL == "" {
		return fmt.Errorf("rclone rc 地址未配置")
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimSuffix(p.cfg.RCURL, "/")+endpoint, strings.NewReader(string(b)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.RCUser != "" {
		req.SetBasicAuth(p.cfg.RCUser, p.cfg.RCPass)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return &rcStatusError{Endpoint: endpoint, Status: resp.StatusCode, Body: msg}
	}
	if rerr != nil {
		// 读响应体阶段撞到 ctx 截止/取消时把底层错误原样抛出（保留
		// errors.Is(context.DeadlineExceeded)），不能当成截断 JSON 误报。
		return fmt.Errorf("rclone rc %s 读取响应失败: %w", endpoint, rerr)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// remoteFor 把挂载根相对 rel 换算成发给 rclone 的 remote 参数
// （与旧 ListDir 口径逐字一致：config.Remote 是 FS 子根时拼在 rel 前）。
func (p *RcloneProvider) remoteFor(rel string) string {
	rel = strings.Trim(rel, "/")
	remote := rel
	if p.cfg.Remote != "" && p.cfg.FS != "" && p.cfg.Remote != p.cfg.FS {
		remote = strings.Trim(p.cfg.Remote, "/")
		if rel != "" {
			remote += "/" + rel
		}
	}
	return remote
}

func (p *RcloneProvider) baseListTimeout() time.Duration {
	if p.listBase > 0 {
		return p.listBase
	}
	return ListTimeout()
}

func (p *RcloneProvider) maxListTimeout(base time.Duration) time.Duration {
	if p.listMaxTimeout > base {
		return p.listMaxTimeout
	}
	return base
}

// listBudgetCache 记住慢/大目录上次成功列举折算出的起始超时预算：
// 常驻 worker 同目录下一轮扫描直接按学到的预算起步，不再每次白等
// 一轮基础超时（如「影库」9,389 条目录首轮 60s 超时后 120s 成功，
// 次轮直接以 ~2×耗时起步）。容量有界，满时逐出任意一项。
const listBudgetCacheMax = 512

var listBudgets = struct {
	mu sync.Mutex
	m  map[string]time.Duration
}{m: make(map[string]time.Duration)}

func listBudgetKey(p *RcloneProvider, remote string) string {
	return p.cfg.RCURL + "\x00" + p.cfg.FS + "\x00" + remote
}

func listBudgetLookup(key string) time.Duration {
	listBudgets.mu.Lock()
	defer listBudgets.mu.Unlock()
	return listBudgets.m[key]
}

func listBudgetRemember(key string, d time.Duration) {
	listBudgets.mu.Lock()
	defer listBudgets.mu.Unlock()
	if _, ok := listBudgets.m[key]; !ok && len(listBudgets.m) >= listBudgetCacheMax {
		for k := range listBudgets.m {
			delete(listBudgets.m, k)
			break
		}
	}
	listBudgets.m[key] = d
}

func clearListBudgets() {
	listBudgets.mu.Lock()
	defer listBudgets.mu.Unlock()
	listBudgets.m = make(map[string]time.Duration)
}

// listRetryBackoff 重试前的短退避：与当次预算同量级缩放（上限 500ms），
// 给 rcd/上游一个瞬时喘息，又不在单目录上叠加可观延迟。
func listRetryBackoff(attemptTimeout time.Duration) time.Duration {
	d := attemptTimeout / 10
	if d > 500*time.Millisecond {
		d = 500 * time.Millisecond
	}
	if d < 20*time.Millisecond {
		d = 20 * time.Millisecond
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// DirReadable 轻量校验远程目录可读（存在且为目录）：走 /operations/stat
// 单条 stat（一次 API 调用、不枚举目录内容），供来源预检用——旧实现
// 对子目录来源预检调 ListDir，对「影库」9,389 条大目录整表列举 60 秒
// 超时即判来源不可用（来源不完整）。
// 旧版 rclone 无 operations/stat（404）时回落 ListDir，行为与旧实现等价。
func (p *RcloneProvider) DirReadable(ctx context.Context, rel string) error {
	if p.cfg.RCURL == "" {
		return fmt.Errorf("rclone rc 地址未配置")
	}
	lctx, cancel := context.WithTimeout(ctx, p.baseListTimeout())
	defer cancel()
	var resp struct {
		Item *rcListEntry `json:"item"`
	}
	err := p.rcPost(lctx, "/operations/stat", map[string]any{
		"fs":     p.cfg.FS,
		"remote": p.remoteFor(rel),
		"opt":    map[string]any{"noModTime": true, "noMimeType": true},
	}, &resp)
	if err != nil {
		var se *rcStatusError
		if errors.As(err, &se) && se.Status == http.StatusNotFound {
			_, lerr := p.ListDir(ctx, rel)
			return lerr
		}
		return err
	}
	if resp.Item == nil {
		return fmt.Errorf("目录不存在")
	}
	if !resp.Item.IsDir {
		return fmt.Errorf("不是目录")
	}
	return nil
}

// ListDir 列一层远程目录。rel 相对挂载根（"" 或 "/" = 根）。
// 每次尝试套一个带预算的派生 ctx（调用方取消或单次超时都会让本次
// RC 请求有界收束）。超时（仅父 ctx 仍有效时）按分级重试：单次预算
// 翻倍（封顶 listMaxTimeout），最多 listRetries 次；成功时若目录较慢
// 就把 2×实际耗时记入 listBudgetCache 供后续起始预算用。
func (p *RcloneProvider) ListDir(ctx context.Context, rel string) ([]MountEntry, error) {
	rel = strings.Trim(rel, "/")
	remote := p.remoteFor(rel)
	base := p.baseListTimeout()
	maxTimeout := p.maxListTimeout(base)
	key := listBudgetKey(p, remote)
	timeout := base
	if hint := listBudgetLookup(key); hint > timeout {
		timeout = hint
		if timeout > maxTimeout {
			timeout = maxTimeout
		}
	}
	var lastErr error
	lastTimeout := false
	attempts := 0
	for attempt := 0; attempt <= p.listRetries; attempt++ {
		attempts = attempt + 1
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attemptStart := time.Now()
		lctx, cancel := context.WithTimeout(ctx, timeout)
		var resp rcListResp
		p.lists.Add(1)
		err := p.rcPost(lctx, "/operations/list", map[string]any{
			"fs": p.cfg.FS, "remote": remote,
		}, &resp)
		timedOut := lctx.Err() == context.DeadlineExceeded
		cancel()
		if err == nil {
			took := time.Since(attemptStart)
			if took >= base/2 || attempt > 0 || timeout > base {
				next := took * 2
				if next < base {
					next = base
				}
				if next > maxTimeout {
					next = maxTimeout
				}
				listBudgetRemember(key, next)
			}
			return p.buildEntries(rel, &resp), nil
		}
		lastErr = err
		lastTimeout = timedOut
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !timedOut || attempt >= p.listRetries {
			break
		}
		// 分级重试：预算翻倍封顶；重试前短退避（可被 ctx 取消）。
		next := timeout * 2
		if next > maxTimeout {
			next = maxTimeout
		}
		backoff := listRetryBackoff(timeout)
		timeout = next
		if err := sleepCtx(ctx, backoff); err != nil {
			return nil, err
		}
	}
	if lastErr != nil && lastTimeout && attempts > 1 {
		return nil, fmt.Errorf("rclone 列举 %s 超时（尝试 %d 次，单次上限 %s）: %w",
			rel, attempts, timeout, lastErr)
	}
	return nil, lastErr
}

func (p *RcloneProvider) buildEntries(rel string, resp *rcListResp) []MountEntry {
	out := make([]MountEntry, 0, len(resp.List))
	for _, e := range resp.List {
		name := e.Name
		if name == "" {
			name = path.Base(e.Path)
		}
		var modTS float64
		if e.ModTime != "" {
			if t, perr := time.Parse(time.RFC3339Nano, e.ModTime); perr == nil {
				modTS = float64(t.UnixNano()) / 1e9
			}
		}
		hash, algo := pickHash(e.Hashes)
		out = append(out, MountEntry{
			Name: name, IsDir: e.IsDir, Size: e.Size, ModTS: modTS,
			FileID: e.ID, ContentHash: hash, HashAlgo: algo,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if p.OnList != nil {
		p.OnList(rel, out)
	}
	return out
}

func pickHash(hashes map[string]string) (string, string) {
	for _, algo := range []string{"md5", "sha-1", "sha1", "sha-256", "sha256"} {
		if v := hashes[algo]; v != "" {
			name := algo
			switch algo {
			case "sha-1", "sha1":
				name = "sha1"
			case "sha-256", "sha256":
				name = "sha256"
			}
			return v, name
		}
	}
	return "", ""
}

// WalkMedia 递归收集媒体文件（WalkMediaStream 的收集形态，兼容
// 旧接口；子目录失败收集后统一报错、根目录失败体现在错误里，
// 结果按 Rel 排序，与旧实现一致）。
func (p *RcloneProvider) WalkMedia(subpath string) ([]MountFile, error) {
	var mu sync.Mutex
	var files []MountFile
	err := p.WalkMediaStream(context.Background(), subpath, func(f MountFile) error {
		mu.Lock()
		files = append(files, f)
		mu.Unlock()
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].Rel < files[j].Rel })
	return files, err
}

// WalkMediaStream 流式递归 walk（剪原盘子树）：目录队列 + 每挂载
// 有界 worker 池，发现文件即回调 emit，不整树收集——上层边扫边
// 分批写库，run 中断时已写批次不丢（旧实现整源枚举完才回数据，
// 一轮全量 walk 数小时内写库恒 0，见 run 1598）。
//
// 并发模型：固定 worker 数从队列取目录，worker 不在列举中途派生
// 新 goroutine。旧实现是 errgroup 递归 g.Go：SetLimit 后 Go() 先
// 抢额度再派生，父目录 walk 占着额度阻塞在派生子目录上、子目录
// 永远等不到额度——当在途的全是内部节点时构成真死锁（基线在
// 40 剧×5 季夹具树上实证永久挂死、零 CPU 零产出；生产 run 1598
// 五小时写库 0 即此机制）。本实现队列进出只经 mutex+cond，
// worker 阻塞点只有 ListDir（带 ctx + 单次超时）与 emit（由消费
// 方驱动、可经 ctx 中止），不存在无界等待。
//
// 失败隔离：单个子目录列举失败只记一条 subErr、该子树跳过，其余
// 目录照常；全部走完后若有 subErr 统一以「挂载列举失败: …」报错
// （与旧口径同文案），已 emit 的文件不撤回。ctx 取消时立即收束
// 并返回 ctx 错误。
//
// emit 可能被多个 worker 并发调用，回调方须自行保证并发安全。
func (p *RcloneProvider) WalkMediaStream(ctx context.Context, subpath string, emit func(MountFile) error) error {
	root := strings.Trim(subpath, "/")
	workers := walkWorkers()

	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	pending := []string{root}
	inFlight := 0
	stopped := false
	var subErrs []string
	var emitErr error

	stop := func(err error) {
		mu.Lock()
		if emitErr == nil {
			emitErr = err
		}
		stopped = true
		cond.Broadcast()
		mu.Unlock()
	}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		safego.Go(nil, "scan-mount-walk", func() {
			defer wg.Done()
			for {
				mu.Lock()
				for !stopped && len(pending) == 0 && inFlight > 0 {
					cond.Wait()
				}
				if stopped || len(pending) == 0 {
					mu.Unlock()
					return
				}
				rel := pending[len(pending)-1]
				pending = pending[:len(pending)-1]
				inFlight++
				mu.Unlock()

				var entries []MountEntry
				// 预置 panic 错误：safego recover 后 err 保持非 nil，
				// 列举 panic 不得被当空目录静默跳过（扫描洗成成功）。
				err := fmt.Errorf("列举 panic: %s", rel)
				safego.Run(nil, "scan-mount-walk-listdir", func() {
					entries, err = p.ListDir(ctx, rel)
				})

				mu.Lock()
				inFlight--
				if err != nil {
					subErrs = append(subErrs, fmt.Sprintf("%s: %v", rel, err))
				} else {
					for _, e := range entries {
						if e.IsDir && !IsDiscSubtreeDir(e.Name) {
							child := e.Name
							if rel != "" {
								child = rel + "/" + e.Name
							}
							pending = append(pending, child)
						}
					}
				}
				cond.Broadcast()
				mu.Unlock()
				if err != nil {
					if ctx.Err() != nil {
						stop(ctx.Err())
						return
					}
					continue
				}
				for _, e := range entries {
					if e.IsDir || !IsVideoExt(path.Ext(e.Name)) {
						continue
					}
					entryRel := e.Name
					if rel != "" {
						entryRel = rel + "/" + e.Name
					}
					ferr := fmt.Errorf("emit panic: %s", entryRel)
					safego.Run(nil, "scan-mount-walk-emit", func() {
						ferr = emit(MountFile{Rel: entryRel, Name: e.Name, Entry: e})
					})
					if ferr != nil {
						stop(ferr)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	if emitErr != nil {
		return emitErr
	}
	if len(subErrs) > 0 {
		return fmt.Errorf("挂载列举失败: %s", strings.Join(subErrs, "; "))
	}
	return nil
}

// walkWorkers 每挂载 walk 的列目录并发（SCAN_WALK_WORKERS，
// 默认 6，钳 1–16）。依据：单个 rcd 是单进程代理一个 Drive 远端，
// 生产实测单次列举 3–5 秒；6 路在途 ≈ 每挂载 1.2–2 目录/秒，
// scanqueue 全局并行 2 且同挂载任务串行，最坏全进程 12 路在途，
// 远低于 rcd/Drive 的承受面（旧实现名义 8 路、实际会在宽树上
// 死锁成 0）。调大前先想主链路红线：walk 是后台任务，列举走
// 的是与播放取流同一个 rcd。
func walkWorkers() int {
	if v := strings.TrimSpace(os.Getenv("SCAN_WALK_WORKERS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			if n > 16 {
				n = 16
			}
			return n
		}
	}
	return 6
}

// ResolveFinal rc-serve 直链（无 serve 配置时回存储路径形态）。
// rel 为相对挂载根的路径。
func (p *RcloneProvider) ResolveFinal(rel string) (PlayTarget, error) {
	rel = strings.Trim(rel, "/")
	if p.cfg.ServeURL != "" && rel != "" {
		return PlayTarget{Value: strings.TrimSuffix(p.cfg.ServeURL, "/") + "/" + rel, Headers: map[string]string{}}, nil
	}
	if p.Mount != nil {
		return PlayTarget{Value: MountPathStr(p.Mount.ID, rel)}, nil
	}
	return PlayTarget{Value: rel}, nil
}

// ReadText 读远程文本（NFO）：优先 serve 直链 GET，回落 operations/cat。
func (p *RcloneProvider) ReadText(rel string) (string, error) {
	rel = strings.Trim(rel, "/")
	// 全局 HTTP 不再设 Timeout，这里补上逐请求有界截止（ListTimeout 口径）。
	// serve 与 cat 回落各一份独立预算：serve 挂满不能饿死回落（#418 审查 P3）。
	if p.cfg.ServeURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), ListTimeout())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			strings.TrimSuffix(p.cfg.ServeURL, "/")+"/"+rel, nil)
		if err == nil {
			if p.cfg.RCUser != "" {
				req.SetBasicAuth(p.cfg.RCUser, p.cfg.RCPass)
			}
			if resp, derr := p.http.Do(req); derr == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					b, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
					if rerr == nil {
						return string(b), nil
					}
				}
			}
		}
	}
	// operations/cat 直接返回文件字节（非 JSON），单独走一遍。
	if p.cfg.RCURL == "" {
		return "", fmt.Errorf("rclone rc 地址未配置")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ListTimeout())
	defer cancel()
	b, _ := json.Marshal(map[string]any{"fs": p.cfg.FS, "remote": rel})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimSuffix(p.cfg.RCURL, "/")+"/operations/cat", strings.NewReader(string(b)))
	if err != nil {
		return "", err
	}
	if p.cfg.RCUser != "" {
		req.SetBasicAuth(p.cfg.RCUser, p.cfg.RCPass)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("rclone rc /operations/cat 返回 %d", resp.StatusCode)
	}
	return string(data), nil
}

// MediaExists 文件是否还存在（mounts.media_exists 的清理口径）：
// 本机 stat；挂载列父目录对名；拿不准回 true（保守不删）。
func MediaExists(ctx context.Context, storedPath string, providers map[int64]Provider) bool {
	if storedPath == "" {
		return false
	}
	if mid, rel, ok := ParseMountPath(storedPath); ok {
		prov := providers[mid]
		if prov == nil {
			return true
		}
		if lp, isLocal := prov.(*LocalProvider); isLocal {
			_, err := os.Stat(filepath.Join(lp.Root, filepath.FromSlash(strings.TrimPrefix(rel, "/"))))
			return err == nil
		}
		trimmed := strings.Trim(rel, "/")
		dir := path.Dir(trimmed)
		if dir == "." {
			dir = ""
		}
		entries, err := prov.ListDir(ctx, dir)
		if err != nil {
			return true
		}
		base := path.Base(trimmed)
		for _, e := range entries {
			if e.Name == base {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(storedPath, "byos://") {
		return true
	}
	_, err := os.Stat(storedPath)
	return err == nil
}
