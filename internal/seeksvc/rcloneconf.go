package seeksvc

// mount_rclone.py 的 rclone.conf 读写面：路径口径、INI 解析
// （configparser RawConfigParser 的主形态）、写盘（tmp+chmod+rename）。

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// MountError 对齐 mount_rclone.MountError（端点转 400 的文案面）。
type MountError struct{ Msg string }

func (e *MountError) Error() string { return e.Msg }

// rcloneConfPath 对齐 mount_rclone 的 CONF_PATH（env
// MOUNT_RCLONE_CONF，现读近似 import 时读）。
func (s *Service) rcloneConfPath() string {
	if v := s.envGet("MOUNT_RCLONE_CONF", ""); v != "" {
		return v
	}
	return "/config/rclone/rclone.conf"
}

// ConfPathForServer 对齐 mount_rclone.conf_path_for_server。
func (s *Service) ConfPathForServer(serverID int64) string {
	base := s.rcloneConfPath()
	if serverID <= 0 {
		return base
	}
	return filepath.Join(filepath.Dir(base), fmt.Sprintf("rclone-%d.conf", serverID))
}

// iniSection 是 INI 的一段（保序键）。
type iniSection struct {
	Name string
	Keys []string
	Vals map[string]string
}

// pyReprStr 复刻 Python repr(str) 的常用形态（单引号、转义
// 反斜杠/单引号/控制符，可打印 Unicode 原样）。
func pyReprStr(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

var rcloneSectionRe = regexp.MustCompile(`^\[([^\]]+)\]\s*(?:[#;].*)?$`)

// parseRcloneConf 对齐 mount_rclone 的 configparser 解析
// （RawConfigParser, strict=False）：段头 [name]（尾随注释可）、
// key = value / key: value、; 与 # 整行注释、键大小写敏感、
// 缩进行为续行。错误文案逐字复刻 configparser 两类：
// MissingSectionHeaderError（段外内容行，立即抛）与
// ParsingError（段内无分隔符行，攒齐再抛）。
func parseRcloneConf(text string) ([]*iniSection, error) {
	var sections []*iniSection
	byName := map[string]*iniSection{}
	var current *iniSection
	lastKey := ""
	type parseErr struct {
		line int
		raw  string
	}
	var parseErrs []parseErr
	rawLines := strings.SplitAfter(text, "\n")
	for i, rawWithNL := range rawLines {
		raw := strings.TrimSuffix(rawWithNL, "\n")
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if current != nil && lastKey != "" && len(raw) > 0 &&
			(raw[0] == ' ' || raw[0] == '\t') {
			continue // 续行：并入上一键的值（内容不外显，忽略）
		}
		if m := rcloneSectionRe.FindStringSubmatch(line); m != nil {
			name := m[1]
			lastKey = ""
			if existing, ok := byName[name]; ok {
				current = existing
				continue
			}
			current = &iniSection{Name: name, Vals: map[string]string{}}
			byName[name] = current
			sections = append(sections, current)
			continue
		}
		if current == nil {
			return nil, &MountError{Msg: fmt.Sprintf(
				"rclone.conf 不是合法的 INI 文本：File contains no section headers.\nfile: '<string>', line: %d\n%s",
				i+1, pyReprStr(rawWithNL))}
		}
		idx := strings.IndexAny(line, "=:")
		key := ""
		if idx >= 0 {
			key = strings.TrimSpace(line[:idx])
		}
		if idx < 0 || key == "" {
			parseErrs = append(parseErrs, parseErr{line: i + 1, raw: rawWithNL})
			continue
		}
		value := strings.TrimSpace(line[idx+1:])
		if _, dup := current.Vals[key]; !dup {
			current.Keys = append(current.Keys, key)
		}
		current.Vals[key] = value
		lastKey = key
	}
	if len(parseErrs) > 0 {
		msg := "rclone.conf 不是合法的 INI 文本：Source contains parsing errors: '<string>'"
		for _, pe := range parseErrs {
			msg += fmt.Sprintf("\n\t[line %2d]: %s", pe.line, pyReprStr(pe.raw))
		}
		return nil, &MountError{Msg: msg}
	}
	return sections, nil
}

// ConfRemoteNames 对齐 mount_rclone.conf_remote_names。
func ConfRemoteNames(text string) ([]string, error) {
	sections, err := parseRcloneConf(text)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(sections))
	for _, sec := range sections {
		out = append(out, sec.Name+":")
	}
	return out, nil
}

// ReadRcloneConf 对齐 mount_rclone.read_rclone_conf（不存在回 ""）。
func ReadRcloneConf(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// WriteRcloneConf 对齐 mount_rclone.write_rclone_conf：校验段与
// type、写 tmp 文件 chmod 600 后 rename，回目标路径。
func WriteRcloneConf(text, target string) (string, error) {
	sections, err := parseRcloneConf(text)
	if err != nil {
		return "", err
	}
	if len(sections) == 0 {
		return "", &MountError{Msg: "rclone.conf 里一个 remote 段都没有——至少要有 ``[名字]`` 加 ``type =...``"}
	}
	for _, sec := range sections {
		if strings.TrimSpace(sec.Vals["type"]) == "" {
			return "", &MountError{Msg: fmt.Sprintf("rclone.conf 的 [%s] 缺 type =...", sec.Name)}
		}
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, target); err != nil {
		return "", err
	}
	return target, nil
}

var _ = strconv.Itoa
