package enrich

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// errMountUnavailable 对应 mounts.MountError 在补全链路上的效果：
// 存储读不动 → 条目长退避重排、不烧 attempts（process 层处置）。
var errMountUnavailable = errors.New("mount unavailable")

// ScanContext 是同组（同一部剧）共享的列举/NFO 缓存，对应 scanner
// 的 _ScanContext 在 enrich 侧用到的两格缓存（目录列举、NFO 解析）。
// 组边界换新（process 层管理），缓存不随积压增长。
type ScanContext struct {
	mu   sync.Mutex
	dirs map[string][]string
	nfos map[string]*NFOData
}

func NewScanContext() *ScanContext {
	return &ScanContext{dirs: map[string][]string{}, nfos: map[string]*NFOData{}}
}

// ScanFile 是从 DB 条目重建的最小文件视图（_scanfile_from_item）。
//
// scanfile-lite（偏差 D-S2-10）：scanner 本体属第 4 步 S4，尚未迁 Go。
// 本批只支持本机路径与 local 型挂载（挂载根即本机目录）；远程挂载
// （115/rclone/drive）的目录列举与旁挂读取按「提供者不可用」处理——
// side/NFO 返回空、字幕刷新跳过（见 sideinfo），绝不把不可用误判成
// 「没有字幕」去清库；byos:// 按无提供者远程文件（TMDB 照常、
// side/NFO 无），与 Python 的 byos 回落口径一致。S4 scanner 落地后
// 换成全量 provider。
type ScanFile struct {
	StoredPath string
	Name       string
	LocalDir   string // 本机目录（本机文件或 local 挂载）；"" = 非本机
	DirRel     string // 挂载内目录（"/a/b"）；本机文件为 ""
	Size       int64
	Container  string
	MountID    *int64
	Rel        string // 挂载内文件路径（"/a/b/f.mkv"）
	MountType  string // local 挂载的 mount_type；本机文件为 ""
	Byos       bool
	BindingID  *int64
	// Remote 表示远程挂载（提供者在 Go 侧不可用）。
	Remote bool
}

// ScanfileFromItem 按条目 file_path 重建 ScanFile；无路径/挂载行不
// 存在时返回 nil（与 Python 返回 None 同口径）。
func (e *Env) ScanfileFromItem(ctx context.Context, it *Item) *ScanFile {
	p := strings.TrimSpace(it.Str("file_path"))
	if p == "" {
		return nil
	}
	name := path.Base(strings.ReplaceAll(p, "\\", "/"))
	size := it.Int("size")
	container := it.Str("container")
	if strings.HasPrefix(p, "mount://") {
		rest := p[len("mount://"):]
		idStr, rel, _ := strings.Cut(rest, "/")
		mountID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			return nil
		}
		if !strings.HasPrefix(rel, "/") {
			rel = "/" + rel
		}
		var mtype, mpath string
		err = e.Pool.QueryRow(ctx,
			"SELECT mount_type, path FROM storage_mounts WHERE id=$1", mountID).
			Scan(&mtype, &mpath)
		if err != nil {
			return nil
		}
		sf := &ScanFile{
			StoredPath: p, Name: name, DirRel: dirOfRel(rel),
			Size: size, Container: container, MountID: &mountID,
			Rel: rel, MountType: mtype,
		}
		if mtype == "local" {
			sf.LocalDir = filepath.Join(mpath, filepath.FromSlash(strings.TrimPrefix(dirOfRel(rel), "/")))
		} else {
			sf.Remote = true
		}
		return sf
	}
	if strings.HasPrefix(p, "byos://") {
		rest := p[len("byos://"):]
		idStr, rel, _ := strings.Cut(rest, "/")
		sf := &ScanFile{StoredPath: p, Name: name, Size: size, Container: container, Byos: true}
		if id, err := strconv.ParseInt(idStr, 10, 64); err == nil {
			sf.BindingID = &id
		}
		if !strings.HasPrefix(rel, "/") {
			rel = "/" + rel
		}
		sf.Rel = rel
		sf.DirRel = dirOfRel(rel)
		return sf
	}
	return &ScanFile{
		StoredPath: p, Name: name, LocalDir: filepath.Dir(p),
		Size: size, Container: container,
	}
}

func dirOfRel(rel string) string {
	d := path.Dir(rel)
	if d == "." {
		return "/"
	}
	return d
}

// dirNames 列出文件所在目录的文件名（组内缓存）。本机目录读不到
// 时按空目录处理（与 scanner _list_dir_cached 的容错同向）；远程
// 挂载返回 errMountUnavailable。
func (sf *ScanFile) dirNames(ctx *ScanContext) ([]string, error) {
	if sf.Remote {
		return nil, errMountUnavailable
	}
	if sf.Byos {
		return nil, nil
	}
	key := "local:" + sf.LocalDir
	ctx.mu.Lock()
	if names, ok := ctx.dirs[key]; ok {
		ctx.mu.Unlock()
		return names, nil
	}
	ctx.mu.Unlock()
	entries, err := os.ReadDir(sf.LocalDir)
	names := []string{}
	if err == nil {
		for _, en := range entries {
			if !en.IsDir() {
				names = append(names, en.Name())
			}
		}
	}
	ctx.mu.Lock()
	ctx.dirs[key] = names
	ctx.mu.Unlock()
	return names, nil
}

// dirNamesAt 列指定目录（本机绝对路径或挂载内相对目录）的文件名。
func (sf *ScanFile) dirNamesAt(ctx *ScanContext, dir string) ([]string, error) {
	if sf.Remote {
		return nil, errMountUnavailable
	}
	if sf.Byos {
		return nil, nil
	}
	// 本机语义：dir 是本机绝对目录。
	key := "local:" + dir
	ctx.mu.Lock()
	if names, ok := ctx.dirs[key]; ok {
		ctx.mu.Unlock()
		return names, nil
	}
	ctx.mu.Unlock()
	entries, err := os.ReadDir(dir)
	names := []string{}
	if err == nil {
		for _, en := range entries {
			if !en.IsDir() {
				names = append(names, en.Name())
			}
		}
	}
	ctx.mu.Lock()
	ctx.dirs[key] = names
	ctx.mu.Unlock()
	return names, nil
}

// readText 读同目录（或指定本机目录）下的文本文件（NFO 用）。
func (sf *ScanFile) readTextAt(dir, fname string) (string, error) {
	if sf.Remote {
		return "", errMountUnavailable
	}
	b, err := os.ReadFile(filepath.Join(dir, fname))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// EpisodeHasOwnNFO 本集有没有自己的 NFO（_episode_has_own_nfo）：
// 只看目录列举；判定不了（远程不可用）时保守当「有」——不走纯继承捷径。
func (sf *ScanFile) EpisodeHasOwnNFO(ctx *ScanContext) bool {
	names, err := sf.dirNames(ctx)
	if err != nil {
		return true
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	for _, cand := range nfoCandidates("episode", sf.Name) {
		if set[cand] {
			return true
		}
	}
	return false
}
