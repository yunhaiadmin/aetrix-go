package biz

import "testing"

// L-091 回归：推广码小号（零充值、余额 $3）可转赠额度必须为 0，
// 汇总链在生成赠送码一步被掐断。
func TestGiftableAmountL091(t *testing.T) {
	cases := []struct {
		name                                 string
		recharge, giftOut, refund, balance   string
		want                                 string
	}{
		{"promo only", "0", "0", "0", "3.00", "0.00"},
		{"real topup", "10.00", "0", "0", "13.00", "10.00"},
		{"already gifted", "10.00", "10.00", "0", "3.00", "0.00"},
		{"gift refunded", "10.00", "10.00", "4.00", "7.00", "4.00"},
		{"spent on sub caps at balance", "10.00", "0", "0", "1.20", "1.20"},
		{"negative floor", "0", "5.00", "0", "0.00", "0.00"},
	}
	for _, c := range cases {
		if got := giftableAmount(c.recharge, c.giftOut, c.refund, c.balance); got != c.want {
			t.Errorf("%s: giftableAmount=%s want %s", c.name, got, c.want)
		}
	}
}
