package changewatcher

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/libsrc"
)

// 库来源枚举（_library_local_paths / _library_mount_sources 的
// 移植）：新表 library_sources 优先，旧列 paths/mount_ids 兜底。

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// libraryLocalPaths 对应 _library_local_paths。
func (r *Runner) libraryLocalPaths(ctx context.Context, lib libsrc.Library) ([]string, error) {
	rows, hasRows := libsrc.NewTableRows(ctx, r.pool, lib.ID)
	var out []string
	if hasRows {
		for _, row := range rows {
			if !row.IsEnabled {
				continue
			}
			if row.MountID != nil {
				continue
			}
			if row.SubPath != "" && isDir(row.SubPath) {
				out = append(out, row.SubPath)
			}
		}
		return out, nil
	}
	for _, p := range libsrc.SplitLibraryPaths(lib.Paths) {
		if _, _, ok := libsrc.ParseMountPath(p); ok {
			continue
		}
		if isDir(p) {
			out = append(out, p)
		}
	}
	// 旧列 mount_ids 里的 local 挂载：Python 读 mount.mount_path /
	// local_path 两列——模型里不存在这两列，该段恒无产出（死代码
	// 口径复刻：跳过）。
	return out, nil
}

type mountSource struct {
	MountID int64
	Rel     string
}

// libraryMountSources 对应 _library_mount_sources。
func (r *Runner) libraryMountSources(ctx context.Context, lib libsrc.Library) ([]mountSource, error) {
	rows, hasRows := libsrc.NewTableRows(ctx, r.pool, lib.ID)
	var out []mountSource
	if hasRows {
		for _, row := range rows {
			if row.MountID == nil || !row.IsEnabled {
				continue
			}
			rel := row.SubPath
			if rel == "" {
				rel = "/"
			}
			out = append(out, mountSource{MountID: *row.MountID, Rel: rel})
		}
		return out, nil
	}
	for _, p := range libsrc.SplitLibraryPaths(lib.Paths) {
		if mid, rel, ok := libsrc.ParseMountPath(p); ok {
			out = append(out, mountSource{MountID: mid,
				Rel: "/" + strings.TrimLeft(rel, "/")})
		}
	}
	return out, nil
}

// mountURL 对应 _mount_url。
func mountURL(mountID int64, rel string) string {
	return "mount://" + itoa(mountID) + "/" + strings.TrimLeft(rel, "/")
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// parentPrefix 对应 _parent_prefix（os.path.dirname 语义）。
func parentPrefix(p string) string {
	if strings.HasPrefix(p, "mount://") {
		rest := p[len("mount://"):]
		slash := strings.Index(rest, "/")
		if slash == -1 {
			return p
		}
		parent := pyDirname(rest[slash:])
		if parent == "" {
			parent = "/"
		}
		return "mount://" + rest[:slash] + parent
	}
	return pyDirname(p)
}

// pyDirname 复刻 os.path.dirname（posixpath.split 的 head 口径）。
func pyDirname(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ""
	}
	head := p[:i+1]
	allSlash := true
	for _, c := range head {
		if c != '/' {
			allSlash = false
			break
		}
	}
	if head != "" && !allSlash {
		head = strings.TrimRight(head, "/")
	}
	return head
}

// joinLocal 对应 os.path.join(base, rel)。
func joinLocal(base, rel string) string {
	if strings.HasPrefix(rel, "/") {
		return rel
	}
	return filepath.Join(base, rel)
}
