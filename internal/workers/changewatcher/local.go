package changewatcher

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/libsrc"
)

// 本地源检测（_find_new_videos / _scandir_new_videos /
// _find_new_videos_local 的移植）：find -newermt 首选，超时走
// scandir 一层兜底，候选再过快照 diff 二次确认。

func (r *Runner) findTimeout() time.Duration {
	sec := 60
	if r.cfg.Getenv != nil {
		if v := strings.TrimSpace(r.cfg.Getenv("CHASE_NEW_FIND_TIMEOUT")); v != "" {
			if n, err := atoiLoose(v); err == nil {
				sec = n
			}
		}
	}
	if sec < 10 {
		sec = 10
	}
	return time.Duration(sec) * time.Second
}

func atoiLoose(s string) (int, error) {
	n := 0
	neg := false
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	if i >= len(s) {
		return 0, errParseInt
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errParseInt
		}
		n = n*10 + int(s[i]-'0')
	}
	if neg {
		n = -n
	}
	return n, nil
}

var errParseInt = &parseError{"invalid int"}

type parseError struct{ s string }

func (e *parseError) Error() string { return e.s }

// findNewVideos 对应 _find_new_videos（单 base）。
func (r *Runner) findNewVideos(ctx context.Context, base string, sinceTS float64, exts map[string]bool) []string {
	sinceStr := time.Unix(int64(sinceTS), 0).UTC().Format("2006-01-02 15:04:05")
	sortedExts := make([]string, 0, len(exts))
	for e := range exts {
		sortedExts = append(sortedExts, e)
	}
	sort.Strings(sortedExts)
	args := []string{base, "-type", "f", "-newermt", sinceStr, "("}
	for i, ext := range sortedExts {
		if i > 0 {
			args = append(args, "-o")
		}
		args = append(args, "-iname", "*"+ext)
	}
	args = append(args, ")", "-print")

	cctx, cancel := context.WithTimeout(ctx, r.findTimeout())
	defer cancel()
	cmd := exec.CommandContext(cctx, "find", args...)
	out, err := cmd.Output()
	if err != nil {
		if cctx.Err() == context.DeadlineExceeded {
			r.log.Warn("[chase-new] find 超时，改用 scandir 兜底", "base", base)
			return r.scandirNewVideos(base, sinceTS, exts)
		}
		// rc != 0 或启动失败：只告警、候选为空（Python 同口径）。
		r.log.Warn("[chase-new] find 失败", "base", base, "error", err)
		return nil
	}
	text := strings.TrimSpace(string(out))
	if text == "" {
		return nil
	}
	var files []string
	for _, line := range strings.Split(text, "\n") {
		if line != "" {
			files = append(files, line)
		}
	}
	return files
}

// scandirNewVideos 对应 _scandir_new_videos（只扫 base 一层）。
func (r *Runner) scandirNewVideos(base string, sinceTS float64, exts map[string]bool) []string {
	entries, err := os.ReadDir(base)
	if err != nil {
		r.log.Warn("[chase-new] scandir 失败", "base", base, "error", err)
		return nil
	}
	var found []string
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
			// is_file(follow_symlinks=False)：符号链接不算普通文件
			if !entry.Type().IsRegular() {
				continue
			}
		}
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !exts[extOf(name)] {
			// Python 用 endswith(后缀集)（含大小写不敏感）
			lower := strings.ToLower(name)
			hit := false
			for e := range exts {
				if strings.HasSuffix(lower, e) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		info, err := entry.Info() // Lstat 语义（不跟随符号链接）
		if err != nil {
			continue
		}
		mtime := float64(info.ModTime().Unix()) + float64(info.ModTime().Nanosecond())/1e9
		if mtime <= sinceTS {
			continue
		}
		found = append(found, filepath.Join(base, name))
	}
	return found
}

// findNewVideosLocal 对应 _find_new_videos_local。
func (r *Runner) findNewVideosLocal(ctx context.Context, libraryID int64, base string, fallbackSince float64, exts map[string]bool) ([]string, int, error) {
	state, err := r.getSourceState(ctx, base)
	if err != nil {
		return nil, 0, err
	}
	sinceTS := fallbackSince
	if state != nil && state.LastOKAt != nil {
		sinceTS = float64(state.LastOKAt.Unix()) + float64(state.LastOKAt.Nanosecond())/1e9
	}
	candidates := r.findNewVideos(ctx, base, sinceTS, exts)
	var entries []fileEntry
	for _, p := range candidates {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			continue
		}
		rel = "/" + strings.ReplaceAll(rel, string(os.PathSeparator), "/")
		entries = append(entries, fileEntry{
			Rel:  rel,
			Size: st.Size(),
			Mod:  float64(st.ModTime().Unix()) + float64(st.ModTime().Nanosecond())/1e9,
		})
	}
	baseline := state == nil || state.LastOKAt == nil
	changed, err := r.diffAgainstSnapshot(ctx, libraryID, base, entries, baseline)
	if err != nil {
		_ = r.touchSourceState(ctx, base, false, err.Error(), false)
		return nil, 0, err
	}
	if err := r.touchSourceState(ctx, base, true, "", false); err != nil {
		_ = r.touchSourceState(ctx, base, false, err.Error(), false)
		return nil, 0, err
	}
	out := make([]string, 0, len(changed))
	for _, rel := range changed {
		out = append(out, joinLocal(base, strings.TrimLeft(rel, "/")))
	}
	return out, len(entries), nil
}

// findNewVideosRemote 对应 _find_new_videos_remote。
func (r *Runner) findNewVideosRemote(ctx context.Context, libraryID, mountID int64, relDir string, exts map[string]bool) ([]string, int, error) {
	if relDir == "" {
		relDir = "/"
	}
	skey := mountURL(mountID, relDir)
	state, err := r.getSourceState(ctx, skey)
	if err != nil {
		return nil, 0, err
	}
	if state != nil && state.LastSnapshotAt != nil {
		if time.Since(*state.LastSnapshotAt) < remoteSnapshotMinInterval {
			return []string{}, 0, nil
		}
	}
	if r.driveChangesActive != nil && r.driveChangesActive() {
		return []string{}, 0, nil
	}
	mount, err := libsrc.LoadMount(ctx, r.pool, mountID)
	if err != nil {
		return nil, 0, err
	}
	if mount == nil {
		return []string{}, 0, nil
	}
	prov := r.chaseProvider(ctx, mount)
	if prov == nil {
		return []string{}, 0, nil
	}
	base := "/" + strings.TrimLeft(relDir, "/")
	walked := r.walkFiles(ctx, prov, base, r.walkDepth, remoteSnapshotMaxEntries, exts)
	entries := make([]fileEntry, 0, len(walked))
	for _, e := range walked {
		entries = append(entries, fileEntry{Rel: e.Rel, Size: e.Size, Mod: e.ModTS})
	}
	baseline := state == nil || state.LastOKAt == nil
	changed, err := r.diffAgainstSnapshot(ctx, libraryID, skey, entries, baseline)
	if err != nil {
		return nil, 0, err
	}
	if err := r.touchSourceState(ctx, skey, true, "", true); err != nil {
		return nil, 0, err
	}
	out := make([]string, 0, len(changed))
	for _, rel := range changed {
		out = append(out, mountURL(mountID, rel))
	}
	return out, len(entries), nil
}
