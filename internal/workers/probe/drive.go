package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ------------------------------------------------------------ 凭据层接口
// （规格 §10.6 偏差 D-1/D-3 结案接线：第 4 步 S0）

// DriveAuth 是 probe 对凭据层（internal/driveauth，唯一一套 SA
// 池/轮换/冷却/限流）的最小需求。由 cmd/worker 注入适配器；为 nil
// 时 drive 挂载保持 ErrProviderDeferred（无凭据层时的旧行为）。
type DriveAuth interface {
	// TokenForDrive 对应 drive_changes.get_token_for_drive。
	TokenForDrive(ctx context.Context, driveID string, forceRefresh bool) (string, error)
	// NextSharedSA 对应 drive_changes.next_shared_sa（推进一次轮换）。
	NextSharedSA(ctx context.Context) (DriveSA, bool)
	// SAToken 对应 drive_changes._sa_access_token（指定 SA 取令牌）。
	SAToken(ctx context.Context, sa DriveSA, minRemaining float64) string
	// RefreshSAToken 对应 drive_changes.refresh_sa_token。
	RefreshSAToken(ctx context.Context, sa DriveSA, minRemaining float64) string
	// BearerToken 对应 drive_auth.get_drive_bearer_token（亲和选号）。
	BearerToken(ctx context.Context, affinityKey string) string
	// Headers 对应 drive_auth.drive_auth_headers。
	Headers(ctx context.Context, rawURL, affinityKey string) map[string]string
	// APIGet 对应 drive_changes._api_get；401/404/410 分别以
	// DrivePermissionError / DriveNotFoundError /
	// DrivePageTokenError 返回，其余 HTTP 失败为带 "HTTP <状态>"
	// 字样的普通 error（供 ClassifyResolveError 归类）。
	APIGet(ctx context.Context, token, rawURL string, params map[string]string) (map[string]any, int, error)
}

// DriveSA 是不透明的 SA 句柄（Email 仅供错误消息与日志脱敏用）。
type DriveSA struct {
	Email string
	Ref   any
}

// DrivePermissionError 是 APIGet 的 401 形态（drive_changes.PermissionError）。
type DrivePermissionError struct{ Msg string }

func (e *DrivePermissionError) Error() string { return e.Msg }

// DriveNotFoundError 是 APIGet 的 404 形态（drive_changes.DriveNotFoundError）。
type DriveNotFoundError struct{ DriveID string }

func (e *DriveNotFoundError) Error() string { return "drive not found" }

// DrivePageTokenError 是 APIGet 的 410 形态（drive_changes.PageTokenExpiredError）。
type DrivePageTokenError struct{ Msg string }

func (e *DrivePageTokenError) Error() string { return e.Msg }

// MountAuthError 对应 mounts.MountAuthError（凭据类 MountError）。
type MountAuthError struct{ Msg string }

func (e *MountAuthError) Error() string { return e.Msg }

// DriveUsercontentDownloadURL 对应
// drive_auth.drive_usercontent_download_url：usercontent 下载直链
// （confirm=t 是 2026-10-30 生产实证的契约，不许删）。
func DriveUsercontentDownloadURL(fileID string) string {
	if fileID == "" {
		return ""
	}
	return "https://drive.usercontent.google.com/download?id=" + fileID + "&export=download&confirm=t"
}

// attachDriveAuth 是 D-3 结案接线：.strm 直链指向 Drive 时按
// mounts._strm_play_target 口径附 drive_auth_headers（亲和键默认
// url 本身）；非 Drive 链接或无凭据层时原样返回。
func attachDriveAuth(ctx context.Context, cfg Config, t *PlayTarget) *PlayTarget {
	if t == nil || t.Kind != "url" || cfg.DriveAuth == nil {
		return t
	}
	if !IsDriveURL(t.Value) {
		return t
	}
	if t.Headers == nil {
		t.Headers = map[string]string{}
	}
	for k, v := range cfg.DriveAuth.Headers(ctx, t.Value, "") {
		t.Headers[k] = v
	}
	return t
}

// ------------------------------------------------------------ Drive 挂载

// driveFolderMIME 是 Drive 文件夹的 MIME 类型（mount_drive.FOLDER_MIME）。
const driveFolderMIME = "application/vnd.google-apps.folder"

// driveListFields 是 files.list 的字段白名单（mount_drive
// ._LIST_FIELDS；不许加 etag——共享盘带 etag 回 400）。
const driveListFields = "nextPageToken,files(id,name,mimeType,size,modifiedTime,trashed,md5Checksum,headRevisionId,version)"

// drivePinTokenMinRemaining 是单次列举钉住 SA 时 token 的最小剩余
// 寿命（mount_drive._PIN_TOKEN_MIN_REMAINING）。
const drivePinTokenMinRemaining = 1800.0

// 分页护栏（drive_changes.DRIVE_PAGE_GUARD_MAX_PAGES / _MAX_ITEMS）。
const (
	drivePageGuardMaxPages = 1000
	drivePageGuardMaxItems = 20000
)

// errPathDeadEnd 对应 mount_drive._PathDeadEnd（内部回溯信号）。
var errPathDeadEnd = errors.New("probe: drive path dead end")

// driveEntry 对应 mounts.MountEntry 的解析所需子集。
type driveEntry struct {
	Name        string
	Rel         string
	IsDir       bool
	Size        int64
	EntryID     string // 目录的 id（文件为空）
	FileID      string // 文件的 id（目录为空）
	ModTS       float64
	ContentHash string
}

// driveCred 是一次列举内钉住的凭据（token + 可选 SA）。
type driveCred struct {
	token string
	sa    *DriveSA
}

type driveProvider struct {
	cfg      Config
	auth     DriveAuth
	driveID  string
	personal bool
	rootID   string

	mu        sync.Mutex
	fidCache  map[string]string
	listCache map[string][]driveEntry
}

// newDriveProvider 对应 mount_drive.DriveMount.__init__。
func newDriveProvider(m *MountRow, cfg Config) (provider, error) {
	if cfg.DriveAuth == nil {
		return nil, ErrProviderDeferred
	}
	var dc struct {
		DriveID string `json:"drive_id"`
		RootID  string `json:"root_id"`
	}
	if s := strings.TrimSpace(m.Config); s != "" {
		_ = json.Unmarshal([]byte(s), &dc)
	}
	rawPath := strings.TrimSpace(m.Path)
	pathDriveID := ""
	if strings.HasPrefix(rawPath, "drive:") {
		pathDriveID = strings.TrimSpace(rawPath[len("drive:"):])
	}
	driveID := strings.TrimSpace(dc.DriveID)
	if driveID == "" {
		driveID = pathDriveID
	}
	if driveID == "" {
		return nil, &MountError{Msg: "Google 云盘挂载缺少盘 ID：路径应为 drive:<共享盘 ID>，个人盘为 drive:myDrive:<rclone remote 名>"}
	}
	personal := strings.HasPrefix(driveID, "myDrive:")
	rootID := strings.TrimSpace(dc.RootID)
	if rootID == "" {
		if personal {
			rootID = "root"
		} else {
			rootID = driveID
		}
	}
	return &driveProvider{
		cfg: cfg, auth: cfg.DriveAuth, driveID: driveID,
		personal: personal, rootID: rootID,
		fidCache:  map[string]string{"/": rootID},
		listCache: map[string][]driveEntry{},
	}, nil
}

// apiFilesURL 是 files.list 端点（Config.DriveAPIBase 可覆盖，仅
// 对拍/测试用）。
func (p *driveProvider) apiFilesURL() string {
	base := p.cfg.DriveAPIBase
	if base == "" {
		base = "https://www.googleapis.com"
	}
	return strings.TrimRight(base, "/") + "/drive/v3/files"
}

// token 对应 DriveMount._token：按盘取凭据，失败翻译 MountAuthError。
func (p *driveProvider) token(ctx context.Context, forceRefresh bool) (string, error) {
	tok, err := p.auth.TokenForDrive(ctx, p.driveID, forceRefresh)
	if err != nil {
		return "", &MountAuthError{Msg: err.Error()}
	}
	if tok == "" {
		return "", &MountAuthError{Msg: "无可用 Drive 凭据：服务账号池为空，或个人盘授权已失效"}
	}
	return tok, nil
}

// pinListingCred 对应 DriveMount._pin_listing_cred：个人盘固定
// OAuth；共享盘轮换一个 SA 并钉住其长寿 token。
func (p *driveProvider) pinListingCred(ctx context.Context) (*driveCred, error) {
	if p.personal {
		tok, err := p.token(ctx, false)
		if err != nil {
			return nil, err
		}
		return &driveCred{token: tok}, nil
	}
	sa, ok := p.auth.NextSharedSA(ctx)
	if !ok {
		return nil, &MountAuthError{Msg: "无可用 Drive 凭据：服务账号池为空，或个人盘授权已失效"}
	}
	tok := p.auth.SAToken(ctx, sa, drivePinTokenMinRemaining)
	if tok == "" {
		return nil, &MountAuthError{Msg: "服务账号取 token 失败: " + sa.Email}
	}
	saCopy := sa
	return &driveCred{token: tok, sa: &saCopy}, nil
}

// listPage 对应 DriveMount._list_page：一页 files.list；401 时按
// 钉住语义刷新一次续跑（同 SA 刷新 / 未钉住走 force_refresh），
// 再 401 抛 MountAuthError；其余失败原样上抛由 listAll 翻译。
func (p *driveProvider) listPage(ctx context.Context, cred *driveCred, folderID, pageToken string) (map[string]any, error) {
	params := map[string]string{
		"q":                         "'" + folderID + "' in parents and trashed = false",
		"pageSize":                  "1000",
		"fields":                    driveListFields,
		"supportsAllDrives":         "true",
		"includeItemsFromAllDrives": "true",
	}
	if pageToken != "" {
		params["pageToken"] = pageToken
	}
	if p.personal {
		params["spaces"] = "drive"
	} else {
		params["driveId"] = p.driveID
		params["corpora"] = "drive"
	}
	if cred.token == "" {
		tok, err := p.token(ctx, false)
		if err != nil {
			return nil, err
		}
		cred.token = tok
	}
	body, _, err := p.auth.APIGet(ctx, cred.token, p.apiFilesURL(), params)
	if err == nil {
		return body, nil
	}
	var permErr *DrivePermissionError
	if !errors.As(err, &permErr) {
		return nil, err
	}
	// 401：刷新一次续跑。
	if cred.sa != nil {
		fresh := p.auth.RefreshSAToken(ctx, *cred.sa, drivePinTokenMinRemaining)
		if fresh == "" {
			return nil, &MountAuthError{Msg: "Drive 凭据已失效（同 SA 刷新失败），请检查服务账号池"}
		}
		body, _, err = p.auth.APIGet(ctx, fresh, p.apiFilesURL(), params)
		if err != nil {
			if errors.As(err, &permErr) {
				return nil, &MountAuthError{Msg: "Drive 凭据已失效（刷新后仍被拒绝），请检查服务账号池"}
			}
			return nil, err
		}
		cred.token = fresh
		return body, nil
	}
	fresh, terr := p.token(ctx, true)
	if terr != nil {
		return nil, terr
	}
	body, _, err = p.auth.APIGet(ctx, fresh, p.apiFilesURL(), params)
	if err != nil {
		if errors.As(err, &permErr) {
			return nil, &MountAuthError{Msg: "Drive 凭据已失效（刷新后仍被拒绝），请检查服务账号池或个人盘授权"}
		}
		return nil, err
	}
	cred.token = fresh
	return body, nil
}

// pageGuardReason 对应 drive_changes._page_guard_reason（只在还有
// 下一页时调用）。reqToken 为 nil 表示首页请求（Python 的 None）。
func pageGuardReason(pages, total int, reqToken *string, nextToken string) string {
	if reqToken != nil && nextToken == *reqToken {
		return "nextPageToken 卡住（与本页请求 token 相同）"
	}
	if pages >= drivePageGuardMaxPages {
		return fmt.Sprintf("页数达到上限 %d", drivePageGuardMaxPages)
	}
	if total >= drivePageGuardMaxItems {
		return fmt.Sprintf("条数达到上限 %d", drivePageGuardMaxItems)
	}
	return ""
}

// listAll 对应 DriveMount._list_all：钉住同一凭据分页拉完；失败
// 一律 MountError，绝不吞成空页。
func (p *driveProvider) listAll(ctx context.Context, folderID string) ([]map[string]any, error) {
	cred, err := p.pinListingCred(ctx)
	if err != nil {
		return nil, err
	}
	var items []map[string]any
	pageToken := ""
	pages := 0
	for {
		body, err := p.listPage(ctx, cred, folderID, pageToken)
		if err != nil {
			var nf *DriveNotFoundError
			var mErr *MountError
			var aErr *MountAuthError
			switch {
			case errors.As(err, &nf):
				return nil, &MountError{Msg: fmt.Sprintf(
					"目录不存在或无权访问（folder=%s）：盘 ID 写错、目录被删、或服务账号不在该盘成员里都会这样", folderID)}
			case errors.As(err, &aErr):
				return nil, err
			case errors.As(err, &mErr):
				return nil, err
			default:
				return nil, &MountError{Msg: fmt.Sprintf("列目录失败（folder=%s）: %v", folderID, err)}
			}
		}
		if files, ok := body["files"].([]any); ok {
			for _, f := range files {
				if fm, ok := f.(map[string]any); ok {
					items = append(items, fm)
				}
			}
		}
		next, _ := body["nextPageToken"].(string)
		if next == "" {
			return items, nil
		}
		var reqToken *string
		if pages > 0 || pageToken != "" {
			reqToken = &pageToken
		}
		pages++
		if reason := pageGuardReason(pages, len(items), reqToken, next); reason != "" {
			return nil, &MountError{Msg: fmt.Sprintf(
				"列目录分页护栏停表（folder=%s）: %s", folderID, reason)}
		}
		pageToken = next
	}
}

// entriesOf 对应 DriveMount._entries_of：建条目列表；cacheChildren
// 时子目录 rel→id 按首个匹配写 fid 缓存（setdefault 语义）。
func (p *driveProvider) entriesOf(ctx context.Context, folderID, prefix string, cacheChildren bool) ([]driveEntry, error) {
	items, err := p.listAll(ctx, folderID)
	if err != nil {
		return nil, err
	}
	var entries []driveEntry
	for _, item := range items {
		name, _ := item["name"].(string)
		itemID := stringOf(item["id"])
		if name == "" || itemID == "" {
			continue
		}
		isDir := item["mimeType"] == driveFolderMIME
		childRel := prefix + "/" + name
		e := driveEntry{Name: name, Rel: childRel, IsDir: isDir}
		if isDir {
			e.EntryID = itemID
			if cacheChildren {
				p.mu.Lock()
				if _, ok := p.fidCache[childRel]; !ok {
					p.fidCache[childRel] = itemID
				}
				p.mu.Unlock()
			}
		} else {
			e.FileID = itemID
			e.Size = intOf(item["size"])
			e.ContentHash = stringOf(item["md5Checksum"])
		}
		e.ModTS = parseModTS(stringOf(item["modifiedTime"]))
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, nil
}

// listDir 对应 DriveMount.list_dir（带实例内缓存——Python 的
// cached_listing 是跨实例 TTL 缓存，Go 侧按 D-5 先例只做实例内
// 缓存：单次解析内同目录只列一次，跨解析现列，结果等价）。
func (p *driveProvider) listDir(ctx context.Context, rel string) ([]driveEntry, error) {
	p.mu.Lock()
	if cached, ok := p.listCache[rel]; ok {
		p.mu.Unlock()
		return cached, nil
	}
	p.mu.Unlock()
	folderID, err := p.fidOf(ctx, rel, nil)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimRight("/"+strings.TrimLeft(rel, "/"), "/")
	entries, err := p.entriesOf(ctx, folderID, prefix, true)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.listCache[rel] = entries
	p.mu.Unlock()
	return entries, nil
}

// listByID 对应 DriveMount._list_by_id（不写 fid 子缓存）。
func (p *driveProvider) listByID(ctx context.Context, folderID string) ([]driveEntry, error) {
	return p.entriesOf(ctx, folderID, "", false)
}

// fidOf 对应 DriveMount._fid_of：死胡同翻译成 MountError。
func (p *driveProvider) fidOf(ctx context.Context, rel string, exclude map[string]bool) (string, error) {
	fid, err := p.resolveFolderID(ctx, rel, exclude)
	if err != nil {
		if errors.Is(err, errPathDeadEnd) {
			return "", &MountError{Msg: "Google 云盘上找不到目录: " + rel}
		}
		return "", err
	}
	return fid, nil
}

// normalizeRel 对应 _resolve_folder_id 的 rel 归一：
// ("/" + rel.lstrip("/")).rstrip("/") or "/"。
func normalizeRel(rel string) string {
	norm := strings.TrimRight("/"+strings.TrimLeft(rel, "/"), "/")
	if norm == "" {
		return "/"
	}
	return norm
}

// resolveFolderID 对应 DriveMount._resolve_folder_id：快速路径
// （逐级首个匹配）→ 死胡同改带回溯解析；只有全程无歧义才把各级
// rel 写进 fid 缓存；exclude 非空时跳过缓存与快速路径。
func (p *driveProvider) resolveFolderID(ctx context.Context, rel string, exclude map[string]bool) (string, error) {
	norm := normalizeRel(rel)
	if len(exclude) == 0 {
		p.mu.Lock()
		fid, ok := p.fidCache[norm]
		p.mu.Unlock()
		if ok {
			return fid, nil
		}
	}
	var parts []string
	for _, part := range strings.Split(norm, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if len(exclude) == 0 {
		fid, err := p.fidOfFast(ctx, parts)
		if err == nil {
			return fid, nil
		}
		if !errors.Is(err, errPathDeadEnd) {
			return "", err
		}
	}
	var trail []trailEntry
	fid, err := p.walkParts(ctx, parts, 0, p.rootID, &trail, exclude)
	if err != nil {
		return "", err
	}
	if len(exclude) == 0 && len(trail) > 0 {
		unambiguous := true
		for _, t := range trail {
			if !t.unambiguous {
				unambiguous = false
				break
			}
		}
		if unambiguous {
			p.mu.Lock()
			for _, t := range trail {
				p.fidCache[t.levelRel] = t.fid
			}
			p.mu.Unlock()
		}
	}
	return fid, nil
}

type trailEntry struct {
	levelRel    string
	fid         string
	unambiguous bool
}

// fidOfFast 对应 DriveMount._fid_of_fast：逐级取首个同名文件夹，
// 每级当场写 fid 缓存；某级无匹配抛死胡同。
func (p *driveProvider) fidOfFast(ctx context.Context, parts []string) (string, error) {
	fid := p.rootID
	current := ""
	for _, part := range parts {
		parentRel := current
		if parentRel == "" {
			parentRel = "/"
		}
		current = current + "/" + part
		p.mu.Lock()
		cached, ok := p.fidCache[current]
		p.mu.Unlock()
		if ok {
			fid = cached
			continue
		}
		entries, err := p.listDir(ctx, parentRel)
		if err != nil {
			return "", err
		}
		var child *driveEntry
		for i := range entries {
			if entries[i].Name == part && entries[i].IsDir {
				child = &entries[i]
				break
			}
		}
		if child == nil || child.EntryID == "" {
			return "", errPathDeadEnd
		}
		fid = child.EntryID
		p.mu.Lock()
		p.fidCache[current] = fid
		p.mu.Unlock()
	}
	return fid, nil
}

// walkParts 对应 DriveMount._walk_parts：带同名回溯的逐级解析；
// 列举失败原样上抛（不回溯）；exclude 里的文件夹永不入选。
func (p *driveProvider) walkParts(ctx context.Context, parts []string, idx int, folderID string, trail *[]trailEntry, exclude map[string]bool) (string, error) {
	if idx >= len(parts) {
		return folderID, nil
	}
	part := parts[idx]
	levelRel := "/" + strings.Join(parts[:idx+1], "/")
	entries, err := p.listByID(ctx, folderID)
	if err != nil {
		return "", err
	}
	var cands []driveEntry
	for _, e := range entries {
		if e.IsDir && e.Name == part && e.EntryID != "" && !exclude[e.EntryID] {
			cands = append(cands, e)
		}
	}
	if len(cands) == 0 {
		return "", errPathDeadEnd
	}
	var lastDead error
	for _, cand := range cands {
		*trail = append(*trail, trailEntry{levelRel, cand.EntryID, len(cands) == 1})
		fid, err := p.walkParts(ctx, parts, idx+1, cand.EntryID, trail, exclude)
		if err == nil {
			return fid, nil
		}
		if !errors.Is(err, errPathDeadEnd) {
			return "", err
		}
		*trail = (*trail)[:len(*trail)-1]
		lastDead = err
	}
	return "", lastDead
}

// findFile 对应 DriveMount._find_file：同名文件夹逐个候选试，
// 全部查完无文件回 (nil, nil)；列举失败上抛。
func (p *driveProvider) findFile(ctx context.Context, parent, name string) (*driveEntry, error) {
	if name == "" {
		return nil, nil
	}
	excluded := map[string]bool{}
	for {
		folderID, err := p.resolveFolderID(ctx, parent, excluded)
		if err != nil {
			if errors.Is(err, errPathDeadEnd) {
				return nil, nil
			}
			return nil, err
		}
		entries, err := p.listByID(ctx, folderID)
		if err != nil {
			return nil, err
		}
		for i := range entries {
			if entries[i].Name == name && !entries[i].IsDir {
				return &entries[i], nil
			}
		}
		if excluded[folderID] {
			return nil, nil
		}
		excluded[folderID] = true
	}
}

// locate 对应 DriveMount._locate。
func (p *driveProvider) locate(ctx context.Context, rel string) (*driveEntry, error) {
	trimmed := strings.TrimRight(rel, "/")
	parent, name := trimmed, ""
	if i := strings.LastIndex(trimmed, "/"); i >= 0 {
		parent, name = trimmed[:i], trimmed[i+1:]
	}
	if parent == "" {
		parent = "/"
	}
	entry, err := p.findFile(ctx, parent, name)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, &MountError{Msg: "Google 云盘上找不到文件: " + rel}
	}
	return entry, nil
}

// ResolvePlayTarget 对应 DriveMount.resolve_play_target：
// usercontent 直链 + drive_auth_headers（亲和键 = file_id）。
func (p *driveProvider) ResolvePlayTarget(ctx context.Context, rel string) (*PlayTarget, error) {
	entry, err := p.locate(ctx, rel)
	if err != nil {
		return nil, err
	}
	if entry.FileID == "" {
		return nil, &MountError{Msg: "该文件没有 Drive id，无法解析: " + rel}
	}
	url := DriveUsercontentDownloadURL(entry.FileID)
	return &PlayTarget{Kind: "url", Value: url,
		Headers: p.auth.Headers(ctx, url, entry.FileID)}, nil
}

// ResolveFinal 对应 MountProvider.resolve_final：.strm 先读内容再
// 解析（D-3 的 SA 头在 StrmPlayTarget 后由 attachDriveAuth 补齐），
// 其余走 ResolvePlayTarget。
func (p *driveProvider) ResolveFinal(ctx context.Context, rel string) (*PlayTarget, error) {
	if strings.HasSuffix(strings.ToLower(rel), ".strm") {
		text, err := p.readText(ctx, rel)
		if err != nil {
			return nil, err
		}
		target, err := StrmPlayTarget(text, rel, p.cfg.MountUA)
		if err != nil {
			return nil, err
		}
		return attachDriveAuth(ctx, p.cfg, target), nil
	}
	return p.ResolvePlayTarget(ctx, rel)
}

// readText 对应 RemoteMount.read_text：换链后 GET 内容当文本读
// （不查状态码，与 Python 同口径）；网络失败翻译 MountError。
func (p *driveProvider) readText(ctx context.Context, rel string) (string, error) {
	target, err := p.ResolvePlayTarget(ctx, rel)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.Value, nil)
	if err != nil {
		return "", &MountError{Msg: err.Error()}
	}
	for k, v := range target.Headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: time.Duration(p.cfg.HTTPTimeoutSec * float64(time.Second))}
	resp, err := client.Do(req)
	if err != nil {
		return "", &MountError{Msg: fmt.Sprintf("连接Google 云盘失败: %v", err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", &MountError{Msg: fmt.Sprintf("连接Google 云盘失败: %v", err)}
	}
	return strings.ToValidUTF8(string(body), ""), nil
}

// ------------------------------------------------------------ 小工具

// stringOf 把 JSON 解码值取成字符串（非字符串回空串）。
func stringOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// intOf 把 JSON 数字/字符串数字取成 int64（Drive 的 size 是字符串）。
func intOf(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case string:
		parsed, _ := strconv.ParseInt(n, 10, 64)
		return parsed
	}
	return 0
}

// parseModTS 对应 mount_drive._parse_mod_ts：RFC3339 → Unix 秒，
// 解析不了回 0。
func parseModTS(value string) float64 {
	if value == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return 0
	}
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}
