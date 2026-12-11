package biz

// census_mounts.go — 普查补迁 A2：portal_mount_routes.py 的 12 条挂载端点
// 与 mounts.py / mount_rclone.py / mount_health.py 的提供者面移植。
//
// 标红项（Go 侧无等价能力，未自创语义，留 parent 定夺）：
//   - drive（Google 云盘）挂载的 test/browse：Go 全仓无 mounts.py
//     DriveMount 的管理面等价物（scan 包 provider.go 头注已定版：Drive
//     形态的生产挂载不存在、drive 来源由 driveauth 扫描客户端单独承接）。
//     本文件对 drive 一律回 MountError 失败形，文案为自拟并在此标明。
//   - yun139 挂载：YUN139_ENABLED 关时按 Python 原文案回 MountError；
//     开时 Go 无 sidecar 运行时客户端，回自拟 MountError 文案。
//   - 115 挂载：Python 生产形态走 sidecar 进程（PAN115_SIDECAR_ENABLED
//     默认开），Go biz 无 sidecar 客户端；本文件走进程内 Pan115Client
//     （与 Python 关闸形态同一实现），逻辑同源、仅注明不标红。
//   - rclone CLI 模式已按 mount_rclone.run_rclone 全量移植（os/exec）。
//   - mounts_health 的源健康表同步（library_source_health，env
//     LIBRARY_SOURCE_HEALTH_ENABLED 默认关）：Go 工人侧有同表维护者，
//     biz 侧体检不重复写，默认关口径下行为一致；开闸时 biz 体检不落
//     源健康表（差异注明，见 hMountsHealth 处）。
//   - 网络/系统错误文本（连接失败、目录不可读等）为 Go net/os 形态，
//     与 Python httpx/OSError 原文不可能逐字一致，属环境文本。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/errutil"
	"github.com/yunhaiadmin/aetrix-go/internal/mountcreds"
	"github.com/yunhaiadmin/aetrix-go/internal/mountx"
	seeksvc "github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// ---- 挂载错误（mounts.MountError / MountAuthError / MountMethodMissing） ----

// mountError/mountAuthError 为 mountx.Error/AuthError 别名
// （批 15d 错误类型合一；原 auth 标志位改为分型，与 proto/probe 同口径）。
type mountError = mountx.Error

type mountAuthError = mountx.AuthError

var mountErr = mountx.Errf

var mountAuthErr = mountx.AuthErrf

type mountEntry struct {
	Name    string
	Rel     string
	IsDir   bool
	Size    int64
	EntryID string
}

type mountProvider interface {
	test(ctx context.Context) (*PyObj, error)
	listDir(ctx context.Context, rel string) ([]mountEntry, error)
}

// ---- 类型元数据（mounts.MOUNT_TYPES + mount_yun139 注册项） ----

type mountTypeMeta struct {
	kind      string
	label     string
	needsPath bool
}

var mountTypeMetas = map[string]mountTypeMeta{
	"local":  {kind: "local", label: "本地硬盘", needsPath: true},
	"115":    {kind: "remote", label: "115 网盘"},
	"rclone": {kind: "remote", label: "rclone"},
	"drive":  {kind: "remote", label: "Google 云盘"},
	"yun139": {kind: "remote", label: "移动云盘 139"},
}

func mountTypeLabel(t string) string {
	if meta, ok := mountTypeMetas[t]; ok {
		return meta.label
	}
	return t
}

func mountTypeKind(t string) string {
	if meta, ok := mountTypeMetas[t]; ok {
		return meta.kind
	}
	return "local"
}

// mountTypesPayload 对齐 [dict(t) for t in MOUNT_TYPES]（含 yun139 注册项）。
func mountTypesPayload() []any {
	field := func(pairs ...any) *PyObj {
		o := NewPyObj()
		for i := 0; i+1 < len(pairs); i += 2 {
			o.Set(pairs[i].(string), pairs[i+1])
		}
		return o
	}
	local := NewPyObj(
		KV("value", "local"), KV("label", "本地硬盘"), KV("kind", "local"),
		KV("group", "local"),
		KV("hint", "服务器本机目录，任意绝对路径都行（/media 只是约定，裸机常在 /mnt/media）。目录里的 .strm 小文件照样认。"),
		KV("needs_path", true), KV("browse", true), KV("root_key", ""),
		KV("fields", []any{}),
	)
	pan115 := NewPyObj(
		KV("value", "115"), KV("label", "115 网盘"), KV("kind", "remote"),
		KV("group", "cloud"),
		KV("hint", "Cookie 型 API 直读网盘，不用挂到本机。路径以 115:/ 开头；目录 ID 填 0 表示根目录，可先浏览再选。"),
		KV("needs_path", false), KV("browse", true), KV("root_key", "cid"),
		KV("fields", []any{
			field("key", "cid", "label", "目录 ID", "placeholder", "0 = 根目录"),
			field("key", "account_id", "label", "115 账号（留空用默认账号）", "type", "account115"),
		}),
	)
	rclone := NewPyObj(
		KV("value", "rclone"), KV("label", "rclone"), KV("kind", "remote"),
		KV("group", "gateway"),
		KV("hint", "路径以 rclone: 开头，例如 rclone:gdrive/Movies。rclone.conf 在「rclone 配置」页粘贴，本面板只负责用它跑 rclone 命令。"),
		KV("needs_path", false), KV("browse", true), KV("root_key", "fs"),
		KV("remotes", true),
		KV("fields", []any{
			field("key", "mode", "label", "调用方式", "type", "select",
				"options", []any{
					NewPyObj(KV("label", "RC API（需你自己跑 rclone rcd --rc-serve）"), KV("value", "rc")),
					NewPyObj(KV("label", "直接调用 rclone 命令（用粘贴的 rclone.conf）"), KV("value", "cli")),
				}),
			field("key", "rc_url", "label", "RC 地址", "placeholder", "http://127.0.0.1:5572"),
			field("key", "rc_user", "label", "RC 用户名（可选）"),
			field("key", "rc_pass", "label", "RC 密码（可选）", "secret", true),
			field("key", "serve_url", "label", "取流地址（可选）",
				"placeholder", "http://127.0.0.1:8080",
				"hint", "留空则用 RC 地址取流；填了则媒体字节走该端点（rclone serve http + VFS 缓存）。"),
			field("key", "rclone_bin", "label", "rclone 路径（可选）", "placeholder", "默认从 PATH 找 rclone"),
			field("key", "rclone_config", "label", "rclone.conf 路径（可选）", "placeholder", "默认 data/rclone/rclone.conf"),
		}),
	)
	drive := NewPyObj(
		KV("value", "drive"), KV("label", "Google 云盘"), KV("kind", "remote"),
		KV("group", "cloud"),
		KV("hint", "Drive API 直读，不经 rclone、不绑单个账号。路径以 drive: 开头，后接共享盘 ID，例如 drive:0AER…；个人盘写 drive:myDrive:<rclone remote 名>。列目录走 100 个服务账号轮换 + 全局限流（个人盘用它自己的 OAuth）。"),
		KV("needs_path", false), KV("browse", true), KV("root_key", ""),
		KV("fields", []any{
			field("key", "root_id", "label", "根目录 ID（可选）",
				"placeholder", "留空 = 盘根目录；填了就把挂载根钉在这个文件夹"),
		}),
	)
	yun139 := NewPyObj(
		KV("value", "yun139"), KV("label", "移动云盘 139"), KV("kind", "remote"),
		KV("group", "cloud"),
		KV("hint", "移动云盘 139 sidecar（独立进程 + UDS，协议 external-provider-runtime-v1）。默认关（YUN139_ENABLED=1 开启）；路径以 139:/ 开头。"),
		KV("needs_path", false), KV("browse", true), KV("root_key", ""),
		KV("fields", []any{
			field("key", "root", "label", "根目录", "placeholder", "/ = 盘根目录"),
			field("key", "space", "label", "空间", "type", "select",
				"options", []any{
					NewPyObj(KV("label", "个人空间（只有原画）"), KV("value", "personal")),
					NewPyObj(KV("label", "分享空间（原画 + 云转码）"), KV("value", "share")),
				}),
			field("key", "pool_id", "label", "账号池 ID（可选）", "placeholder", "留空 = 不用账号池"),
		}),
	)
	return []any{local, pan115, rclone, drive, yun139}
}

// ---- 配置 dict 工具（parse_config / dump_config / 脱敏 / 合并） ----

var mountSecretKeys = map[string]bool{
	"password": true, "token": true, "cookie": true, "access_token": true,
	"rc_pass": true,
}

// parseMountConfig 对齐 mounts.parse_config（坏 JSON / 非 dict 回空）。
func parseMountConfig(m *mountRowCensus) *PyObj {
	if m == nil || m.Config == nil {
		return NewPyObj()
	}
	v, err := ParsePyJSON([]byte(*m.Config))
	if err != nil {
		return NewPyObj()
	}
	if obj, ok := v.(*PyObj); ok {
		return obj
	}
	return NewPyObj()
}

// dumpCompactJSON 是 json.dumps(separators=(",", ":"), ensure_ascii=False)。
func dumpCompactJSON(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		if t {
			return "true"
		}
		return "false"
	case string:
		return dumpPyJSONString(t)
	case PyNum:
		return t.Raw
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	case float64:
		return pyFloatRepr(t)
	case *PyObj:
		parts := make([]string, 0, len(t.Keys))
		for _, k := range t.Keys {
			parts = append(parts, dumpPyJSONString(k)+":"+dumpCompactJSON(t.Vals[k]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			parts = append(parts, dumpCompactJSON(e))
		}
		return "[" + strings.Join(parts, ",") + "]"
	default:
		return dumpPyJSONString(fmt.Sprint(t))
	}
}

func dumpMountConfig(cfg *PyObj) string { return dumpCompactJSON(cfg) }

// cfgStr 取 config 里的字符串值（Python str() 口径的近似：仅字符串/数字）。
func cfgStr(cfg *PyObj, key string) string {
	v, ok := cfg.Get(key)
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case PyNum:
		return t.Raw
	case bool:
		if t {
			return "True"
		}
		return "False"
	}
	return ""
}

// maskMountConfig 对齐 _mask_mount_config。
func maskMountConfig(cfg *PyObj) (*PyObj, []any) {
	public := NewPyObj()
	secrets := []any{}
	for _, k := range cfg.Keys {
		v := cfg.Vals[k]
		if mountSecretKeys[k] && pyTruthy(v) {
			secrets = append(secrets, k)
			continue
		}
		public.Set(k, v)
	}
	return public, secrets
}

// mergeMountConfig 对齐 _merge_mount_config（密钥键空值不覆盖）。
func mergeMountConfig(old, new *PyObj) *PyObj {
	merged := NewPyObj()
	for _, k := range old.Keys {
		merged.Set(k, old.Vals[k])
	}
	for _, k := range new.Keys {
		v := new.Vals[k]
		if mountSecretKeys[k] && (v == nil || v == "") {
			continue
		}
		merged.Set(k, v)
	}
	return merged
}

// ---- 字段校验 / 类型判定（portal_mount_routes） ----

func validateMountFields(mountType, path string, cfg *PyObj) *censusDetailErr {
	meta, ok := mountTypeMetas[mountType]
	if !ok {
		name := mountType
		if name == "" {
			name = "(空)"
		}
		return &censusDetailErr{status: 400, msg: "不支持的挂载类型: " + name}
	}
	if meta.needsPath {
		if strings.TrimSpace(path) == "" {
			return &censusDetailErr{status: 400, msg: "请填写目录路径"}
		}
		if st, err := os.Stat(path); err != nil || !st.IsDir() {
			return &censusDetailErr{status: 400, msg: "目录不存在: " + path}
		}
	}
	return nil
}

func resolveMountTypeForPath(path string) (string, *censusDetailErr) {
	if t := detectMountType(path); t != "" {
		return t, nil
	}
	return "", &censusDetailErr{status: 400, msg: "路径要带上来源前缀：本机目录（约定 /media）填绝对路径，115 以 115:/ 开头，rclone 以 rclone: 开头，Google 云盘以 drive: 开头"}
}

// ---- rclone fs 文本规则（mount_rclone） ----

func fsRemoteName(value string) string {
	head := strings.SplitN(strings.TrimSpace(value), "/", 2)[0]
	name, sep, _ := strings.Cut(head, ":")
	if sep != "" && name != "" {
		return name
	}
	return ""
}

func looksLikeLocalPath(value string) bool {
	v := strings.TrimSpace(value)
	return strings.HasPrefix(v, "/") || strings.HasPrefix(v, ".") ||
		strings.HasPrefix(v, "~") || strings.HasPrefix(v, "\\")
}

func remoteNameList(remotes []string) []string {
	names := []string{}
	seen := map[string]bool{}
	for _, item := range remotes {
		name := strings.TrimRight(strings.TrimSpace(item), ":")
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

func normalizeFS(value string, remotes []string) string {
	raw := strings.TrimSpace(value)
	if raw == "" || fsRemoteName(raw) != "" || looksLikeLocalPath(raw) {
		return raw
	}
	head, tail, _ := strings.Cut(raw, "/")
	head = strings.TrimSpace(head)
	found := false
	for _, n := range remoteNameList(remotes) {
		if n == head {
			found = true
			break
		}
	}
	if !found {
		return raw
	}
	tail = strings.Trim(tail, "/")
	if tail != "" {
		return head + ":" + tail
	}
	return head + ":"
}

func fsMissingColonHint(value string, remotes []string) string {
	raw := strings.TrimSpace(value)
	if raw == "" || fsRemoteName(raw) != "" || looksLikeLocalPath(raw) {
		return ""
	}
	head := strings.TrimSpace(strings.SplitN(raw, "/", 2)[0])
	if head == "" {
		return ""
	}
	hint := fmt.Sprintf("remote 名后面要带冒号：「%s」会被 rclone 当成本机目录（报 refers to a local folder）。正确写法：%s: 或 %s:子目录。", head, head, head)
	if names := remoteNameList(remotes); len(names) > 0 {
		hint += fmt.Sprintf(" 远端已配置的 remote：%s。", strings.Join(names, ", "))
	}
	return hint
}

// fixRcloneRoot 对齐 _fix_rclone_root。
func (s *Server) fixRcloneRoot(mountType, path string, cfg *PyObj) (string, *censusDetailErr) {
	if mountType != "rclone" {
		return path, nil
	}
	target := strings.TrimSpace(path[len("rclone")+1:])
	if target == "" || fsRemoteName(target) != "" || looksLikeLocalPath(target) {
		return path, nil
	}
	confPath := cfgStr(cfg, "rclone_config")
	if confPath == "" {
		confPath = s.seekHandlers().S.ConfPathForServer(0)
	}
	remotes, err := seeksvc.ConfRemoteNames(seeksvc.ReadRcloneConf(confPath))
	if err != nil {
		remotes = []string{}
	}
	if fixed := normalizeFS(target, remotes); fixed != target {
		return "rclone:" + fixed, nil
	}
	if hint := fsMissingColonHint(target, remotes); hint != "" {
		return "", &censusDetailErr{status: 400, msg: hint}
	}
	return path, nil
}

// ---- build_provider（mounts.build_provider） ----

func (s *Server) buildProvider(ctx context.Context, q webauth.Querier, m *mountRowCensus, library *libRowFull) (mountProvider, error) {
	mountType := strings.TrimSpace(m.MountType)
	switch mountType {
	case "115":
		// Python 生产走 sidecar（默认开）；Go biz 无 sidecar 客户端，
		// 走进程内提供者（Python 关闸形态），见文件头注记。
		return &pan115Provider{s: s, q: q, m: m, library: library}, nil
	case "local":
		return &localProvider{m: m}, nil
	case "rclone":
		return s.newRcloneProvider(m), nil
	case "drive":
		// Python 的 drive 是真实提供者（mount_drive.DriveMount），
		// 其构造期唯一确定性失败是缺盘 ID——文案逐字对齐
		// DriveMount.__init__ 的 MountError。有盘 ID 时 Python 会
		// 真连 Drive API（Go 业务面无等价提供者），回明确失败形。
		driveID := strings.TrimSpace(cfgStr(parseMountConfig(m), "drive_id"))
		if driveID == "" && m.Path != nil {
			rawPath := strings.TrimSpace(*m.Path)
			if strings.HasPrefix(rawPath, "drive:") {
				driveID = strings.TrimSpace(rawPath[len("drive:"):])
			}
		}
		if driveID == "" {
			return nil, mountErr("Google 云盘挂载缺少盘 ID：路径应为 drive:<共享盘 ID>，个人盘为 drive:myDrive:<rclone remote 名>")
		}
		return &unsupportedProvider{msg: "Google 云盘挂载在 Go 业务面暂无等价提供者（drive provider 未移植；生产现行挂载均为 rclone），请改用 rclone 挂载或本地目录"}, nil
	case "yun139":
		if !yun139Enabled() {
			return nil, mountErr("139 挂载未启用（YUN139_ENABLED=1 开启；默认关，关时不许静默当成空库）")
		}
		return &unsupportedProvider{msg: "移动云盘 139 挂载在 Go 业务面暂无等价提供者（sidecar 运行时未移植），请改用其他挂载类型"}, nil
	}
	supported := []string{}
	for _, t := range []string{"local", "115", "rclone", "drive", "yun139"} {
		supported = append(supported, t)
	}
	name := mountType
	if name == "" {
		name = "(空)"
	}
	return nil, mountErr("不支持的挂载类型：%s（这类型已在 v2.42.12 下线，数据仍然保留）。请在服务器管理里改成受支持的类型之一：%s。Google 云盘选 drive 类型（API 直读）；其余后端 rclone 都支持，粘一份 rclone.conf 就能接上。",
		name, strings.Join(supported, "、"))
}

func yun139Enabled() bool {
	v := os.Getenv("YUN139_ENABLED")
	if v == "" {
		v = "0"
	}
	return v != "0" && v != "false" && v != "False"
}

// unsupportedProvider 是标红类型的失败形提供者（见文件头）。
type unsupportedProvider struct{ msg string }

func (p *unsupportedProvider) test(context.Context) (*PyObj, error) {
	return nil, mountErr("%s", p.msg)
}

func (p *unsupportedProvider) listDir(context.Context, string) ([]mountEntry, error) {
	return nil, mountErr("%s", p.msg)
}

// ---- LocalMount ----

type localProvider struct{ m *mountRowCensus }

func (p *localProvider) root() string {
	if p.m.Path == nil {
		return ""
	}
	return strings.TrimSpace(*p.m.Path)
}

func (p *localProvider) requirePath() (string, error) {
	path := p.root()
	if path == "" {
		return "", mountErr("未配置目录路径")
	}
	if st, err := os.Stat(path); err != nil || !st.IsDir() {
		return "", mountErr("目录不可用: %s", path)
	}
	return path, nil
}

func (p *localProvider) test(context.Context) (*PyObj, error) {
	path, err := p.requirePath()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, mountErr("目录不可读: %s", pyOSErrorTextBiz(err))
	}
	return NewPyObj(
		KV("ok", true),
		KV("message", fmt.Sprintf("目录可读（顶层 %d 项）", len(entries))),
		KV("path", path),
	), nil
}

// safeLocalPath 对齐 playback_security.safe_local_path。
func safeLocalPath(root, relative string) (string, error) {
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		rootReal = filepath.Clean(root)
	}
	joined := filepath.Join(rootReal, relative)
	candidate, err := filepath.EvalSymlinks(joined)
	if err != nil {
		candidate = filepath.Clean(joined)
	}
	inside := candidate == rootReal || strings.HasPrefix(candidate, rootReal+string(os.PathSeparator))
	if !inside {
		return "", fmt.Errorf("媒体路径超出挂载根目录")
	}
	current := rootReal
	for _, part := range strings.Split(strings.ReplaceAll(relative, string(os.PathSeparator), "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return "", fmt.Errorf("媒体路径包含非法目录遍历")
		}
		current = filepath.Join(current, part)
		if fi, err := os.Lstat(current); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("媒体路径禁止经过符号链接")
		}
	}
	return candidate, nil
}

func (p *localProvider) listDir(_ context.Context, rel string) ([]mountEntry, error) {
	root, err := p.requirePath()
	if err != nil {
		return nil, err
	}
	target, err := safeLocalPath(root, strings.TrimLeft(rel, "/"))
	if err != nil {
		return nil, mountErr("%s", err.Error())
	}
	if st, err := os.Stat(target); err != nil || !st.IsDir() {
		return nil, mountErr("目录不存在: %s", rel)
	}
	names, err := readDirNames(target)
	if err != nil {
		return nil, mountErr("%s", pyOSErrorTextBiz(err))
	}
	sort.Strings(names)
	entries := []mountEntry{}
	for _, name := range names {
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(target, name)
		fi, err := os.Stat(full)
		isDir := err == nil && fi.IsDir()
		var size int64
		if !isDir && err == nil {
			size = fi.Size()
		}
		relPath, _ := filepath.Rel(root, full)
		entries = append(entries, mountEntry{
			Name:  name,
			Rel:   "/" + filepath.ToSlash(relPath),
			IsDir: isDir,
			Size:  size,
		})
	}
	return entries, nil
}

func readDirNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// pyOSErrorTextBiz 近似 Python OSError 的 str()（[Errno N] 文案）。
func pyOSErrorTextBiz(err error) string {
	var pe *os.PathError
	if ok := errorAs(err, &pe); ok {
		return fmt.Sprintf("[Errno %d] %s: '%s'", errnoOfBiz(pe.Err), pe.Err.Error(), pe.Path)
	}
	return err.Error()
}

func errorAs(err error, target any) bool {
	switch t := target.(type) {
	case **os.PathError:
		for err != nil {
			if pe, ok := err.(*os.PathError); ok {
				*t = pe
				return true
			}
			u, ok := err.(interface{ Unwrap() error })
			if !ok {
				return false
			}
			err = u.Unwrap()
		}
	}
	return false
}

func errnoOfBiz(err error) int {
	if os.IsNotExist(err) {
		return 2
	}
	if os.IsPermission(err) {
		return 13
	}
	if se, ok := err.(errutil.Errnoer); ok {
		return int(se.Errno())
	}
	return 1
}

// ---- Pan115Mount ----

type pan115Provider struct {
	s       *Server
	q       webauth.Querier
	m       *mountRowCensus
	library *libRowFull
	cfg     *PyObj
	cidMemo map[string]string
}

func (p *pan115Provider) config() *PyObj {
	if p.cfg == nil {
		p.cfg = parseMountConfig(p.m)
	}
	return p.cfg
}

func (p *pan115Provider) rootCID() string {
	cid := cfgStr(p.config(), "cid")
	if cid == "" {
		return "0"
	}
	return cid
}

func (p *pan115Provider) accountID() *int64 {
	raw := p.config().Vals["account_id"]
	if raw == nil || raw == "" || raw == "0" {
		return nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(cfgStr(p.config(), "account_id")), 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func (p *pan115Provider) boundAccountID() *int64 {
	if p.library != nil {
		return p.library.Account115ID
	}
	return nil
}

// cookie 对齐 Pan115Mount._cookie（含源级凭据表优先读，旗标默认关）。
func (p *pan115Provider) cookie(ctx context.Context) (string, error) {
	cfg := p.config()
	if p.q == nil {
		explicit := normalizeCookie115(cfgStr(cfg, "cookie"))
		cookie := explicit
		source := "挂载配置"
		if cookie == "" {
			cookie = normalizeCookie115(os.Getenv("PAN115_COOKIE"))
			source = "服务器级 PAN115_COOKIE"
		}
		if cookie == "" {
			return "", mountAuthErr("未解析到 115 Cookie（来源：%s）", source)
		}
		return cookie, nil
	}
	if mountcreds.SourceCredentialsEnabled(os.Getenv) && p.m.ID != 0 {
		creds := mountcreds.FromEnv(p.s.secretTrimmed(), os.Getenv, p.s.log)
		plain, found, err := creds.LoadSourceCredential(ctx, mountcreds.NewPgStore(p.s.pool), p.m.ID)
		if err != nil {
			if _, isSealed := err.(*mountcreds.SealedError); isSealed {
				return "", mountAuthErr("源级凭据解不开，请管理员重录或轮换（凭据表行）")
			}
			return "", err
		}
		if found {
			return plain, nil
		}
	}
	cookie, source, err := p.s.resolveCookie115(ctx, p.q, p.boundAccountID(), p.accountID(), "")
	if err != nil {
		if pe, ok := err.(*pan115Error); ok {
			if pe.auth {
				return "", mountAuthErr("%s", pe.msg)
			}
			return "", mountErr("%s", pe.msg)
		}
		return "", err
	}
	if cookie == "" {
		return "", mountAuthErr("未解析到 115 Cookie（来源：%s）", source)
	}
	return cookie, nil
}

func (p *pan115Provider) ua(ctx context.Context) string {
	if p.q == nil {
		return ""
	}
	return p.s.resolveUA115(ctx, p.q, p.boundAccountID(), p.accountID(), cfgStr(p.config(), "ua"))
}

func (p *pan115Provider) client(ctx context.Context) (*pan115Client, error) {
	cookie, err := p.cookie(ctx)
	if err != nil {
		return nil, err
	}
	client, err := newPan115Client(cookie, p.ua(ctx))
	if err != nil {
		if pe, ok := err.(*pan115Error); ok && pe.auth {
			return nil, mountAuthErr("%s", pe.msg)
		}
		return nil, err
	}
	return client, nil
}

func wrap115Err(err error) error {
	if pe, ok := err.(*pan115Error); ok {
		if pe.auth {
			return mountAuthErr("%s", pe.msg)
		}
		return mountErr("%s", pe.msg)
	}
	return err
}

func (p *pan115Provider) test(ctx context.Context) (*PyObj, error) {
	client, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	info, err := client.check()
	if err != nil {
		return nil, wrap115Err(err)
	}
	entries, err := client.listDir(p.rootCID(), 200)
	if err != nil {
		return nil, wrap115Err(err)
	}
	uid, _ := info.Get("uid")
	root := "根目录"
	if p.rootCID() != "0" {
		root = "目录 " + p.rootCID()
	}
	return NewPyObj(
		KV("ok", true),
		KV("message", fmt.Sprintf("Cookie 有效（uid=%s），%s 下有 %d 项", jsStr(uid), root, len(entries))),
		KV("uid", uid),
	), nil
}

func (p *pan115Provider) rawList(ctx context.Context, cid string) ([]pan115Entry, error) {
	client, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := client.listDir(cid, 200)
	if err != nil {
		return nil, wrap115Err(err)
	}
	return entries, nil
}

func (p *pan115Provider) cidOf(ctx context.Context, rel string) (string, error) {
	rel = "/" + strings.TrimLeft(rel, "/")
	rel = strings.TrimRight(rel, "/")
	if rel == "" {
		rel = "/"
	}
	if p.cidMemo == nil {
		p.cidMemo = map[string]string{"": p.rootCID(), "/": p.rootCID()}
	}
	if cid, ok := p.cidMemo[rel]; ok && cid != "" {
		return cid, nil
	}
	cid := p.rootCID()
	for _, part := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' }) {
		entries, err := p.rawList(ctx, cid)
		if err != nil {
			return "", err
		}
		found := ""
		for _, e := range entries {
			if e.Name == part && e.IsDir {
				found = e.CID
				break
			}
		}
		if found == "" {
			return "", mountErr("115 上找不到目录: %s", rel)
		}
		cid = found
	}
	p.cidMemo[rel] = cid
	return cid, nil
}

func (p *pan115Provider) listDir(ctx context.Context, rel string) ([]mountEntry, error) {
	cid, err := p.cidOf(ctx, rel)
	if err != nil {
		return nil, err
	}
	raw, err := p.rawList(ctx, cid)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimRight("/"+strings.TrimLeft(rel, "/"), "/")
	entries := []mountEntry{}
	for _, item := range raw {
		childRel := prefix + "/" + item.Name
		if p.cidMemo == nil {
			p.cidMemo = map[string]string{}
		}
		if _, ok := p.cidMemo[childRel]; !ok {
			p.cidMemo[childRel] = item.CID
		}
		entries = append(entries, mountEntry{
			Name:    item.Name,
			Rel:     childRel,
			IsDir:   item.IsDir,
			Size:    item.Size,
			EntryID: item.CID,
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, nil
}

// ---- RcloneMount（mount_rclone.py） ----

func mountTimeout() time.Duration {
	return time.Duration(envx.Float(os.Getenv("MOUNT_TIMEOUT"), 120) * float64(time.Second))
}

func mountUA() string {
	if v := os.Getenv("MOUNT_UA"); v != "" {
		return v
	}
	return pan115UA()
}

func rcEnvURL() string {
	if v := os.Getenv("MOUNT_RCLONE_RC_URL"); v != "" {
		return v
	}
	return "http://127.0.0.1:5572"
}

func rcEnvUser() string { return strings.TrimSpace(os.Getenv("MOUNT_RCLONE_RC_USER")) }
func rcEnvPass() string { return os.Getenv("MOUNT_RCLONE_RC_PASS") }

type rcloneProvider struct {
	s          *Server
	m          *mountRowCensus
	cfg        *PyObj
	mode       string
	fs         string
	rcURL      string
	serveURL   string
	rcUser     string
	rcPass     string
	binPath    string
	configPath string
	healedFrom string
}

func (s *Server) newRcloneProvider(m *mountRowCensus) *rcloneProvider {
	cfg := parseMountConfig(m)
	p := &rcloneProvider{s: s, m: m, cfg: cfg}
	p.mode = strings.ToLower(strings.TrimSpace(cfgStr(cfg, "mode")))
	if p.mode != "rc" && p.mode != "cli" {
		p.mode = "rc"
	}
	raw := ""
	if m.Path != nil {
		raw = strings.TrimSpace(*m.Path)
	}
	if len(raw) >= len("rclone:") && strings.EqualFold(raw[:len("rclone:")], "rclone:") {
		raw = raw[len("rclone:"):]
	}
	p.fs = strings.TrimSpace(raw)
	if p.fs == "" {
		p.fs = strings.TrimSpace(cfgStr(cfg, "fs"))
	}
	if p.fs == "" {
		p.fs = strings.TrimSpace(cfgStr(cfg, "remote"))
	}
	p.rcURL = strings.TrimRight(strings.TrimSpace(cfgStr(cfg, "rc_url")), "/")
	if cfgStr(cfg, "rc_url") == "" {
		p.rcURL = strings.TrimRight(rcEnvURL(), "/")
	}
	if p.rcURL == "" {
		p.rcURL = rcEnvURL()
	}
	p.serveURL = strings.TrimRight(strings.TrimSpace(cfgStr(cfg, "serve_url")), "/")
	p.rcUser = strings.TrimSpace(cfgStr(cfg, "rc_user"))
	if cfgStr(cfg, "rc_user") == "" {
		p.rcUser = rcEnvUser()
	}
	p.rcPass = cfgStr(cfg, "rc_pass")
	if p.rcPass == "" {
		p.rcPass = rcEnvPass()
	}
	p.binPath = strings.TrimSpace(cfgStr(cfg, "rclone_bin"))
	p.configPath = strings.TrimSpace(cfgStr(cfg, "rclone_config"))
	if p.configPath == "" {
		var serverID int64
		if m.ServerID != nil {
			serverID = *m.ServerID
		}
		p.configPath = s.seekHandlers().S.ConfPathForServer(serverID)
	}
	return p
}

func (p *rcloneProvider) requireFS() (string, error) {
	if p.fs == "" {
		return "", mountErr("请填写 remote（例如 gdrive:Movies）")
	}
	return p.fs, nil
}

func (p *rcloneProvider) knownRemotes(ctx context.Context) []string {
	if p.mode == "cli" {
		remotes, err := seeksvc.ConfRemoteNames(seeksvc.ReadRcloneConf(p.configPath))
		if err != nil {
			return []string{}
		}
		return remotes
	}
	remotes, err := p.listRemotesRC(ctx)
	if err != nil {
		return []string{}
	}
	return remotes
}

func (p *rcloneProvider) healFS(ctx context.Context) {
	if p.fs == "" || fsRemoteName(p.fs) != "" || looksLikeLocalPath(p.fs) {
		return
	}
	fixed := normalizeFS(p.fs, p.knownRemotes(ctx))
	if fixed == p.fs {
		return
	}
	p.healedFrom, p.fs = p.fs, fixed
}

func (p *rcloneProvider) target(rel string) (string, error) {
	fs, err := p.requireFS()
	if err != nil {
		return "", err
	}
	fs = strings.TrimRight(fs, "/")
	rel = strings.TrimLeft(rel, "/")
	joined := fs
	if rel != "" {
		joined = fs + "/" + rel
	}
	return strings.ReplaceAll(joined, "\\", "/"), nil
}

func (p *rcloneProvider) listRemotesRC(ctx context.Context) ([]string, error) {
	body, err := p.rcCall(ctx, "/config/listremotes", map[string]any{})
	if err != nil {
		return nil, err
	}
	raw, _ := body["remotes"].([]any)
	out := []string{}
	for _, item := range raw {
		out = append(out, jsStr(item))
	}
	sort.Strings(out)
	return out, nil
}

// rcCall 对齐 mount_rclone.rc_call（含表单凭据被拒时回退 env 凭据一次）。
func (p *rcloneProvider) rcCall(ctx context.Context, path string, payload map[string]any) (map[string]any, error) {
	base := strings.TrimRight(p.rcURL, "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, mountErr("RC 地址必须以 http:// 或 https:// 开头（如 http://127.0.0.1:5572）")
	}
	try := func(user, pass string) (int, []byte, error) {
		data, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			base+"/"+strings.TrimLeft(path, "/"), bytes.NewReader(data))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if user != "" {
			req.SetBasicAuth(user, pass)
		}
		client := &http.Client{Timeout: mountTimeout()}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return 0, nil, err
		}
		return resp.StatusCode, body, nil
	}
	user := strings.TrimSpace(p.rcUser)
	pass := p.rcPass
	status, bodyBytes, err := try(user, pass)
	if err == nil && (status == 401 || status == 403) {
		envUser := rcEnvUser()
		if envUser != "" && (user != envUser || pass != rcEnvPass()) {
			status, bodyBytes, err = try(envUser, rcEnvPass())
		}
	}
	if err != nil {
		return nil, mountErr("连接 rclone RC 失败: %s（确认已启动 rclone rcd --rc-serve，地址 %s）", err.Error(), base)
	}
	if status == 401 || status == 403 {
		return nil, mountAuthErr("rclone RC 拒绝访问（HTTP %d），请检查 RC 用户名 / 密码", status)
	}
	if status == 404 {
		return nil, classifyRC404(path, bodyBytes)
	}
	if status >= 400 {
		return nil, mountErr("rclone RC 返回 HTTP %d", status)
	}
	var bodyAny any
	if err := json.Unmarshal(bodyBytes, &bodyAny); err != nil {
		return nil, mountErr("rclone RC 返回了无法解析的响应: %s", err.Error())
	}
	body, _ := bodyAny.(map[string]any)
	if body == nil {
		return map[string]any{}, nil
	}
	if errVal, ok := body["error"]; ok && jsTruthy(errVal) {
		message := jsStr(errVal)
		lower := strings.ToLower(message)
		for _, hint := range rcAuthHints {
			if strings.Contains(lower, hint) {
				return nil, mountAuthErr("rclone: %s", message)
			}
		}
		return nil, mountErr("rclone: %s", message)
	}
	return body, nil
}

var rcAuthHints = []string{"unauthorized", "401", "403", "invalid_grant", "token",
	"credentials", "authentication", "not authorized", "permission denied"}

var rcNotFoundHints = []string{"not found", "doesn't exist", "no such file", "directory not found"}

func classifyRC404(path string, bodyBytes []byte) error {
	var body map[string]any
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		return &mountError{Msg: fmt.Sprintf("rclone RC 没有这个接口: %s（该 rclone 版本不提供）", path), MethodMissing: true}
	}
	detail := ""
	if body != nil {
		detail = strings.TrimSpace(jsStr(body["error"]))
	}
	if detail != "" && strings.Contains(strings.ToLower(detail), "couldn't find method") {
		return &mountError{Msg: fmt.Sprintf("rclone RC 没有这个接口: %s（该 rclone 版本不提供）", path), MethodMissing: true}
	}
	if detail != "" {
		return mountErr("rclone: %s", detail)
	}
	return mountErr("rclone RC 未找到: %s（HTTP 404，未带原因）", path)
}

func (p *rcloneProvider) rcListItems(ctx context.Context, fs, remote string) ([]map[string]any, error) {
	body, err := p.rcCall(ctx, "/operations/list", map[string]any{"fs": fs, "remote": remote})
	if err != nil {
		return nil, err
	}
	raw, _ := body["list"].([]any)
	out := []map[string]any{}
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// runRclone 对齐 mount_rclone.run_rclone。
func (p *rcloneProvider) runRclone(ctx context.Context, args []string) ([]byte, error) {
	binary := strings.TrimSpace(p.binPath)
	if binary == "" {
		binary = strings.TrimSpace(os.Getenv("MOUNT_RCLONE_BIN"))
	}
	if binary == "" {
		binary = "rclone"
	}
	if _, err := exec.LookPath(binary); err != nil && !filepath.IsAbs(binary) {
		return nil, mountErr("找不到 rclone 可执行文件：%s（在挂载配置里填写绝对路径，或用 MOUNT_RCLONE_BIN 指定）", binary)
	}
	command := append([]string{}, args...)
	configPath := strings.TrimSpace(p.configPath)
	if configPath != "" {
		command = append(command, "--config="+configPath)
	}
	runCtx, cancel := context.WithTimeout(ctx, mountTimeout()*3)
	defer cancel()
	cmd := exec.CommandContext(runCtx, binary, command...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if runCtx.Err() == context.DeadlineExceeded {
		shown := append([]string{binary}, command...)
		if len(shown) > 3 {
			shown = shown[:3]
		}
		return nil, mountErr("rclone 命令超时: %s …", strings.Join(shown, " "))
	}
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return nil, cliError(stderr.String(), exitErr.ExitCode())
		}
		return nil, mountErr("无法执行 rclone: %s", err.Error())
	}
	return stdout.Bytes(), nil
}

var remoteSuggestRe = regexp.MustCompile(`(?i)use\s+"([^"]+)"\s+to refer to your remote`)

// cliError 对齐 mount_rclone._cli_error。
func cliError(stderrText string, returnCode int) error {
	lines := []string{}
	for _, line := range strings.Split(stderrText, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			lines = append(lines, s)
		}
	}
	message := truncateRunes(strings.Join(lines, " "), 300)
	if message == "" {
		message = fmt.Sprintf("rclone 退出码 %d", returnCode)
	}
	lower := strings.ToLower(message)
	for _, hint := range rcAuthHints {
		if strings.Contains(lower, hint) {
			return mountAuthErr("rclone: %s", message)
		}
	}
	if strings.Contains(lower, "refers to a local folder") {
		remote := "你的 remote 名（如 paul_emby:）"
		if m := remoteSuggestRe.FindStringSubmatch(message); m != nil && strings.TrimSpace(m[1]) != "" {
			remote = strings.TrimSpace(m[1])
		}
		return mountErr("rclone: %s 是本机目录，不是 remote——remote 名后面必须带冒号。正确写法：%s 或 %s子目录（例如 %sMovies）。",
			remote, remote, remote, remote)
	}
	for _, hint := range rcNotFoundHints {
		if strings.Contains(lower, hint) {
			return mountErr("rclone: 路径不存在（%s）", message)
		}
	}
	return mountErr("rclone: %s", message)
}

func (p *rcloneProvider) cliLsjson(ctx context.Context, rel string) ([]map[string]any, error) {
	target, err := p.target(rel)
	if err != nil {
		return nil, err
	}
	out, err := p.runRclone(ctx, []string{"lsjson", "--hash", target})
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(string(out))
	if text == "" {
		text = "[]"
	}
	var data []any
	if err := json.Unmarshal([]byte(text), &data); err != nil {
		return nil, mountErr("rclone lsjson 返回了无法解析的 JSON: %s", err.Error())
	}
	items := []map[string]any{}
	for _, raw := range data {
		if m, ok := raw.(map[string]any); ok {
			items = append(items, m)
		}
	}
	return items, nil
}

func (p *rcloneProvider) rawListing(ctx context.Context, rel string) ([]map[string]any, error) {
	var items []map[string]any
	var err error
	if p.mode == "cli" {
		items, err = p.cliLsjson(ctx, rel)
	} else {
		fs, ferr := p.requireFS()
		if ferr != nil {
			return nil, ferr
		}
		items, err = p.rcListItems(ctx, fs, strings.TrimLeft(rel, "/"))
	}
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(items))
	for _, i := range items {
		out = append(out, map[string]any{
			"Path":  jsStr(i["Path"]),
			"Name":  jsStr(i["Name"]),
			"Size":  jsInt(i["Size"]),
			"IsDir": jsTruthy(i["IsDir"]),
		})
	}
	return out, nil
}

func (p *rcloneProvider) explainColonless(err error) error {
	if fsRemoteName(p.fs) != "" || looksLikeLocalPath(p.fs) {
		return err
	}
	hint := fsMissingColonHint(p.fs, nil)
	if hint == "" {
		return err
	}
	if me, ok := err.(*mountError); ok {
		return mountErr("%s；%s", me.Msg, hint)
	}
	if ae, ok := err.(*mountAuthError); ok {
		return mountErr("%s；%s", ae.Msg, hint)
	}
	return err
}

func (p *rcloneProvider) listDir(ctx context.Context, rel string) ([]mountEntry, error) {
	p.healFS(ctx)
	baseRel := strings.TrimRight("/"+strings.TrimLeft(rel, "/"), "/")
	if baseRel == "" {
		baseRel = "/"
	}
	raw, err := p.rawListing(ctx, rel)
	if err != nil {
		return nil, p.explainColonless(err)
	}
	entries := []mountEntry{}
	for _, item := range raw {
		name := item["Name"].(string)
		if name == "" {
			name = filepath.Base(item["Path"].(string))
		}
		if name == "" || name == "." {
			continue
		}
		childRel := "/" + name
		if baseRel != "/" {
			childRel = baseRel + "/" + name
		}
		entryID := ""
		if item["IsDir"].(bool) {
			entryID = item["Path"].(string)
		}
		entries = append(entries, mountEntry{
			Name:    name,
			Rel:     childRel,
			IsDir:   item["IsDir"].(bool),
			Size:    item["Size"].(int64),
			EntryID: entryID,
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, nil
}

func (p *rcloneProvider) rcPlayURL(rel string) (string, error) {
	fs, err := p.requireFS()
	if err != nil {
		return "", err
	}
	fs = strings.TrimRight(fs, "/")
	rel = strings.TrimLeft(strings.ReplaceAll(rel, "\\", "/"), "/")
	segs := []string{}
	for _, seg := range strings.Split(rel, "/") {
		if seg != "" {
			segs = append(segs, url.PathEscape(seg))
		}
	}
	tail := strings.Join(segs, "/")
	if p.serveURL != "" {
		if tail != "" {
			return p.serveURL + "/" + tail, nil
		}
		return p.serveURL + "/", nil
	}
	base := p.rcURL + "/[" + fs + "]"
	if rel == "" {
		return base + "/", nil
	}
	return base + "/" + tail, nil
}

func (p *rcloneProvider) test(ctx context.Context) (*PyObj, error) {
	p.healFS(ctx)
	var count int
	var how string
	if p.mode == "cli" {
		items, err := p.cliLsjson(ctx, "/")
		if err != nil {
			return nil, err
		}
		count = len(items)
		how = "rclone 命令"
	} else {
		fs, err := p.requireFS()
		if err != nil {
			return nil, err
		}
		items, err := p.rcListItems(ctx, fs, "")
		if err != nil {
			return nil, err
		}
		count = len(items)
		how = fmt.Sprintf("rclone RC（%s）", p.rcURL)
	}
	hint := ""
	if p.healedFrom != "" {
		hint += fmt.Sprintf("；配置里写的是 %s（漏冒号，rclone 会当成本机目录），已按 %s 访问，建议把配置改成 %s", p.healedFrom, p.fs, p.fs)
	}
	if p.mode == "rc" {
		if playURL, err := p.rcPlayURL("/"); err == nil {
			if status, err := p.probeRCServe(ctx, playURL); err == nil && status == 404 {
				hint += "；注意：rc-serve 可能未开启（rclone rcd 需带 --rc-serve），播放会 404"
			}
		}
	}
	return NewPyObj(
		KV("ok", true),
		KV("message", fmt.Sprintf("%s 可访问（%s 下 %d 项）%s", how, p.fs, count, hint)),
		KV("mode", p.mode),
	), nil
}

func (p *rcloneProvider) probeRCServe(ctx context.Context, playURL string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, playURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", mountUA())
	if p.rcUser != "" {
		token := base64.StdEncoding.EncodeToString([]byte(p.rcUser + ":" + p.rcPass))
		req.Header.Set("Authorization", "Basic "+token)
	}
	client := &http.Client{Timeout: mountTimeout()}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// testMount 对齐 mounts.test_mount（失败不抛，收成结果 dict）。
func (s *Server) testMount(ctx context.Context, q webauth.Querier, m *mountRowCensus, library *libRowFull) *PyObj {
	provider, err := s.buildProvider(ctx, q, m, library)
	if err == nil {
		var result *PyObj
		result, err = provider.test(ctx)
		if err == nil {
			message := "连接正常"
			if v, ok := result.Get("message"); ok {
				if ms, isStr := v.(string); isStr && ms != "" {
					message = ms
				}
			}
			return NewPyObj(
				KV("ok", true),
				KV("message", message),
				KV("detail", result),
			)
		}
	}
	if ae, ok := err.(*mountAuthError); ok {
		return NewPyObj(
			KV("ok", false),
			KV("message", ae.Msg),
			KV("auth_error", true),
		)
	}
	if me, ok := err.(*mountError); ok {
		return NewPyObj(
			KV("ok", false),
			KV("message", me.Msg),
			KV("auth_error", false),
		)
	}
	return NewPyObj(
		KV("ok", false),
		KV("message", "连接失败: "+err.Error()),
		KV("auth_error", false),
	)
}

// ---- 序列化（_serialize_mount） ----

func pyNumberToInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case PyNum:
		if n, err := strconv.ParseInt(t.Raw, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(t.Raw, 64); err == nil {
			return int64(f), true
		}
	case int64:
		return t, true
	case float64:
		return int64(t), true
	}
	return 0, false
}

// eaMountMap 对齐 mount_health.ea_mount_map（realmID nil → 当前服快照）。
func (s *Server) eaMountMap(ctx context.Context, realmID *int64) map[int64]*PyObj {
	health := s.seekHandlers().S.ReadEAHealth(ctx, s.pool, realmID)
	py := seekObjToPy(health)
	out := map[int64]*PyObj{}
	if py == nil {
		return out
	}
	raw, ok := py.Get("mounts")
	if !ok {
		return out
	}
	arr, ok := raw.([]any)
	if !ok {
		return out
	}
	for _, item := range arr {
		obj, ok := item.(*PyObj)
		if !ok {
			continue
		}
		idv, ok := obj.Get("id")
		if !ok {
			continue
		}
		if n, ok := pyNumberToInt64(idv); ok {
			out[n] = obj
		}
	}
	return out
}

func (s *Server) eaServerNames(ctx context.Context) map[int64]string {
	names := map[int64]string{}
	rows, err := s.pool.Query(ctx, `SELECT id, COALESCE(name,'') FROM remote_servers WHERE kind = 'ea'`)
	if err != nil {
		return names
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err == nil {
			names[id] = name
		}
	}
	return names
}

// mountLibraryIDs 对齐 _serialize_mount 的 library_ids（旧列口径、全库）。
func (s *Server) mountLibraryIDs(ctx context.Context, mountID int64) []any {
	ids := []any{}
	rows, err := s.pool.Query(ctx, `SELECT id, mount_ids FROM emby_libraries ORDER BY id`)
	if err != nil {
		return ids
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var mountIDs *string
		if err := rows.Scan(&id, &mountIDs); err != nil {
			continue
		}
		for _, mid := range parseMountIDsList(mountIDs) {
			if mid == mountID {
				ids = append(ids, pyIntOf(id))
				break
			}
		}
	}
	return ids
}

func legacyNote(mountType string) string {
	if _, ok := mountTypeMetas[mountType]; ok {
		return ""
	}
	name := mountType
	if name == "" {
		name = "(空)"
	}
	return fmt.Sprintf("「%s」是 v2.42.12 已下线的挂载类型，数据仍然保留，但不再可用。请在服务器管理里把它改成下面几种之一：本地硬盘（绝对路径）/ 115 网盘（115:/ 开头）/ rclone（rclone: 开头）/ Google 云盘（drive: 开头，API 直读）。除 Google 云盘外，这些后端 rclone 都支持，粘一份 rclone.conf 即可接上。", name)
}

func (s *Server) serializeMount(ctx context.Context, m *mountRowCensus, eaMap map[int64]*PyObj, serverNames map[int64]string, hasServerNames bool) *PyObj {
	if eaMap == nil {
		eaMap = s.eaMountMap(ctx, nil)
	}
	cfg, secrets := maskMountConfig(parseMountConfig(m))
	kind := mountTypeKind(m.MountType)
	path := strings.TrimSpace(strOrEmpty(m.Path))
	var pathExists any
	if kind == "local" && path != "" {
		if st, err := os.Stat(path); err == nil && st.IsDir() {
			pathExists = true
		} else {
			pathExists = false
		}
	}
	var serverName any
	if hasServerNames && m.ServerID != nil {
		if name, ok := serverNames[*m.ServerID]; ok {
			serverName = name
		}
	}
	var eaReachable any
	eaMessage := ""
	if item := eaMap[m.ID]; item != nil {
		if v, ok := item.Get("ok"); ok {
			eaReachable = v
		}
		if v, ok := item.Get("message"); ok {
			if ms, isStr := v.(string); isStr {
				eaMessage = ms
			}
		}
	}
	return NewPyObj(
		KV("id", pyIntOf(m.ID)),
		KV("name", m.Name),
		KV("realm_id", intPtrOrNil(m.RealmID)),
		KV("server_id", intPtrOrNil(m.ServerID)),
		KV("server_name", serverName),
		KV("mount_type", m.MountType),
		KV("mount_type_label", mountTypeLabel(m.MountType)),
		KV("legacy_note", legacyNote(m.MountType)),
		KV("kind", kind),
		KV("path", path),
		KV("config", cfg),
		KV("secret_keys", secrets),
		KV("is_enabled", m.IsEnabled),
		KV("remark", strOrNil(m.Remark)),
		KV("last_checked_at", isoFullOrNil(m.LastCheckedAt)),
		KV("last_check_ok", boolPtrOrNil(m.LastCheckOK)),
		KV("last_check_message", strPtrOrNil(m.LastCheckMessage)),
		KV("path_exists", pathExists),
		KV("em_reachable", boolPtrOrNil(m.LastCheckOK)),
		KV("em_message", strOrNil(m.LastCheckMessage)),
		KV("em_checked_at", isoFullOrNil(m.LastCheckedAt)),
		KV("ea_reachable", eaReachable),
		KV("ea_message", eaMessage),
		KV("library_ids", s.mountLibraryIDs(ctx, m.ID)),
	)
}

// resolveMountServer 对齐 _resolve_mount_server。
func (s *Server) resolveMountServer(ctx context.Context, serverID *int64, realmID int64) (*int64, *censusDetailErr) {
	if serverID != nil && *serverID != 0 {
		row, err := s.loadRemoteServerLite(ctx, *serverID)
		if err != nil {
			return nil, &censusDetailErr{status: 500, msg: "内部错误"}
		}
		if row == nil {
			return nil, &censusDetailErr{status: 400, msg: fmt.Sprintf("服务器不存在: #%d", *serverID)}
		}
		if row.kind != "ea" {
			return nil, &censusDetailErr{status: 400, msg: fmt.Sprintf("「%s」不是 EA（%s），只有 EA 能读存储挂载", row.name, row.kind)}
		}
		id := *serverID
		return &id, nil
	}
	var id int64
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM remote_servers WHERE kind = 'ea' AND is_active AND is_enabled
			AND (realm_id IS NULL OR realm_id = $1) ORDER BY id LIMIT 1`, realmID).Scan(&id)
	if err != nil {
		return nil, nil
	}
	return &id, nil
}

// ---- 体检（mount_health） ----

// mountLibraryMap 对齐 _mount_library_map（新表行优先、无行回落派生）。
func (s *Server) mountLibraryMap(ctx context.Context, realmID *int64) map[int64][]int64 {
	usage := map[int64][]int64{}
	q := `SELECT id, paths, mount_ids FROM emby_libraries
		WHERE ($1::bigint IS NULL OR realm_id IS NULL OR realm_id = $1) ORDER BY id`
	rows, err := s.pool.Query(ctx, q, realmID)
	if err != nil {
		return usage
	}
	type libLite struct {
		id       int64
		paths    *string
		mountIDs *string
	}
	libs := []libLite{}
	for rows.Next() {
		var l libLite
		if err := rows.Scan(&l.id, &l.paths, &l.mountIDs); err == nil {
			libs = append(libs, l)
		}
	}
	rows.Close()
	for _, l := range libs {
		mountSet := map[int64]bool{}
		srcRows, err := s.pool.Query(ctx,
			`SELECT mount_id FROM library_sources WHERE library_id = $1 ORDER BY id`, l.id)
		hasRows := false
		if err == nil {
			for srcRows.Next() {
				hasRows = true
				var mid *int64
				if err := srcRows.Scan(&mid); err == nil && mid != nil {
					mountSet[*mid] = true
				}
			}
			srcRows.Close()
		}
		if !hasRows {
			for _, row := range deriveSourceRows(splitLibraryPaths(l.paths), parseMountIDsList(l.mountIDs)) {
				if row.MountID != nil {
					mountSet[*row.MountID] = true
				}
			}
		}
		for mid := range mountSet {
			usage[mid] = append(usage[mid], l.id)
		}
	}
	return usage
}

// redactMountMessage 对齐 mount_health.redact。
func redactMountMessage(message string, m *mountRowCensus) string {
	text := message
	cfg := parseMountConfig(m)
	for _, k := range cfg.Keys {
		if !mountSecretKeys[k] {
			continue
		}
		if v, isStr := cfg.Vals[k].(string); isStr && len([]rune(v)) >= 4 && strings.Contains(text, v) {
			text = strings.ReplaceAll(text, v, "***")
		}
	}
	return truncateRunes(text, 300)
}

// probeOneMount 对齐 mount_health.probe_one_mount。
func (s *Server) probeOneMount(ctx context.Context, m *mountRowCensus, usage map[int64][]int64) *PyObj {
	kind := mountTypeKind(m.MountType)
	path := strings.TrimSpace(strOrEmpty(m.Path))
	var pathExists any
	if kind == "local" && path != "" {
		if st, err := os.Stat(path); err == nil && st.IsDir() {
			pathExists = true
		} else {
			pathExists = false
		}
	}
	libIDs := []any{}
	for _, id := range usage[m.ID] {
		libIDs = append(libIDs, pyIntOf(id))
	}
	item := NewPyObj(
		KV("id", pyIntOf(m.ID)),
		KV("name", m.Name),
		KV("mount_type", m.MountType),
		KV("mount_type_label", mountTypeLabel(m.MountType)),
		KV("kind", kind),
		KV("path", path),
		KV("is_enabled", m.IsEnabled),
		KV("path_exists", pathExists),
		KV("library_ids", libIDs),
		KV("used_by_library", len(libIDs) > 0),
	)
	if !m.IsEnabled {
		item.Set("ok", nil)
		item.Set("message", "已停用（未体检）")
		item.Set("skipped", true)
		return item
	}
	result := s.testMount(ctx, s.pool, m, nil)
	okVal, _ := result.Get("ok")
	msgVal, _ := result.Get("message")
	msg, _ := msgVal.(string)
	authVal, _ := result.Get("auth_error")
	item.Set("ok", okVal)
	item.Set("message", redactMountMessage(msg, m))
	item.Set("auth_error", authVal)
	return item
}

// mountsHealth 对齐 mount_health.mounts_health（service="panel"）。
// 注：lsh 源健康同步（默认关）不在 biz 侧重复落表，见文件头标红注记。
func (s *Server) mountsHealth(ctx context.Context, realmID int64) (*PyObj, error) {
	usage := s.mountLibraryMap(ctx, &realmID)
	rows, err := s.pool.Query(ctx,
		`SELECT `+mountColsCensus+` FROM storage_mounts
			WHERE (realm_id IS NULL OR realm_id = $1) ORDER BY id`, realmID)
	if err != nil {
		return nil, err
	}
	mounts := []*mountRowCensus{}
	for rows.Next() {
		m, err := scanMountRowCensus(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		mounts = append(mounts, m)
	}
	rows.Close()
	items := []any{}
	probed, failed := 0, 0
	failedItems := []*PyObj{}
	for _, m := range mounts {
		item := s.probeOneMount(ctx, m, usage)
		items = append(items, item)
		if okVal, has := item.Get("ok"); has && okVal != nil {
			probed++
			if okVal != true {
				failed++
				failedItems = append(failedItems, item)
			}
		}
	}
	node := s.playbackNodeForRealm(ctx, realmID)
	var slug string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(slug,'') FROM server_realms WHERE id = $1`, realmID).Scan(&slug); err != nil {
		s.log.Warn("mounts health realm slug read failed", "error", err)
	}
	unreachable := []any{}
	if node == "ea" {
		for _, item := range failedItems {
			if used, _ := item.Get("used_by_library"); used == true {
				idv, _ := item.Get("id")
				unreachable = append(unreachable, idv)
			}
		}
	}
	now := webauth.NowWall()
	return NewPyObj(
		KV("service", "panel"),
		KV("checked_at", isoFull(&now)),
		KV("mounts", items),
		KV("total", pyIntOf(int64(len(items)))),
		KV("probed", pyIntOf(int64(probed))),
		KV("ok_count", pyIntOf(int64(probed-failed))),
		KV("failed_count", pyIntOf(int64(failed))),
		KV("playback_node", node),
		KV("realm_id", pyIntOf(realmID)),
		KV("realm_slug", slug),
		KV("unreachable", unreachable),
	), nil
}

// ---- 端点（portal_mount_routes.py） ----

func (s *Server) hListMounts(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	scope, ok := s.parseMountRealmScope(w, r)
	if !ok {
		return
	}
	q := `SELECT ` + mountColsCensus + ` FROM storage_mounts`
	args := []any{}
	if scope != nil {
		q += ` WHERE (realm_id IS NULL OR realm_id = $1)`
		args = append(args, *scope)
	}
	q += ` ORDER BY id`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	mounts := []*mountRowCensus{}
	for rows.Next() {
		m, err := scanMountRowCensus(rows)
		if err != nil {
			rows.Close()
			s.writeCensusErr(w, err)
			return
		}
		mounts = append(mounts, m)
	}
	rows.Close()
	eaMap := s.eaMountMap(ctx, scope)
	serverNames := s.eaServerNames(ctx)
	mountList := []any{}
	for _, m := range mounts {
		mountList = append(mountList, s.serializeMount(ctx, m, eaMap, serverNames, true))
	}
	// ea_health 快照（scope 口径与 ea_mount_map 同：None → 当前服）。
	snapshot := seekObjToPy(s.seekHandlers().S.ReadEAHealth(ctx, s.pool, scope))
	snapOK := false
	var snapChecked any
	snapErr := ""
	if snapshot != nil {
		if v, has := snapshot.Get("ok"); has && v == true {
			snapOK = true
		}
		if v, has := snapshot.Get("checked_at"); has {
			snapChecked = v
		}
		if v, has := snapshot.Get("error"); has {
			if es, isStr := v.(string); isStr {
				snapErr = es
			}
		}
	}
	nodeRealm := int64(0)
	if scope != nil {
		nodeRealm = *scope
	} else {
		nodeRealm = s.activeRealmIDBiz(ctx)
	}
	node := s.playbackNodeForRealm(ctx, nodeRealm)
	realmNames := NewPyObj()
	realmRows, err := s.pool.Query(ctx, `SELECT id, COALESCE(name,'') FROM server_realms ORDER BY id`)
	if err == nil {
		for realmRows.Next() {
			var id int64
			var name string
			if err := realmRows.Scan(&id, &name); err == nil {
				realmNames.Set(strconv.FormatInt(id, 10), name)
			}
		}
		realmRows.Close()
	}
	var scopeVal any
	if scope != nil {
		scopeVal = pyIntOf(*scope)
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("mounts", mountList),
		KV("mount_types", mountTypesPayload()),
		KV("playback_node", node),
		KV("realm_id", scopeVal),
		KV("realm_names", realmNames),
		KV("ea_health", NewPyObj(
			KV("ok", snapOK),
			KV("checked_at", snapChecked),
			KV("error", snapErr),
		)),
	))
}

// parseMountRealmScope 对齐 mounts 列表的 realm_id query 口径：
// 缺省当前服、0 = 全部（nil）。
func (s *Server) parseMountRealmScope(w http.ResponseWriter, r *http.Request) (*int64, bool) {
	raw := r.URL.Query().Get("realm_id")
	if raw == "" {
		id := s.activeRealmIDBiz(r.Context())
		return &id, true
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		validationError(w, "int_parsing", []any{"query", "realm_id"},
			"Input should be a valid integer, unable to parse string as an integer", raw, "")
		return nil, false
	}
	if n == 0 {
		return nil, true
	}
	return &n, true
}

func (s *Server) hMountsHealth(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	active := s.activeRealmIDBiz(ctx)
	health, err := s.mountsHealth(ctx, active)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	// 写回每条 ok 非 None 的结果。
	now := webauth.NowWall()
	if raw, has := health.Get("mounts"); has {
		if arr, isArr := raw.([]any); isArr {
			for _, item := range arr {
				obj, isObj := item.(*PyObj)
				if !isObj {
					continue
				}
				okVal, hasOK := obj.Get("ok")
				if !hasOK || okVal == nil {
					continue
				}
				idVal, _ := obj.Get("id")
				id, okID := pyNumberToInt64(idVal)
				if !okID {
					continue
				}
				msgVal, _ := obj.Get("message")
				msg, _ := msgVal.(string)
				_, _ = s.pool.Exec(ctx,
					`UPDATE storage_mounts SET last_checked_at = $1, last_check_ok = $2,
						last_check_message = $3 WHERE id = $4`,
					now, okVal == true, truncateRunes(msg, 300), id)
			}
		}
	}
	writeJSON(w, http.StatusOK, health)
}

func (s *Server) hGetRcloneConf(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	confPath := s.seekHandlers().S.ConfPathForServer(0)
	text := seeksvc.ReadRcloneConf(confPath)
	remotes, err := seeksvc.ConfRemoteNames(text)
	if err != nil {
		if me, isME := err.(*seeksvc.MountError); isME {
			writeDetail(w, http.StatusBadRequest, me.Msg)
			return
		}
		s.writeCensusErr(w, err)
		return
	}
	remoteList := []any{}
	for _, name := range remotes {
		remoteList = append(remoteList, name)
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("path", confPath),
		KV("configured", len(remotes) > 0),
		KV("remotes", remoteList),
		KV("total", pyIntOf(int64(len(remotes)))),
	))
}

func (s *Server) hSaveRcloneConf(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		defStrField("conf", "", -1, -1),
	})
	if !ok {
		return
	}
	conf := vals["conf"].(string)
	target := s.seekHandlers().S.ConfPathForServer(0)
	path, err := seeksvc.WriteRcloneConf(conf, target)
	if err != nil {
		if me, isME := err.(*seeksvc.MountError); isME {
			writeDetail(w, http.StatusBadRequest, me.Msg)
			return
		}
		s.writeCensusErr(w, err)
		return
	}
	remotes, err := seeksvc.ConfRemoteNames(conf)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	remoteList := []any{}
	for _, name := range remotes {
		remoteList = append(remoteList, name)
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("path", path),
		KV("remotes", remoteList),
		KV("total", pyIntOf(int64(len(remotes)))),
	))
}

func (s *Server) hCreateMount(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("name"),
		reqStrField("mount_type"),
		defStrField("path", "", -1, -1),
		dictField("config", true),
		boolField("is_enabled", true),
		defStrField("remark", "", -1, -1),
		optIntSpec("realm_id"),
		optIntSpec("server_id"),
	})
	if !ok {
		return
	}
	ctx := r.Context()
	name := strings.TrimSpace(vals["name"].(string))
	if name == "" {
		writeDetail(w, http.StatusBadRequest, "请填写挂载名称")
		return
	}
	var dup int
	if err := s.pool.QueryRow(ctx, `SELECT 1 FROM storage_mounts WHERE name = $1`, name).Scan(&dup); err != nil && err != pgx.ErrNoRows {
		writeInternalError(w, "create_mount_dup_check_failed")
		return
	}
	if dup == 1 {
		writeDetail(w, http.StatusBadRequest, "挂载名称已存在: "+name)
		return
	}
	cfgIn, _ := vals["config"].(*PyObj)
	if cfgIn == nil {
		cfgIn = NewPyObj()
	}
	config := mergeMountConfig(NewPyObj(), cfgIn)
	path := strings.TrimSpace(vals["path"].(string))
	mountType, derr := resolveMountTypeForPath(path)
	if derr != nil {
		s.writeCensusErr(w, derr)
		return
	}
	path, derr = s.fixRcloneRoot(mountType, path, config)
	if derr != nil {
		s.writeCensusErr(w, derr)
		return
	}
	if derr := validateMountFields(mountType, path, config); derr != nil {
		s.writeCensusErr(w, derr)
		return
	}
	var realmID int64
	if v := vals["realm_id"]; v != nil {
		realmID = v.(int64)
	} else {
		realmID = s.activeRealmIDBiz(ctx)
	}
	if exists, err := s.realmExists(ctx, s.pool, realmID); err != nil {
		s.writeCensusErr(w, err)
		return
	} else if !exists {
		writeDetail(w, http.StatusBadRequest, fmt.Sprintf("服不存在: #%d", realmID))
		return
	}
	var serverArg *int64
	if v := vals["server_id"]; v != nil {
		id := v.(int64)
		serverArg = &id
	}
	serverID, derr := s.resolveMountServer(ctx, serverArg, realmID)
	if derr != nil {
		s.writeCensusErr(w, derr)
		return
	}
	var newID int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO storage_mounts (name, mount_type, path, config, is_enabled, remark, realm_id, server_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
		name, mountType, path, dumpMountConfig(config), vals["is_enabled"].(bool),
		truncateRunes(vals["remark"].(string), 300), realmID, serverID).Scan(&newID)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	mount, err := s.loadMountCensus(ctx, s.pool, newID)
	if err != nil || mount == nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("mount", s.serializeMount(ctx, mount, nil, s.eaServerNames(ctx), true)),
	))
}

func (s *Server) hUpdateMount(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	mountID, ok := parseIntParam(w, params["mount_id"], []any{"path", "mount_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("name", -1),
		optStrField("path", -1),
		dictField("config", true),
		optBoolField("is_enabled"),
		optStrField("remark", -1),
		optIntSpec("realm_id"),
		optIntSpec("server_id"),
	})
	if !ok {
		return
	}
	present := presentSet(body)
	ctx := r.Context()
	mount, err := s.loadMountCensus(ctx, s.pool, mountID)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if mount == nil {
		writeDetail(w, http.StatusNotFound, "挂载不存在")
		return
	}
	if raw, has := vals["name"]; has && raw != nil {
		name := strings.TrimSpace(raw.(string))
		if name == "" {
			writeDetail(w, http.StatusBadRequest, "请填写挂载名称")
			return
		}
		var dup int
		if err := s.pool.QueryRow(ctx,
			`SELECT 1 FROM storage_mounts WHERE name = $1 AND id != $2`, name, mountID).Scan(&dup); err != nil && err != pgx.ErrNoRows {
			writeInternalError(w, "update_mount_dup_check_failed")
			return
		}
		if dup == 1 {
			writeDetail(w, http.StatusBadRequest, "挂载名称已存在: "+name)
			return
		}
		mount.Name = name
	}
	cfgIn, _ := vals["config"].(*PyObj)
	if cfgIn == nil {
		cfgIn = NewPyObj()
	}
	config := mergeMountConfig(parseMountConfig(mount), cfgIn)
	path := strOrEmpty(mount.Path)
	if raw, has := vals["path"]; has && raw != nil {
		path = raw.(string)
	}
	path = strings.TrimSpace(path)
	mountType, derr := resolveMountTypeForPath(path)
	if derr != nil {
		s.writeCensusErr(w, derr)
		return
	}
	typeChanged := mountType != mount.MountType
	path, derr = s.fixRcloneRoot(mountType, path, config)
	if derr != nil {
		s.writeCensusErr(w, derr)
		return
	}
	if derr := validateMountFields(mountType, path, config); derr != nil {
		s.writeCensusErr(w, derr)
		return
	}
	mount.MountType = mountType
	mount.Path = &path
	configText := dumpMountConfig(config)
	mount.Config = &configText
	if raw, has := vals["is_enabled"]; has && raw != nil {
		mount.IsEnabled = raw.(bool)
	}
	if raw, has := vals["remark"]; has && raw != nil {
		remark := truncateRunes(raw.(string), 300)
		mount.Remark = &remark
	}
	if present["server_id"] && vals["server_id"] != nil {
		serverArg := vals["server_id"].(int64)
		var realmArg int64
		if mount.RealmID != nil {
			realmArg = *mount.RealmID
		}
		serverID, derr := s.resolveMountServer(ctx, &serverArg, realmArg)
		if derr != nil {
			s.writeCensusErr(w, derr)
			return
		}
		mount.ServerID = serverID
	}
	realmChanged := false
	if present["realm_id"] && vals["realm_id"] != nil {
		newRealm := vals["realm_id"].(int64)
		if exists, err := s.realmExists(ctx, s.pool, newRealm); err != nil {
			s.writeCensusErr(w, err)
			return
		} else if !exists {
			writeDetail(w, http.StatusBadRequest, fmt.Sprintf("服不存在: #%d", newRealm))
			return
		}
		mount.RealmID = &newRealm
		realmChanged = true
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`UPDATE storage_mounts SET name = $1, mount_type = $2, path = $3, config = $4,
			is_enabled = $5, remark = $6, realm_id = $7, server_id = $8 WHERE id = $9`,
		mount.Name, mount.MountType, mount.Path, mount.Config, mount.IsEnabled,
		mount.Remark, mount.RealmID, mount.ServerID, mountID); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if realmChanged {
		// 引用本挂载的媒体库跟着走（ILIKE 预筛 + token 精确核对）。
		rows, err := tx.Query(ctx,
			`SELECT id, mount_ids FROM emby_libraries WHERE mount_ids ILIKE $1`,
			fmt.Sprintf("%%%d%%", mountID))
		if err != nil {
			s.writeCensusErr(w, err)
			return
		}
		libIDs := []int64{}
		for rows.Next() {
			var id int64
			var mids *string
			if err := rows.Scan(&id, &mids); err != nil {
				continue
			}
			for _, mid := range parseMountIDsList(mids) {
				if mid == mountID {
					libIDs = append(libIDs, id)
					break
				}
			}
		}
		rows.Close()
		for _, id := range libIDs {
			if _, err := tx.Exec(ctx, `UPDATE emby_libraries SET realm_id = $1 WHERE id = $2`,
				*mount.RealmID, id); err != nil {
				s.writeCensusErr(w, err)
				return
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("mount", s.serializeMount(ctx, mount, nil, s.eaServerNames(ctx), true)),
		KV("rescan_required", true),
		KV("mount_type_changed", typeChanged),
	))
}

func (s *Server) hDeleteMount(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	mountID, ok := parseIntParam(w, params["mount_id"], []any{"path", "mount_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	mount, err := s.loadMountCensus(ctx, s.pool, mountID)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if mount == nil {
		writeDetail(w, http.StatusNotFound, "挂载不存在")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	defer tx.Rollback(ctx)
	rowLibIDs := map[int64]bool{}
	srcRows, err := tx.Query(ctx, `SELECT DISTINCT library_id FROM library_sources WHERE mount_id = $1`, mountID)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	for srcRows.Next() {
		var id int64
		if err := srcRows.Scan(&id); err == nil {
			rowLibIDs[id] = true
		}
	}
	srcRows.Close()
	libs, err := tx.Query(ctx, `SELECT id, paths, mount_ids FROM emby_libraries ORDER BY id`)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	type libRef struct {
		id       int64
		paths    *string
		mountIDs *string
	}
	libList := []libRef{}
	for libs.Next() {
		var l libRef
		if err := libs.Scan(&l.id, &l.paths, &l.mountIDs); err == nil {
			libList = append(libList, l)
		}
	}
	libs.Close()
	unbound := 0
	for _, l := range libList {
		ids := parseMountIDsList(l.mountIDs)
		rawPaths := splitLibraryPaths(l.paths)
		kept := []string{}
		for _, p := range rawPaths {
			if mid, _, isMount := parseMountPath(p); isMount && mid == mountID {
				continue
			}
			kept = append(kept, p)
		}
		pathsChanged := len(kept) != len(rawPaths)
		idsChanged := false
		for _, id := range ids {
			if id == mountID {
				idsChanged = true
				break
			}
		}
		rowsChanged := rowLibIDs[l.id]
		if !pathsChanged && !idsChanged && !rowsChanged {
			continue
		}
		if pathsChanged {
			if _, err := tx.Exec(ctx, `UPDATE emby_libraries SET paths = $1 WHERE id = $2`,
				strings.Join(kept, ","), l.id); err != nil {
				s.writeCensusErr(w, err)
				return
			}
		}
		if idsChanged {
			rest := []string{}
			for _, id := range ids {
				if id != mountID {
					rest = append(rest, strconv.FormatInt(id, 10))
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE emby_libraries SET mount_ids = $1 WHERE id = $2`,
				strings.Join(rest, ","), l.id); err != nil {
				s.writeCensusErr(w, err)
				return
			}
		}
		if rowsChanged {
			if _, err := tx.Exec(ctx,
				`DELETE FROM library_sources WHERE library_id = $1 AND mount_id = $2`,
				l.id, mountID); err != nil {
				s.writeCensusErr(w, err)
				return
			}
		}
		unbound++
	}
	if _, err := tx.Exec(ctx, `DELETE FROM storage_mounts WHERE id = $1`, mountID); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("unbound_libraries", pyIntOf(int64(unbound))),
	))
}

func (s *Server) hTestSavedMount(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	mountID, ok := parseIntParam(w, params["mount_id"], []any{"path", "mount_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	mount, err := s.loadMountCensus(ctx, s.pool, mountID)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if mount == nil {
		writeDetail(w, http.StatusNotFound, "挂载不存在")
		return
	}
	result := s.testMount(ctx, s.pool, mount, nil)
	okVal, _ := result.Get("ok")
	msgVal, _ := result.Get("message")
	msg, _ := msgVal.(string)
	now := webauth.NowWall()
	mount.LastCheckedAt = &now
	okBool := okVal == true
	mount.LastCheckOK = &okBool
	msgTrunc := truncateRunes(msg, 300)
	mount.LastCheckMessage = &msgTrunc
	if _, err := s.pool.Exec(ctx,
		`UPDATE storage_mounts SET last_checked_at = $1, last_check_ok = $2,
			last_check_message = $3 WHERE id = $4`,
		now, okBool, msgTrunc, mountID); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", okBool),
		KV("result", result),
		KV("mount", s.serializeMount(ctx, mount, nil, nil, false)),
	))
}

func (s *Server) hTestUnsavedMount(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("mount_type"),
		defStrField("path", "", -1, -1),
		dictField("config", true),
	})
	if !ok {
		return
	}
	cfgIn, _ := vals["config"].(*PyObj)
	if cfgIn == nil {
		cfgIn = NewPyObj()
	}
	config := mergeMountConfig(NewPyObj(), cfgIn)
	path := strings.TrimSpace(vals["path"].(string))
	configText := dumpMountConfig(config)
	probe := &mountRowCensus{
		Name:      "(未保存)",
		MountType: vals["mount_type"].(string),
		Path:      &path,
		Config:    &configText,
		IsEnabled: true,
	}
	result := s.testMount(r.Context(), nil, probe, nil)
	okVal, _ := result.Get("ok")
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", okVal == true),
		KV("result", result),
	))
}

func (s *Server) hBrowseMount(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	mountID, ok := parseIntParam(w, params["mount_id"], []any{"path", "mount_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	mount, err := s.loadMountCensus(ctx, s.pool, mountID)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if mount == nil {
		writeDetail(w, http.StatusNotFound, "挂载不存在")
		return
	}
	rel := r.URL.Query().Get("rel")
	if rel == "" {
		rel = "/"
	}
	provider, err := s.buildProvider(ctx, s.pool, mount, nil)
	if err != nil {
		s.writeMountProviderErr(w, err)
		return
	}
	entries, err := provider.listDir(ctx, rel)
	if err != nil {
		s.writeMountProviderErr(w, err)
		return
	}
	out := []any{}
	for _, e := range entries {
		out = append(out, NewPyObj(
			KV("name", e.Name),
			KV("rel", e.Rel),
			KV("is_dir", e.IsDir),
			KV("size", pyIntOf(e.Size)),
			KV("entry_id", e.EntryID),
		))
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("rel", rel),
		KV("entries", out),
		KV("total", pyIntOf(int64(len(out)))),
	))
}

func (s *Server) writeMountProviderErr(w http.ResponseWriter, err error) {
	if ae, ok := err.(*mountAuthError); ok {
		writeDetail(w, http.StatusUnauthorized, ae.Msg)
		return
	}
	if me, ok := err.(*mountError); ok {
		writeDetail(w, http.StatusBadRequest, me.Msg)
		return
	}
	s.writeCensusErr(w, err)
}

// normalizeBrowsePath 对齐 _normalize_browse_path。
func normalizeBrowsePath(raw string) (string, error) {
	text := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	parts := []string{}
	for _, seg := range strings.Split(text, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", fmt.Errorf("路径不允许包含 ..")
		}
		parts = append(parts, seg)
	}
	return "/" + strings.Join(parts, "/"), nil
}

func browseCrumbs(clean string) []any {
	crumbs := []any{}
	acc := []string{}
	for _, seg := range strings.Split(strings.Trim(clean, "/"), "/") {
		if seg == "" {
			continue
		}
		acc = append(acc, seg)
		crumbs = append(crumbs, NewPyObj(
			KV("name", seg),
			KV("path", "/"+strings.Join(acc, "/")),
		))
	}
	return crumbs
}

func (s *Server) hBrowseLocalDirs(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	clean := strings.TrimSpace(r.URL.Query().Get("path"))
	if clean == "" {
		clean = "/"
	}
	if !strings.HasPrefix(clean, "/") {
		writeDetail(w, http.StatusBadRequest, "本地目录必须是绝对路径（以 / 开头）")
		return
	}
	st, err := os.Stat(clean)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "目录不存在或不可读："+clean)
		return
	}
	if !st.IsDir() {
		writeDetail(w, http.StatusBadRequest, "不是目录："+clean)
		return
	}
	entries, err := os.ReadDir(clean)
	if err != nil {
		if os.IsPermission(err) {
			writeDetail(w, http.StatusForbidden, "没有权限读取该目录："+clean)
			return
		}
		writeDetail(w, http.StatusBadRequest, "读取目录失败："+err.Error())
		return
	}
	dirs := []any{}
	truncated := false
	count := 0
	for _, e := range entries {
		name := e.Name()
		full0 := filepath.Join(clean, name)
		// is_dir(follow_symlinks=False)：Lstat 口径，符号链接不算目录。
		fi, err := os.Lstat(full0)
		if err != nil || !fi.IsDir() {
			continue
		}
		full := "/" + name
		if clean != "/" {
			full = strings.TrimRight(clean, "/") + "/" + name
		}
		dirs = append(dirs, NewPyObj(KV("name", name), KV("path", full)))
		count++
		if count >= 1000 {
			truncated = true
			break
		}
	}
	sort.SliceStable(dirs, func(i, j int) bool {
		ni, _ := dirs[i].(*PyObj).Get("name")
		nj, _ := dirs[j].(*PyObj).Get("name")
		si, _ := ni.(string)
		sj, _ := nj.(string)
		return strings.ToLower(si) < strings.ToLower(sj)
	})
	segments := []string{}
	for _, seg := range strings.Split(clean, "/") {
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	var parent any
	if len(segments) > 1 {
		parent = "/" + strings.Join(segments[:len(segments)-1], "/")
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("path", clean),
		KV("parent", parent),
		KV("crumbs", browseCrumbs(clean)),
		KV("dirs", dirs),
		KV("total", pyIntOf(int64(len(dirs)))),
		KV("truncated", truncated),
	))
}

func (s *Server) hBrowseMountDirs(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	mountID, ok := parseIntParam(w, params["mount_id"], []any{"path", "mount_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	cleanPath, err := normalizeBrowsePath(r.URL.Query().Get("path"))
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	mount, err := s.loadMountCensus(ctx, s.pool, mountID)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if mount == nil {
		writeDetail(w, http.StatusNotFound, "挂载不存在")
		return
	}
	provider, err := s.buildProvider(ctx, s.pool, mount, nil)
	if err != nil {
		s.writeMountProviderErr(w, err)
		return
	}
	entries, err := provider.listDir(ctx, cleanPath)
	if err != nil {
		s.writeMountProviderErr(w, err)
		return
	}
	dirs := []any{}
	for _, e := range entries {
		if !e.IsDir {
			continue
		}
		dirs = append(dirs, NewPyObj(KV("name", e.Name), KV("path", e.Rel)))
	}
	sort.SliceStable(dirs, func(i, j int) bool {
		ni, _ := dirs[i].(*PyObj).Get("name")
		nj, _ := dirs[j].(*PyObj).Get("name")
		si, _ := ni.(string)
		sj, _ := nj.(string)
		return strings.ToLower(si) < strings.ToLower(sj)
	})
	var parent any
	if cleanPath != "/" {
		segs := strings.Split(strings.Trim(cleanPath, "/"), "/")
		parent = "/" + strings.Join(segs[:len(segs)-1], "/")
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("mount_id", pyIntOf(mountID)),
		KV("path", cleanPath),
		KV("parent", parent),
		KV("crumbs", browseCrumbs(cleanPath)),
		KV("dirs", dirs),
		KV("total", pyIntOf(int64(len(dirs)))),
	))
}
