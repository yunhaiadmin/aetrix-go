package plugins

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// 本文件移植 cedar backend/plugins/manifest.py：插件 manifest 的
// 解析与校验（宿主与插件之间的静态契约）。错误文案逐字对齐 Python。

// CoreAPIVersion 是宿主 core_api 契约版本（manifest 的 core_api
// 兼容范围按它判定）。
const CoreAPIVersion = "1.1"

// OfficialPrefix 官方插件 id 前缀（签名状态判定不在本文件）。
const OfficialPrefix = "aetrix."

var capabilitiesSet = map[string]bool{
	"routes": true, "events": true, "metadata": true, "tasks": true,
}

var runtimesSet = map[string]bool{"inprocess": true, "subprocess": true}

var configFieldTypes = map[string]bool{
	"str": true, "secret": true, "int": true, "bool": true, "select": true,
}

var (
	pluginIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(\.[a-z0-9][a-z0-9_-]*)+$`)
	versionRe   = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	configKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	coreTokRe   = regexp.MustCompile(`^(>=|<=|==|>|<)\s*(\d+(?:\.\d+){0,3})$`)
)

// ManifestError 是 manifest 校验失败（文案直接回给管理端）。
type ManifestError struct{ Msg string }

func (e *ManifestError) Error() string { return e.Msg }

// ConfigField 是 config_spec 的一条。
type ConfigField struct {
	Key        string
	Type       string
	Label      string
	Default    any
	HasDefault bool
	Help       string
	Options    []string // 仅 select（已 str 化）
	Raw        map[string]any
}

// Manifest 是校验后的插件清单。
type Manifest struct {
	ID             string
	Name           string
	Version        string
	CoreAPI        string
	Runtime        string
	Entry          string
	Description    string
	Author         string
	Homepage       string
	Capabilities   []string
	Permissions    []string
	ConfigSpec     []ConfigField
	DataScope      []string
	DefaultEnabled bool
	Raw            map[string]any
}

// verTuple 对齐 Python 的版本元组（点分整数，长度不限）。
// verTuple 对齐 Python _version_tuple：跳过空段、补零到 3 段、
// 截断到 3 段。
func verTuple(v string) []int {
	out := make([]int, 0, 3)
	for _, p := range strings.Split(v, ".") {
		if p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return []int{0, 0, 0}
		}
		out = append(out, n)
	}
	for len(out) < 3 {
		out = append(out, 0)
	}
	return out[:3]
}

// compareVerTuple 按 Python 元组比较（短的在前缀相等时更小）。
func compareVerTuple(a, b []int) int {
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

// CoreAPICompatible 对齐 manifest.core_api_compatible：范围串为空
// 不兼容；token 须全部成立。
func CoreAPICompatible(rangeStr string) bool {
	rangeStr = strings.TrimSpace(rangeStr)
	if rangeStr == "" {
		return false
	}
	current := verTuple(CoreAPIVersion)
	tokens := strings.FieldsFunc(rangeStr, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == ',' || r == '\r'
	})
	if len(tokens) == 0 {
		return false
	}
	// Python 用 re.split(r"[\s,]+")：连续分隔符不产生空 token；
	// FieldsFunc 同口径。但 token 内的运算符与版本之间可有空格
	// （">= 1.0"）——那是两个 token，Python 会判定不兼容；保持
	// FieldsFunc 口径即与之一致。
	for _, tok := range tokens {
		m := coreTokRe.FindStringSubmatch(tok)
		if m == nil {
			return false
		}
		cmp := compareVerTuple(current, verTuple(m[2]))
		var ok bool
		switch m[1] {
		case ">=":
			ok = cmp >= 0
		case "<=":
			ok = cmp <= 0
		case "==":
			ok = cmp == 0
		case ">":
			ok = cmp > 0
		case "<":
			ok = cmp < 0
		}
		if !ok {
			return false
		}
	}
	return true
}

func strOr(v any, def string) string {
	if v == nil {
		return def
	}
	return PyStr(v)
}

// strOrFalsy 对齐 Python 的 str(v or def)：v 为假值时取 def。
func strOrFalsy(v any, def string) string {
	if !PyTruthy(v) {
		return def
	}
	return PyStr(v)
}

func listOrEmpty(v any) []any {
	if arr, ok := v.([]any); ok {
		return arr
	}
	return nil
}

// ParseManifest 对齐 manifest.parse_manifest：校验并收敛为 Manifest。
func ParseManifest(raw any) (*Manifest, error) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, &ManifestError{Msg: "manifest 必须是 JSON 对象"}
	}
	m := &Manifest{Raw: obj}

	idVal, _ := obj["id"].(string)
	if idVal == "" {
		// Python: raw.get("id") 须为 str 且非空；非 str 也走这一条。
		return nil, &ManifestError{Msg: "manifest 缺少插件 id"}
	}
	if !pluginIDRe.MatchString(idVal) {
		return nil, &ManifestError{Msg: fmt.Sprintf("插件 id 非法（须反向域名风格）：%s", idVal)}
	}
	m.ID = idVal

	name := strOrFalsy(obj["name"], "")
	if name == "" {
		return nil, &ManifestError{Msg: "manifest 缺少插件名 name"}
	}
	m.Name = name

	version := strOrFalsy(obj["version"], "")
	if version == "" {
		return nil, &ManifestError{Msg: "manifest 缺少版本号 version"}
	}
	if !versionRe.MatchString(version) {
		return nil, &ManifestError{Msg: fmt.Sprintf("版本号须为 x.y.z：%s", version)}
	}
	m.Version = version

	coreAPI := strOrFalsy(obj["core_api"], "")
	m.CoreAPI = coreAPI
	if !CoreAPICompatible(coreAPI) {
		shown := coreAPI
		if shown == "" {
			shown = "（未声明）"
		}
		return nil, &ManifestError{Msg: fmt.Sprintf("插件要求的 core_api 不兼容当前宿主 %s：%s", CoreAPIVersion, shown)}
	}

	runtime := strOrFalsy(obj["runtime"], "inprocess")
	if !runtimesSet[runtime] {
		return nil, &ManifestError{Msg: fmt.Sprintf("未知 runtime：%s", runtime)}
	}
	m.Runtime = runtime

	m.Entry = strOrFalsy(obj["entry"], "plugin")
	m.Description = strOrFalsy(obj["description"], "")
	m.Author = strOrFalsy(obj["author"], "")
	m.Homepage = strOrFalsy(obj["homepage"], "")

	capsRaw := obj["capabilities"]
	if capsRaw != nil {
		arr, isList := capsRaw.([]any)
		if !isList {
			return nil, &ManifestError{Msg: "capabilities 必须是数组"}
		}
		for _, c := range arr {
			cs := PyStr(c)
			if !capabilitiesSet[cs] {
				return nil, &ManifestError{Msg: fmt.Sprintf("未知 capability：%s", cs)}
			}
			m.Capabilities = append(m.Capabilities, cs)
		}
	}
	if m.Capabilities == nil {
		m.Capabilities = []string{}
	}

	permsRaw := obj["permissions"]
	if permsRaw != nil {
		arr, isList := permsRaw.([]any)
		if !isList {
			return nil, &ManifestError{Msg: "permissions 必须是数组"}
		}
		for _, p := range arr {
			m.Permissions = append(m.Permissions, PyStr(p))
		}
	}
	if m.Permissions == nil {
		m.Permissions = []string{}
	}

	specRaw := obj["config_spec"]
	if specRaw != nil {
		arr, isList := specRaw.([]any)
		if !isList {
			return nil, &ManifestError{Msg: "config_spec 必须是数组"}
		}
		seen := map[string]bool{}
		for _, item := range arr {
			itemObj, isObj := item.(map[string]any)
			if !isObj {
				return nil, &ManifestError{Msg: "config_spec 项必须是对象"}
			}
			key := strOrFalsy(itemObj["key"], "")
			if !configKeyRe.MatchString(key) {
				return nil, &ManifestError{Msg: fmt.Sprintf("配置项 key 非法：%s", key)}
			}
			if seen[key] {
				return nil, &ManifestError{Msg: fmt.Sprintf("配置项 key 重复：%s", key)}
			}
			seen[key] = true
			ftype := strOrFalsy(itemObj["type"], "str")
			if !configFieldTypes[ftype] {
				return nil, &ManifestError{Msg: fmt.Sprintf("配置项 %s 的 type 非法：%s", key, ftype)}
			}
			f := ConfigField{
				Key:   key,
				Type:  ftype,
				Label: strOrFalsy(itemObj["label"], key),
				Help:  strOrFalsy(itemObj["help"], ""),
				Raw:   itemObj,
			}
			if dv, exists := itemObj["default"]; exists {
				f.Default = dv
				f.HasDefault = true
			}
			if ftype == "select" {
				opts := listOrEmpty(itemObj["options"])
				if len(opts) == 0 {
					return nil, &ManifestError{Msg: fmt.Sprintf("配置项 %s 是 select 必须提供 options", key)}
				}
				for _, o := range opts {
					f.Options = append(f.Options, PyStr(o))
				}
			}
			m.ConfigSpec = append(m.ConfigSpec, f)
		}
	}
	if m.ConfigSpec == nil {
		m.ConfigSpec = []ConfigField{}
	}

	scopeRaw := obj["data_scope"]
	if scopeRaw != nil {
		arr, isList := scopeRaw.([]any)
		if !isList {
			return nil, &ManifestError{Msg: "data_scope 必须是数组"}
		}
		seen := map[string]bool{}
		for _, t := range arr {
			ts := PyStr(t)
			if !configKeyRe.MatchString(ts) {
				return nil, &ManifestError{Msg: fmt.Sprintf("data_scope 表名非法：%s", ts)}
			}
			if seen[ts] {
				return nil, &ManifestError{Msg: fmt.Sprintf("data_scope 表名重复：%s", ts)}
			}
			seen[ts] = true
			m.DataScope = append(m.DataScope, ts)
		}
	}
	if m.DataScope == nil {
		m.DataScope = []string{}
	}

	if dv, exists := obj["default_enabled"]; exists {
		m.DefaultEnabled = PyTruthy(dv)
	} else {
		m.DefaultEnabled = true
	}
	return m, nil
}

// ToDict 对齐 manifest.to_dict 的字段序与归一化（install 落库
// manifest_json 用；键序按 Python dict 字面序）。
func (m *Manifest) ToDictJSON() string {
	var b strings.Builder
	b.WriteString("{")
	first := true
	put := func(key string, valJSON string) {
		if !first {
			b.WriteString(", ")
		}
		first = false
		b.WriteString(DumpJSON(key))
		b.WriteString(": ")
		b.WriteString(valJSON)
	}
	put("id", DumpJSON(m.ID))
	put("name", DumpJSON(m.Name))
	put("version", DumpJSON(m.Version))
	put("core_api", DumpJSON(m.CoreAPI))
	put("runtime", DumpJSON(m.Runtime))
	put("entry", DumpJSON(m.Entry))
	put("description", DumpJSON(m.Description))
	put("author", DumpJSON(m.Author))
	put("homepage", DumpJSON(m.Homepage))
	put("capabilities", DumpJSON(strListAny(m.Capabilities)))
	put("permissions", DumpJSON(strListAny(m.Permissions)))
	// config_spec：dict(item) 拷贝后写回归一化的 options（select）。
	specParts := make([]string, 0, len(m.ConfigSpec))
	for _, f := range m.ConfigSpec {
		item := map[string]any{}
		for k, v := range f.Raw {
			item[k] = v
		}
		if f.Type == "select" {
			item["options"] = strListAny(f.Options)
		}
		specParts = append(specParts, DumpJSON(item))
	}
	put("config_spec", "["+strings.Join(specParts, ", ")+"]")
	put("data_scope", DumpJSON(strListAny(m.DataScope)))
	if m.DefaultEnabled {
		put("default_enabled", "true")
	} else {
		put("default_enabled", "false")
	}
	b.WriteString("}")
	return b.String()
}

func strListAny(in []string) []any {
	out := make([]any, 0, len(in))
	for _, s := range in {
		out = append(out, s)
	}
	return out
}
