package proto

import (
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// 本文件是第 5 步 S2（未迁只读面，规格 A5）的公共助手：查询
// 参数宽容解析（对齐 query_params.py）、Python 浮点序列化、
// 虚拟条目 Id 生成，以及恒空集族 handler（handleEmptyItems 复用 S1 handlers.go 的既有实现）。各端点 handler 按
// 出处分文件：s2_items.go（条目附属/多版本/剧集组）、
// s2_facets.go（分类/分面/人物）、s2_segments.go（片段读口）、
// s2_shows.go（缺集/建议/视图别名）。

// qint 对齐 query_params.qint：缺失/空/畸形 → default，
// 结果钳 [lo, hi]。Python int() 容忍首尾空白与正负号，这里
// 先 TrimSpace 再 Atoi（Atoi 本身认正负号）。
func qint(r *http.Request, name string, def, lo, hi int) int {
	raw := r.URL.Query().Get(name)
	v := def
	if strings.TrimSpace(raw) != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
			v = n
		}
	}
	if v < lo {
		v = lo
	}
	if v > hi {
		v = hi
	}
	return v
}

// qlimit 对齐 query_params.qlimit（下界 1、上界 200）。
func qlimit(r *http.Request, def int) int { return qint(r, "Limit", def, 1, 200) }

// qstart 对齐 query_params.qstart（下界 0、上界 100000）。
func qstart(r *http.Request) int { return qint(r, "StartIndex", 0, 0, 100000) }

// pyFloat 是按 Python json 对 float 的序列化口径封送的浮点数：
// 整数值浮点带 ".0"（0.0 → "0.0"，与 Starlette 的 json.dumps
// 一致），其余用最短十进制。仅用于 Python dict 里恒为 float
// 的字段（UserData.PlayedPercentage）。
type pyFloat float64

func (f pyFloat) MarshalJSON() ([]byte, error) {
	s := strconv.FormatFloat(float64(f), 'f', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return []byte(s), nil
}

// guidOf 对齐 api._guid_of：md5("{kind}:{name}") 的 hex。
func guidOf(kind, name string) string {
	sum := md5.Sum([]byte(kind + ":" + name))
	return hex.EncodeToString(sum[:])
}

// strVal / intVal 是 readapi.Item 可空字段的取值小工具（与
// readapi 包内同名口径一致；readapi 的未导出，这里按同口径
// 各备一份纯函数，不构成第二套语义）。
func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func intVal(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// fail500 写协议面共享出口的 500（批 11a 起为错误信封、
// 批 11d 起带专属码 proto_internal_error，detail 文案不变）；
// Python 侧未捕获异常在 harness 里是 text/plain
// 500，两者只在 DB 故障等异常路径分叉，对拍用例不覆盖该路径
// （Suggestions 的畸形 Limit 是可达的 500，单独按 text/plain
// 复刻，见 s2_shows.go）。
func fail500(w http.ResponseWriter) {
	writeInternalError(w, "proto_internal_error")
}

// requireItem 是 S2 各「按条目取数」handler 的共同前段：经
// readapi 桥的 _require_visible_item 口径取条目，失败已写回
// 响应并返回 nil。
func (s *Server) requireItem(w http.ResponseWriter, r *http.Request, guid string) *readapi.Item {
	item, status, detail := s.shared.RequireVisibleItem(r.Context(), authUser(r), guid)
	if status != 0 {
		writeDetail(w, status, detail)
		return nil
	}
	return item
}

// queryResult 以 readapi 桥的 _query_result 口径组装信封并写回。
func (s *Server) queryResult(w http.ResponseWriter, r *http.Request, items []*readapi.Item) {
	res, err := s.shared.QueryResult(r.Context(), r, authUser(r), items)
	if err != nil {
		fail500(w)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// themeMedia 对齐 compat.theme_media：三键各一份空集。
type themeMedia struct {
	ThemeVideosResult     emptyItems `json:"ThemeVideosResult"`
	ThemeSongsResult      emptyItems `json:"ThemeSongsResult"`
	SoundtrackSongsResult emptyItems `json:"SoundtrackSongsResult"`
}

func (s *Server) handleThemeMedia(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, themeMedia{
		ThemeVideosResult:     newEmptyItems(),
		ThemeSongsResult:      newEmptyItems(),
		SoundtrackSongsResult: newEmptyItems(),
	})
}

// handleCriticReviews 对齐 compat.critic_reviews：恒回裸数组 []。
func (s *Server) handleCriticReviews(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, []any{})
}

// handleThumbnailSet 对齐 media_routes.item_thumbnail_set：
// 先按 _require_visible_item 校验（404/403 同口径），再回
// 合法空集（本站无 ThumbnailSet 形态图集数据）。
func (s *Server) handleThumbnailSet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if s.requireItem(w, r, params["item_id"]) == nil {
		return
	}
	writeJSON(w, http.StatusOK, newEmptyItems())
}
