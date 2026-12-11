package mountx

import (
	"errors"
	"fmt"
	"testing"
)

// 分页循环等价对拍：多页拼接、非 map 条目跳过、无 files 键、
// 护栏停表文案、translate 透传——与 changewatcher/probe 原 listAll
// 逐项同口径。
func TestListAllPages(t *testing.T) {
	pages := map[string]map[string]any{
		"":   {"files": []any{map[string]any{"id": "1"}, "junk", map[string]any{"id": "2"}}, "nextPageToken": "t2"},
		"t2": {"files": []any{map[string]any{"id": "3"}}},
	}
	items, err := ListAllPages("F", func(tok string) (map[string]any, error) {
		return pages[tok], nil
	}, func(err error) error { return err })
	if err != nil || len(items) != 3 || items[2]["id"] != "3" {
		t.Fatalf("items=%v err=%v", items, err)
	}

	// 无 files 键 → 空（nil）不报错。
	items, err = ListAllPages("F", func(string) (map[string]any, error) {
		return map[string]any{}, nil
	}, func(err error) error { return err })
	if err != nil || items != nil {
		t.Fatalf("empty: items=%v err=%v", items, err)
	}

	// fetch 失败走 translate，原文案由调用方定。
	sentinel := errors.New("boom")
	_, err = ListAllPages("F", func(string) (map[string]any, error) {
		return nil, sentinel
	}, func(err error) error { return Errf("列目录失败（folder=%s）: %v", "F", err) })
	var me *Error
	if !errors.As(err, &me) || me.Msg != "列目录失败（folder=F）: boom" {
		t.Fatalf("translate: %v", err)
	}

	// nextPageToken 卡住 → 护栏停表，文案与原两份逐字一致。
	_, err = ListAllPages("F9", func(tok string) (map[string]any, error) {
		return map[string]any{"nextPageToken": "same"}, nil
	}, func(err error) error { return err })
	// 第一页 request="" next="same" 不卡，第二页 request="same" 卡住。
	if !errors.As(err, &me) || me.Msg != "列目录分页护栏停表（folder=F9）: nextPageToken 卡住（与本页请求 token 相同）" {
		t.Fatalf("guard: %v", err)
	}
}

func TestPageGuardReason(t *testing.T) {
	if r := PageGuardReason(1, 10, "a", "b"); r != "" {
		t.Fatalf("normal: %q", r)
	}
	if r := PageGuardReason(GuardMaxPages, 10, "a", "b"); r != fmt.Sprintf("页数达到上限 %d", GuardMaxPages) {
		t.Fatalf("pages: %q", r)
	}
	if r := PageGuardReason(1, GuardMaxItems, "a", "b"); r != fmt.Sprintf("条数达到上限 %d", GuardMaxItems) {
		t.Fatalf("items: %q", r)
	}
}

// 参数面与原 changewatcher/probe listPage 逐键一致。
func TestListPageParams(t *testing.T) {
	p := ListPageParams("FID", "", "DID", false)
	want := map[string]string{
		"q": "'FID' in parents and trashed = false", "pageSize": "1000",
		"fields": DriveListFields, "supportsAllDrives": "true",
		"includeItemsFromAllDrives": "true", "driveId": "DID", "corpora": "drive",
	}
	if len(p) != len(want) {
		t.Fatalf("params=%v", p)
	}
	for k, v := range want {
		if p[k] != v {
			t.Fatalf("params[%s]=%q want %q", k, p[k], v)
		}
	}
	p = ListPageParams("FID", "tok", "myDrive:x", true)
	if p["pageToken"] != "tok" || p["spaces"] != "drive" {
		t.Fatalf("personal params=%v", p)
	}
	if _, ok := p["driveId"]; ok {
		t.Fatalf("personal 不应带 driveId: %v", p)
	}
}

// 错误分型：AuthError 与 Error 互不 As 命中（proto 503/404、
// biz 401/400、probe 透传判定的前提）。
func TestErrorTypesDistinct(t *testing.T) {
	var me *Error
	var ae *AuthError
	if errors.As(AuthErrf("x"), &me) {
		t.Fatal("AuthError 不应 As 成 Error")
	}
	if errors.As(Errf("x"), &ae) {
		t.Fatal("Error 不应 As 成 AuthError")
	}
	if Errf("a%d", 1).Error() != "a1" || AuthErrf("b").Error() != "b" {
		t.Fatal("Error() 文案")
	}
}
