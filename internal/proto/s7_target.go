package proto

// S7 播放目标解析（规格 §18）：mounts.resolve_play_target + item_anchor
// 双读 + 各挂载提供者换链口 + 解析缓存 + mount_serving 挂载直读 +
// cdn.cache_control_for + 变体解析胶水。逐段对齐 cedar
// emby_server/mounts.py、mount_rclone.py、mount_drive.py、
// mount_139.py/mount_yun139.py、playback_security.py、
// item_anchor.py、mount_serving.py、cdn.py、api.py 的
// _play_target/_available_variant_names。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/errutil"
	"github.com/yunhaiadmin/aetrix-go/internal/mountx"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// mountUA 对齐 mounts.MOUNT_UA。
const mountUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0 Safari/537.36"

// remoteUA 对齐 streaming.REMOTE_UA（中继缺省 UA）。
const remoteUA = mountUA

// ---- MountError / MountAuthError -------------------------------------------

// mountError/mountAuthError 为 mountx.Error/AuthError 别名
// （批 15d 错误类型合一；分型保留，playTargetFor 据此分 503/404）。
type mountError = mountx.Error

type mountAuthError = mountx.AuthError

// playTarget 对齐 mounts.PlayTarget。
type playTarget struct {
	Kind    string // "local" | "url"
	Value   string
	Headers map[string]string
	// resolveMS 路径查询耗时（playTargetFor 计时，首字节分段日志用）。
	resolveMS int64
}

// ---- playback_security ------------------------------------------------------

// validateLocalFilePath 对齐 playback_security.validate_local_file_path：
// abspath + 逐段符号链接拒绝（ValueError → 调用方转 MountError）。
func validateLocalFilePath(path string) (string, error) {
	value, err := filepath.Abs(path)
	if err != nil {
		value = path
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

// safeLocalPath 对齐 playback_security.safe_local_path。
func safeLocalPath(root, relative string) (string, error) {
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		rootReal, _ = filepath.Abs(root)
	}
	candidate, err := filepath.EvalSymlinks(filepath.Join(rootReal, relative))
	if err != nil {
		// 文件不存在时 EvalSymlinks 失败：Python realpath 不要求存在，
		// 用词法归一兜底（存在性由调用方另判）。
		candidate = filepath.Clean(filepath.Join(rootReal, relative))
	}
	rel, rerr := filepath.Rel(rootReal, candidate)
	if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("媒体路径超出挂载根目录")
	}
	current := rootReal
	for _, part := range strings.Split(strings.ReplaceAll(relative, string(filepath.Separator), "/"), "/") {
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

// blockPrivateURLs 对齐 playback_security.block_private_urls：
// EMBY_BLOCK_PRIVATE_MEDIA_URLS env 非 ("", "0", "false", "no", "off") 即开（默认关）。
func blockPrivateURLs() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("EMBY_BLOCK_PRIVATE_MEDIA_URLS")))
	return v != "" && v != "0" && v != "false" && v != "no" && v != "off"
}

// validateRemoteURL 对齐 playback_security.validate_remote_url（默认允许内网）。
func validateRemoteURL(raw string) (string, error) {
	return validateRemoteURLMode(raw, !blockPrivateURLs())
}

func validateRemoteURLMode(raw string, allowPrivate bool) (string, error) {
	value := strings.TrimSpace(raw)
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", &mountError{Msg: "播放地址必须是 http 或 https URL"}
	}
	if u.User != nil {
		return "", &mountError{Msg: "播放地址禁止携带内嵌凭据"}
	}
	if !allowPrivate {
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if !allowedMediaHost(host) && (isPrivateHost(host) || resolvesToPrivate(host)) {
			return "", &mountError{Msg: "播放地址指向受保护的内部地址"}
		}
	}
	return value, nil
}

func allowedMediaHost(host string) bool {
	for _, part := range strings.Split(os.Getenv("EMBY_MEDIA_URL_ALLOWED_HOSTS"), ",") {
		if strings.ToLower(strings.TrimSpace(part)) == host && host != "" {
			return true
		}
	}
	return false
}

// parseIPLoose 对齐 ipaddress.ip_address（解析不出回 nil）。
func parseIPLoose(host string) net.IP {
	return net.ParseIP(host)
}

// resolveHostIPs 对齐 socket.getaddrinfo 的地址收集（失败回 nil）。
func resolveHostIPs(host string) ([]string, error) {
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out, nil
}

func isPrivateHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := parseIPLoose(host)
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

func resolvesToPrivate(host string) bool {
	ips, err := resolveHostIPs(host)
	if err != nil || ips == nil {
		return false // 解析失败 fail-open（Python 口径）
	}
	for _, ip := range ips {
		if isPrivateHost(ip) {
			return true
		}
	}
	return false
}

// ---- .strm ------------------------------------------------------------------

var strmURLRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.\-]*://`)

func isStrmName(name string) bool {
	return name != "" && strings.HasSuffix(strings.ToLower(name), ".strm")
}

// strmURL 对齐 mounts.strm_url。
func strmURL(content string) string {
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

// strmPlayTarget 对齐 mounts._strm_play_target。
func (s *Server) strmPlayTarget(ctx context.Context, content, pathHint string) (playTarget, error) {
	u := strmURL(content)
	if u == "" {
		return playTarget{}, &mountError{Msg: fmt.Sprintf("STRM 文件里没有可用的直链: %s", pathHint)}
	}
	headers := map[string]string{"User-Agent": mountUA}
	for k, v := range s.driveAuthHeaders(ctx, u, "") {
		headers[k] = v
	}
	validated, err := validateRemoteURL(u)
	if err != nil {
		return playTarget{}, err
	}
	return playTarget{Kind: "url", Value: validated, Headers: headers}, nil
}

// localPlayTarget 对齐 mounts.local_play_target。
func (s *Server) localPlayTarget(ctx context.Context, path string) (playTarget, error) {
	validated, err := validateLocalFilePath(path)
	if err != nil {
		return playTarget{}, &mountError{Msg: err.Error()}
	}
	if isStrmName(validated) {
		data, rerr := os.ReadFile(validated)
		if rerr != nil {
			return playTarget{}, &mountError{Msg: fmt.Sprintf("读取 STRM 文件失败: %s (%s)", validated, pyOSErrorText(rerr))}
		}
		return s.strmPlayTarget(ctx, string(data), validated)
	}
	return playTarget{Kind: "local", Value: validated}, nil
}

// pyOSErrorText 近似 Python OSError 的 str()（[Errno N] 文案）。
func pyOSErrorText(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return fmt.Sprintf("[Errno %d] %s: '%s'", errnoOf(pe.Err), pe.Err.Error(), pe.Path)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return fmt.Sprintf("[Errno %d] %s", errnoOf(le.Err), le.Err.Error())
	}
	return err.Error()
}

func errnoOf(err error) int {
	var se errutil.Errnoer
	if errors.As(err, &se) {
		return int(se.Errno())
	}
	if os.IsNotExist(err) {
		return 2
	}
	if os.IsPermission(err) {
		return 13
	}
	return 1
}

// ---- 提供者 -----------------------------------------------------------------

type mountProvider interface {
	capabilities() map[string]bool
	resolveFinal(ctx context.Context, rel string) (playTarget, error)
	cacheablePlayTarget(t playTarget) *playTarget
	reattachPlayTarget(ctx context.Context, stored playTarget) playTarget
	readText(ctx context.Context, rel string) (string, error)
	configFingerprint() string
}

type baseProvider struct {
	s       *Server
	mount   *s5Mount
	cfg     map[string]any
	derived mountProvider
}

func (b *baseProvider) configFingerprint() string {
	raw := ""
	if b.mount != nil {
		raw = b.mount.Config
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

func (b *baseProvider) cacheablePlayTarget(t playTarget) *playTarget {
	cp := playTarget{Kind: t.Kind, Value: t.Value, Headers: map[string]string{}}
	for k, v := range t.Headers {
		cp.Headers[k] = v
	}
	return &cp
}

func (b *baseProvider) reattachPlayTarget(ctx context.Context, stored playTarget) playTarget {
	cp := playTarget{Kind: stored.Kind, Value: stored.Value, Headers: map[string]string{}}
	for k, v := range stored.Headers {
		cp.Headers[k] = v
	}
	return cp
}

func (b *baseProvider) readText(ctx context.Context, rel string) (string, error) {
	t, err := b.selfResolve(ctx, rel)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.Value, nil)
	if err != nil {
		return "", &mountError{Msg: fmt.Sprintf("连接%s失败: %s", b.what(), err)}
	}
	for k, v := range t.Headers {
		req.Header.Set(k, v)
	}
	resp, err := mountHTTPClient().Do(req)
	if err != nil {
		return "", &mountError{Msg: fmt.Sprintf("连接%s失败: %s", b.what(), err)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", &mountError{Msg: fmt.Sprintf("连接%s失败: %s", b.what(), err)}
	}
	return string(data), nil
}

func (b *baseProvider) what() string { return "云端存储" }

func (b *baseProvider) selfResolve(ctx context.Context, rel string) (playTarget, error) {
	if sp, ok := any(b.derived).(mountProvider); ok {
		return sp.resolveFinal(ctx, rel)
	}
	return playTarget{}, &mountError{Msg: "提供者未实现换链口"}
}

// ---- local 提供者 ------------------------------------------------------------

type localProvider struct {
	baseProvider
	root string
}

func (p *localProvider) capabilities() map[string]bool {
	return map[string]bool{"can_list": true, "can_random_read": true,
		"can_read_sidecar": true, "can_generate_play_target": true,
		"can_refresh_credentials": false}
}

func (p *localProvider) requireRoot() (string, error) {
	if strings.TrimSpace(p.root) == "" {
		return "", &mountError{Msg: "本地挂载未配置路径"}
	}
	return p.root, nil
}

func (p *localProvider) resolveFinal(ctx context.Context, rel string) (playTarget, error) {
	root, err := p.requireRoot()
	if err != nil {
		return playTarget{}, err
	}
	path, err := safeLocalPath(root, strings.TrimPrefix(rel, "/"))
	if err != nil {
		return playTarget{}, &mountError{Msg: err.Error()}
	}
	return p.s.localPlayTarget(ctx, path)
}

func (p *localProvider) readText(ctx context.Context, rel string) (string, error) {
	root, err := p.requireRoot()
	if err != nil {
		return "", err
	}
	path, err := safeLocalPath(root, strings.TrimPrefix(rel, "/"))
	if err != nil {
		return "", &mountError{Msg: err.Error()}
	}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		return "", &mountError{Msg: fmt.Sprintf("读取文件失败: %s (%s)", rel, pyOSErrorText(rerr))}
	}
	return string(data), nil
}

// ---- rclone 提供者 ------------------------------------------------------------

type rcloneProvider struct {
	baseProvider
	mode   string
	rcURL  string
	rcUser string
	rcPass string
	fs     string
}

func (p *rcloneProvider) capabilities() map[string]bool {
	return map[string]bool{"can_list": true, "can_random_read": true,
		"can_read_sidecar": true, "can_generate_play_target": true,
		"can_refresh_credentials": false}
}

func (p *rcloneProvider) requireFS() (string, error) {
	if strings.TrimSpace(p.fs) == "" {
		return "", &mountError{Msg: "rclone 挂载未配置 remote 路径（应为 rclone:<remote>:<目录>）"}
	}
	return p.fs, nil
}

// rcPlayURL 对齐 mount_rclone._rc_play_url：
// http://<rc>/[<remote>:]/<逐段 quote 的 rel>。
func (p *rcloneProvider) rcPlayURL(rel string) (string, error) {
	fs, err := p.requireFS()
	if err != nil {
		return "", err
	}
	fs = strings.TrimSuffix(fs, "/")
	rel = strings.TrimPrefix(strings.ReplaceAll(rel, "\\", "/"), "/")
	remote := fs
	if idx := strings.Index(fs, ":"); idx >= 0 {
		remote = fs[:idx+1]
		rest := strings.TrimPrefix(fs[idx+1:], "/")
		if rest != "" {
			rel = rest + "/" + rel
		}
	}
	var segs []string
	for _, seg := range strings.Split(rel, "/") {
		if seg != "" {
			segs = append(segs, url.PathEscape(seg))
		}
	}
	tail := strings.Join(segs, "/")
	return strings.TrimSuffix(p.rcURL, "/") + "/[" + remote + "]/" + tail, nil
}

func (p *rcloneProvider) rcHeaders() map[string]string {
	headers := map[string]string{"User-Agent": mountUA}
	if p.rcUser != "" {
		token := base64StdEncode(p.rcUser + ":" + p.rcPass)
		headers["Authorization"] = "Basic " + token
	}
	return headers
}

func (p *rcloneProvider) resolveFinal(ctx context.Context, rel string) (playTarget, error) {
	if p.mode == "cli" {
		return p.cliLink(ctx, rel)
	}
	u, err := p.rcPlayURL(rel)
	if err != nil {
		return playTarget{}, err
	}
	return playTarget{Kind: "url", Value: u, Headers: p.rcHeaders()}, nil
}

func (p *rcloneProvider) cliLink(ctx context.Context, rel string) (playTarget, error) {
	// cli 模式：调 rclone link 取公开直链（与 Python _cli_link 同口径，
	// 二进制缺失/失败的错误文案为环境相关，逐字对齐不保证）。
	target, err := p.cliTarget(rel)
	if err != nil {
		return playTarget{}, err
	}
	out, err := runRcloneLink(ctx, target)
	if err != nil || strings.TrimSpace(out) == "" {
		return playTarget{}, &mountError{Msg: fmt.Sprintf(
			"rclone 未返回公开直链: %s（该后端不支持 link 时，请改用 rc 模式，或把网盘挂到本机后用 local 挂载）", target)}
	}
	return playTarget{Kind: "url", Value: strings.TrimSpace(out),
		Headers: map[string]string{"User-Agent": mountUA}}, nil
}

func (p *rcloneProvider) cliTarget(rel string) (string, error) {
	fs, err := p.requireFS()
	if err != nil {
		return "", err
	}
	fs = strings.TrimSuffix(fs, "/")
	rel = strings.TrimPrefix(rel, "/")
	joined := fs
	if rel != "" {
		joined = fs + "/" + rel
	}
	return strings.ReplaceAll(joined, "\\", "/"), nil
}

func (p *rcloneProvider) readText(ctx context.Context, rel string) (string, error) {
	if p.mode == "cli" {
		target, err := p.cliTarget(rel)
		if err != nil {
			return "", err
		}
		return runRcloneCat(ctx, target)
	}
	return p.baseProvider.readText(ctx, rel)
}

// ---- drive 提供者 -------------------------------------------------------------

type driveProvider struct {
	baseProvider
	driveID  string
	personal bool
	rootID   string
}

func (p *driveProvider) capabilities() map[string]bool {
	return map[string]bool{"can_list": true, "can_random_read": true,
		"can_read_sidecar": true, "can_generate_play_target": true,
		"can_refresh_credentials": true}
}

// driveIDFor 对齐 mount_drive.DriveMount.__init__ 的 drive_id 解析：
// config.drive_id 覆盖 > path 的 drive:<id>；空 → MountError（构造期）。
func driveIDFor(m *s5Mount, cfg map[string]any) (string, error) {
	pathID := ""
	rawPath := strings.TrimSpace(m.Path)
	if strings.HasPrefix(rawPath, "drive:") {
		pathID = strings.TrimSpace(rawPath[len("drive:"):])
	}
	id := cfgString(cfg, "drive_id")
	if id == "" {
		id = pathID
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", &mountError{Msg: "Google 云盘挂载缺少盘 ID：路径应为 drive:<共享盘 ID>，个人盘为 drive:myDrive:<rclone remote 名>"}
	}
	return id, nil
}

func isPersonalDriveKey(driveID string) bool {
	return driveID == "myDrive" || strings.HasPrefix(driveID, "myDrive:")
}

func (p *driveProvider) resolveFinal(ctx context.Context, rel string) (playTarget, error) {
	fileID, err := p.s.driveLocateFileID(ctx, p, rel)
	if err != nil {
		return playTarget{}, err
	}
	if fileID == "" {
		return playTarget{}, &mountError{Msg: fmt.Sprintf("该文件没有 Drive id，无法解析: %s", rel)}
	}
	u := driveUsercontentDownloadURL(fileID)
	headers := p.s.driveAuthHeaders(ctx, u, fileID)
	return playTarget{Kind: "url", Value: u, Headers: headers}, nil
}

// cacheablePlayTarget 对齐 DriveMount.cacheable_play_target：只留 URL。
func (p *driveProvider) cacheablePlayTarget(t playTarget) *playTarget {
	return &playTarget{Kind: t.Kind, Value: t.Value, Headers: map[string]string{}}
}

func (p *driveProvider) reattachPlayTarget(ctx context.Context, stored playTarget) playTarget {
	headers := map[string]string{}
	if fid := usercontentFileID(stored.Value); fid != "" {
		headers = p.s.driveAuthHeaders(ctx, stored.Value, fid)
	}
	return playTarget{Kind: stored.Kind, Value: stored.Value, Headers: headers}
}

// ---- 115 提供者（结构移植；活 API 路见 s7_target_115.go） ---------------------

type pan115Provider struct {
	baseProvider
}

func (p *pan115Provider) capabilities() map[string]bool {
	return map[string]bool{"can_list": true, "can_random_read": true,
		"can_read_sidecar": true, "can_generate_play_target": true,
		"can_refresh_credentials": false}
}

// ---- yun139 提供者（结构移植；活 API 路见 s7_target_139.go） -------------------

type yun139Provider struct {
	baseProvider
}

func (p *yun139Provider) capabilities() map[string]bool {
	return map[string]bool{"can_list": true, "can_random_read": true,
		"can_read_sidecar": true, "can_generate_play_target": true,
		"can_refresh_credentials": false}
}

// ---- build_provider -----------------------------------------------------------

func cfgString(cfg map[string]any, key string) string {
	if cfg == nil {
		return ""
	}
	if v, ok := cfg[key].(string); ok {
		return v
	}
	return ""
}

func parseMountConfig(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]any{}
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil || cfg == nil {
		return map[string]any{}
	}
	return cfg
}

// buildProvider 对齐 mounts.build_provider（按 mount_type 派发）。
func (s *Server) buildProvider(m *s5Mount) (mountProvider, error) {
	cfg := parseMountConfig(m.Config)
	base := baseProvider{s: s, mount: m, cfg: cfg}
	switch m.MountType {
	case "local":
		p := &localProvider{baseProvider: base, root: strings.TrimSpace(m.Path)}
		p.baseProvider.derived = p
		return p, nil
	case "rclone":
		fs := strings.TrimSpace(m.Path)
		if strings.HasPrefix(fs, "rclone:") {
			fs = strings.TrimSpace(fs[len("rclone:"):])
		}
		mode := strings.ToLower(cfgString(cfg, "mode"))
		if mode == "" {
			mode = "rc"
		}
		p := &rcloneProvider{baseProvider: base, mode: mode,
			rcURL: cfgString(cfg, "rc_url"), rcUser: cfgString(cfg, "rc_user"),
			rcPass: cfgString(cfg, "rc_pass"), fs: fs}
		p.baseProvider.derived = p
		return p, nil
	case "drive":
		id, err := driveIDFor(m, cfg)
		if err != nil {
			return nil, err
		}
		personal := isPersonalDriveKey(id)
		rootID := cfgString(cfg, "root_id")
		if rootID == "" {
			if personal {
				rootID = "root"
			} else {
				rootID = id
			}
		}
		p := &driveProvider{baseProvider: base, driveID: id,
			personal: personal, rootID: rootID}
		p.baseProvider.derived = p
		return p, nil
	case "115":
		p := &pan115Provider{baseProvider: base}
		p.baseProvider.derived = p
		return p, nil
	case "yun139":
		p := &yun139Provider{baseProvider: base}
		p.baseProvider.derived = p
		return p, nil
	}
	return nil, &mountError{Msg: fmt.Sprintf("未知挂载类型: %s", m.MountType)}
}

// requireCapability 对齐 mounts.require_capability。
func requireCapability(p mountProvider, bit string) error {
	caps := p.capabilities()
	if caps == nil {
		return nil
	}
	if !caps[bit] {
		return &mountError{Msg: fmt.Sprintf("提供者未声明 %s 能力，拒绝调用对应接口", bit)}
	}
	return nil
}

// capabilitiesForMountType 对齐 mount_sources.capabilities_for_mount_type。
func capabilitiesForMountType(mountType string) map[string]bool {
	switch mountType {
	case "local", "115", "rclone", "yun139":
		return map[string]bool{"can_list": true, "can_random_read": true,
			"can_read_sidecar": true, "can_generate_play_target": true,
			"can_refresh_credentials": false}
	case "drive":
		return map[string]bool{"can_list": true, "can_random_read": true,
			"can_read_sidecar": true, "can_generate_play_target": true,
			"can_refresh_credentials": true}
	}
	return map[string]bool{"can_list": false, "can_random_read": false,
		"can_read_sidecar": false, "can_generate_play_target": false,
		"can_refresh_credentials": false}
}

// ---- 解析缓存（进程内，对齐 mounts._RESOLVE_CACHE） ----------------------------

type resolveCacheKey struct {
	mountID     int64
	mountType   string
	fingerprint string
	rel         string
}

type resolveCacheEntry struct {
	expires time.Time
	target  playTarget
}

var resolveCacheTTL = envx.Int(os.Getenv("RESOLVE_TARGET_CACHE_TTL_SEC"), 600, 0, 3600)

type s7ResolveCache struct {
	mu      sync.Mutex
	entries map[resolveCacheKey]resolveCacheEntry
}

func (c *s7ResolveCache) get(key resolveCacheKey) *playTarget {
	if resolveCacheTTL <= 0 {
		return nil
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	row, ok := c.entries[key]
	if ok && row.expires.After(now) {
		t := row.target
		return &t
	}
	if ok {
		delete(c.entries, key)
	}
	return nil
}

func (c *s7ResolveCache) put(key resolveCacheKey, stored *playTarget) {
	if stored == nil || resolveCacheTTL <= 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 10000 {
		for k, row := range c.entries {
			if !row.expires.After(now) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= 10000 {
			c.entries = map[resolveCacheKey]resolveCacheEntry{}
		}
	}
	c.entries[key] = resolveCacheEntry{
		expires: now.Add(time.Duration(resolveCacheTTL) * time.Second),
		target:  *stored}
}

func (c *s7ResolveCache) invalidate(mountID *int64, rel *string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if (mountID == nil || k.mountID == *mountID) &&
			(rel == nil || k.rel == *rel) {
			delete(c.entries, k)
		}
	}
}

func (c *s7ResolveCache) invalidateByPickcode(pickcode string) {
	if pickcode == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, row := range c.entries {
		if row.target.Headers["X-Pickcode"] == pickcode {
			delete(c.entries, k)
		}
	}
}

// ---- 身份锚（item_anchor.resolve_anchor） --------------------------------------

type s7ItemAnchor struct {
	SourceID       *int64
	ProviderFileID string
}

// resolveAnchorMount 对齐 item_anchor.resolve_anchor：成功回挂载行；
// 失败回 (nil, reason)。计数走 Redis 哈希（best-effort）。
func (s *Server) resolveAnchorMount(ctx context.Context, it *readapi.Item, anchor s7ItemAnchor) (*s5Mount, string) {
	fail := func(reason string) (*s5Mount, string) {
		s.anchorNote(ctx, "fallback")
		s.anchorNote(ctx, "fallback:"+reason)
		return nil, reason
	}
	if anchor.SourceID == nil || strings.TrimSpace(anchor.ProviderFileID) == "" {
		return fail("no_anchor")
	}
	var srcLibraryID, srcMountID *int64
	err := s.pool.QueryRow(ctx, `SELECT library_id, mount_id FROM library_sources WHERE id=$1`, *anchor.SourceID).
		Scan(&srcLibraryID, &srcMountID)
	if err != nil {
		return fail("no_source_row")
	}
	if it.LibraryID != nil && srcLibraryID != nil && *srcLibraryID != *it.LibraryID {
		return fail("no_source_row")
	}
	if srcMountID == nil {
		return fail("no_mount")
	}
	m := s.mountByID(ctx, *srcMountID)
	if m == nil {
		return fail("mount_missing")
	}
	if !m.Enabled {
		return fail("mount_disabled")
	}
	mountID, _, ok := parseMountPath(derefStr(it.FilePath))
	if !ok || mountID != m.ID {
		return fail("mount_mismatch")
	}
	s.anchorNote(ctx, "anchor")
	return m, "ok"
}

func (s *Server) anchorNote(ctx context.Context, field string) {
	if s.s5Redis == nil {
		return
	}
	_ = s.s5Redis.HIncrBy(ctx, "aetrix:item_anchor:v1", field, 1)
}

// itemAnchorOf 读条目的锚字段（source_id / provider_file_id）。
func (s *Server) itemAnchorOf(ctx context.Context, itemID int64) s7ItemAnchor {
	var a s7ItemAnchor
	var fid *string
	_ = s.pool.QueryRow(ctx, `SELECT source_id, provider_file_id FROM emby_items WHERE id=$1`, itemID).
		Scan(&a.SourceID, &fid)
	if fid != nil {
		a.ProviderFileID = *fid
	}
	return a
}

// ---- _play_target（api._play_target + mounts.resolve_play_target） -------------

// playTargetFor 对齐 api._play_target：MountError → 404、MountAuthError → 503。
// userID 是已认证播放上下文的用户（调用方从鉴权结果传入），写进
// 起播事件的 user_id 列；事件的 total_ms 与 resolve_ms 同一计时
// 起点（本函数入口 t0），终点取解析结论落定、事件入队的一刻——
// 本写入点之后字节流才由后续服务环节送出，首字节时刻在此不可达，
// 这是现结构里离「响应写出前」最近的落点。
func (s *Server) playTargetFor(ctx context.Context, userID *int64, it *readapi.Item, variant string) (playTarget, *gateError) {
	// _play_target 的起播打点在此收口：错误一律 method=resolve +
	// error_kind 三分（auth / mount_unavailable / resolve_error）；
	// 成功时 mount_relay/local_file 变体按变体名记。
	t0 := time.Now()
	anchor := s.itemAnchorOf(ctx, it.ID)
	anchorMount, _ := s.resolveAnchorMount(ctx, it, anchor)
	t, err := s.resolvePlayTarget(ctx, derefStr(it.FilePath), anchorMount)
	if err != nil {
		var ae *mountAuthError
		var pe *pan115PlainError
		kind := "mount_unavailable"
		ge := &gateError{Status: 404, Detail: "媒体来源不可用：" + err.Error()}
		if errors.As(err, &ae) {
			kind = "auth"
			ge = &gateError{Status: 503, Detail: "媒体来源凭据失效：" + ae.Msg}
		} else if errors.As(err, &pe) {
			// Pan115Error 不属 MountError 家族：Python 侧穿透 500。
			kind = "resolve_error"
			ge = &gateError{Status: 500, Detail: "Internal Server Error"}
		}
		s.notePlayStartSafe(it, playStartEvent{
			UserID: userID, Method: "resolve", Variant: variant, Result: "error",
			ErrorKind: kind, ResolveMs: msPtr(t0), TotalMs: msPtr(t0)})
		return playTarget{}, ge
	}
	method := "resolve"
	if variant == variantMountDirect || variant == variantMountRelay || variant == variantLocalFile {
		method = variant
	}
	s.notePlayStartSafe(it, playStartEvent{
		UserID: userID, Method: method, Variant: variant, Result: "ok",
		ResolveMs: msPtr(t0), TotalMs: msPtr(t0)})
	t.resolveMS = time.Since(t0).Milliseconds()
	return t, nil
}

// resolvePlayTarget 对齐 mounts.resolve_play_target。
func (s *Server) resolvePlayTarget(ctx context.Context, filePath string, anchorMount *s5Mount) (playTarget, error) {
	if filePath == "" {
		return playTarget{}, &mountError{Msg: "该条目没有可播放的媒体路径（虚拟库聚合条目或源文件已丢失）"}
	}
	mountID, rel, isMount := parseMountPath(filePath)
	if !isMount {
		return s.localPlayTarget(ctx, filePath)
	}
	var m *s5Mount
	if anchorMount != nil && anchorMount.ID == mountID && anchorMount.Enabled {
		m = anchorMount
	}
	if m == nil {
		m = s.mountByID(ctx, mountID)
	}
	if m == nil {
		return playTarget{}, &mountError{Msg: fmt.Sprintf("挂载 #%d 不存在（该条目来自已删除的挂载）", mountID)}
	}
	if !m.Enabled {
		return playTarget{}, &mountError{Msg: fmt.Sprintf("挂载「%s」已停用", mountName(ctx, s, m.ID))}
	}
	provider, err := s.buildProvider(m)
	if err != nil {
		return playTarget{}, err
	}
	if isStrmName(rel) {
		if err := requireCapability(provider, "can_read_sidecar"); err != nil {
			return playTarget{}, err
		}
	} else {
		if err := requireCapability(provider, "can_generate_play_target"); err != nil {
			return playTarget{}, err
		}
	}
	key := resolveCacheKey{mountID: m.ID, mountType: m.MountType,
		fingerprint: provider.configFingerprint(), rel: rel}
	if stored := s.s7ResolveCache().get(key); stored != nil {
		return copyPlayTargetHeaders(s.reattachCachedTarget(ctx, provider, *stored, rel)), nil
	}
	return s.resolveColdCoalesced(ctx, key, provider, rel,
		func(ctx context.Context) (playTarget, error) {
			return s.providerResolveFinal(ctx, provider, rel)
		})
}

// copyPlayTargetHeaders 深拷贝 Headers：合并/缓存共享的结果交付
// 前逐调用方拷贝，任一调用方改 Headers（加 Range/UA 等）不串扰
// 同键等待者与缓存行。
func copyPlayTargetHeaders(t playTarget) playTarget {
	if t.Headers != nil {
		headers := make(map[string]string, len(t.Headers))
		for k, v := range t.Headers {
			headers[k] = v
		}
		t.Headers = headers
	}
	return t
}

// resolveColdTimeout 是冷解析合并执行者的总上限：与
// mountHTTPClient 的 120 秒对齐，防 rclone CLI 等无自带超时的
// 路径在执行者断开（WithoutCancel 剥离取消）后无限挂住同键
// 等待者与后续同键请求。
const resolveColdTimeout = 120 * time.Second

// resolveColdCoalesced 是 resolvePlayTarget 冷缓存的 singleflight
// 合并：同键（挂载+类型+配置指纹+rel）并发只跑一次 resolve，
// 其余等待同一结果/同一错误；错误不进缓存，下一请求重新解析。
// 执行者 ctx 剥离取消（首个请求方断开不连累等待者）并带总
// 超时上限。resolve 为注入缝，生产传 providerResolveFinal。
func (s *Server) resolveColdCoalesced(ctx context.Context, key resolveCacheKey,
	provider mountProvider, rel string,
	resolve func(ctx context.Context) (playTarget, error)) (playTarget, error) {
	sfKey := fmt.Sprintf("%d\x1f%s\x1f%s\x1f%s",
		key.mountID, key.mountType, key.fingerprint, key.rel)
	v, err, _ := s.resolveSF.Do(sfKey, func() (any, error) {
		// 双重检查：排队等合并期间上一轮可能已把结果写进缓存。
		if stored := s.s7ResolveCache().get(key); stored != nil {
			return s.reattachCachedTarget(context.WithoutCancel(ctx), provider, *stored, rel), nil
		}
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveColdTimeout)
		defer cancel()
		target, err := resolve(runCtx)
		if err != nil {
			return playTarget{}, err
		}
		if target.Kind == "url" {
			validated, verr := validateRemoteURL(target.Value)
			if verr != nil {
				return playTarget{}, verr
			}
			target.Value = validated
			s.s7ResolveCache().put(key, s.storedPlayTarget(runCtx, provider, target, rel))
		}
		return target, nil
	})
	if err != nil {
		return playTarget{}, err
	}
	target, ok := v.(playTarget)
	if !ok {
		return playTarget{}, &mountError{Msg: "播放目标解析内部错误"}
	}
	return copyPlayTargetHeaders(target), nil
}

// providerResolveFinal 对齐 MountProvider.resolve_final：.strm 走
// 旁挂文本解析，其余走提供者换链口。
func (s *Server) providerResolveFinal(ctx context.Context, p mountProvider, rel string) (playTarget, error) {
	if isStrmName(rel) {
		content, err := p.readText(ctx, rel)
		if err != nil {
			return playTarget{}, err
		}
		return s.strmPlayTarget(ctx, content, rel)
	}
	return p.resolveFinal(ctx, rel)
}

func (s *Server) storedPlayTarget(ctx context.Context, p mountProvider, t playTarget, rel string) *playTarget {
	if isStrmName(rel) {
		headers := map[string]string{}
		for k, v := range t.Headers {
			if k != "Authorization" {
				headers[k] = v
			}
		}
		return &playTarget{Kind: t.Kind, Value: t.Value, Headers: headers}
	}
	return p.cacheablePlayTarget(t)
}

func (s *Server) reattachCachedTarget(ctx context.Context, p mountProvider, stored playTarget, rel string) playTarget {
	if isStrmName(rel) {
		headers := map[string]string{}
		for k, v := range stored.Headers {
			headers[k] = v
		}
		for k, v := range s.driveAuthHeaders(ctx, stored.Value, "") {
			headers[k] = v
		}
		return playTarget{Kind: stored.Kind, Value: stored.Value, Headers: headers}
	}
	return p.reattachPlayTarget(ctx, stored)
}

func mountName(ctx context.Context, s *Server, id int64) string {
	var name string
	_ = s.pool.QueryRow(ctx, `SELECT COALESCE(name,'') FROM storage_mounts WHERE id=$1`, id).Scan(&name)
	return name
}

// ---- mount_serving 挂载直读 -----------------------------------------------------

type mountServingUnavailable struct{ msg string }

func (e *mountServingUnavailable) Error() string { return e.msg }

type mountServingStatCache struct {
	mu      sync.Mutex
	entries map[string]mountServingStatEntry
}

type mountServingStatEntry struct {
	expires time.Time
	exists  bool
	isFile  bool
}

func (c *mountServingStatCache) stat(path string) (exists, isFile bool) {
	now := time.Now()
	c.mu.Lock()
	if row, ok := c.entries[path]; ok && row.expires.After(now) {
		c.mu.Unlock()
		return row.exists, row.isFile
	}
	c.mu.Unlock()
	fi, err := os.Stat(path)
	exists = err == nil
	isFile = exists && fi.Mode().IsRegular()
	c.mu.Lock()
	c.entries[path] = mountServingStatEntry{
		expires: now.Add(300 * time.Second), exists: exists, isFile: isFile}
	c.mu.Unlock()
	return exists, isFile
}

// resolveLocalFile 对齐 mount_serving.resolve_local_file：
// engages 且文件不在位 → *mountServingUnavailable（调用方转 503）；
// 不 engages → (\"\", nil)。
func (s *Server) resolveLocalFile(ctx context.Context, it *readapi.Item) (string, error) {
	filePath := derefStr(it.FilePath)
	mountID, rel, isMount := parseMountPath(filePath)
	if !isMount {
		return "", nil
	}
	raw := strings.ToLower(strings.TrimSpace(
		s.shared.ExactConfigValue(ctx, "mount_serving_enabled", "")))
	if raw == "0" || raw == "false" || raw == "no" || raw == "off" {
		return "", nil
	}
	idsRaw := s.shared.ExactConfigValue(ctx, "mount_serving_mount_ids", "")
	whitelisted := false
	for _, part := range strings.Split(idsRaw, ",") {
		if v, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && v == mountID {
			whitelisted = true
		}
	}
	if !whitelisted {
		return "", nil
	}
	roots := parseLocalRoots(s.shared.ExactConfigValue(ctx, "mount_serving_local_roots", ""))
	root, ok := roots[mountID]
	if !ok {
		return "", nil
	}
	m := s.mountByID(ctx, mountID)
	if m == nil || !m.Enabled {
		return "", nil
	}
	localPath, err := safeLocalPath(root, strings.TrimPrefix(rel, "/"))
	if err != nil {
		return "", &mountServingUnavailable{fmt.Sprintf("挂载直读路径非法（mount #%d）：%s", mountID, err.Error())}
	}
	exists, isFile := s.s7StatCache().stat(localPath)
	if exists && isFile {
		return localPath, nil
	}
	return "", &mountServingUnavailable{fmt.Sprintf(
		"挂载直读已启用但文件不在挂载点（mount #%d: %s），未改走其他来源", mountID, rel)}
}

// ---- cdn.cache_control_for -------------------------------------------------------

const (
	// cdn.py: SEGMENT_CACHE_SECONDS = 6*3600，浏览器与边缘同长。
	segmentCacheHeader = "public, max-age=21600, s-maxage=21600, immutable"
	noStoreHeader      = "no-store"
)

var segmentSuffixes = []string{".mkv", ".mp4", ".strm", ".ts", ".m4s", ".aac"}

// cacheControlFor 对齐 cdn.cache_control_for。
func cacheControlFor(path string) string {
	if isSegmentPath(path) {
		return segmentCacheHeader
	}
	return noStoreHeader
}

func isSegmentPath(path string) bool {
	lower := strings.ToLower(path)
	isSeg := strings.HasSuffix(lower, "/stream")
	if !isSeg {
		for _, suf := range segmentSuffixes {
			if strings.HasSuffix(lower, suf) {
				isSeg = true
				break
			}
		}
	}
	if !isSeg {
		return false
	}
	if strings.Contains(lower, "/videos/") || strings.HasSuffix(lower, "/stream") {
		return true
	}
	last := lower[strings.LastIndex(lower, "/")+1:]
	return strings.Contains(last, ".stream.")
}

// ---- 容器 / 后缀 ------------------------------------------------------------------

var containerByExt = map[string]string{
	"mkv": "mkv", "mp4": "mp4", "m4v": "mp4", "avi": "avi", "mov": "mov",
	"ts": "ts", "m2ts": "m2ts", "webm": "webm", "flv": "flv", "wmv": "wmv",
	"mpg": "mpeg", "mpeg": "mpeg", "strm": "strm",
}

// containerOf 对齐 api._container_of。
func containerOf(it *readapi.Item) string {
	if it.Container != nil && strings.TrimSpace(*it.Container) != "" {
		return strings.ToLower(strings.TrimSpace(*it.Container))
	}
	p := derefStr(it.FilePath)
	if p == "" {
		return ""
	}
	if idx := strings.Index(p, "?"); idx >= 0 {
		p = p[:idx]
	}
	ext := ""
	if idx := strings.LastIndex(p, "."); idx >= 0 {
		ext = strings.ToLower(p[idx+1:])
	}
	return containerByExt[ext]
}

var directStreamSuffixOK = map[string]bool{
	"mkv": true, "mp4": true, "avi": true, "mov": true, "ts": true,
	"m2ts": true, "webm": true, "flv": true, "wmv": true, "mpeg": true,
}

// directStreamSuffix 对齐 api._direct_stream_suffix。
func directStreamSuffix(it *readapi.Item) string {
	c := containerOf(it)
	if directStreamSuffixOK[c] {
		return "." + c
	}
	return ""
}

// ---- 变体胶水 -----------------------------------------------------------------------

// parseRequestedVariant 对齐 play_variants.parse_requested_variant。
func parseRequestedVariant(query map[string]string) (name string, mismatch bool) {
	variant := strings.TrimSpace(query["variant"])
	msid := strings.TrimSpace(query["MediaSourceId"])
	suffix := ""
	// L-054：只在 MediaSourceId 含冒号时取冒号后当变体名，对齐 Python
	// play_variants.parse_requested_variant（":" in msid 守卫）。
	// 裸 GUID（无冒号）= 没带变体；此前无守卫把整个 GUID 当变体名，
	// 下游 resolve 判不在枚举里回 404，Go 下发的默认 DirectStreamUrl
	// 本身就是裸 GUID 形态，标准播放全中。
	if i := strings.LastIndex(msid, ":"); i >= 0 {
		suffix = strings.TrimSpace(msid[i+1:])
	}
	if variant != "" && suffix != "" && variant != suffix {
		return "", true
	}
	if variant != "" {
		return variant, false
	}
	if suffix != "" {
		return suffix, false
	}
	return "", false
}

var variantEnum = map[string]bool{
	"drive_relay": true, "drive_direct": true, "mount_direct": true, "mount_relay": true,
	"local_file": true, "byos115_direct": true, "byos_drive_relay": true,
	"byos_drive_direct": true, "byos_quark_relay": true,
	"usercopy_relay": true,
}

// resolveRequestedVariant 对齐 play_variants.resolve_requested_variant：
// 回 (name, errStatus)；errStatus 0 = 无错。
func resolveRequestedVariant(query map[string]string, available []string) (string, int) {
	name, mismatch := parseRequestedVariant(query)
	if mismatch {
		return "", 404
	}
	if name == "" {
		return "", 0
	}
	if !variantEnum[name] {
		return "", 404
	}
	for _, a := range available {
		if a == name {
			return name, 0
		}
	}
	return "", 409
}

// availableVariantNames 对齐 api._available_variant_names。
func (s *Server) availableVariantNames(ctx context.Context, it *readapi.Item, user *readapi.User) []string {
	s5it := s5ItemOf(it)
	locatable := s.driveMountIDForItem(ctx, s5it) != ""
	defs := s.listVariants(ctx, s5it, variantSignals{
		DriveMountLocatable:        locatable,
		MountCanGeneratePlayTarget: s.mountCanGeneratePlayTarget(ctx, s5it),
		MountDirectCandidate:       s.mountDirectCandidate(ctx, s5it),
		User115DirectAvailable:     s.user115DirectAvailable(ctx, s5it, user.ID),
		UserDriveByosAvailable:     s.userDriveByosAvailable(ctx, s5it, user.ID),
		ByosQuotaKnown:             s.userDriveByosQuotaKnown(ctx, s5it, user.ID),
		UserCopyAvailable:          s.userCopyRelayAvailable(ctx, s5it, user.ID),
	})
	if !s.itemSourceAvailable(ctx, s5it) {
		return []string{}
	}
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	return names
}

// planReadyLeg 对齐 delivery_plan.plan_ready_leg。
func (s *Server) planReadyLeg(ctx context.Context, it *readapi.Item, user *readapi.User) (string, *readyVariant) {
	if user == nil || it == nil {
		return "", nil
	}
	if !s.deliveryPlanEnabled(ctx) {
		return "", nil
	}
	if !s.transferMasterEnabled() {
		return "", nil
	}
	var planJSON string
	var expires *time.Time
	err := s.pool.QueryRow(ctx, `SELECT plan_json, expires_at FROM playback_delivery_plans
		WHERE user_id=$1 AND item_id=$2`, user.ID, it.ID).Scan(&planJSON, &expires)
	if err != nil || expires == nil || !expires.After(time.Now()) {
		return "", nil
	}
	var plan map[string]any
	if json.Unmarshal([]byte(planJSON), &plan) != nil {
		return "", nil
	}
	legs, _ := plan["legs"].([]any)
	if len(legs) == 0 {
		return "", nil
	}
	top, _ := legs[0].(map[string]any)
	if top == nil || top["leg"] != "user_copy_ready" {
		return "", nil
	}
	vidFloat, ok := top["variant_id"].(float64)
	if !ok {
		return "", nil
	}
	variantID := int64(vidFloat)
	var v readyVariant
	var ownerRef, status string
	var itemID int64
	err = s.pool.QueryRow(ctx, `SELECT id, item_id, COALESCE(variant_drive_id,''), COALESCE(variant_file_id,''),
		COALESCE(owner_scope,''), COALESCE(owner_ref,''), COALESCE(status,''), COALESCE(stale_count,0)
		FROM emby_transfer_variants WHERE id=$1`, variantID).
		Scan(&v.ID, &itemID, &v.VariantDriveID, &v.VariantFileID, &v.OwnerScope, &ownerRef, &status, &v.StaleCount)
	if err != nil {
		return "", nil
	}
	if status != "ready" || v.OwnerScope != "user" ||
		ownerRef != strconv.FormatInt(user.ID, 10) {
		return "", nil
	}
	// 条目对得上 + fid 非空（Python 复核尾段）。
	if itemID != it.ID || v.VariantFileID == "" {
		return "", nil
	}
	return v.VariantFileID, &v
}

// ---- 小工具 ---------------------------------------------------------------------------

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func base64StdEncode(s string) string {
	const tbl = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var b strings.Builder
	data := []byte(s)
	for i := 0; i < len(data); i += 3 {
		var n uint32
		rem := len(data) - i
		n = uint32(data[i]) << 16
		if rem > 1 {
			n |= uint32(data[i+1]) << 8
		}
		if rem > 2 {
			n |= uint32(data[i+2])
		}
		b.WriteByte(tbl[(n>>18)&63])
		b.WriteByte(tbl[(n>>12)&63])
		if rem > 1 {
			b.WriteByte(tbl[(n>>6)&63])
		} else {
			b.WriteByte('=')
		}
		if rem > 2 {
			b.WriteByte(tbl[n&63])
		} else {
			b.WriteByte('=')
		}
	}
	return b.String()
}
