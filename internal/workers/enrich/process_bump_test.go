package enrich

// process_bump_test.go —— 刮削批后 bump 的选库口径：只认确有
// 处置结果（非空、非 skip）的条目所属库；空批 / 全 skip 不 bump。

import (
	"reflect"
	"testing"
)

func TestProcessedLibs(t *testing.T) {
	mk := func(id, lib int64) *Item {
		return NewItemFromRow(map[string]any{"id": id, "library_id": lib})
	}
	if got := processedLibs(nil, nil); len(got) != 0 {
		t.Fatalf("空批 got %v，want 空", got)
	}
	batch := []*Item{mk(1, 10), mk(2, 20), mk(3, 10), mk(4, 30), mk(5, 0)}
	outcomes := []string{"done", "retry", "failed", "skip", "done"}
	got := processedLibs(batch, outcomes)
	want := []int64{10, 20}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v，want %v（skip/0 号库不计，retry/failed 已写库计入）", got, want)
	}
}
