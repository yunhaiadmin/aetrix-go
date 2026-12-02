package bizcfg

import (
	"encoding/json"
	"fmt"
	"strings"
)

// 本文件是 config_schema.py 里 json_drawer / json_landing 两种归一
// 类型的 Go 移植（第 6 步 S5b）：coerce_site_drawer_config、
// coerce_landing_content 与 LANDING_DEFAULT_CONTENT。strict=true
// 是保存侧（任一结构问题抛 ValueError，文案逐字对齐）；
// strict=false 是读侧（整体坏掉回 nil、单字段回落默认）。
//
// 结构用 Obj（保序对象）承载：Python dict 的插入序即
// json.dumps 的输出序，对拍与存量比对都依赖这个顺序。

// Obj 是保序 JSON 对象（键序 = 构造序）。
type Obj struct {
	Keys []string
	Vals map[string]any
}

func NewObj() *Obj { return &Obj{Vals: map[string]any{}} }

func (o *Obj) Set(k string, v any) *Obj {
	if _, ok := o.Vals[k]; !ok {
		o.Keys = append(o.Keys, k)
	}
	o.Vals[k] = v
	return o
}

// Get 取键值（缺失回 nil），对齐 Python dict.get。
func (o *Obj) Get(k string) any {
	if o == nil {
		return nil
	}
	return o.Vals[k]
}

func asObj(v any) (*Obj, bool) {
	o, ok := v.(*Obj)
	return o, ok
}

// Dump 输出 Python json.dumps(ensure_ascii=False) 形态（默认
// 分隔符 ", " 与 ": "）。
func (o *Obj) Dump() string {
	var b strings.Builder
	dumpJSONValue(&b, o)
	return b.String()
}

func dumpJSONValue(b *strings.Builder, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case *Obj:
		b.WriteString("{")
		for i, k := range t.Keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(dumpPyStr(k))
			b.WriteString(": ")
			dumpJSONValue(b, t.Vals[k])
		}
		b.WriteString("}")
	case []any:
		b.WriteString("[")
		for i, x := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			dumpJSONValue(b, x)
		}
		b.WriteString("]")
	case string:
		b.WriteString(dumpPyStr(t))
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case float64:
		b.WriteString(pyFloatStr(t))
	case int64:
		fmt.Fprintf(b, "%d", t)
	case int:
		fmt.Fprintf(b, "%d", t)
	default:
		b.WriteString(dumpPyStr(fmt.Sprint(t)))
	}
}

// ParseOrderedJSON 把 JSON 文本解析为保序结构（对象 → *Obj、
// 数组 → []any、整数 → int64、浮点 → float64）。
func ParseOrderedJSON(raw string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	return parseOrderedValue(dec)
}

func parseOrderedValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := NewObj()
			for dec.More() {
				ktok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := ktok.(string)
				v, err := parseOrderedValue(dec)
				if err != nil {
					return nil, err
				}
				o.Set(key, v)
			}
			_, err := dec.Token()
			return o, err
		case '[':
			out := []any{}
			for dec.More() {
				v, err := parseOrderedValue(dec)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			_, err := dec.Token()
			return out, err
		}
		return nil, fmt.Errorf("unexpected delim %v", t)
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i, nil
		}
		f, _ := t.Float64()
		return f, nil
	default:
		return tok, nil
	}
}

// deepCopyObj 深拷贝保序结构（对齐 copy.deepcopy 的默认值语义）。
func deepCopyObj(v any) any {
	switch t := v.(type) {
	case *Obj:
		o := NewObj()
		for _, k := range t.Keys {
			o.Set(k, deepCopyObj(t.Vals[k]))
		}
		return o
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = deepCopyObj(x)
		}
		return out
	}
	return v
}

// ----------------------------------------------------------------
// site_drawer（config_schema.coerce_site_drawer_config）
// ----------------------------------------------------------------

var SiteDrawerIcons = []string{
	"home", "tag", "book", "bell", "users", "bot", "message", "send",
	"globe", "login",
}

const (
	siteDrawerMaxItems      = 12
	siteDrawerDefaultTitle  = "社区渠道"
	siteDrawerNavIconFB     = "home"
	siteDrawerChannelIconFB = "message"
)

func siteDrawerIconOK(s string) bool {
	for _, x := range SiteDrawerIcons {
		if x == s {
			return true
		}
	}
	return false
}

// SiteDrawerURLOK 对齐 config_schema.site_drawer_url_ok。
func SiteDrawerURLOK(url string, allowInternal bool) bool {
	if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
		return true
	}
	if !allowInternal {
		return false
	}
	return strings.HasPrefix(url, "/") && !strings.HasPrefix(url, "//") &&
		!strings.Contains(url, "\\") &&
		!strings.ContainsAny(url, " \t\n\r\v\f")
}

func drawerBool(v any, def bool) bool {
	switch t := v.(type) {
	case bool:
		return t
	case int64:
		// Python isinstance(int) 分支：JSON 浮点（1.0）不算 int，
		// 落 default——与 _drawer_bool 一致。
		if t == 0 {
			return false
		}
		if t == 1 {
			return true
		}
	case string:
		s := strings.ToLower(strings.TrimSpace(t))
		if boolTrueWords[s] {
			return true
		}
		if boolFalseWords[s] {
			return false
		}
	}
	return def
}

func drawerText(v any, limit int) string {
	if v == nil {
		return ""
	}
	s := strings.TrimSpace(pyStr(v))
	r := []rune(s)
	if len(r) > limit {
		r = r[:limit]
	}
	return string(r)
}

func drawerItems(raw any, strict bool, field string) ([]any, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("site_drawer_config.%s 必须是数组", field)}
		}
		return nil, nil
	}
	if len(list) > siteDrawerMaxItems {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("site_drawer_config.%s 最多 %d 条", field, siteDrawerMaxItems)}
		}
		list = list[:siteDrawerMaxItems]
	}
	return list, nil
}

func drawerLinkItem(item any, strict bool, field, labelField, iconFallback string, allowInternal bool) (*Obj, error) {
	m, ok := asObj(item)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("site_drawer_config.%s 每条必须是对象", field)}
		}
		return nil, nil
	}
	label := drawerText(m.Get(labelField), 40)
	if label == "" {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("site_drawer_config.%s 的%s不能为空", field, labelField)}
		}
		return nil, nil
	}
	url := drawerText(m.Get("url"), 500)
	if url != "" && !SiteDrawerURLOK(url, allowInternal) {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("site_drawer_config.%s「%s」的链接不合法（只接受 http(s):// 或站内 / 路径）", field, label)}
		}
		// 读侧保留条目与原文（下发侧再滤）。
	}
	icon := drawerText(m.Get("icon"), 20)
	if !siteDrawerIconOK(icon) {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("site_drawer_config.%s「%s」的图标必须是 %s 之一", field, label, pyTupleStr(SiteDrawerIcons))}
		}
		icon = iconFallback
	}
	out := NewObj()
	out.Set("icon", icon)
	out.Set(labelField, label)
	out.Set("url", url)
	out.Set("enabled", drawerBool(m.Get("enabled"), true))
	if field == "nav_items" {
		out.Set("external", drawerBool(m.Get("external"), false))
	} else {
		out.Set("subtitle", drawerText(m.Get("subtitle"), 80))
	}
	return out, nil
}

// CoerceSiteDrawer 对齐 coerce_site_drawer_config：value 可为
// JSON 文本或已解析的保序结构；strict 时坏结构抛 ValueError；
// 非 strict 整体坏掉回 (nil, nil)。
func CoerceSiteDrawer(value any, strict bool) (*Obj, error) {
	if s, ok := value.(string); ok {
		v, err := ParseOrderedJSON(s)
		if err != nil {
			if strict {
				return nil, &ValueError{Msg: "site_drawer_config 必须是合法的 JSON"}
			}
			return nil, nil
		}
		value = v
	}
	m, ok := asObj(value)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: "site_drawer_config 必须是对象"}
		}
		return nil, nil
	}
	navRaw, err := drawerItems(m.Get("nav_items"), strict, "nav_items")
	if err != nil {
		return nil, err
	}
	nav := []any{}
	for _, item := range navRaw {
		c, err := drawerLinkItem(item, strict, "nav_items", "label", siteDrawerNavIconFB, true)
		if err != nil {
			return nil, err
		}
		if c != nil {
			o := NewObj()
			o.Set("icon", c.Get("icon"))
			o.Set("label", c.Get("label"))
			o.Set("url", c.Get("url"))
			o.Set("external", c.Get("external"))
			o.Set("enabled", c.Get("enabled"))
			nav = append(nav, o)
		}
	}
	chRaw, err := drawerItems(m.Get("channels"), strict, "channels")
	if err != nil {
		return nil, err
	}
	channels := []any{}
	for _, item := range chRaw {
		c, err := drawerLinkItem(item, strict, "channels", "title", siteDrawerChannelIconFB, false)
		if err != nil {
			return nil, err
		}
		if c != nil {
			o := NewObj()
			o.Set("icon", c.Get("icon"))
			o.Set("title", c.Get("title"))
			o.Set("subtitle", c.Get("subtitle"))
			o.Set("url", c.Get("url"))
			o.Set("enabled", c.Get("enabled"))
			channels = append(channels, o)
		}
	}
	var channelsTitle string
	if m.Get("channels_title") == nil {
		channelsTitle = siteDrawerDefaultTitle
	} else {
		channelsTitle = drawerText(m.Get("channels_title"), 20)
	}
	rawCTA := m.Get("cta")
	if rawCTA == nil {
		rawCTA = NewObj()
	}
	ctaMap, ok := asObj(rawCTA)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: "site_drawer_config.cta 必须是对象"}
		}
		ctaMap = NewObj()
	}
	ctaURL := drawerText(ctaMap.Get("url"), 500)
	if ctaURL != "" && !SiteDrawerURLOK(ctaURL, true) {
		if strict {
			return nil, &ValueError{Msg: "site_drawer_config.cta 的链接不合法（只接受 http(s):// 或站内 / 路径，留空 = 内置入口）"}
		}
		ctaURL = ""
	}
	ctaLabel := drawerText(ctaMap.Get("label"), 40)
	if ctaLabel == "" {
		ctaLabel = "进入后台"
	}
	cta := NewObj()
	cta.Set("label", ctaLabel)
	cta.Set("url", ctaURL)
	cta.Set("enabled", drawerBool(ctaMap.Get("enabled"), true))

	out := NewObj()
	out.Set("nav_items", nav)
	out.Set("channels_title", channelsTitle)
	out.Set("channels", channels)
	out.Set("cta", cta)
	return out, nil
}

// NormalizeSiteDrawer 对齐 normalize_site_drawer_config（保存侧）。
func NormalizeSiteDrawer(value any) (*string, error) {
	coerced, err := CoerceSiteDrawer(value, true)
	if err != nil {
		return nil, err
	}
	s := coerced.Dump()
	return &s, nil
}
