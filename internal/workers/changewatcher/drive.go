package changewatcher

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/libsrc"
)

// Drive 提供者（mount_drive.py 的追新面移植）：逐级按名解析目录
// （同名回溯）、files.list 分页（单次列举钉住同一 SA）、按
// folder id BFS 的合并命名空间枚举（walk_media_merged）。

const (
	driveFolderMime = "application/vnd.google-apps.folder"
	driveListFields = "nextPageToken,files(id,name,mimeType,size,modifiedTime,trashed,md5Checksum,headRevisionId,version)"
	drivePageSize   = "1000"
	pinTokenMinRemaining = 1800.0
)

// driveClient 是提供者对凭据池的需求（*driveauth.Pool 满足）。
type driveClient interface {
	TokenForDrive(ctx context.Context, driveID string, forceRefresh bool) (string, error)
	APIGet(ctx context.Context, token, rawURL string, params map[string]string) (map[string]any, int, error)
	NextSharedSA() *driveauth.SA
	RefreshSAToken(ctx context.Context, sa *driveauth.SA, minRemaining float64) string
	GetCachedToken(email string, minRemainingSeconds float64) (string, bool)
	MintSAToken(ctx context.Context, sa *driveauth.SA, minRemaining float64) string
}

type mountError struct{ msg string }

func (e *mountError) Error() string { return e.msg }

func newMountError(format string, args ...any) *mountError {
	return &mountError{msg: fmt.Sprintf(format, args...)}
}

type notFoundError struct{ folderID string }

func (e *notFoundError) Error() string { return "not found: " + e.folderID }

var errDeadEnd = errors.New("path dead end")

var discStructureDirs = map[string]bool{
	"BDMV": true, "VIDEO_TS": true, "CERTIFICATE": true,
	"AUXDATA": true, "SSIF": true,
}

// isDiscSubtreeDir 对应 disc_filter.is_disc_subtree_dir。
func isDiscSubtreeDir(name string) bool {
	return discStructureDirs[strings.ToUpper(strings.TrimSpace(name))]
}

type driveProvider struct {
	driveID  string
	personal bool
	rootID   string
	client   driveClient
	filesURL string
	fidCache map[string]string
}

func newDriveProvider(mount *libsrc.Mount, cfg map[string]any, client driveClient, apiBase string) (*driveProvider, error) {
	if client == nil {
		return nil, newMountError("Drive 凭据池不可用")
	}
	rawPath := strings.TrimSpace(mount.Path)
	pathDriveID := ""
	if strings.HasPrefix(rawPath, "drive:") {
		pathDriveID = strings.TrimSpace(rawPath[len("drive:"):])
	}
	driveID := strings.TrimSpace(libsrc.ConfigStr(cfg, "drive_id"))
	if driveID == "" {
		driveID = pathDriveID
	}
	if driveID == "" {
		return nil, newMountError("Google 云盘挂载缺少盘 ID：路径应为 drive:<共享盘 ID>，个人盘为 drive:myDrive:<rclone remote 名>")
	}
	personal := driveauth.IsPersonalDriveKey(driveID)
	rootID := strings.TrimSpace(libsrc.ConfigStr(cfg, "root_id"))
	if rootID == "" {
		if personal {
			rootID = "root"
		} else {
			rootID = driveID
		}
	}
	base := strings.TrimRight(apiBase, "/")
	if base == "" {
		base = "https://www.googleapis.com"
	}
	return &driveProvider{
		driveID: driveID, personal: personal, rootID: rootID,
		client: client, filesURL: base + "/drive/v3/files",
		fidCache: map[string]string{"/": rootID},
	}, nil
}

func (p *driveProvider) token(ctx context.Context, forceRefresh bool) (string, error) {
	tok, err := p.client.TokenForDrive(ctx, p.driveID, forceRefresh)
	if err != nil {
		return "", newMountError("%v", err)
	}
	if tok == "" {
		return "", newMountError("无可用 Drive 凭据：服务账号池为空，或个人盘授权已失效")
	}
	return tok, nil
}

// pinListingCred 对应 _pin_listing_cred（单次列举钉住凭据）。
func (p *driveProvider) pinListingCred(ctx context.Context) (string, *driveauth.SA, error) {
	if p.personal {
		tok, err := p.token(ctx, false)
		return tok, nil, err
	}
	sa := p.client.NextSharedSA()
	if sa == nil {
		return "", nil, newMountError("无可用 Drive 凭据：服务账号池为空，或个人盘授权已失效")
	}
	if tok, ok := p.client.GetCachedToken(sa.ClientEmail, pinTokenMinRemaining); ok && tok != "" {
		return tok, sa, nil
	}
	tok := p.client.MintSAToken(ctx, sa, pinTokenMinRemaining)
	if tok == "" {
		return "", nil, newMountError("服务账号取 token 失败: %s", sa.ClientEmail)
	}
	return tok, sa, nil
}

// listPage 对应 _list_page（401 同 SA 刷新一次续跑）。
func (p *driveProvider) listPage(ctx context.Context, folderID, pageToken, token string, sa *driveauth.SA) (map[string]any, string, error) {
	params := map[string]string{
		"q":                         fmt.Sprintf("'%s' in parents and trashed = false", folderID),
		"pageSize":                  drivePageSize,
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
	if token == "" {
		var err error
		token, err = p.token(ctx, false)
		if err != nil {
			return nil, token, err
		}
	}
	body, _, err := p.client.APIGet(ctx, token, p.filesURL, params)
	if err == nil {
		return body, token, nil
	}
	var permErr *driveauth.PermissionError
	if !errors.As(err, &permErr) {
		var nfErr *driveauth.NotFoundError
		if errors.As(err, &nfErr) {
			return nil, token, &notFoundError{folderID: folderID}
		}
		return nil, token, err
	}
	// 401：刷新凭据重试一次。
	if sa != nil {
		fresh := p.client.RefreshSAToken(ctx, sa, pinTokenMinRemaining)
		if fresh == "" {
			return nil, token, newMountError("Drive 凭据已失效（同 SA 刷新失败），请检查服务账号池")
		}
		body, _, err = p.client.APIGet(ctx, fresh, p.filesURL, params)
		if err != nil {
			var perm2 *driveauth.PermissionError
			if errors.As(err, &perm2) {
				return nil, token, newMountError("Drive 凭据已失效（刷新后仍被拒绝），请检查服务账号池")
			}
			return nil, token, err
		}
		return body, fresh, nil
	}
	fresh, terr := p.token(ctx, true)
	if terr != nil {
		return nil, token, terr
	}
	body, _, err = p.client.APIGet(ctx, fresh, p.filesURL, params)
	if err != nil {
		var perm2 *driveauth.PermissionError
		if errors.As(err, &perm2) {
			return nil, token, newMountError("Drive 凭据已失效（刷新后仍被拒绝），请检查服务账号池或个人盘授权")
		}
		return nil, token, err
	}
	return body, fresh, nil
}

// listAll 对应 _list_all（分页拉完；护栏停表）。
func (p *driveProvider) listAll(ctx context.Context, folderID string) ([]map[string]any, error) {
	token, sa, err := p.pinListingCred(ctx)
	if err != nil {
		return nil, err
	}
	var items []map[string]any
	pageToken := ""
	pages := 0
	for {
		body, usedToken, err := p.listPage(ctx, folderID, pageToken, token, sa)
		token = usedToken
		if err != nil {
			var nf *notFoundError
			if errors.As(err, &nf) {
				return nil, newMountError("目录不存在或无权访问（folder=%s）：盘 ID 写错、目录被删、或服务账号不在该盘成员里都会这样", folderID)
			}
			var me *mountError
			if errors.As(err, &me) {
				return nil, err
			}
			return nil, newMountError("列目录失败（folder=%s）: %v", folderID, err)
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
		pages++
		if reason := pageGuardReason(pages, len(items), pageToken, next); reason != "" {
			return nil, newMountError("列目录分页护栏停表（folder=%s）: %s", folderID, reason)
		}
		pageToken = next
	}
}

// pageGuardReason 复刻 drive_changes._page_guard_reason（与
// drivechanges 包内同口径，此处按挂载面再实现一份小函数）。
func pageGuardReason(pages, total int, requestToken, nextToken string) string {
	if nextToken == requestToken {
		return "nextPageToken 卡住（与本页请求 token 相同）"
	}
	if pages >= drivechanges.GuardMaxPages {
		return fmt.Sprintf("页数达到上限 %d", drivechanges.GuardMaxPages)
	}
	if total >= drivechanges.GuardMaxItems {
		return fmt.Sprintf("条数达到上限 %d", drivechanges.GuardMaxItems)
	}
	return ""
}

// entriesOf 对应 _entries_of。
func (p *driveProvider) entriesOf(ctx context.Context, folderID, prefix string, cacheChildren bool) ([]mountEntry, error) {
	items, err := p.listAll(ctx, folderID)
	if err != nil {
		return nil, err
	}
	entries := []mountEntry{}
	for _, item := range items {
		name, _ := item["name"].(string)
		id := pyIDStr(item["id"])
		if name == "" || id == "" {
			continue
		}
		isDir := item["mimeType"] == driveFolderMime
		childRel := prefix + "/" + name
		if isDir && cacheChildren {
			if _, ok := p.fidCache[childRel]; !ok {
				p.fidCache[childRel] = id
			}
		}
		e := mountEntry{Name: name, Rel: childRel, IsDir: isDir}
		if isDir {
			e.EntryID = id
		} else {
			e.FileID = id
			if sz, ok := item["size"].(string); ok {
				fmt.Sscan(sz, &e.Size)
			} else if szf, ok := item["size"].(float64); ok {
				e.Size = int64(szf)
			}
			e.ModTS = parseModTS(item["modifiedTime"])
		}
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

func pyIDStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return fmt.Sprintf("%v", t)
	default:
		return ""
	}
}

func (p *driveProvider) listByID(ctx context.Context, folderID string) ([]mountEntry, error) {
	return p.entriesOf(ctx, folderID, "", false)
}

func normalizeRel(rel string) string {
	out := "/" + strings.TrimLeft(rel, "/")
	out = strings.TrimRight(out, "/")
	if out == "" {
		return "/"
	}
	return out
}

// fidOf 对应 _fid_of（找不到目录 → MountError）。
func (p *driveProvider) fidOf(ctx context.Context, rel string) (string, error) {
	fid, err := p.resolveFolderID(ctx, rel)
	if err != nil {
		if errors.Is(err, errDeadEnd) {
			return "", newMountError("Google 云盘上找不到目录: %s", rel)
		}
		return "", err
	}
	return fid, nil
}

func (p *driveProvider) resolveFolderID(ctx context.Context, rel string) (string, error) {
	rel = normalizeRel(rel)
	if fid, ok := p.fidCache[rel]; ok {
		return fid, nil
	}
	parts := strings.FieldsFunc(rel, func(r rune) bool { return r == '/' })
	if fid, err := p.fidOfFast(ctx, parts); err == nil {
		return fid, nil
	} else if !errors.Is(err, errDeadEnd) {
		return "", err
	}
	var trail []trailEntry
	fid, err := p.walkParts(ctx, parts, 0, p.rootID, &trail)
	if err != nil {
		return "", err
	}
	if len(trail) > 0 {
		allClear := true
		for _, t := range trail {
			if !t.unambiguous {
				allClear = false
			}
		}
		if allClear {
			for _, t := range trail {
				p.fidCache[t.rel] = t.fid
			}
		}
	}
	return fid, nil
}

func (p *driveProvider) fidOfFast(ctx context.Context, parts []string) (string, error) {
	fid := p.rootID
	current := ""
	for _, part := range parts {
		parentRel := current
		if parentRel == "" {
			parentRel = "/"
		}
		current = current + "/" + part
		if cached, ok := p.fidCache[current]; ok {
			fid = cached
			continue
		}
		entries, err := p.ListDir(ctx, parentRel)
		if err != nil {
			return "", err
		}
		var found *mountEntry
		for i := range entries {
			if entries[i].Name == part && entries[i].IsDir {
				found = &entries[i]
				break
			}
		}
		if found == nil || found.EntryID == "" {
			return "", errDeadEnd
		}
		fid = found.EntryID
		p.fidCache[current] = fid
	}
	return fid, nil
}

type trailEntry struct {
	rel         string
	fid         string
	unambiguous bool
}

func (p *driveProvider) walkParts(ctx context.Context, parts []string, idx int, folderID string, trail *[]trailEntry) (string, error) {
	if idx >= len(parts) {
		return folderID, nil
	}
	part := parts[idx]
	levelRel := "/" + strings.Join(parts[:idx+1], "/")
	entries, err := p.listByID(ctx, folderID)
	if err != nil {
		return "", err
	}
	var cands []mountEntry
	for _, e := range entries {
		if e.IsDir && e.Name == part && e.EntryID != "" {
			cands = append(cands, e)
		}
	}
	if len(cands) == 0 {
		return "", errDeadEnd
	}
	var lastErr error
	for _, cand := range cands {
		*trail = append(*trail, trailEntry{levelRel, cand.EntryID, len(cands) == 1})
		fid, err := p.walkParts(ctx, parts, idx+1, cand.EntryID, trail)
		if err == nil {
			return fid, nil
		}
		if !errors.Is(err, errDeadEnd) {
			return "", err
		}
		*trail = (*trail)[:len(*trail)-1]
		lastErr = err
	}
	return "", lastErr
}

// ListDir 对应 list_dir（经名解析 + 子目录 id 缓存）。
func (p *driveProvider) ListDir(ctx context.Context, rel string) ([]mountEntry, error) {
	folderID, err := p.fidOf(ctx, rel)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimRight("/"+strings.TrimLeft(rel, "/"), "/")
	return p.entriesOf(ctx, folderID, prefix, true)
}

type driveFile struct {
	rel   string
	name  string
	size  int64
	modTS float64
	bkey  []string
	fileID string
}

// WalkMediaMerged 对应 walk_media_merged（walk_media 本体）：
// 按 folder id BFS 合并同名文件夹命名空间；真撞按 (分支键,
// file_id) 排序后改名。子目录失败收集后以聚合错误收尾返回
// （已产出照常返回，与 Python 生成器收尾抛错同口径）。
func (p *driveProvider) WalkMediaMerged(ctx context.Context, root string, maxDepth int, exts map[string]bool) ([]mountEntry, error) {
	rootFid, err := p.fidOf(ctx, root)
	if err != nil {
		return nil, err
	}
	rootRel := "/" + strings.Trim(root, "/")
	type queueItem struct {
		fid   string
		dpath string
		depth int
		bkey  []string
	}
	var collected []driveFile
	seenFolders := map[string]bool{rootFid: true}
	var walkErrors []string
	current := []queueItem{{rootFid, rootRel, 0, []string{rootFid}}}
	for len(current) > 0 {
		var next []queueItem
		for _, q := range current {
			entries, err := p.listByID(ctx, q.fid)
			if err != nil {
				walkErrors = append(walkErrors, fmt.Sprintf("%s: %v", q.dpath, err))
				continue
			}
			for _, e := range entries {
				childRel := q.dpath + "/" + e.Name
				if q.dpath == "/" {
					childRel = "/" + e.Name
				}
				if e.IsDir {
					if isDiscSubtreeDir(e.Name) {
						continue
					}
					if e.EntryID == "" || seenFolders[e.EntryID] {
						continue
					}
					if q.depth < maxDepth {
						seenFolders[e.EntryID] = true
						nb := append(append([]string{}, q.bkey...), e.EntryID)
						next = append(next, queueItem{e.EntryID, childRel, q.depth + 1, nb})
					}
					continue
				}
				if !exts[extOf(e.Name)] {
					continue
				}
				if e.FileID == "" {
					continue
				}
				collected = append(collected, driveFile{
					rel: childRel, name: e.Name, size: e.Size,
					modTS: e.ModTS, bkey: q.bkey, fileID: e.FileID,
				})
			}
		}
		current = next
	}
	byRel := map[string]map[string]driveFile{}
	for _, f := range collected {
		group, ok := byRel[f.rel]
		if !ok {
			group = map[string]driveFile{}
			byRel[f.rel] = group
		}
		if _, dup := group[f.fileID]; !dup {
			group[f.fileID] = f
		}
	}
	rels := make([]string, 0, len(byRel))
	for rel := range byRel {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	var out []mountEntry
	for _, rel := range rels {
		group := byRel[rel]
		members := make([]driveFile, 0, len(group))
		for _, f := range group {
			members = append(members, f)
		}
		sort.SliceStable(members, func(i, j int) bool {
			if c := compareBKey(members[i].bkey, members[j].bkey); c != 0 {
				return c < 0
			}
			return members[i].fileID < members[j].fileID
		})
		for idx, f := range members {
			name, outRel := f.name, rel
			if idx > 0 {
				stem, ext := pySplitext(f.name)
				name = fmt.Sprintf("%s [%d]%s", stem, idx+1, ext)
				if strings.HasSuffix(rel, f.name) {
					outRel = rel[:len(rel)-len(f.name)] + name
				} else {
					outRel = fmt.Sprintf("%s [%d]", rel, idx+1)
				}
			}
			out = append(out, mountEntry{
				Name: name, Rel: outRel, IsDir: false,
				Size: f.size, ModTS: f.modTS, FileID: f.fileID,
			})
		}
	}
	if len(walkErrors) > 0 {
		shown := walkErrors
		suffix := ""
		if len(shown) > 5 {
			shown = shown[:5]
			suffix = "..."
		}
		return out, newMountError("Google 云盘 %d 个子目录列举失败: %s%s",
			len(walkErrors), strings.Join(shown, "; "), suffix)
	}
	return out, nil
}

func compareBKey(a, b []string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}
