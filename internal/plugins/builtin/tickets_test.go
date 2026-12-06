package builtin

import "testing"

// L-028：建单 category 白名单——用户端可提交的合法值全通过，
// 白名单外（含存量 chase 族与任意字符串）一律拒绝。
func TestValidTicketCategory(t *testing.T) {
	valid := []string{
		"emby", "account", "subscription", "payment", "other",
		"correction",
	}
	for _, c := range valid {
		if !validTicketCategory(c) {
			t.Errorf("category %q 应合法", c)
		}
	}
	invalid := []string{
		"", "chase", "chase_movie", "chase_series",
		"bug", "OTHER", " other", "other ",
	}
	for _, c := range invalid {
		if validTicketCategory(c) {
			t.Errorf("category %q 应被拒", c)
		}
	}
}
