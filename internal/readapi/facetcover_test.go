package readapi

import "testing"

// 本组用例复现 2026-12-02 生产实证的 Paramount 工作室分区池
// （emby_item_facets kind='studio' value='Paramount'，按客户端
// 分区口径 DateLastContentAdded 倒序）：去重代表只有 4 条，首条
// 《The Terrible Elephant Man Revealed》有海报、无横图，其余
// 花絮条目多为合并副本。派生封面必须跳过无图成员借到真图，
// 不许把无横图的首条顶到 Backdrop 位上留灰。

func fcRow(id int64, merged *int64, poster, backdrop bool) *facetCoverRow {
	r := &facetCoverRow{}
	r.id = id
	r.guid = "g"
	r.mergedIntoID = merged
	if poster {
		r.primaryImageURL = strptr("https://img/p.jpg")
	}
	if backdrop {
		r.backdropImageURL = strptr("https://img/b.jpg")
	}
	return r
}

func fcTag(r *facetCoverRow) string { return "vb-test" }

func TestPickFacetCoverRowsParamountPool(t *testing.T) {
	primary := int64(133279)
	rows := []*facetCoverRow{
		fcRow(133293, nil, true, false),   // 首条：有海报、无横图
		fcRow(133291, nil, true, true),    // 有海报、有横图
		fcRow(133289, &primary, true, true), // 合并副本，不作代表
		fcRow(133279, nil, true, true),    // 合并原条
		fcRow(89905, nil, true, true),
	}
	got := pickFacetCoverRows(rows, fcTag)
	if got.primaryID != 133293 {
		t.Errorf("primaryID = %d, want 133293（首条有海报）", got.primaryID)
	}
	if got.backdropID != 133291 {
		t.Errorf("backdropID = %d, want 133291（首条无横图必须跳过，不许留灰位）", got.backdropID)
	}
	if got.tag != "vb-test" {
		t.Errorf("tag = %q, want vb-test", got.tag)
	}
}

func TestPickFacetCoverRowsMergedCopyNotRepresentative(t *testing.T) {
	primary := int64(10)
	rows := []*facetCoverRow{
		fcRow(11, &primary, false, true), // 副本有横图，但原条在集内
		fcRow(10, nil, true, false),      // 原条只有海报
	}
	got := pickFacetCoverRows(rows, fcTag)
	if got.backdropID != 0 {
		t.Errorf("backdropID = %d, want 0（副本不作代表，原条无横图即无封面）", got.backdropID)
	}
	if got.primaryID != 10 {
		t.Errorf("primaryID = %d, want 10", got.primaryID)
	}
}

func TestPickFacetCoverRowsCopyEligibleWhenPrimaryAbsent(t *testing.T) {
	absent := int64(999)
	rows := []*facetCoverRow{
		fcRow(11, &absent, true, true), // 原条不在本 facet 集内，副本可作代表
	}
	got := pickFacetCoverRows(rows, fcTag)
	if got.primaryID != 11 || got.backdropID != 11 {
		t.Errorf("got %+v, want primary/backdrop 均为 11", got)
	}
}

func TestPickFacetCoverRowsNoImagesNoCover(t *testing.T) {
	rows := []*facetCoverRow{
		fcRow(1, nil, false, false),
		fcRow(2, nil, false, false),
	}
	got := pickFacetCoverRows(rows, fcTag)
	if got.primaryID != 0 || got.backdropID != 0 || got.tag != "" {
		t.Errorf("got %+v, want 全空（无可用图不伪造封面）", got)
	}
}

func TestPickFacetCoverRowsEmptyPool(t *testing.T) {
	got := pickFacetCoverRows(nil, fcTag)
	if got.primaryID != 0 || got.backdropID != 0 {
		t.Errorf("got %+v, want 全空", got)
	}
}
