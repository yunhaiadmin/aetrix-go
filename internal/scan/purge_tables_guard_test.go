package scan

import "testing"

// 子表清单表名守卫：生产实表 danmaku_comments /
// user_nextup_dismissals 曾被写成带 emby_ 前缀的假名，purge
// 整批报错被吞、条目永远删不掉。此处钉死与生产 schema 一致的
// 全清单，改名必须先核生产 pg_tables 再同步改本表。
func TestChildRowTablesMatchProdSchema(t *testing.T) {
	want := map[string]string{
		"emby_media_streams":         "item_id",
		"emby_user_media_data":       "item_id",
		"emby_item_facets":           "item_id",
		"emby_people":                "item_id",
		"emby_playback_sessions":     "item_id",
		"emby_series_follows":        "series_item_id",
		"emby_media_segments":        "item_id",
		"emby_dynamic_library_items": "item_id",
		"danmaku_comments":           "item_id",
		"user_nextup_dismissals":     "series_id",
	}
	if len(childRowTables) != len(want) {
		t.Fatalf("childRowTables len=%d want %d", len(childRowTables), len(want))
	}
	for _, e := range childRowTables {
		col, ok := want[e.table]
		if !ok {
			t.Errorf("childRowTables 含未核实表名 %q（先查生产 pg_tables）", e.table)
			continue
		}
		if col != e.col {
			t.Errorf("%s col=%q want %q", e.table, e.col, col)
		}
	}
}
