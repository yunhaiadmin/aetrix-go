package fswatcher

import (
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// is_watchable / fstype_of / _count_subdirs_capped 的移植：FUSE 与
// 网络文件系统不挂 inotify（按 /proc/self/mountinfo 的 fstype 判，
// 60 秒缓存）。

var fuseFSTypes = map[string]bool{
	"fuse": true, "fuseblk": true, "fuse.sshfs": true,
	"fuse.rclone": true, "fuse.rclonefs": true, "fuse.glusterfs": true,
	"fuse.portal": true, "rclone": true, "sshfs": true,
	"ntfs-3g": true, "ntfs3": true, "exfat": true, "cifs": true,
	"smb3": true, "afpfs": true, "davfs": true, "gfs2": true,
	"ceph": true, "9p": true, "virtiofs": true,
}

type mountRow struct {
	point  string
	fstype string
}

var (
	mountCacheMu sync.Mutex
	mountCacheAt time.Time
	mountCache   []mountRow
)

func readMountTable() []mountRow {
	mountCacheMu.Lock()
	defer mountCacheMu.Unlock()
	if mountCache != nil && time.Since(mountCacheAt) < 60*time.Second {
		return mountCache
	}
	var rows []mountRow
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			left, right, found := strings.Cut(line, " - ")
			if !found {
				continue
			}
			fstype := strings.SplitN(right, " ", 2)[0]
			fields := strings.Split(left, " ")
			if len(fields) < 5 {
				continue
			}
			mp := fields[4]
			mp = strings.ReplaceAll(mp, `\040`, " ")
			mp = strings.ReplaceAll(mp, `\011`, "\t")
			mp = strings.ReplaceAll(mp, `\012`, "\n")
			mp = strings.ReplaceAll(mp, `\134`, `\`)
			mp = strings.TrimRight(mp, "/")
			if mp == "" {
				mp = "/"
			}
			rows = append(rows, mountRow{point: mp, fstype: strings.ToLower(fstype)})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return len(rows[i].point) > len(rows[j].point)
	})
	mountCache = rows
	mountCacheAt = time.Now()
	return rows
}

// fstypeOf 对应 fstype_of（最长挂载点前缀匹配；认不出返回 ""）。
func fstypeOf(path string) string {
	best := ""
	bestLen := 0
	for _, row := range readMountTable() {
		if path == row.point || strings.HasPrefix(path, strings.TrimRight(row.point, "/")+"/") {
			if len(row.point) >= bestLen {
				best, bestLen = row.fstype, len(row.point)
			}
		}
	}
	return best
}

// isWatchable 对应 is_watchable。
func isWatchable(path string) (bool, string) {
	if path == "" {
		return false, "路径为空"
	}
	if !strings.HasPrefix(path, "/") {
		return false, "不是绝对路径"
	}
	if fstype := fstypeOf(path); fstype != "" && fuseFSTypes[fstype] {
		return false, fstype + " 挂载不支持实时监听（已降级为定时扫描）"
	}
	st, err := os.Stat(path)
	if err != nil || !st.IsDir() {
		return false, "目录不存在或不可读"
	}
	if syscall.Access(path, 0x4 /* R_OK */) != nil {
		return false, "没有读权限"
	}
	return true, ""
}

// countSubdirsCapped 对应 _count_subdirs_capped（到 cap 即停）。
func countSubdirsCapped(root string, cap int) int {
	count := 0
	stack := []string{root}
	seen := map[[2]int64]bool{}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		st, err := os.Stat(cur)
		if err != nil {
			continue
		}
		stat, ok := st.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		key := [2]int64{int64(stat.Dev), int64(stat.Ino)}
		if seen[key] {
			continue
		}
		seen[key] = true
		entries, err := os.ReadDir(cur)
		if err != nil {
			continue
		}
		for _, e := range entries {
			// is_dir(follow_symlinks=False)：符号链接不计、不入栈
			if e.Type().IsDir() {
				count++
				if count >= cap {
					return count
				}
				stack = append(stack, cur+"/"+e.Name())
			}
		}
	}
	return count
}
