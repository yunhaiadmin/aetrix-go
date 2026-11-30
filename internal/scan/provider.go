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

	"golang.org/x/sync/errgroup"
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
func (p *LocalProvider) ListDir(rel string) ([]MountEntry, error) {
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
}

// NewRcloneProvider 构造。
func NewRcloneProvider(m *StorageMount) *RcloneProvider {
	return &RcloneProvider{
		Mount: m,
		cfg:   parseRcloneCfg(m),
		http:  &http.Client{Timeout: 120 * time.Second},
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
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("rclone rc %s 返回 %d: %s", endpoint, resp.StatusCode, msg)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// ListDir 列一层远程目录。rel 相对挂载根（"" 或 "/" = 根）。
func (p *RcloneProvider) ListDir(rel string) ([]MountEntry, error) {
	rel = strings.Trim(rel, "/")
	remote := rel
	if p.cfg.Remote != "" && p.cfg.FS != "" && p.cfg.Remote != p.cfg.FS {
		remote = strings.Trim(p.cfg.Remote, "/")
		if rel != "" {
			remote += "/" + rel
		}
	}
	var resp struct {
		List []rcListEntry `json:"list"`
	}
	p.lists.Add(1)
	if err := p.rcPost(context.Background(), "/operations/list", map[string]any{
		"fs": p.cfg.FS, "remote": remote,
	}, &resp); err != nil {
		return nil, err
	}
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
	return out, nil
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

// WalkMedia 递归收集媒体文件（并发列目录；子目录失败收集后统一报错，
// 根目录失败直接体现在错误里）。
func (p *RcloneProvider) WalkMedia(subpath string) ([]MountFile, error) {
	root := strings.Trim(subpath, "/")
	var mu sync.Mutex
	var files []MountFile
	var subErrs []string
	g, _ := errgroup.WithContext(context.Background())
	g.SetLimit(walkWorkers())
	var walk func(rel string, isRoot bool)
	walk = func(rel string, isRoot bool) {
		entries, err := p.ListDir(rel)
		if err != nil {
			mu.Lock()
			subErrs = append(subErrs, fmt.Sprintf("%s: %v", rel, err))
			mu.Unlock()
			return
		}
		for _, e := range entries {
			entryRel := e.Name
			if rel != "" {
				entryRel = rel + "/" + e.Name
			}
			if e.IsDir {
				if IsDiscSubtreeDir(e.Name) {
					continue
				}
				r := entryRel
				g.Go(func() error { walk(r, false); return nil })
				continue
			}
			if !IsVideoExt(path.Ext(e.Name)) {
				continue
			}
			ent := e
			mu.Lock()
			files = append(files, MountFile{Rel: entryRel, Name: e.Name, Entry: ent})
			mu.Unlock()
		}
	}
	walk(root, true)
	_ = g.Wait()
	if len(subErrs) > 0 {
		return files, fmt.Errorf("挂载列举失败: %s", strings.Join(subErrs, "; "))
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Rel < files[j].Rel })
	return files, nil
}

func walkWorkers() int {
	if v := strings.TrimSpace(os.Getenv("SCAN_WALK_WORKERS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 8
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
	if p.cfg.ServeURL != "" {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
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
	b, _ := json.Marshal(map[string]any{"fs": p.cfg.FS, "remote": rel})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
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
func MediaExists(storedPath string, providers map[int64]Provider) bool {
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
		entries, err := prov.ListDir(dir)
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
