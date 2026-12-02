package proto

// DV-80：parseAboutQuota 对齐 Python about_storage 的解析段
// （Drive about.get，fields=storageQuota）：
//   - storageQuota 的 limit/usage 在 Drive API 里是字符串
//     数字，走 _to_int（int()）口径解析，解析不到给 nil；
//   - free = limit - usage，仅两者都测得时非 nil；
//   - storageQuota 缺失按空 dict（三数全 nil、不报错）；
//   - 响应非 JSON 抛错（resp.json() 同口径）。
// 纯解析函数，无 DB/网络依赖，不设门控。

import "testing"

func TestParseAboutQuota(t *testing.T) {
	intEq := func(p *int64, want int64) bool { return p != nil && *p == want }

	// 字符串数字（Drive API 实际形态）。
	q, err := parseAboutQuota([]byte(
		`{"storageQuota":{"limit":"1099511627776","usage":"123456789"}}`))
	if err != nil {
		t.Fatalf("string numbers: %v", err)
	}
	if !intEq(q.Limit, 1099511627776) || !intEq(q.Usage, 123456789) ||
		!intEq(q.Free, 1099511627776-123456789) {
		t.Errorf("string numbers = %+v", q)
	}

	// 数字形态同样可解析；limit 缺失（不限量）→ limit/free nil。
	q, err = parseAboutQuota([]byte(`{"storageQuota":{"usage":42}}`))
	if err != nil {
		t.Fatalf("usage only: %v", err)
	}
	if q.Limit != nil || !intEq(q.Usage, 42) || q.Free != nil {
		t.Errorf("usage only = %+v, want limit/free nil", q)
	}

	// storageQuota 整段缺失 → 三数全 nil、不报错。
	q, err = parseAboutQuota([]byte(`{"kind":"drive#about"}`))
	if err != nil {
		t.Fatalf("no storageQuota: %v", err)
	}
	if q.Limit != nil || q.Usage != nil || q.Free != nil {
		t.Errorf("no storageQuota = %+v, want all nil", q)
	}

	// 非数字串解析不到 → nil（_to_int 兜底），不报错。
	q, err = parseAboutQuota([]byte(
		`{"storageQuota":{"limit":"abc","usage":"7"}}`))
	if err != nil {
		t.Fatalf("bad limit: %v", err)
	}
	if q.Limit != nil || !intEq(q.Usage, 7) || q.Free != nil {
		t.Errorf("bad limit = %+v, want limit/free nil", q)
	}

	// 非 JSON 响应抛错。
	if _, err = parseAboutQuota([]byte(`<html>oops</html>`)); err == nil {
		t.Errorf("non-JSON body: want error, got nil")
	}

	// storageQuota 非对象抛错（Python quota.get 对非 dict 抛）。
	if _, err = parseAboutQuota([]byte(
		`{"storageQuota":"weird"}`)); err == nil {
		t.Errorf("non-object storageQuota: want error, got nil")
	}
}
