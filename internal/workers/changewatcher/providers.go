package changewatcher

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/libsrc"
)

// 挂载提供者（mounts.py 的 MountEntry 与 change_watcher._walk_files
// 的追新口径移植）：追新只需要 (rel, size, mod_ts) 三元组与目录
// 枚举，不移植 resolve/播放面。

type mountEntry struct {
	Name   string
	Rel    string
	IsDir  bool
	Size   int64
	ModTS  float64
	FileID string
	EntryID string
}

type provider interface {
	ListDir(ctx context.Context, rel string) ([]mountEntry, error)
}

// mergedProvider 是 Drive 的合并命名空间枚举（walk_media_merged）。
type mergedProvider interface {
	provider
	WalkMediaMerged(ctx context.Context, root string, maxDepth int, exts map[string]bool) ([]mountEntry, error)
}

// parseModTS 对应 mounts.parse_mod_ts：ISO/RFC3339/纪元秒 → unix
// 秒（float）；无时区按本地时间解释；失败 0。
func parseModTS(v any) float64 {
	switch t := v.(type) {
	case nil:
		return 0
	case float64:
		return t
	case int64:
		return float64(t)
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
		return parseISOTime(s)
	}
	return 0
}

func parseISOTime(s string) float64 {
	// Python: 小数秒截断/补齐到 6 位后 fromisoformat。
	if i := strings.IndexByte(s, '.'); i >= 0 {
		j := i + 1
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		frac := s[i+1 : j]
		if len(frac) > 6 {
			frac = frac[:6]
		}
		for len(frac) < 6 {
			frac += "0"
		}
		s = s[:i] + "." + frac + s[j:]
	}
	layouts := []string{
		"2006-01-02T15:04:05.999999Z07:00",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02 15:04:05.999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return float64(t.Unix()) + float64(t.Nanosecond())/1e9
		}
	}
	// 无时区 → 本地时间解释（Python .timestamp() 同口径）。
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999", "2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999", "2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return float64(t.Unix()) + float64(t.Nanosecond())/1e9
		}
	}
	return 0
}

// pySplitext 复刻 os.path.splitext（最后一个点且不在首字符处才算扩展名）。
func pySplitext(name string) (stem, ext string) {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return name, ""
	}
	// splitext 还要求点之前不能全是点（如 "..mkv" → 无扩展名）。
	allDots := true
	for _, r := range name[:i] {
		if r != '.' {
			allDots = false
			break
		}
	}
	if allDots {
		return name, ""
	}
	return name[:i], name[i:]
}

func extOf(name string) string {
	_, ext := pySplitext(name)
	return strings.ToLower(ext)
}

// walkFiles 对应 _walk_files：Drive 走合并枚举，其余逐层 BFS。
// 列举失败只告警不中断（与 Python 同口径）；返回文件条目
// (rel 以 "/" 开头的挂载内全路径)。
func (r *Runner) walkFiles(ctx context.Context, p provider, root string, maxDepth, maxEntries int, exts map[string]bool) []mountEntry {
	if mp, ok := p.(mergedProvider); ok {
		files, err := mp.WalkMediaMerged(ctx, root, maxDepth, exts)
		if err != nil {
			r.log.Warn("[chase-new] 合并枚举有子目录失败（已产出照常）", "error", err)
		}
		return files
	}
	root = "/" + strings.TrimLeft(root, "/")
	var found []mountEntry
	seenDirs := map[string]bool{root: true}
	current := []string{root}
	depth := 0
walk:
	for len(current) > 0 && depth < maxDepth && len(found) < maxEntries {
		var next []string
		for _, dirRel := range current {
			entries, err := p.ListDir(ctx, dirRel)
			if err != nil {
				r.log.Warn("[chase-new] 列目录失败", "dir", dirRel, "error", err)
				continue
			}
			for _, e := range entries {
				if e.IsDir {
					if !seenDirs[e.Rel] {
						seenDirs[e.Rel] = true
						next = append(next, e.Rel)
					}
					continue
				}
				if exts[extOf(e.Name)] {
					found = append(found, e)
					if len(found) >= maxEntries {
						r.log.Warn("[chase-new] 遍历达到条目上限，截断", "max", maxEntries)
						break walk
					}
				}
			}
		}
		current = next
		depth++
	}
	return found
}

// chaseProvider 对应 _chase_provider：mount 未启用 / 构造失败 /
// 非 remote / rclone 非 rc 模式 → nil（跳过该源）。
func (r *Runner) chaseProvider(ctx context.Context, mount *libsrc.Mount) provider {
	if mount == nil || !mount.IsEnabled {
		return nil
	}
	cfg := mount.ParseConfig()
	switch mount.MountType {
	case "rclone":
		mode := strings.ToLower(strings.TrimSpace(libsrc.ConfigStr(cfg, "mode")))
		if mode == "" {
			mode = "rc"
		}
		if mode != "rc" {
			return nil
		}
		return newRcloneProvider(mount, cfg, r.cfg.Getenv, r.httpClient)
	case "drive":
		dp, err := newDriveProvider(mount, cfg, r.drive, r.cfg.DriveAPIBase)
		if err != nil {
			r.log.Warn("[chase-new] Drive 提供者构造失败", "mount_id", mount.ID, "error", err)
			return nil
		}
		return dp
	default:
		// local（kind=local）与 pan115（Go 未移植提供者，生产已下线）
		// 及未知类型一律跳过——与 Python 构造失败/非 remote 的
		// 返回 None 同结果。
		return nil
	}
}

// ---- rclone RC 提供者（mount_rclone.py 的 rc 模式列举面） ----

type rcloneProvider struct {
	fs     string
	rcURL  string
	rcUser string
	rcPass string
	http   *http.Client
	healed bool
}

func newRcloneProvider(mount *libsrc.Mount, cfg map[string]any, getenv func(string) string, httpClient *http.Client) *rcloneProvider {
	raw := strings.TrimSpace(mount.Path)
	if strings.HasPrefix(strings.ToLower(raw), "rclone:") {
		raw = raw[len("rclone:"):]
	}
	fs := strings.TrimSpace(raw)
	if fs == "" {
		fs = strings.TrimSpace(libsrc.ConfigStr(cfg, "fs"))
	}
	if fs == "" {
		fs = strings.TrimSpace(libsrc.ConfigStr(cfg, "remote"))
	}
	rcURL := strings.TrimSpace(libsrc.ConfigStr(cfg, "rc_url"))
	if rcURL == "" && getenv != nil {
		rcURL = strings.TrimSpace(getenv("MOUNT_RCLONE_RC_URL"))
	}
	if rcURL == "" {
		rcURL = "http://127.0.0.1:5572"
	}
	rcURL = strings.TrimRight(rcURL, "/")
	rcUser := strings.TrimSpace(libsrc.ConfigStr(cfg, "rc_user"))
	if rcUser == "" && getenv != nil {
		rcUser = strings.TrimSpace(getenv("MOUNT_RCLONE_RC_USER"))
	}
	rcPass := libsrc.ConfigStr(cfg, "rc_pass")
	if rcPass == "" && getenv != nil {
		rcPass = getenv("MOUNT_RCLONE_RC_PASS")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 120 * time.Second}
	}
	return &rcloneProvider{fs: fs, rcURL: rcURL, rcUser: rcUser, rcPass: rcPass, http: httpClient}
}

func (p *rcloneProvider) rcCall(ctx context.Context, endpoint string, payload map[string]any) (map[string]any, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.rcURL+endpoint, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.rcUser != "" {
		req.SetBasicAuth(p.rcUser, p.rcPass)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("rclone RC 请求失败：%w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("rclone RC %s 返回 %d：%s",
			endpoint, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var out map[string]any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, fmt.Errorf("rclone RC %s 响应解析失败：%w", endpoint, err)
		}
	}
	return out, nil
}

// healFS 对应 _heal_fs + normalize_fs：remote 名漏冒号时按已知
// remote 列表补冒号（只补一次）。
func (p *rcloneProvider) healFS(ctx context.Context) {
	if p.healed {
		return
	}
	p.healed = true
	fs := p.fs
	if fs == "" || strings.Contains(fs, ":") ||
		strings.HasPrefix(fs, "/") || strings.HasPrefix(fs, "~") {
		return
	}
	body, err := p.rcCall(ctx, "/config/listremotes", map[string]any{})
	if err != nil {
		return
	}
	remotes, _ := body["remotes"].([]any)
	names := []string{}
	for _, v := range remotes {
		if s, ok := v.(string); ok {
			names = append(names, s)
		}
	}
	sort.Strings(names)
	seg := fs
	rest := ""
	if i := strings.Index(fs, "/"); i >= 0 {
		seg, rest = fs[:i], fs[i:]
	}
	for _, name := range names {
		if strings.TrimSuffix(name, ":") == seg {
			p.fs = seg + ":" + rest
			return
		}
	}
}

func (p *rcloneProvider) ListDir(ctx context.Context, rel string) ([]mountEntry, error) {
	p.healFS(ctx)
	if p.fs == "" {
		return nil, fmt.Errorf("请填写 remote（例如 gdrive:Movies）")
	}
	remote := strings.TrimLeft(rel, "/")
	body, err := p.rcCall(ctx, "/operations/list",
		map[string]any{"fs": p.fs, "remote": remote})
	if err != nil {
		return nil, err
	}
	list, _ := body["list"].([]any)
	baseRel := "/" + strings.Trim(rel, "/")
	entries := []mountEntry{}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		name, _ := item["Name"].(string)
		itemPath, _ := item["Path"].(string)
		if name == "" {
			name = path.Base(itemPath)
		}
		if name == "" || name == "." {
			continue
		}
		childRel := "/" + name
		if baseRel != "/" && baseRel != "" {
			childRel = baseRel + "/" + name
		}
		isDir, _ := item["IsDir"].(bool)
		size := int64(0)
		switch v := item["Size"].(type) {
		case float64:
			size = int64(v)
		case string:
			size, _ = strconv.ParseInt(v, 10, 64)
		}
		entry := mountEntry{
			Name:  name,
			Rel:   childRel,
			IsDir: isDir,
			Size:  size,
			ModTS: parseModTS(item["ModTime"]),
		}
		if isDir {
			entry.EntryID = itemPath
		} else if id, ok := item["ID"].(string); ok {
			entry.FileID = id
		}
		entries = append(entries, entry)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, nil
}
