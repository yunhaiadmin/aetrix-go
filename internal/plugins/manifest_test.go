package plugins

import (
	"encoding/json"
	"strings"
	"testing"
)

func parseRaw(t *testing.T, s string) any {
	t.Helper()
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestParseManifestValid(t *testing.T) {
	m, err := ParseManifest(parseRaw(t, `{
		"id": "example.demo", "name": "演示", "version": "1.2.3",
		"core_api": ">=1.0 <2.0", "runtime": "inprocess",
		"capabilities": ["routes"], "permissions": ["notify:staff"],
		"config_spec": [{"key": "token", "type": "secret"},
		                {"key": "mode", "type": "select", "options": ["a", "b"], "default": "a"}],
		"data_scope": ["demo_table"], "default_enabled": false
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "example.demo" || m.Version != "1.2.3" || m.DefaultEnabled {
		t.Fatalf("manifest = %+v", m)
	}
	if len(m.ConfigSpec) != 2 || m.ConfigSpec[1].Options[1] != "b" {
		t.Fatalf("config spec = %+v", m.ConfigSpec)
	}
}

func TestParseManifestErrors(t *testing.T) {
	cases := map[string]string{
		`{"id": "Bad ID", "version": "1.0.0"}`:                                                                                      "插件 id 非法",
		`{"id": "nodot", "version": "1.0.0"}`:                                                                                       "插件 id 非法",
		`{"id": "a.b", "name": "x", "version": "1.0"}`:                                                                              "版本号须为 x.y.z",
		`{"id": "a.b", "name": "x", "version": "1.0.0", "core_api": ">=1.0 <2.0", "runtime": "wasm"}`:                               "未知 runtime",
		`{"id": "a.b", "name": "x", "version": "1.0.0", "core_api": ">=1.0 <2.0", "capabilities": ["fly"]}`:                         "未知 capability",
		`{"id": "a.b", "name": "x", "version": "1.0.0", "core_api": ">=1.0 <2.0", "config_spec": [{"key": "X", "type": "str"}]}`:    "配置项 key 非法",
		`{"id": "a.b", "name": "x", "version": "1.0.0", "core_api": ">=1.0 <2.0", "config_spec": [{"key": "m", "type": "select"}]}`: "是 select 必须提供 options",
		`{"id": "a.b", "name": "x", "version": "1.0.0", "core_api": ">=1.0 <2.0", "data_scope": ["Bad Table"]}`:                     "data_scope 表名非法",
	}
	for in, want := range cases {
		_, err := ParseManifest(parseRaw(t, in))
		if err == nil {
			t.Fatalf("%s: expected error containing %q", in, want)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error %q does not contain %q", in, err.Error(), want)
		}
	}
	// 非对象
	if _, err := ParseManifest(parseRaw(t, `[1,2]`)); err == nil ||
		!strings.Contains(err.Error(), "manifest 必须是 JSON 对象") {
		t.Fatalf("non-object err = %v", err)
	}
	if _, err := ParseManifest(nil); err == nil ||
		!strings.Contains(err.Error(), "manifest 必须是 JSON 对象") {
		t.Fatalf("nil err = %v", err)
	}
}

func TestCoreAPICompatible(t *testing.T) {
	cases := map[string]bool{
		"":           false, // 空范围 = 不兼容（Python 口径）
		">=1.0 <2.0": true,
		">=1.1 <2.0": true,
		">=1.2":      false, // 当前 1.1
		"==1.1":      true,
		"==1.1.0":    true,
		"<1.1":       false,
		"<=1.1":      true,
		">0.9, <1.2": true,
		"garbage":    false,
		// Python 先按 [\s,]+ 切 token，">=" 单独成 token 匹配失败。
		">= 1.0 <2.0": false,
	}
	for in, want := range cases {
		if got := CoreAPICompatible(in); got != want {
			t.Fatalf("CoreAPICompatible(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestManifestToDictJSONOrder(t *testing.T) {
	m, err := ParseManifest(parseRaw(t, `{"id":"a.b","name":"x","version":"0.1.0","core_api":">=1.0 <2.0"}`))
	if err != nil {
		t.Fatal(err)
	}
	out := m.ToDictJSON()
	// 字段序与键集合对齐 manifest.to_dict
	for _, k := range []string{`"id"`, `"name"`, `"version"`, `"core_api"`, `"runtime"`,
		`"entry"`, `"description"`, `"author"`, `"homepage"`, `"capabilities"`,
		`"permissions"`, `"config_spec"`, `"data_scope"`, `"default_enabled"`} {
		if !strings.Contains(out, k) {
			t.Fatalf("ToDictJSON missing %s: %s", k, out)
		}
	}
	if !strings.HasPrefix(out, `{"id": "a.b", "name": "x"`) {
		t.Fatalf("ToDictJSON head = %s", out[:60])
	}
}
