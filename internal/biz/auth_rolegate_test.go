package biz

import (
	"strings"
	"testing"
)

// L-059 回归兜底：生产 /api/admin/* 的实际守卫是 biz 版
// adminBlockedReason，此前零测试。本文件把三份超管清单逐条钉死：
// 清单删一条/改一条、或守卫漏判，都会在这里变红（与 Python 时代
// tests/test_admin_roles_super_only.py 同口径）。proto 侧有一份
// 逐字相同的副本（internal/proto/s3.go），其清单由 proto 包内
// 的同名钉死测试守着同一份期望值——两边任一漂移都会变红。

// wantSuperOnlyPrefixes 是期望的「写操作超管前缀」清单（18 条），
// 与 superOnlyPrefixes 逐字比对。L-029 补入的两条
// （economy/wallet/settings、teams/config）必须在内。
var wantSuperOnlyPrefixes = []string{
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

// wantSuperOnlyAllPrefixes 是期望的「全方法超管前缀」清单（2 条）。
var wantSuperOnlyAllPrefixes = []string{
	"/api/admin/system/backup",
	"/api/admin/license",
}

// wantSuperOnlySuffixes 是期望的「超管后缀」清单（1 条）。
var wantSuperOnlySuffixes = []string{"/rclone-conf"}

func checkPinned(t *testing.T, name string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s 共 %d 条, want %d 条: %q", name, len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s[%d] = %q, want %q", name, i, got[i], want[i])
		}
	}
}

// TestSuperOnlyListsPinned 钉死三份清单的内容与顺序：
// 新增敏感写口漏加前缀不会被这里发现，但删/改既有条目必然变红；
// 新增条目时必须同步改本文件的期望清单（连同 proto 侧钉子）。
func TestSuperOnlyListsPinned(t *testing.T) {
	checkPinned(t, "superOnlyPrefixes", superOnlyPrefixes, wantSuperOnlyPrefixes)
	checkPinned(t, "superOnlyAllPrefixes", superOnlyAllPrefixes, wantSuperOnlyAllPrefixes)
	checkPinned(t, "superOnlySuffixes", superOnlySuffixes, wantSuperOnlySuffixes)
}

// TestAdminBlockedReasonSuperOnlyPrefixes 逐条断言写口前缀：
// operator/viewer 写被拦、读放行；super 全放行。
func TestAdminBlockedReasonSuperOnlyPrefixes(t *testing.T) {
	for _, p := range wantSuperOnlyPrefixes {
		sub := strings.TrimSuffix(p, "/") + "/sub"
		if got := adminBlockedReason("POST", p, "operator"); got == "" {
			t.Errorf("operator POST %s 放行, want 拦", p)
		}
		if got := adminBlockedReason("PUT", sub, "operator"); got == "" {
			t.Errorf("operator PUT %s 放行, want 拦（前缀须覆盖子路径）", sub)
		}
		if got := adminBlockedReason("GET", p, "operator"); got != "" {
			t.Errorf("operator GET %s 被拦 (%q), want 放行", p, got)
		}
		if got := adminBlockedReason("POST", p, "viewer"); got == "" {
			t.Errorf("viewer POST %s 放行, want 拦", p)
		}
		if got := adminBlockedReason("GET", p, "viewer"); got != "" {
			t.Errorf("viewer GET %s 被拦 (%q), want 放行", p, got)
		}
		if got := adminBlockedReason("POST", p, "super"); got != "" {
			t.Errorf("super POST %s 被拦 (%q), want 放行", p, got)
		}
	}
}

// TestAdminBlockedReasonSuperOnlyAllPrefixes 逐条断言全方法前缀：
// 非 super 角色连读都拦，super 全放行。
func TestAdminBlockedReasonSuperOnlyAllPrefixes(t *testing.T) {
	for _, p := range wantSuperOnlyAllPrefixes {
		for _, m := range []string{"GET", "HEAD", "POST", "PUT", "DELETE"} {
			if got := adminBlockedReason(m, p, "operator"); got == "" {
				t.Errorf("operator %s %s 放行, want 拦（全方法）", m, p)
			}
			if got := adminBlockedReason(m, p, "viewer"); got == "" {
				t.Errorf("viewer %s %s 放行, want 拦（全方法）", m, p)
			}
			if got := adminBlockedReason(m, p, "super"); got != "" {
				t.Errorf("super %s %s 被拦 (%q), want 放行", m, p, got)
			}
		}
		if got := adminBlockedReason("GET", p+"/sub", "operator"); got == "" {
			t.Errorf("operator GET %s/sub 放行, want 拦（全子树）", p)
		}
	}
}

// TestAdminBlockedReasonSuperOnlySuffix 断言后缀规则：
// 不命中任何前缀的 rclone-conf 路径，非 super 读写都拦。
func TestAdminBlockedReasonSuperOnlySuffix(t *testing.T) {
	path := "/api/admin/servers/1/rclone-conf" // 只走后缀规则
	if got := adminBlockedReason("POST", path, "operator"); got == "" {
		t.Errorf("operator POST %s 放行, want 拦（后缀）", path)
	}
	if got := adminBlockedReason("GET", path, "operator"); got == "" {
		t.Errorf("operator GET %s 放行, want 拦（后缀不分方法）", path)
	}
	if got := adminBlockedReason("POST", path, "super"); got != "" {
		t.Errorf("super POST %s 被拦 (%q), want 放行", path, got)
	}
}

// TestAdminBlockedReasonRoles 断言角色口径与 L-029 两条前缀：
// viewer 写全拦读放行、空/未知角色 fail closed 到 viewer、
// 角色名大小写与空白不敏感、普通写口 operator 放行。
func TestAdminBlockedReasonRoles(t *testing.T) {
	cases := []struct {
		method  string
		path    string
		role    string
		blocked bool
	}{
		{"POST", "/api/admin/users/5/notes", "operator", false}, // 普通写口
		{"POST", "/api/admin/users/5/notes", "viewer", true},    // viewer 写全拦
		{"GET", "/api/admin/users", "viewer", false},           // viewer 读放行
		{"HEAD", "/api/admin/users", "viewer", false},
		{"POST", "/api/admin/users/5/notes", "", true},       // 空角色 fail closed
		{"POST", "/api/admin/users/5/notes", "bogus", true},  // 未知角色 fail closed
		{"POST", "/api/admin/admins", "SUPER", false},        // 大小写不敏感
		{"POST", "/api/admin/admins", " operator ", true},    // 去空白后仍是 operator
		{"PUT", "/api/admin/economy/wallet/settings", "operator", true},  // L-029
		{"GET", "/api/admin/economy/wallet/settings", "operator", false}, // L-029 读放行
		{"DELETE", "/api/admin/teams/config", "operator", true},          // L-029
		{"GET", "/api/admin/teams/config", "operator", false},            // L-029 读放行
	}
	for _, c := range cases {
		got := adminBlockedReason(c.method, c.path, c.role)
		if (got != "") != c.blocked {
			t.Errorf("adminBlockedReason(%q, %q, %q) = %q, want blocked=%v",
				c.method, c.path, c.role, got, c.blocked)
		}
	}
}
