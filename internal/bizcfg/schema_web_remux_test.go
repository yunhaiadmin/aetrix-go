package bizcfg

import "testing"

// Phase 0 web_remux 灰度开关：schema 家族登记 + bool 归一化（默认
// false 语义由读口缺省值兜底；非法值必须报错不得静默落库）+ env 接管映射。
func TestWebRemuxSchemaAndEnvSwitch(t *testing.T) {
	spec, ok := Schemas["web_remux"]["web_remux_enabled"]
	if !ok || spec.Kind != "bool" {
		t.Fatalf("Schemas[web_remux][web_remux_enabled] = %+v, ok=%v; want bool spec", spec, ok)
	}
	on, err := Normalize("web_remux_enabled", spec, true, "word")
	if err != nil || on == nil || *on != "true" {
		t.Fatalf("Normalize(true) = %v, %v; want true", on, err)
	}
	off, err := Normalize("web_remux_enabled", spec, false, "word")
	if err != nil || off == nil || *off != "false" {
		t.Fatalf("Normalize(false) = %v, %v; want false", off, err)
	}
	if _, err := Normalize("web_remux_enabled", spec, "banana", "word"); err == nil {
		t.Fatal("Normalize(banana) must fail")
	}

	t.Setenv("WEB_REMUX_ENABLED", "true")
	if v, ok := SwitchEnvValue("web_remux_enabled"); !ok || v != "true" {
		t.Fatalf("SwitchEnvValue(web_remux_enabled) = %q, %v; want true,true", v, ok)
	}
	t.Setenv("WEB_REMUX_ENABLED", "   ")
	if _, ok := SwitchEnvValue("web_remux_enabled"); ok {
		t.Fatal("blank env must not override")
	}
}
