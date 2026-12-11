package envx

import "testing"

// 批 13a 逐变体语义钉死：夹缺省 vs 不夹缺省、hi<=0 无上限、
// 特殊回落、Flag 各口径——合一前 57+20 个副本的差异全在此表。
func TestIntVariants(t *testing.T) {
	cases := []struct {
		name string
		got  int
		want int
	}{
		{"Int empty def unclamped", Int("", 5, 10, 20), 5},
		{"Int bad def unclamped", Int("x", 5, 10, 20), 5},
		{"Int lo", Int("1", 5, 10, 20), 10},
		{"Int hi", Int("99", 5, 10, 20), 20},
		{"Int trim", Int(" 15 ", 5, 10, 20), 15},
		{"ClampDef empty def clamped", IntClampDef("", 5, 10, 20), 10},
		{"ClampDef bad def clamped hi", IntClampDef("x", 99, 10, 20), 20},
		{"ClampDef hi0 no cap", IntClampDef("999", 5, 1, 0), 999},
		{"ClampDef hi neg no cap", IntClampDef("999", 5, 1, -1), 999},
		{"MinClampDef def clamped", IntMinClampDef("", 1, 10), 10},
		{"Plain neg", IntPlain("-3", 5), -3},
		{"Plain bad", IntPlain("1.5", 5), 5},
		{"Py both zero no clamp", IntPy("-99", 5, 0, 0), -99},
		{"Py clamp", IntPy("99", 5, 1, 10), 10},
		{"Py def unclamped", IntPy("", 99, 1, 10), 99},
		{"Loose underscore", IntLoose("1_000", 5), 1000},
		{"Loose bad underscore", IntLoose("_100", 5), 100},
		{"Positive zero", IntPositive("0", 5), 5},
		{"Positive neg", IntPositive("-1", 5), 5},
		{"Positive ok", IntPositive(" 7 ", 5), 7},
		{"Strict plus", IntStrictGetenv(func(string) string { return "+12" }, "K", 5), 12},
		{"Strict underscore bad", IntStrictGetenv(func(string) string { return "1_0" }, "K", 5), 5},
		{"Strict nil getenv", IntStrictGetenv(nil, "K", 5), 5},
		{"PlainGetenv nil", IntPlainGetenv(nil, "K", 5), 5},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

func TestInt64FloatVariants(t *testing.T) {
	if got := Int64("", 5, 10, 20); got != 5 {
		t.Errorf("Int64 def unclamped = %d", got)
	}
	if got := Int64Min("1", 5, 10); got != 10 {
		t.Errorf("Int64Min = %d", got)
	}
	if got := Int64Min("", 1, 10); got != 1 {
		t.Errorf("Int64Min def unclamped = %d", got)
	}
	if got := Int64MinClampDef("", 1, 10); got != 10 {
		t.Errorf("Int64MinClampDef = %d", got)
	}
	if got := Int64FloatFallback("1.9", 5); got != 1 {
		t.Errorf("FloatFallback trunc = %d", got)
	}
	if got := Int64FloatFallback("x", 5); got != 5 {
		t.Errorf("FloatFallback bad = %d", got)
	}
	if got := FloatMin("", 0.5, 1); got != 0.5 {
		t.Errorf("FloatMin def unclamped = %v", got)
	}
	if got := FloatMinClampDef("", 0.5, 1); got != 1 {
		t.Errorf("FloatMinClampDef = %v", got)
	}
	if got := FloatRange("99", 5, 1, 10); got != 10 {
		t.Errorf("FloatRange = %v", got)
	}
	if got := FloatRangeClampDef("999", 5, 1, 0); got != 999 {
		t.Errorf("FloatRangeClampDef hi0 = %v", got)
	}
	if got := Float(" 1.5 ", 5); got != 1.5 {
		t.Errorf("Float = %v", got)
	}
	if got := Str("  x ", "d"); got != "x" {
		t.Errorf("Str = %q", got)
	}
	if got := Str("  ", "d"); got != "d" {
		t.Errorf("Str empty = %q", got)
	}
}

func TestFlagVariants(t *testing.T) {
	cases := []struct {
		name string
		got  bool
		want bool
	}{
		{"Flag empty def", Flag("", true), true},
		{"Flag off", Flag(" OFF ", true), false},
		{"Flag unknown on", Flag("whatever", false), true},
		{"Strict unknown def", FlagStrict("whatever", true), true},
		{"Strict yes", FlagStrict("yes", false), true},
		{"Strict empty def", FlagStrict("", false), false},
		{"TruthyOnly unknown off", FlagTruthyOnly("whatever", true), false},
		{"TruthyOnly empty def", FlagTruthyOnly("", true), true},
		{"DefaultStr empty def empty on", FlagDefaultStr("", ""), true},
		{"DefaultStr def off", FlagDefaultStr("", "off"), false},
		{"Present empty off", FlagPresent("", true, true), false},
		{"Present absent def", FlagPresent("", false, true), true},
		{"OffSet hit", FlagOffSet(func(string) string { return "No" }, "K", "1", "no"), false},
		{"OffSet nil getenv def", FlagOffSet(nil, "K", "0", "0"), false},
		{"ZeroOnly space not zero", FlagZeroOnly(" 0", false), true},
		{"ZeroOnly false word on", FlagZeroOnly("false", false), true},
		{"ZeroOnly empty def", FlagZeroOnly("", true), true},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if got := TermList(`["a","","b"]`); len(got) != 2 {
		t.Errorf("TermList = %v", got)
	}
	if got := TermList(`[""]`); got != nil {
		t.Errorf("TermList all empty = %v, want nil", got)
	}
	if got := TermListEmpty(`[""]`); got == nil || len(got) != 0 {
		t.Errorf("TermListEmpty all empty = %v, want empty non-nil", got)
	}
	if got := TermList("bad"); got != nil {
		t.Errorf("TermList bad = %v", got)
	}
}
