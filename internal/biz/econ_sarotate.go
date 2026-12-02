package biz

import (
	"crypto/rand"
	"encoding/json"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// 本文件是管理端 SA 轮换（playback_tune.ensure_sa_rotation 与
// admin.py 的 POST /api/admin/gdrive/sa-rotate）。轮换是文件
// 系统操作：读状态 → 随机步长推进 → 改写 rclone.conf 中带
// service_account_* 的节（configparser 语义：整文件规范化重写）。

var saRotateMu sync.Mutex

type saRotateResult struct {
	Changed      bool
	NeedsRemount bool
	Mode         string
	Warning      *string
	SAFile       *string
}

func saJSONFiles(saDir string) []string {
	entries, err := os.ReadDir(saDir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, filepath.Join(saDir, e.Name()))
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		sub := filepath.Join(saDir, "sa")
		if info, err := os.Stat(sub); err == nil && info.IsDir() {
			subEntries, err := os.ReadDir(sub)
			if err == nil {
				for _, e := range subEntries {
					if e.Type().IsRegular() &&
						strings.HasSuffix(e.Name(), ".json") {
						files = append(files, filepath.Join(sub, e.Name()))
					}
				}
				sort.Strings(files)
			}
		}
	}
	return files
}

func nextSAIndex(saFiles []string, statePath string) int {
	n := len(saFiles)
	if n < 1 {
		n = 1
	}
	idx := 0
	if data, err := os.ReadFile(statePath); err == nil {
		var state struct {
			Index *int64 `json:"index"`
		}
		if err := json.Unmarshal(data, &state); err == nil &&
			state.Index != nil {
			idx = int(*state.Index)
		}
	}
	idx = ((idx % n) + n) % n
	step := 1
	if n > 1 {
		if v, err := rand.Int(rand.Reader, big.NewInt(int64(n))); err == nil {
			step = 1 + int(v.Int64())
		}
	}
	state := struct {
		Index int    `json:"index"`
		File  string `json:"file"`
	}{Index: idx + step, File: filepath.Base(saFiles[idx])}
	if data, err := json.Marshal(state); err == nil {
		// Python json.dumps 用 ", " / ": " 分隔，补齐空格形态。
		text := strings.ReplaceAll(string(data), "\":", "\": ")
		text = strings.ReplaceAll(text, ",\"", ", \"")
		_ = os.WriteFile(statePath, []byte(text), 0o644)
	}
	return idx
}

// iniSection 是 configparser 的一节（键小写、保序）。
type iniSection struct {
	name string
	keys []string
	vals map[string]*string
}

func (sec *iniSection) has(key string) bool {
	_, ok := sec.vals[key]
	return ok
}

func (sec *iniSection) get(key string) *string {
	return sec.vals[key]
}

func (sec *iniSection) set(key, value string) {
	if _, ok := sec.vals[key]; !ok {
		sec.keys = append(sec.keys, key)
	}
	v := value
	sec.vals[key] = &v
}

func (sec *iniSection) remove(key string) {
	if _, ok := sec.vals[key]; !ok {
		return
	}
	delete(sec.vals, key)
	for i, k := range sec.keys {
		if k == key {
			sec.keys = append(sec.keys[:i], sec.keys[i+1:]...)
			break
		}
	}
}

// parseINI 按 configparser 的常用语义解析（= 或 : 分隔、键
// 小写、注释行与空行丢弃、续行并入上一值）。
func parseINI(content string) []*iniSection {
	sections := []*iniSection{}
	var cur *iniSection
	var lastKey string
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") ||
			strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			name := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			cur = &iniSection{name: name, vals: map[string]*string{}}
			sections = append(sections, cur)
			lastKey = ""
			continue
		}
		if cur == nil {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && lastKey != "" {
			// 续行：并入上一值（configparser 以换行拼接）
			prev := cur.vals[lastKey]
			if prev != nil {
				joined := *prev + "\n" + trimmed
				cur.vals[lastKey] = &joined
			}
			continue
		}
		eq := strings.IndexAny(line, "=:")
		if eq < 0 {
			cur.set(strings.ToLower(trimmed), "")
			lastKey = strings.ToLower(trimmed)
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:eq]))
		value := strings.TrimSpace(line[eq+1:])
		v := value
		if _, ok := cur.vals[key]; !ok {
			cur.keys = append(cur.keys, key)
		}
		cur.vals[key] = &v
		lastKey = key
	}
	return sections
}

// writeINI 按 configparser.write 的形态输出：[节]\n键 = 值\n，
// 节间与文件尾各一空行。
func writeINI(sections []*iniSection) string {
	var b strings.Builder
	for _, sec := range sections {
		b.WriteString("[" + sec.name + "]\n")
		for _, key := range sec.keys {
			v := sec.vals[key]
			if v == nil {
				b.WriteString(key + "\n")
			} else {
				b.WriteString(key + " = " + *v + "\n")
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// ensureSARotation 对齐 playback_tune.ensure_sa_rotation。
func ensureSARotation(confPath, saDir string) saRotateResult {
	saRotateMu.Lock()
	defer saRotateMu.Unlock()
	result := saRotateResult{Mode: "none"}
	confInfo, err := os.Stat(confPath)
	if err != nil || !confInfo.Mode().IsRegular() {
		w := "rclone 配置不存在：" + confPath
		result.Warning = &w
		return result
	}
	saFiles := saJSONFiles(saDir)
	if len(saFiles) == 0 {
		w := "SA 目录为空或不存在：" + saDir + "，未启用轮换"
		result.Warning = &w
		return result
	}
	statePath := filepath.Join(filepath.Dir(confPath),
		".sa_rotation.json")
	idx := nextSAIndex(saFiles, statePath)
	want, err := filepath.EvalSymlinks(saFiles[idx])
	if err != nil {
		want, _ = filepath.Abs(saFiles[idx])
	}
	result.SAFile = &want
	if len(saFiles) >= 2 {
		result.Mode = "rotated"
	} else {
		result.Mode = "single"
	}
	content, err := os.ReadFile(confPath)
	if err != nil {
		return result
	}
	sections := parseINI(string(content))
	changed := false
	for _, sec := range sections {
		hasSingle := sec.has("service_account_file")
		hasDir := sec.has("service_account_file_path")
		if !hasSingle && !hasDir {
			continue
		}
		if hasDir {
			sec.remove("service_account_file_path")
			changed = true
			w := "已清理废弃的 service_account_file_path" +
				"（rclone 已移除内核目录轮换），改用应用层轮换"
			result.Warning = &w
		}
		if !hasSingle || strPtrVal(sec.get("service_account_file")) != want {
			sec.set("service_account_file", want)
			changed = true
		}
	}
	if changed {
		_ = os.WriteFile(confPath, []byte(writeINI(sections)), 0o644)
	}
	result.Changed = changed
	result.NeedsRemount = changed
	return result
}

// hAdminSARotate POST /api/admin/gdrive/sa-rotate
func (s *Server) hAdminSARotate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	saDir := os.Getenv("RCLONE_SA_DIR")
	if saDir == "" {
		saDir = "/sa-accounts"
	}
	if _, err := os.Stat(saDir); err != nil {
		writeDetail(w, http.StatusNotFound, "SA 目录不存在")
		return
	}
	confPath := os.Getenv("MOUNT_RCLONE_CONF")
	if confPath == "" {
		confPath = "/config/rclone/rclone.conf"
	}
	result := ensureSARotation(confPath, saDir)
	zero := int64(0)
	var saFileAny any
	if result.SAFile != nil {
		saFileAny = *result.SAFile
	}
	s.auditSync(ctx, admin.ID, "gdrive_sa_rotate", "gdrive_sa", &zero,
		map[string]any{"sa_file": saFileAny}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	out.Set("sa_file", saFileAny)
	out.Set("mode", result.Mode)
	out.Set("needs_remount", result.NeedsRemount)
	hint := ""
	if result.NeedsRemount {
		hint = "已改写 rclone.conf，但正在运行的 rclone 仍在用旧账号：需在宿主机重新挂载" +
			"（重跑 scripts/rclone_vfs_mount.sh）或重启 rclone 控制面" +
			"（scripts/restart_rclone_rcd.sh）后才生效。"
	}
	out.Set("remount_hint", hint)
	writeJSON(w, http.StatusOK, out)
}
