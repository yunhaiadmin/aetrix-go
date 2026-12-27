package bizcfg

import (
	"testing"
)

// 手续费百分比配置（DecimalPlacesSpec(0,100,2)）：整数/小数都接受，
// 最多两位小数、0~100；归一化去尾零；非法值明确报错（不会静默落库）。
func TestDecimalPlacesSpecFeePct(t *testing.T) {
	spec := Schemas["economy"]["wallet_topup_fee_pct_alipay"]
	if spec.Kind != "float" || spec.Places != 2 || spec.Lo != 0 || spec.Hi != 100 {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	good := []struct {
		key   string
		value any
		want  string
	}{
		{"wallet_topup_fee_pct", "5", "5"},
		{"wallet_topup_fee_pct", "5.5", "5.5"},
		{"wallet_topup_fee_pct", "5.50", "5.5"},
		{"wallet_topup_fee_pct", "5.75", "5.75"},
		{"wallet_topup_fee_pct", "0", "0"},
		{"wallet_topup_fee_pct", "0.01", "0.01"},
		{"wallet_topup_fee_pct", "100", "100"},
		{"wallet_topup_fee_pct", "100.00", "100"},
		{"wallet_topup_fee_pct", ".5", "0.5"},
		{"wallet_topup_fee_pct", 5.5, "5.5"},
		{"wallet_topup_fee_pct", int64(3), "3"},
		{"wallet_topup_fee_pct", 5.55, "5.55"},
		{"wallet_topup_fee_pct_alipay", "5", "5"},
		{"wallet_topup_fee_pct_wxpay", "5.5", "5.5"},
		{"wallet_topup_fee_pct_qqpay", "5.75", "5.75"},
	}
	for _, c := range good {
		sp := Schemas["economy"][c.key]
		got, err := Normalize(c.key, sp, c.value, "word")
		if err != nil || got == nil || *got != c.want {
			t.Fatalf("Normalize(%s,%#v) = %v,%v want %q", c.key, c.value, got, err, c.want)
		}
	}
	// 空串/空白 = 删行回退（未配置）。
	if got, err := Normalize("wallet_topup_fee_pct_alipay", spec, "  ", "word"); err != nil || got != nil {
		t.Fatalf("blank should normalize to nil, got %v %v", got, err)
	}
	bad := []any{
		"abc", "-1", "100.01", "101", "5.555",
		"NaN", "5,5", 5.555,
	}
	for _, v := range bad {
		if got, err := Normalize("wallet_topup_fee_pct_wxpay", spec, v, "word"); err == nil {
			t.Fatalf("Normalize(%#v) should fail, got %q", v, *got)
		}
	}
	// 全部四个手续费键都在 economy 家族登记（管理端可写）。
	for _, k := range []string{
		"wallet_topup_fee_pct", "wallet_topup_fee_pct_alipay",
		"wallet_topup_fee_pct_wxpay", "wallet_topup_fee_pct_qqpay",
	} {
		sp, ok := Schemas["economy"][k]
		if !ok || sp.Kind != "float" || sp.Places != 2 {
			t.Fatalf("missing/misconfigured fee key %s: %+v", k, sp)
		}
	}
}
