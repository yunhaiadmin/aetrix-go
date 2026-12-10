package proto

// 播出平台单卡诊断的契约钉（2026-12-11）：
//
// 用户截图里首页“播出平台”一行只剩 Paramount 一张卡。诊断结论是
// 客户端侧：生产日志证明 Rex 在可观测会话内一次都没调过 /Studios，
// 而服务端回的列表是全的（生产实测 16,064 厂牌 + 626 网络 =
// 16,690 项，分面就绪水位 = MAX(id)）。本测试把服务端契约钉死：
// /Studios 不接受 Limit/StartIndex 分页、恒返回全量名单；每项 Id
// 恒为 md5("Studio:"+name)，客户端凭此 Id 调 StudioIds 取拼贴。
// 若将来有人给 /Studios 加上 Limit 截断，本测试变红。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"testing"
)

type studiosFullListItem struct {
	Name string `json:"Name"`
	ID   string `json:"Id"`
	Type string `json:"Type"`
}

type studiosFullListResult struct {
	Items            []studiosFullListItem `json:"Items"`
	TotalRecordCount int                   `json:"TotalRecordCount"`
	StartIndex       int                   `json:"StartIndex"`
}

func callStudiosRaw(t *testing.T, s *Server, rawurl string) studiosFullListResult {
	t.Helper()
	req := httptest.NewRequest("GET", rawurl, nil)
	rec := httptest.NewRecorder()
	s.handleStudios(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("handleStudios %s status = %d, want 200", rawurl, rec.Code)
	}
	var out studiosFullListResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	return out
}

func TestHandleStudiosReturnsFullListDespiteLimit(t *testing.T) {
	s, _, _ := studiosBatchServers(t)
	// 种子库：4 个厂牌（Paramount / Paramount Pictures / LonelyCopy / NoImages），0 网络。
	want := []string{"Paramount", "Paramount Pictures", "LonelyCopy", "NoImages"}
	for _, rawurl := range []string{
		"/emby/Studios",
		"/emby/Studios?Limit=1&StartIndex=0",
		"/emby/Studios?Limit=1",
	} {
		got := callStudiosRaw(t, s, rawurl)
		if got.TotalRecordCount != len(want) {
			t.Errorf("%s: TotalRecordCount = %d, want %d（/Studios 恒返全量，不接受 Limit 截断）", rawurl, got.TotalRecordCount, len(want))
		}
		if len(got.Items) != len(want) {
			t.Errorf("%s: len(Items) = %d, want %d", rawurl, len(got.Items), len(want))
			continue
		}
		byName := map[string]studiosFullListItem{}
		for _, it := range got.Items {
			byName[it.Name] = it
		}
		for _, name := range want {
			it, ok := byName[name]
			if !ok {
				t.Errorf("%s: 响应缺 %s 项", rawurl, name)
				continue
			}
			if it.Type != "Studio" {
				t.Errorf("%s: %s Type = %q, want Studio", rawurl, name, it.Type)
			}
			sum := md5.Sum([]byte("Studio:" + name))
			if it.ID != hex.EncodeToString(sum[:]) {
				t.Errorf("%s: %s Id = %q, want md5(Studio:%s)", rawurl, name, it.ID, name)
			}
		}
	}
}
