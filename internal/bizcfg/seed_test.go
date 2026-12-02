package bizcfg

import "testing"

// R-6 硬约束：三键不许以「开」补种——chat_points_enabled 是退役
// 死键（永不补种）；altmeta_enabled / system_alerts_enabled 的
// Python 缺省为关且不在自愈清单内，种子表不得收录。
func TestS5aSeedDefaultsR6(t *testing.T) {
	seen := map[string]string{}
	for _, it := range S5aSeedDefaults() {
		if _, dup := seen[it.Key]; dup {
			t.Fatalf("duplicate seed key %s", it.Key)
		}
		seen[it.Key] = it.Value
	}
	for _, banned := range []string{
		"chat_points_enabled", "altmeta_enabled", "system_alerts_enabled",
	} {
		if _, ok := seen[banned]; ok {
			t.Fatalf("R-6 key %s must not be seeded", banned)
		}
	}
	// 保值坑：生产现值口径——enrich_batch/db_pool_size 不在本表
	// （走 tuning/env 口径，种子不得覆盖）。
	for _, k := range []string{"enrich_batch", "db_pool_size"} {
		if _, ok := seen[k]; ok {
			t.Fatalf("key %s must not be seeded by S5a table", k)
		}
	}
	if seen["drive_direct_play_enabled"] != "true" {
		t.Fatalf("drive_direct_play_enabled default = %q, want true",
			seen["drive_direct_play_enabled"])
	}
	if seen["auto_scan_enabled"] != "1" || seen["chase_new_enabled"] != "1" {
		t.Fatalf("scan/chase defaults wrong: %v", seen)
	}
}
