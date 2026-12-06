package readapi

import (
	"strconv"
	"testing"
)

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

// tagger 按行 id 派生，断言能钉住 tag 来自被挑中的那一行
// （Primary 与 Backdrop 挑选可落不同行，tag 不许串行）。
func fcTag(r *facetCoverRow) string { return "vb-p-" + strconv.FormatInt(r.id, 10) }

func fcBackdropTag(r *facetCoverRow) string { return "vb-b-" + strconv.FormatInt(r.id, 10) }

func TestPickFacetCoverRowsParamountPool(t *testing.T) {
	primary := int64(133279)
	rows := []*facetCoverRow{
		fcRow(133293, nil, true, false),     // 首条：有海报、无横图
		fcRow(133291, nil, true, true),      // 有海报、有横图
		fcRow(133289, &primary, true, true), // 合并副本，不作代表
		fcRow(133279, nil, true, true),      // 合并原条
		fcRow(89905, nil, true, true),
	}
	got := pickFacetCoverRows(rows, fcTag, fcBackdropTag)
	if got.primaryID != 133293 {
		t.Errorf("primaryID = %d, want 133293（首条有海报）", got.primaryID)
	}
	if got.backdropID != 133291 {
		t.Errorf("backdropID = %d, want 133291（首条无横图必须跳过，不许留灰位）", got.backdropID)
	}
	if got.tag != "vb-p-133293" {
		t.Errorf("tag = %q, want vb-p-133293（Primary 借图行派生）", got.tag)
	}
	if got.backdropTag != "vb-b-133291" {
		t.Errorf("backdropTag = %q, want vb-b-133291（Backdrop 借图行派生，与 Primary 不同行不许串）", got.backdropTag)
	}
}

func TestPickFacetCoverRowsMergedCopyNotRepresentative(t *testing.T) {
	primary := int64(10)
	rows := []*facetCoverRow{
		fcRow(11, &primary, false, true), // 副本有横图，但原条在集内
		fcRow(10, nil, true, false),      // 原条只有海报
	}
	got := pickFacetCoverRows(rows, fcTag, fcBackdropTag)
	if got.backdropID != 0 {
		t.Errorf("backdropID = %d, want 0（副本不作代表，原条无横图即无封面）", got.backdropID)
	}
	if got.backdropTag != "" {
		t.Errorf("backdropTag = %q, want 空（无 Backdrop 不许宣告）", got.backdropTag)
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
	got := pickFacetCoverRows(rows, fcTag, fcBackdropTag)
	if got.primaryID != 11 || got.backdropID != 11 {
		t.Errorf("got %+v, want primary/backdrop 均为 11", got)
	}
	if got.tag != "vb-p-11" || got.backdropTag != "vb-b-11" {
		t.Errorf("tags = %q/%q, want vb-p-11/vb-b-11（同行双借时各自派生）", got.tag, got.backdropTag)
	}
}

func TestPickFacetCoverRowsBackdropOnlyMember(t *testing.T) {
	rows := []*facetCoverRow{
		fcRow(21, nil, false, true), // 只有横图、无海报
		fcRow(22, nil, false, false),
	}
	got := pickFacetCoverRows(rows, fcTag, fcBackdropTag)
	if got.primaryID != 0 || got.tag != "" {
		t.Errorf("primary = %d/%q, want 无 Primary（无海报不许借横图顶替）", got.primaryID, got.tag)
	}
	if got.backdropID != 21 || got.backdropTag != "vb-b-21" {
		t.Errorf("backdrop = %d/%q, want 21/vb-b-21（只有横图也要能宣告 Backdrop）", got.backdropID, got.backdropTag)
	}
}

func TestPickFacetCoverRowsNoImagesNoCover(t *testing.T) {
	rows := []*facetCoverRow{
		fcRow(1, nil, false, false),
		fcRow(2, nil, false, false),
	}
	got := pickFacetCoverRows(rows, fcTag, fcBackdropTag)
	if got.primaryID != 0 || got.backdropID != 0 || got.tag != "" || got.backdropTag != "" {
		t.Errorf("got %+v, want 全空（无可用图不伪造封面）", got)
	}
}

func TestPickFacetCoverRowsEmptyPool(t *testing.T) {
	got := pickFacetCoverRows(nil, fcTag, fcBackdropTag)
	if got.primaryID != 0 || got.backdropID != 0 {
		t.Errorf("got %+v, want 全空", got)
	}
}
