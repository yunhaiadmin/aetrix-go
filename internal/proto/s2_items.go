package proto

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// 本文件的每个 handler 逐个对齐 gate-shell-repo/backend/emby_server
// 的现行 Python 实现（文件头注 Python 出处）；查询/去重/版本
// 组装全部经 readapi 桥复用同一实现，本文件只做端点级组装。

// handleSimilar 对齐 compat.similar_items：取源条目 → 无流派
// 回空集 → 桥的 SimilarCandidates（同类型/非自身/未隐藏/非
// 物理副本 + 流派条件 + 身份门 + 库范围 + 评分降序 Limit）→
// deduplicate_items 选代表 → _query_result 信封。四种前缀
// （Items/Movies/Shows/Trailers）共用同一 handler，Python 侧
// 亦然（不按前缀校验条目类型）。
func (s *Server) handleSimilar(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	hasGenre := false
	for _, g := range strings.Split(strVal(item.Genres), ",") {
		if g != "" {
			hasGenre = true
			break
		}
	}
	if !hasGenre {
		writeJSON(w, http.StatusOK, newEmptyItems())
		return
	}
	rows, err := s.shared.SimilarCandidates(ctx, authUser(r), item, qlimit(r, 12))
	if err != nil {
		fail500(w)
		return
	}
	rows = s.shared.Deduplicate(ctx, rows)
	s.queryResult(w, r, rows)
}

// handleAncestors 对齐 compat.item_ancestors：集 → 先加季
// （parent），集/季 → 再加剧（series，去重）；其余类型回空
// 信封。关系行经桥的 RelationByID 取（软删口径同 ORM 关系
// 加载）。
func (s *Server) handleAncestors(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	var chain []*readapi.Item
	seen := map[int64]bool{}
	if item.ItemType == "episode" && item.ParentID != nil {
		if parent, err := s.shared.RelationByID(ctx, *item.ParentID); err == nil && parent != nil {
			chain = append(chain, parent)
			seen[parent.ID] = true
		}
	}
	if (item.ItemType == "episode" || item.ItemType == "season") && item.SeriesID != nil && !seen[*item.SeriesID] {
		if series, err := s.shared.RelationByID(ctx, *item.SeriesID); err == nil && series != nil {
			chain = append(chain, series)
		}
	}
	s.queryResult(w, r, chain)
}

// versionEntry 对齐 media_routes._version_dto + handler 尾加的
// IsPrimary（字段序按 Python dict 插入序：_version_dto 的键序
// 在前、IsPrimary 最后写入）。Bitrate 是原始探测列（非
// _effective_bitrate 推导值，推导只用于排序）。
type versionEntry struct {
	Id              string `json:"Id"`
	Name            string `json:"Name"`
	Height          int64  `json:"Height"`
	Width           int64  `json:"Width"`
	Size            int64  `json:"Size"`
	Container       string `json:"Container"`
	VideoCodec      string `json:"VideoCodec"`
	AudioCodec      string `json:"AudioCodec"`
	Bitrate         int64  `json:"Bitrate"`
	VideoResolution string `json:"VideoResolution"`
	MediaSource     string `json:"MediaSource"`
	IsPrimary       bool   `json:"IsPrimary"`
}

type versionsResult struct {
	Items            []versionEntry `json:"Items"`
	TotalRecordCount int            `json:"TotalRecordCount"`
}

// handleAlternateVersions 对齐 media_routes.item_alternate_versions：
// 被合并行先定位主记录 → 桥的 AlternateVersions（物理合并闭包
// + 每库展示开关）→ 身份门三期开时并入同库同身份未合并副本
// （主记录所在库 merge_same 关则不并）→ 只留用户可见库 →
// id 序为稳定基线再按有效码率降序 → _version_dto + IsPrimary。
// 信封无 StartIndex（与 Python 一致）。
func (s *Server) handleAlternateVersions(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user := authUser(r)
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	primaryID := item.ID
	if item.MergedIntoID != nil {
		primaryID = *item.MergedIntoID
	}
	versions := s.shared.AlternateVersions(ctx, primaryID)
	if versions == nil {
		versions = []*readapi.Item{}
	}
	if s.shared.Phase3On() {
		var primaryRow *readapi.Item
		if item.ID == primaryID {
			primaryRow = item
		} else {
			primaryRow, _ = s.shared.RelationByID(ctx, primaryID)
		}
		if primaryRow != nil && primaryRow.LibraryID != nil &&
			s.shared.LibraryMergeSame(ctx, primaryRow.LibraryID) {
			tmdb := strings.TrimSpace(strVal(primaryRow.TmdbID))
			imdb := strings.TrimSpace(strVal(primaryRow.ImdbID))
			cond, arg := "", ""
			if tmdb != "" {
				cond, arg = "btrim(tmdb_id) = $3", tmdb
			} else if imdb != "" {
				cond, arg = "btrim(imdb_id) = $3", imdb
			}
			if cond != "" {
				extra, err := s.shared.QueryItems(ctx,
					`SELECT `+readapi.ItemCols+` FROM emby_items
					 WHERE library_id = $1 AND merged_into_id IS NULL
					   AND id <> $2 AND deleted_at IS NULL AND `+cond,
					*primaryRow.LibraryID, primaryID, arg)
				if err == nil {
					seen := map[int64]bool{}
					for _, v := range versions {
						seen[v.ID] = true
					}
					for _, v := range extra {
						if !seen[v.ID] {
							versions = append(versions, v)
						}
					}
				}
			}
		}
	}
	scope := s.shared.ScopeIDs(ctx, user)
	visible := make([]*readapi.Item, 0, len(versions))
	for _, v := range versions {
		if scope == nil || (v.LibraryID != nil && scope[*v.LibraryID]) {
			visible = append(visible, v)
		}
	}
	sort.SliceStable(visible, func(i, j int) bool { return visible[i].ID < visible[j].ID })
	visible = s.shared.SortVersionsByBitrate(visible)
	entries := make([]versionEntry, 0, len(visible))
	for _, v := range visible {
		entries = append(entries, versionEntry{
			Id:              v.GUID,
			Name:            s.shared.VersionLabel(v),
			Height:          intVal(v.Height),
			Width:           intVal(v.Width),
			Size:            intVal(v.Size),
			Container:       strVal(v.Container),
			VideoCodec:      strVal(v.VideoCodec),
			AudioCodec:      strVal(v.AudioCodec),
			Bitrate:         intVal(v.Bitrate),
			VideoResolution: strVal(v.VideoResolution),
			MediaSource:     strVal(v.MediaSource),
			IsPrimary:       v.ID == primaryID,
		})
	}
	writeJSON(w, http.StatusOK, versionsResult{Items: entries, TotalRecordCount: len(entries)})
}

// ---- TMDB 剧集组（episode_groups.py） ----

// episodeGroupEntry 对齐 get_episode_groups 的归一条目（键为
// 小写，与 Python dict 逐字一致）。
type episodeGroupEntry struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	EpisodeCount int64  `json:"episode_count"`
}

type episodeGroupsResult struct {
	Groups   []episodeGroupEntry `json:"Groups"`
	Selected string              `json:"Selected"`
}

// pyStr 对齐 Python str(x or "")：nil → ""，字符串原样，数字
// 按十进制（缓存里的 id 恒为字符串，此为兜底口径）。
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		if t {
			return "True"
		}
		return "False"
	default:
		return ""
	}
}

// pyInt 对齐 Python int(x or 0)（异常按 0）：数字截断，数字串
// 解析，布尔按 1/0。
func pyInt(v any) int64 {
	switch t := v.(type) {
	case json.Number:
		n, _ := t.Int64()
		return n
	case int64:
		return t
	case float64:
		return int64(t)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0
		}
		return n
	case bool:
		if t {
			return 1
		}
	}
	return 0
}

// normalizeGroupEntries 把 TMDB results / 缓存列表归一为
// episodeGroupEntry 切片（跳过非 dict、id 为空者），与
// get_episode_groups 活源路径的归一逐项一致；缓存命中路径
// Python 是原样回放，但缓存的唯一写入方就是该归一路径，
// 形状恒定，重建等价（规格 DV-11）。
func normalizeGroupEntries(list []any) []episodeGroupEntry {
	out := []episodeGroupEntry{}
	for _, g := range list {
		m, ok := g.(map[string]any)
		if !ok {
			continue
		}
		e := episodeGroupEntry{
			ID:           pyStr(m["id"]),
			Name:         pyStr(m["name"]),
			Type:         pyStr(m["type"]),
			EpisodeCount: pyInt(m["episode_count"]),
		}
		if e.ID != "" {
			out = append(out, e)
		}
	}
	return out
}

func groupEntriesAsAny(entries []episodeGroupEntry) []any {
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"id": e.ID, "name": e.Name, "type": e.Type, "episode_count": e.EpisodeCount,
		})
	}
	return out
}

// episodeGroups 对齐 episode_groups.get_episode_groups：磁盘
// 缓存（episode_groups/tmdb_id/en-US）命中且为 list → 归一
// 回放；未命中 → TMDB 回源（RawGet，瞬态异常吞为 []、同
// Python 的 except 口径）→ 归一 → 写回缓存。
func (s *Server) episodeGroups(ctx context.Context, tmdbID string) []episodeGroupEntry {
	if hit, data := s.tmdb.LoadDetailsCache("episode_groups", tmdbID, "en-US"); hit {
		if list, ok := data.([]any); ok {
			return normalizeGroupEntries(list)
		}
	}
	data, err := s.tmdb.RawGet(ctx, "/tv/"+tmdbID+"/episode_groups",
		map[string]string{"language": "en-US"})
	if err != nil {
		return []episodeGroupEntry{}
	}
	var results []any
	if data != nil {
		results, _ = data["results"].([]any)
	}
	entries := normalizeGroupEntries(results)
	raw := groupEntriesAsAny(entries)
	s.tmdb.SaveDetailsCache("episode_groups", tmdbID, raw, "en-US", raw)
	return entries
}

// handleEpisodeGroups 对齐 media_routes.item_episode_groups：
// 无 tmdb_id 回 {Groups: [], Selected: ""}；否则组列表 +
// SystemConfig 里用户选定的组（tmdb_episode_group_<tmdb_id>）。
func (s *Server) handleEpisodeGroups(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	tmdbID := strings.TrimSpace(strVal(item.TmdbID))
	if tmdbID == "" {
		writeJSON(w, http.StatusOK, episodeGroupsResult{Groups: []episodeGroupEntry{}, Selected: ""})
		return
	}
	writeJSON(w, http.StatusOK, episodeGroupsResult{
		Groups:   s.episodeGroups(ctx, tmdbID),
		Selected: s.shared.ConfigString(ctx, "tmdb_episode_group_"+tmdbID, ""),
	})
}

// handleEpisodeGroupDetail 对齐 media_routes.episode_group_detail
// / episode_groups.get_episode_group_detail：缓存命中且为 dict
// → 原样回放；未命中 → 回源，拿到数据写回缓存再回放；无数据
// → 404 {"detail":"Episode group not found"}。回放的是 TMDB
// 原始 dict（外部载荷透传，字段序口径见规格 DV-8）。
func (s *Server) handleEpisodeGroupDetail(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	groupID := strings.TrimSpace(params["group_id"])
	if groupID != "" {
		if hit, data := s.tmdb.LoadDetailsCache("episode_group", groupID, "en-US"); hit {
			if m, ok := data.(map[string]any); ok {
				writeJSON(w, http.StatusOK, m)
				return
			}
		}
		// Python get_episode_group_detail 把 _get 的全部异常
		// catch 后回 None → 路由 404（与列表路径同口径）。
		data, err := s.tmdb.RawGet(ctx, "/tv/episode_group/"+groupID,
			map[string]string{"language": "en-US"})
		if err == nil && len(data) > 0 {
			s.tmdb.SaveDetailsCache("episode_group", groupID, data, "en-US", data)
			writeJSON(w, http.StatusOK, data)
			return
		}
	}
	writeDetail(w, http.StatusNotFound, "Episode group not found")
}
