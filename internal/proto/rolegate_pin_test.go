package proto

import "testing"

// L-059 回归兜底：本包的 superOnly 三表是 biz 版（internal/biz/auth.go）
// 的逐字副本，两份清单必须始终一致。biz 侧无法直接引用本包的未导出
// 清单做比对，故两边各钉一份相同的期望值——任一侧漂移（删/改条目）
// 都会在漂移侧变红。新增条目时须同步三处：biz 清单、本清单、
// biz 侧期望（internal/biz/auth_rolegate_test.go）。

var wantSuperOnlyPrefixesPin = []string{
	"/api/admin/admins",
	"/api/admin/economy/settings",
	"/api/admin/economy/wallet/settings",
	"/api/admin/teams/config",
	"/api/admin/playback/policy",
	"/api/admin/capabilities",
	"/api/admin/share-guard",
	"/api/admin/access-guard",
	"/api/admin/api-keys",
	"/api/admin/auth/magic-link",
	"/api/admin/emby/mounts/rclone/conf",
	"/api/admin/settings/registration",
	"/api/admin/hotlink-config",
	"/api/admin/login-logs/purge",
	"/api/admin/items-dedup-cache-config",
	"/api/admin/transfer-config",
	"/api/admin/emby/scrape/tmdb-keys",
	"/api/admin/emby/scrape/meta-sources/",
}

var wantSuperOnlyAllPrefixesPin = []string{
	"/api/admin/system/backup",
	"/api/admin/license",
}

var wantSuperOnlySuffixesPin = []string{"/rclone-conf"}

func TestSuperOnlyListsPinned(t *testing.T) {
	check := func(name string, got, want []string) {
		if len(got) != len(want) {
			t.Fatalf("%s 共 %d 条, want %d 条: %q", name, len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s[%d] = %q, want %q", name, i, got[i], want[i])
			}
		}
	}
	check("superOnlyPrefixes", superOnlyPrefixes, wantSuperOnlyPrefixesPin)
	check("superOnlyAllPrefixes", superOnlyAllPrefixes, wantSuperOnlyAllPrefixesPin)
	check("superOnlySuffixes", superOnlySuffixes, wantSuperOnlySuffixesPin)
}
