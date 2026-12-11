package probe

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/mountx"
)

// DefaultMountUA 是 MOUNT_UA / PAN115_USER_AGENT 都未配时的回退
// （mounts.MOUNT_UA = env MOUNT_UA 或 transfer115.PAN115_UA，后者
// 缺省为此串，逐字对齐 transfer115.py）。
const DefaultMountUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0 Safari/537.36"

// MountError 对应 mounts.MountError（挂载层一切解析失败的统一类型；
// 批 15d 起为 mountx.Error 别名）。
type MountError = mountx.Error

// ErrProviderDeferred 标记「该挂载类型的 provider 尚未移植到 Go」
// （115 / Drive / 云 139，属第 4 步供给侧子系统）。探测工人对这类
// 条目无损放回、变体探活跳过不记账（规格 §10.6 偏差 D-1/D-2）。
var ErrProviderDeferred = errors.New("probe: provider not ported yet")

// MountRow 是 storage_mounts 的探测所需子集。
type MountRow struct {
	ID        int64
	Name      string
	MountType string
	Path      string
	Config    string // JSON 文本
	IsEnabled bool
}

// MountStore 是解析层对存储的全部需求。
type MountStore interface {
	LoadMount(ctx context.Context, id int64) (*MountRow, error) // 不存在返回 (nil, nil)
	MountType(ctx context.Context, id int64) (string, bool, error)
}

// PlayTarget 对应 mounts.PlayTarget：kind 为 "local" 或 "url"。
type PlayTarget struct {
	Kind    string
	Value   string
	Headers map[string]string
}

// Resolved 是 resolve_probe_input 的成功产出（喂给 ProbeMetadata）。
type Resolved struct {
	Path      string
	Headers   map[string]string
	Size      int64
	Container string
}

// ParseMountPath 拆 mount://<id>/<rel>。
func ParseMountPath(fp string) (int64, string, bool) {
	if !strings.HasPrefix(fp, "mount://") {
		return 0, "", false
	}
	rest := fp[len("mount://"):]
	idStr, rel, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return id, rel, true
}

// ---------------------------------------------------------------- provider

type provider interface {
	// ResolveFinal 对应 provider.resolve_final：.strm 先读内容再解析，
	// 其余走 ResolvePlayTarget。
	ResolveFinal(ctx context.Context, rel string) (*PlayTarget, error)
	ResolvePlayTarget(ctx context.Context, rel string) (*PlayTarget, error)
}

type rcloneConfig struct {
	Mode       string `json:"mode"`
	FS         string `json:"fs"`
	Remote     string `json:"remote"`
	RCURL      string `json:"rc_url"`
	ServeURL   string `json:"serve_url"`
	RCUser     string `json:"rc_user"`
	RCPass     string `json:"rc_pass"`
	BinPath    string `json:"bin_path"`
	ConfigPath string `json:"config_path"`
}

func buildProvider(m *MountRow, cfg Config) (provider, error) {
	switch m.MountType {
	case "local":
		return &localProvider{root: m.Path, ua: cfg.MountUA, cfg: cfg}, nil
	case "rclone":
		var rc rcloneConfig
		if s := strings.TrimSpace(m.Config); s != "" {
			if err := json.Unmarshal([]byte(s), &rc); err != nil {
				return nil, &MountError{Msg: fmt.Sprintf("rclone 挂载配置无法解析: %v", err)}
			}
		}
		mode := strings.ToLower(strings.TrimSpace(rc.Mode))
		if mode != "rc" && mode != "cli" {
			mode = "rc"
		}
		fs := strings.TrimPrefix(m.Path, "rclone:")
		if strings.TrimSpace(fs) == "" {
			fs = rc.FS
			if fs == "" {
				fs = rc.Remote
			}
		}
		rcURL := strings.TrimRight(rc.RCURL, "/")
		if rcURL == "" {
			rcURL = cfg.RcloneRCURL
		}
		user := rc.RCUser
		if user == "" {
			user = cfg.RcloneRCUser
		}
		pass := rc.RCPass
		if pass == "" {
			pass = cfg.RcloneRCPass
		}
		return &rcloneProvider{
			cfg: cfg, mode: mode, fs: fs, rcURL: rcURL,
			serveURL: strings.TrimRight(rc.ServeURL, "/"),
			rcUser:   user, rcPass: pass,
			binPath: rc.BinPath, configPath: rc.ConfigPath,
		}, nil
	case "drive":
		// D-1 结案（第 4 步 S0）：凭据层（internal/driveauth）已落地，
		// Drive 挂载 provider 在 drive.go；无凭据层注入时仍 deferred。
		return newDriveProvider(m, cfg)
	default:
		// 115 / yun139：第 4 步供给侧子系统（换链/凭据），本步未移植
		// （规格 §10.6 偏差 D-1；115 已按 §3.3 改记不搬、代码保留）。
		return nil, ErrProviderDeferred
	}
}

// ---------------------------------------------------------------- local

type localProvider struct {
	root string
	ua   string
	cfg  Config
}

func (p *localProvider) ResolvePlayTarget(_ context.Context, rel string) (*PlayTarget, error) {
	if strings.TrimSpace(p.root) == "" {
		return nil, &MountError{Msg: "挂载未配置目录路径"}
	}
	if _, err := os.Stat(p.root); err != nil {
		return nil, &MountError{Msg: "挂载目录不可用"}
	}
	path, err := SafeLocalPath(p.root, rel)
	if err != nil {
		return nil, &MountError{Msg: err.Error()}
	}
	return LocalPlayTarget(path, p.ua)
}

func (p *localProvider) ResolveFinal(ctx context.Context, rel string) (*PlayTarget, error) {
	if strings.HasSuffix(strings.ToLower(rel), ".strm") {
		path, err := SafeLocalPath(p.root, rel)
		if err != nil {
			return nil, &MountError{Msg: err.Error()}
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, &MountError{Msg: fmt.Sprintf("读取 STRM 文件失败: %s (%v)", path, err)}
		}
		target, err := StrmPlayTarget(string(content), path, p.ua)
		if err != nil {
			return nil, err
		}
		return attachDriveAuth(ctx, p.cfg, target), nil
	}
	return p.ResolvePlayTarget(ctx, rel)
}

// LocalPlayTarget 对应 mounts.local_play_target：先做本机路径校验
// （符号链接等 → MountError），.strm 读内容解析，其余直接本机路径。
func LocalPlayTarget(path string, ua string) (*PlayTarget, error) {
	clean, err := ValidateLocalFilePath(path)
	if err != nil {
		return nil, &MountError{Msg: err.Error()}
	}
	path = clean
	if strings.HasSuffix(strings.ToLower(path), ".strm") {
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, &MountError{Msg: fmt.Sprintf("读取 STRM 文件失败: %s (%v)", path, err)}
		}
		return StrmPlayTarget(string(content), path, ua)
	}
	return &PlayTarget{Kind: "local", Value: path, Headers: map[string]string{}}, nil
}

// StrmURL 取 .strm 内容里的首个直链行（容忍 BOM、空行、注释与前后
// 空白；行须匹配 scheme:// 形态），对应 mounts.strm_url。
var strmURLRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.\-]*://`)

func StrmURL(content string) string {
	content = strings.ReplaceAll(content, "\ufeff", "")
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strmURLRe.MatchString(line) {
			return line
		}
	}
	return ""
}

// StrmPlayTarget 把 .strm 内容解析成播放目标（mounts._strm_play_target）：
// 无可用直链 → MountError；有则校验后返回 url 目标。本函数只附 UA；
// Drive 链接的 SA Bearer 头由调用方经 attachDriveAuth 补齐（规格
// §10.6 偏差 D-3 已结案：第 4 步 S0 接线 internal/driveauth）。
func StrmPlayTarget(content, pathHint, ua string) (*PlayTarget, error) {
	raw := StrmURL(content)
	if raw == "" {
		return nil, &MountError{Msg: fmt.Sprintf("STRM 文件里没有可用的直链: %s", pathHint)}
	}
	v, err := ValidateRemoteURL(raw, false)
	if err != nil {
		return nil, err
	}
	return &PlayTarget{Kind: "url", Value: v,
		Headers: map[string]string{"User-Agent": ua}}, nil
}

// ---------------------------------------------------------------- rclone

type rcloneProvider struct {
	cfg        Config
	mode       string
	fs         string
	rcURL      string
	serveURL   string
	rcUser     string
	rcPass     string
	binPath    string
	configPath string
}

func (p *rcloneProvider) target(rel string) string {
	if rel == "" {
		return p.fs
	}
	return strings.TrimRight(p.fs, "/") + "/" + rel
}

func (p *rcloneProvider) rcPlayURL(rel string) string {
	fs := strings.TrimRight(p.fs, "/")
	if p.serveURL != "" {
		if rel == "" {
			return p.serveURL + "/"
		}
		return p.serveURL + "/" + quoteRel(rel)
	}
	base := p.rcURL + "/[" + fs + "]/"
	if rel == "" {
		return base
	}
	return base + quoteRel(rel)
}

// quoteRel 逐段 URL-quote（safe=""），对应 _rc_play_url 的 urllib quote。
func quoteRel(rel string) string {
	parts := strings.Split(rel, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func (p *rcloneProvider) rcHeaders() map[string]string {
	h := map[string]string{"User-Agent": p.cfg.MountUA}
	if p.rcUser != "" {
		h["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString(
			[]byte(p.rcUser+":"+p.rcPass))
	}
	return h
}

func (p *rcloneProvider) ResolvePlayTarget(ctx context.Context, rel string) (*PlayTarget, error) {
	if p.mode == "cli" {
		link, err := p.cliLink(ctx, rel)
		if err != nil {
			return nil, err
		}
		if link == "" {
			return nil, &MountError{Msg: fmt.Sprintf(
				"rclone 未返回公开直链: %s（该后端不支持 link 时，请改用 rc 模式，或把网盘挂到本机后用 local 挂载）",
				p.target(rel))}
		}
		return &PlayTarget{Kind: "url", Value: link,
			Headers: map[string]string{"User-Agent": p.cfg.MountUA}}, nil
	}
	return &PlayTarget{Kind: "url", Value: p.rcPlayURL(rel), Headers: p.rcHeaders()}, nil
}

func (p *rcloneProvider) ResolveFinal(ctx context.Context, rel string) (*PlayTarget, error) {
	if strings.HasSuffix(strings.ToLower(rel), ".strm") {
		text, err := p.readText(ctx, rel)
		if err != nil {
			return nil, err
		}
		target, err := StrmPlayTarget(text, p.target(rel), p.cfg.MountUA)
		if err != nil {
			return nil, err
		}
		return attachDriveAuth(ctx, p.cfg, target), nil
	}
	return p.ResolvePlayTarget(ctx, rel)
}

func (p *rcloneProvider) readText(ctx context.Context, rel string) (string, error) {
	if p.mode == "cli" {
		out, err := runRclone(ctx, p.binPath, p.configPath, []string{"cat", p.target(rel)})
		if err != nil {
			return "", err
		}
		return string(out), nil
	}
	t, err := p.ResolvePlayTarget(ctx, rel)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.Value, nil)
	if err != nil {
		return "", &MountError{Msg: err.Error()}
	}
	for k, v := range t.Headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: time.Duration(p.cfg.HTTPTimeoutSec * float64(time.Second))}
	resp, err := client.Do(req)
	if err != nil {
		return "", &MountError{Msg: fmt.Sprintf("读取 .strm 失败: %v", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", &MountError{Msg: fmt.Sprintf("读取 .strm 失败: HTTP %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", &MountError{Msg: fmt.Sprintf("读取 .strm 失败: %v", err)}
	}
	return string(body), nil
}

func (p *rcloneProvider) cliLink(ctx context.Context, rel string) (string, error) {
	out, err := runRclone(ctx, p.binPath, p.configPath, []string{"link", p.target(rel)})
	if err != nil {
		// 后端不支持公开链接时 link 会失败，这不算挂载不可用（返回空）。
		return "", nil
	}
	s := strings.TrimSpace(string(out))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s, nil
}

// runRclone 跑 rclone 子命令（mount_rclone.run_rclone 的最小子集：
// link/cat 用）。无总预算概念，沿用 ctx。
func runRclone(ctx context.Context, binPath, configPath string, args []string) ([]byte, error) {
	bin := binPath
	if bin == "" {
		bin = "rclone"
	}
	full := args
	if configPath != "" {
		full = append([]string{"--config", configPath}, args...)
	}
	res := BoundedRun(ctx, nil, append([]string{bin}, full...), 120)
	if res.ReturnErr != nil {
		return nil, &MountError{Msg: fmt.Sprintf("rclone %s 失败: %v", args[0], res.ReturnErr)}
	}
	return res.Stdout, nil
}

// ---------------------------------------------------------------- 路径/URL 校验
// （playback_security 的探测所需子集）

// SafeLocalPath 对应 safe_local_path：realpath 后必须在 root 内，
// 且 rel 的每一级都不许是符号链接、不许含 ".."。
func SafeLocalPath(root, relative string) (string, error) {
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		rootReal = filepath.Clean(root)
	}
	candidate := filepath.Join(rootReal, relative)
	if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
		candidate = resolved
	} else {
		candidate = filepath.Clean(candidate)
	}
	rel, err := filepath.Rel(rootReal, candidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("媒体路径超出挂载根目录")
	}
	current := rootReal
	for _, part := range strings.Split(strings.ReplaceAll(relative, "\\", "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return "", errors.New("媒体路径包含非法目录遍历")
		}
		current = filepath.Join(current, part)
		if fi, err := os.Lstat(current); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("媒体路径禁止经过符号链接")
		}
	}
	return candidate, nil
}

// ValidateLocalFilePath 对应 validate_local_file_path：绝对路径的
// 每一级都不许是符号链接。
func ValidateLocalFilePath(path string) (string, error) {
	value := filepath.Clean(path)
	if !filepath.IsAbs(value) {
		abs, err := filepath.Abs(value)
		if err != nil {
			return "", err
		}
		value = abs
	}
	current := string(filepath.Separator)
	for _, part := range strings.Split(value, string(filepath.Separator)) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		if fi, err := os.Lstat(current); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("媒体路径禁止经过符号链接")
		}
	}
	return value, nil
}

// ValidateRemoteURL 对应 validate_remote_url＋_validate_url 的探测
// 所需子集：必须是 http/https、无内嵌凭据；blockPrivate 时拒绝指向
// 内网/回环的地址（含 DNS 解析后命中）。DNS pinning 不移植（探测
// 不消费 pinning，规格 §10.6 偏差 D-4）。
func ValidateRemoteURL(raw string, blockPrivate bool) (string, error) {
	value := strings.TrimSpace(raw)
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", &MountError{Msg: "播放地址必须是 http 或 https URL"}
	}
	if u.User != nil {
		return "", &MountError{Msg: "播放地址禁止携带内嵌凭据"}
	}
	if blockPrivate {
		host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		if isPrivateHost(host) {
			return "", &MountError{Msg: "播放地址指向受保护的内部地址"}
		}
		if ip := net.ParseIP(host); ip == nil {
			ips, err := net.DefaultResolver.LookupIP(context.Background(), "ip", host)
			if err == nil {
				for _, ip := range ips {
					if isPrivateIP(ip) {
						return "", &MountError{Msg: "播放地址指向受保护的内部地址"}
					}
				}
			}
			// 解析失败 fail-open（与 Python 事故教训口径一致）。
		}
	}
	return value, nil
}

func isPrivateHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return isPrivateIP(ip)
	}
	return false
}

func isPrivateIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

// ---------------------------------------------------------------- Drive URL 改写

var driveHosts = map[string]bool{
	"drive.google.com":             true,
	"drive.usercontent.google.com": true,
	"www.googleapis.com":           true,
	"docs.google.com":              true,
}

// IsDriveURL 对应 drive_auth.is_drive_url（host 在 DRIVE_HOSTS 内）。
func IsDriveURL(raw string) bool {
	if raw == "" {
		return false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return driveHosts[strings.ToLower(u.Hostname())]
}

// DriveAPIMediaURL 对应 drive_auth.drive_api_media_url（纯 URL 改写）：
// drive.google.com/uc?id= 与 drive.usercontent.google.com/download?id=
// 两种形态转 Drive API alt=media 地址；其余原样。
// DriveAPIMediaURL 对应 drive_auth.drive_api_media_url：仅
// drive.google.com 的 /uc 与 drive.usercontent.google.com 的
// /download 两种形态（带 id 参数）才改写为 alt=media 端点；
// usercontent 形态追加 supportsAllDrives=true，uc 形态不加。
func DriveAPIMediaURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host := strings.ToLower(u.Hostname())
	path := strings.TrimRight(u.Path, "/")
	switch {
	case host == "drive.google.com" && path == "/uc":
	case host == "drive.usercontent.google.com" && path == "/download":
	default:
		return raw
	}
	fileID := u.Query().Get("id")
	if fileID == "" {
		return raw
	}
	if host == "drive.usercontent.google.com" {
		return "https://www.googleapis.com/drive/v3/files/" + fileID + "?alt=media&supportsAllDrives=true"
	}
	return "https://www.googleapis.com/drive/v3/files/" + fileID + "?alt=media"
}

// probeURL 是 media_probe._probe_url（即 DriveAPIMediaURL）。
func probeURL(raw string) string { return DriveAPIMediaURL(raw) }

// ---------------------------------------------------------------- 错误分类

var resolveHTTPRe = regexp.MustCompile(`HTTP\s*(\d{3})`)

// ClassifyResolveError 对应 media_probe.classify_resolve_error：
// 从异常消息里分出 quota / ratelimit / server / auth / not_found。
func ClassifyResolveError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	code := 0
	if m := resolveHTTPRe.FindStringSubmatch(msg); m != nil {
		code, _ = strconv.Atoi(m[1])
	}
	lower := strings.ToLower(msg)
	switch {
	case code == 403 || strings.Contains(lower, "ratelimitexceeded") ||
		strings.Contains(lower, "quotaexceeded") || strings.Contains(msg, "配额") ||
		strings.Contains(lower, "quota"):
		return "quota"
	case code == 429:
		return "ratelimit"
	case code == 500 || code == 502 || code == 503 || code == 504:
		return "server"
	case code == 401:
		return "auth"
	case code == 404:
		return "not_found"
	}
	return ""
}

// ---------------------------------------------------------------- Resolver

// Resolver 汇集解析入口（media_probe.resolve_probe_input 与
// mounts.resolve_play_target 两个口径）。
type Resolver struct {
	store       MountStore
	cfg         Config
	remoteCache sync.Map // key -> bool（is_remote_key 的进程内缓存）
}

// NewResolver 建解析器。
func NewResolver(store MountStore, cfg Config) *Resolver {
	return &Resolver{store: store, cfg: cfg}
}

// ResolveProbeInput 对应 media_probe.resolve_probe_input：
// 返回 (resolved, kind, err)——err 只用于非 provider 类失败（如读
// 挂载行时 DB 出错）；provider 失败按 Python 口径吞成 (nil, kind)。
// kind 为 "deferred" 时表示 provider 未移植（偏差 D-1 的内部信号，
// Python 无此值）。
func (r *Resolver) ResolveProbeInput(ctx context.Context, item *ItemRow) (*Resolved, string, error) {
	fp := item.FilePath
	if id, rel, ok := ParseMountPath(fp); ok {
		mount, err := r.store.LoadMount(ctx, id)
		if err != nil {
			return nil, "", err
		}
		if mount == nil {
			return nil, "", nil
		}
		prov, err := buildProvider(mount, r.cfg)
		if err != nil {
			if errors.Is(err, ErrProviderDeferred) {
				return nil, "deferred", nil
			}
			return nil, ClassifyResolveError(err), nil
		}
		target, err := prov.ResolveFinal(ctx, rel)
		if err != nil {
			if errors.Is(err, ErrProviderDeferred) {
				return nil, "deferred", nil
			}
			return nil, ClassifyResolveError(err), nil
		}
		if target == nil || target.Value == "" {
			return nil, "", nil
		}
		return &Resolved{Path: probeURL(target.Value), Headers: target.Headers,
			Size: item.Size, Container: item.Container}, "", nil
	}
	if strings.HasSuffix(strings.ToLower(fp), ".strm") {
		target, err := LocalPlayTarget(fp, r.cfg.MountUA)
		if err != nil {
			// Python 口径：STRM 解析异常按 classify_resolve_error 归类。
			return nil, ClassifyResolveError(err), nil
		}
		target = attachDriveAuth(ctx, r.cfg, target)
		if target == nil || target.Kind != "url" {
			return nil, "", nil
		}
		return &Resolved{Path: probeURL(target.Value), Headers: target.Headers,
			Size: item.Size, Container: item.Container}, "", nil
	}
	if fi, err := os.Stat(fp); err == nil && fi.Mode().IsRegular() {
		size := fi.Size()
		if size == 0 {
			size = item.Size
		}
		return &Resolved{Path: fp, Headers: map[string]string{}, Size: size,
			Container: item.Container}, "", nil
	}
	return nil, "", nil
}

// ResolvePlayTarget 对应 mounts.resolve_play_target（变体探活与播放
// 共用口径）：挂载须存在且启用；url 目标过 validate_remote_url。
// 与 Python 的差异：不走解析缓存（偏差 D-5，结果等价、只是每次
// 现解析）；能力门不单独执法（已移植 provider 均声明全能力）。
func (r *Resolver) ResolvePlayTarget(ctx context.Context, filePath string) (*PlayTarget, error) {
	if strings.TrimSpace(filePath) == "" {
		return nil, &MountError{Msg: "条目没有文件路径"}
	}
	if id, rel, ok := ParseMountPath(filePath); ok {
		mount, err := r.store.LoadMount(ctx, id)
		if err != nil {
			return nil, err
		}
		if mount == nil {
			return nil, &MountError{Msg: fmt.Sprintf("挂载 #%d 不存在", id)}
		}
		if !mount.IsEnabled {
			return nil, &MountError{Msg: fmt.Sprintf("挂载「%s」已停用", mount.Name)}
		}
		prov, err := buildProvider(mount, r.cfg)
		if err != nil {
			return nil, err
		}
		target, err := prov.ResolveFinal(ctx, rel)
		if err != nil {
			return nil, err
		}
		if target == nil {
			return nil, &MountError{Msg: "无法解析播放地址"}
		}
		if target.Kind == "url" {
			if _, err := ValidateRemoteURL(target.Value, r.cfg.BlockPrivateMediaURLs); err != nil {
				return nil, err
			}
		}
		return target, nil
	}
	target, err := LocalPlayTarget(filePath, r.cfg.MountUA)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, &MountError{Msg: "无法解析播放地址"}
	}
	return attachDriveAuth(ctx, r.cfg, target), nil
}

// IsRemoteKey 对应 probe_worker.is_remote_key（带进程内缓存）：
// mount:// 看挂载类型（local 才算本机，其余/异常按远程）、http(s)
// 恒远程、本机路径查 /proc/mounts 的 fstype。
func (r *Resolver) IsRemoteKey(ctx context.Context, key string) bool {
	if v, ok := r.remoteCache.Load(key); ok {
		return v.(bool)
	}
	remote := true
	switch {
	case strings.HasPrefix(key, "mount://"):
		idStr := strings.TrimSuffix(strings.TrimPrefix(key, "mount://"), "/")
		if id, err := strconv.ParseInt(idStr, 10, 64); err == nil {
			if mt, found, err := r.store.MountType(ctx, id); err == nil && found {
				remote = mt != "local"
			}
		}
	case strings.HasPrefix(key, "http://") || strings.HasPrefix(key, "https://"):
		remote = true
	default:
		remote = false
		for _, m := range procMounts() {
			if key == m.mountPoint || strings.HasPrefix(key, strings.TrimSuffix(m.mountPoint, "/")+"/") {
				remote = isRemoteFS(m.fsType)
				break
			}
		}
	}
	r.remoteCache.Store(key, remote)
	return remote
}

var remoteFSTypes = []string{"fuse", "nfs", "cifs", "smb", "sshfs", "rclone", "davfs", "9p"}

func isRemoteFS(fstype string) bool {
	lower := strings.ToLower(fstype)
	for _, t := range remoteFSTypes {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}

type procMount struct{ mountPoint, fsType string }

func procMounts() []procMount {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	var out []procMount
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			out = append(out, procMount{fields[1], fields[2]})
		}
	}
	// 按挂载点长度降序（与 Python 一致：最长前缀先匹配）。
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if len(out[j].mountPoint) > len(out[i].mountPoint) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}
