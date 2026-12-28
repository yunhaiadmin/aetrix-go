package readapi

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/playsign"
)

// 本文件对齐 _item_dto 的 full 分支、_signed_local_stream_url、
// _url_auth_qs、public_url.client_base_url 与多版本三来源组装。

// clientBaseURL 对齐 public_url.client_base_url。
func (s *Server) clientBaseURL(r *http.Request) string {
	if pub := strings.TrimSpace(s.cfg.Get("EMBY_PUBLIC_URL", "")); pub != "" {
		if strings.HasPrefix(pub, "http://") || strings.HasPrefix(pub, "https://") {
			return stripDefaultPort(strings.TrimSuffix(pub, "/"))
		}
	}
	proto := ""
	host := ""
	if s.trustedProxy(r) {
		if h := r.Header.Get("X-Forwarded-Host"); h != "" {
			host = strings.TrimSpace(strings.Split(h, ",")[0])
		}
		if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
			proto = strings.TrimSpace(strings.Split(p, ",")[0])
		}
	}
	scheme := proto
	if scheme == "" {
		scheme = "http"
		if r.TLS != nil {
			scheme = "https"
		}
	}
	h := host
	if h == "" {
		h = r.Host
	}
	if !validForwardedHost(h) {
		h = r.Host
	}
	return stripDefaultPort(scheme + "://" + h)
}

// trustedProxy 对齐 public_url 的可信代理判定：对端在
// TRUSTED_PROXIES / FORWARDED_ALLOW_IPS 名单内，或 Cloudflare
// 中间件留下的 real_ip 标记（本服务以 X-Aetrix-Real-IP-Mark 头
// 承接同等标记——部署形态差异，见规格 §8.6 注）。
func (s *Server) trustedProxy(r *http.Request) bool {
	if r.Header.Get("X-Aetrix-Real-IP-Mark") == "1" {
		return true
	}
	remote := r.RemoteAddr
	if idx := strings.LastIndex(remote, ":"); idx >= 0 {
		remote = remote[:idx]
	}
	for _, key := range []string{"TRUSTED_PROXIES", "FORWARDED_ALLOW_IPS"} {
		for _, part := range strings.Split(s.cfg.Get(key, ""), ",") {
			if strings.TrimSpace(part) == remote && remote != "" {
				return true
			}
		}
	}
	return false
}

// validForwardedHost 对齐 host 校验：≤255、无空格/路径/userinfo 字符。
func validForwardedHost(h string) bool {
	if h == "" || len(h) > 255 {
		return false
	}
	return !strings.ContainsAny(h, " /\\@?#")
}

// stripDefaultPort 去掉默认端口（80/443）。
func stripDefaultPort(u string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return u
	}
	host := parsed.Host
	if (parsed.Scheme == "http" && strings.HasSuffix(host, ":80")) ||
		(parsed.Scheme == "https" && strings.HasSuffix(host, ":443")) {
		parsed.Host = strings.TrimSuffix(strings.TrimSuffix(host, ":80"), ":443")
	}
	return parsed.String()
}

// urlAuthQs 对齐 _url_auth_qs：有 api_key 用它，否则现签（无条件）。
func (s *Server) urlAuthQs(r *http.Request, user *User, guid string, runtimeSeconds int64) string {
	if apiKey := s.apiKeyFor(r); apiKey != "" {
		return "api_key=" + apiKey
	}
	if user == nil {
		return ""
	}
	ttl := playsign.TTLForRuntime(runtimeSeconds, playsign.RuntimeKnobs(s.store))
	sign, exp := playsign.Issue(s.secret, user.ID, guid, ttl, time.Now().Unix())
	return "uid=" + strconv.FormatInt(user.ID, 10) +
		"&exp=" + strconv.FormatInt(exp, 10) + "&sign=" + sign
}

// signedLocalStreamURL 对齐 _signed_local_stream_url。
func (s *Server) signedLocalStreamURL(dc *dtoCtx, it *Item, base, apiKey string, withSign bool, userID int64) string {
	var signedQs string
	if withSign {
		ttl := playsign.TTLForRuntime(dc.runTimeTicks(it)/10000000, playsign.RuntimeKnobs(s.store))
		sign, exp := playsign.Issue(s.secret, userID, it.GUID, ttl, time.Now().Unix())
		signedQs = "&uid=" + strconv.FormatInt(userID, 10) +
			"&exp=" + strconv.FormatInt(exp, 10) + "&sign=" + sign
	}
	keyQs := ""
	if apiKey != "" {
		keyQs = "&api_key=" + apiKey
	}
	suffix := directStreamSuffix(containerOf(it))
	return base + "/emby/Videos/" + it.GUID + "/stream" + suffix +
		"?static=true&MediaSourceId=" + it.GUID + keyQs + signedQs
}

// fillFullDTO 对齐 _item_dto 的 full 分支。
//
// MediaSources 含整组有效版本（2026-12-22 修）：主条目 it 的源恒在
// [0]（Chapters 复用与旧客户端行为不变），同组其他版本（movie 为
// 三来源合并后的 all；episode 为按码率排序后的 versions）按同序追加，
// 口径与 PlaybackInfo 的 copyVersionSources 对齐。此前只发 1 条主源、
// 其他版本只塞进非标准字段 Versions，Emby 原生客户端（Forward/Rex/
// Infuse）在详情页与 Fields=MediaSources 列表里永远只看到 1 个版本。
// MediaSourceCount 与 MediaSources 等长；Versions 契约不变。
func (dc *dtoCtx) fillFullDTO(dto M, it *Item, base, apiKey, authQs string) {
	s := dc.s
	hostedRow := (it.ItemType == "movie" || it.ItemType == "episode") && strVal(it.FilePath) == ""

	// 版本组：与 Versions 契约同一份来源，先算好供 MediaSources 复用。
	var versions []*Item
	if it.ItemType == "movie" || it.ItemType == "episode" {
		primaryID := it.ID
		if it.MergedIntoID != nil {
			primaryID = *it.MergedIntoID
		}
		switch it.ItemType {
		case "movie":
			var all []*Item
			seen := map[int64]bool{}
			add := func(list []*Item) {
				for _, v := range list {
					if !seen[v.ID] {
						seen[v.ID] = true
						all = append(all, v)
					}
				}
			}
			// 三来源互相独立（各自只查库、不写 dc 状态），并发扇出
			// 后仍按串行版顺序汇合（规格 §20.1）。
			var sibs, alts, group []*Item
			_ = fanout(dc.ctx, 3,
				func(ctx context.Context) error { sibs = dc.versionSiblings(it); return nil },
				func(ctx context.Context) error { alts = dc.alternateVersions(primaryID); return nil },
				func(ctx context.Context) error { group = dc.versionGroupItems(it); return nil },
			)
			add(sibs)
			add(alts)
			add(group)
			sort.SliceStable(all, func(i, j int) bool { return all[i].ID < all[j].ID })
			versions = sortVersionsByBitrate(all)
		case "episode":
			versions = sortVersionsByBitrate(dc.versionGroupItems(it))
		}
		// 先滤掉无权限库的版本，Versions 与 MediaSources 同口径不泄露；
		// 单版本时免解析可见库范围（绝大多数条目）。
		if len(versions) > 1 {
			versions = dc.filterVisibleVersions(it, versions)
		}
		dto["Versions"] = versionEntries(versions, primaryID)
	}

	var sources []any
	if hostedRow {
		sources = []any{}
	} else {
		ms := dc.mediaSource(it, base, apiKey, authQs, true)
		sources = []any{ms}
		withSign := false
		var uid int64
		if it.ItemType == "movie" || it.ItemType == "episode" {
			if strVal(it.FilePath) != "" {
				withSign = dc.signAllowed()
				if dc.user != nil {
					uid = dc.user.ID
				}
				u := s.signedLocalStreamURL(dc, it, base, apiKey, withSign, uid)
				ms["DirectPlayUrl"] = u
				ms["DirectStreamUrl"] = u
			}
		}
		if len(versions) > 1 {
			allowed := dc.allowedLibraries()
			for _, v := range versions {
				if v == nil || v.ID == it.ID {
					continue
				}
				if !dc.versionSourceEligible(v, allowed) {
					continue
				}
				sources = append(sources, dc.versionMediaSource(v, base, apiKey, authQs, withSign, uid))
			}
		}
	}
	dto["MediaSources"] = sources
	dto["MediaSourceCount"] = len(sources)
	// Chapters：复用 MediaSources[0] 已算好的。
	chapters := []any{}
	if list, ok := dto["MediaSources"].([]any); ok && len(list) > 0 {
		if ch, ok := list[0].(M)["Chapters"].([]any); ok && ch != nil {
			chapters = ch
		}
	}
	dto["Chapters"] = chapters
}

// versionEntries 组装 Versions 字段（>1 个版本才发条目，否则空数组）。
func versionEntries(versions []*Item, primaryID int64) []any {
	entries := []any{}
	if len(versions) > 1 {
		for _, v := range versions {
			entries = append(entries, versionDTOEntry(v, primaryID))
		}
	}
	return entries
}

// filterVisibleVersions 去掉用户无权限库的版本（只保留 it 自身与可见
// 库的条目）。单版本或无库范围限制（allowed == nil）时原样返回。
func (dc *dtoCtx) filterVisibleVersions(it *Item, versions []*Item) []*Item {
	if len(versions) <= 1 {
		return versions
	}
	allowed := dc.allowedLibraries()
	if allowed == nil {
		return versions
	}
	out := make([]*Item, 0, len(versions))
	for _, v := range versions {
		if v == nil {
			continue
		}
		if v.ID == it.ID || itemVisible(allowed, v) {
			out = append(out, v)
		}
	}
	return out
}

// versionSourceEligible 判断同组副本能否作为额外 MediaSource 暴露：
// 必须有实体文件（空 FilePath 的宿主/占位行跳过）且在用户可见库内。
func (dc *dtoCtx) versionSourceEligible(v *Item, allowed idSet) bool {
	if v == nil || strings.TrimSpace(strVal(v.FilePath)) == "" {
		return false
	}
	return itemVisible(allowed, v)
}

// versionMediaSource 为同组副本版本组装一条额外 MediaSource。与
// PlaybackInfo 的 copyVersionSources 口径一致：Id 用副本自己的 GUID，
// Name 带版本标签（主源 Name 不变），DirectPlayUrl/DirectStreamUrl 用
// 副本自己的 GUID 签名；MediaStreams 由副本自身流表组装（HDR10 副本
// 的 VideoRange/VideoRangeType/ColorTransfer 等随流字段原样发出）。
func (dc *dtoCtx) versionMediaSource(v *Item, base, apiKey, primaryAuthQs string, withSign bool, userID int64) M {
	src := dc.mediaSource(v, base, apiKey, dc.versionAuthQs(v, apiKey, primaryAuthQs), true)
	u := dc.s.signedLocalStreamURL(dc, v, base, apiKey, withSign, userID)
	src["DirectPlayUrl"] = u
	src["DirectStreamUrl"] = u
	label := versionLabel(v)
	if name := strVal(v.Name); name != "" {
		src["Name"] = name + " · " + label
	} else {
		src["Name"] = label
	}
	return src
}

// versionAuthQs 给副本源内的带凭据地址（字幕 DeliveryUrl 等）配本版本
// 的查询凭据：有 api_key 与主源同用；否则主源带了签名时按副本自己的
// GUID 现签——防盗链验签按路径里的条目 GUID 校验，沿用主源签名会被拒。
func (dc *dtoCtx) versionAuthQs(v *Item, apiKey, primaryAuthQs string) string {
	if apiKey != "" {
		return "api_key=" + apiKey
	}
	if primaryAuthQs == "" || dc.user == nil {
		return ""
	}
	ttl := playsign.TTLForRuntime(dc.runTimeTicks(v)/10000000, playsign.RuntimeKnobs(dc.s.store))
	sign, exp := playsign.Issue(dc.s.secret, dc.user.ID, v.GUID, ttl, time.Now().Unix())
	return "uid=" + strconv.FormatInt(dc.user.ID, 10) +
		"&exp=" + strconv.FormatInt(exp, 10) + "&sign=" + sign
}

// sortVersionsByBitrate 对齐 _sort_versions_by_bitrate（稳定排序）。
func sortVersionsByBitrate(versions []*Item) []*Item {
	out := make([]*Item, len(versions))
	copy(out, versions)
	sort.SliceStable(out, func(i, j int) bool {
		bi, bj := effectiveBitrate(out[i]), effectiveBitrate(out[j])
		if bi != nil && bj != nil {
			return *bi > *bj
		}
		if bi != nil {
			return true
		}
		return false
	})
	return out
}

// versionDTOEntry 对齐 _version_dto_entry。
func versionDTOEntry(s *Item, primaryID int64) M {
	label := versionLabel(s)
	return M{
		"Id":           s.GUID,
		"Name":         label,
		"VersionLabel": label,
		"Height":       intVal(s.Height),
		"Width":        intVal(s.Width),
		"Size":         intVal(s.Size),
		"SizeBytes":    intVal(s.Size),
		"Container":    strVal(s.Container),
		"IsPrimary":    s.ID == primaryID,
	}
}

// versionLabel 对齐 _version_label。
func versionLabel(it *Item) string {
	fp := strVal(it.FilePath)
	name := fp
	if idx := strings.LastIndex(fp, "/"); idx >= 0 {
		name = fp[idx+1:]
	}
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = name[:idx]
	}
	if idx := strings.Index(name, " - "); idx >= 0 {
		return name[idx+3:]
	}
	h := intVal(it.Height)
	switch {
	case h >= 2160:
		return "4K"
	case h >= 1080:
		return "1080p"
	case h >= 720:
		return "720p"
	}
	return "480p"
}

// parentDirOf 对齐 _parent_dir。
func parentDirOf(filePath *string) string {
	fp := strVal(filePath)
	if fp == "" || !strings.Contains(fp, "/") {
		return ""
	}
	return fp[:strings.LastIndex(fp, "/")]
}

// versionBaseName 对齐 _version_base_name。
func versionBaseName(filePath *string) string {
	fp := strVal(filePath)
	if fp == "" || !strings.Contains(fp, "/") {
		return ""
	}
	fname := fp[strings.LastIndex(fp, "/")+1:]
	if idx := strings.LastIndex(fname, "."); idx >= 0 {
		fname = fname[:idx]
	}
	if idx := strings.Index(fname, " - "); idx >= 0 {
		fname = fname[:idx]
	}
	return strings.TrimSpace(fname)
}

// librarySwitches 对齐 dedup.resolve_library_switches：
// {库 id: (mergeSame, enableMerge)}，查不到按 (true, false)。
type libSwitch struct {
	mergeSame   bool
	enableMerge bool
}

func (dc *dtoCtx) librarySwitches(ids []int64) map[int64]libSwitch {
	out := map[int64]libSwitch{}
	uniq := map[int64]bool{}
	var list []int64
	for _, id := range ids {
		if !uniq[id] {
			uniq[id] = true
			list = append(list, id)
		}
	}
	if len(list) == 0 {
		return out
	}
	// 开关列经库表快照取（规格 §20.2；快照失败与旧版查库失败
	// 同口径：out 留空、下方默认填充）。
	if libs, err := dc.s.store.librariesSnapshot(dc.ctx); err == nil {
		byID := make(map[int64]*Library, len(libs))
		for _, l := range libs {
			byID[l.ID] = l
		}
		for _, id := range list {
			if l, ok := byID[id]; ok {
				out[id] = libSwitch{
					mergeSame:   l.MergeSame == nil || *l.MergeSame,
					enableMerge: l.EnableMerge,
				}
			}
		}
	}
	for _, id := range list {
		if _, ok := out[id]; !ok {
			out[id] = libSwitch{mergeSame: true, enableMerge: false}
		}
	}
	return out
}

func (dc *dtoCtx) switchOf(switches map[int64]libSwitch, libraryID *int64) libSwitch {
	if libraryID == nil {
		return libSwitch{mergeSame: true, enableMerge: false}
	}
	if sw, ok := switches[*libraryID]; ok {
		return sw
	}
	return libSwitch{mergeSame: true, enableMerge: false}
}

// versionGroupAllowed 对齐 dedup.version_group_allowed。
func (dc *dtoCtx) versionGroupAllowed(switches map[int64]libSwitch, primaryLib, otherLib *int64) bool {
	sameLib := (primaryLib == nil && otherLib == nil) ||
		(primaryLib != nil && otherLib != nil && *primaryLib == *otherLib)
	if sameLib {
		return dc.switchOf(switches, primaryLib).mergeSame
	}
	return dc.switchOf(switches, primaryLib).enableMerge &&
		dc.switchOf(switches, otherLib).enableMerge
}

// versionSiblings 对齐 _version_siblings（仅 movie）。
func (dc *dtoCtx) versionSiblings(it *Item) []*Item {
	if dc.movieSiblings != nil {
		if out, ok := dc.movieSiblings[it.ID]; ok {
			return out
		}
	}
	if it.ItemType != "movie" {
		return nil
	}
	switches := dc.librarySwitches([]int64{intVal(it.LibraryID)})
	if !dc.switchOf(switches, it.LibraryID).mergeSame {
		return nil
	}
	pdir := parentDirOf(it.FilePath)
	base := versionBaseName(it.FilePath)
	if pdir == "" || base == "" {
		return nil
	}
	cands, err := dc.s.store.queryItems(dc.ctx,
		`SELECT `+itemCols+` FROM emby_items
		 WHERE library_id = $1 AND item_type = 'movie' AND is_hidden = false
		   AND file_path LIKE $2 ORDER BY id`,
		intVal(it.LibraryID), pdir+"/%")
	if err != nil {
		return nil
	}
	var out []*Item
	for _, c := range cands {
		if dc.s.softDelete && c.DeletedAt != nil {
			continue
		}
		if versionBaseName(c.FilePath) == base {
			out = append(out, c)
		}
	}
	return out
}

// alternateVersions 对齐 merge_versions_worker.get_alternate_versions
// （含主记录自身；传递闭包上限 32 层；展示开关过滤）。
func (dc *dtoCtx) alternateVersions(primaryID int64) []*Item {
	if dc.movieAlternates != nil {
		if out, ok := dc.movieAlternates[primaryID]; ok {
			return out
		}
	}
	primary, err := dc.s.store.itemByID(dc.ctx, primaryID)
	if err != nil || primary == nil || primary.DeletedAt != nil {
		return nil
	}
	alternates := []*Item{}
	seen := map[int64]bool{primaryID: true}
	frontier := []int64{primaryID}
	for depth := 0; len(frontier) > 0 && depth < 32; depth++ {
		rows, err := dc.s.store.queryItems(dc.ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE merged_into_id = ANY($1) AND deleted_at IS NULL`, frontier)
		if err != nil {
			break
		}
		var next []int64
		for _, row := range rows {
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			alternates = append(alternates, row)
			next = append(next, row.ID)
		}
		frontier = next
	}
	if len(alternates) > 0 {
		ids := []int64{intVal(primary.LibraryID)}
		for _, a := range alternates {
			ids = append(ids, intVal(a.LibraryID))
		}
		switches := dc.librarySwitches(ids)
		filtered := alternates[:0]
		for _, a := range alternates {
			if dc.versionGroupAllowed(switches, primary.LibraryID, a.LibraryID) {
				filtered = append(filtered, a)
			}
		}
		alternates = filtered
	}
	return append([]*Item{primary}, alternates...)
}

// versionGroupItems 对齐 _version_group_items。
func (dc *dtoCtx) versionGroupItems(it *Item) []*Item {
	if dc.versionGroups != nil {
		if out, ok := dc.versionGroups[it.ID]; ok {
			return out
		}
	}
	if it.ItemType != "movie" && it.ItemType != "episode" {
		return []*Item{it}
	}
	anchor := it
	if it.MergedIntoID != nil {
		primary, err := dc.s.store.itemByID(dc.ctx, *it.MergedIntoID)
		if err == nil && primary != nil && primary.DeletedAt == nil {
			anchor = primary
		}
	}
	group := map[int64]*Item{}
	var rows []*Item
	var err error
	if it.ItemType == "episode" {
		if anchor.SeriesID == nil || anchor.SeasonNumber == nil || anchor.EpisodeNumber == nil {
			return []*Item{it}
		}
		rows, err = dc.s.store.queryItems(dc.ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE item_type = 'episode' AND series_id = $1 AND season_number = $2
			   AND episode_number = $3 AND deleted_at IS NULL`,
			*anchor.SeriesID, *anchor.SeasonNumber, *anchor.EpisodeNumber)
	} else {
		tmdb := strings.TrimSpace(strVal(anchor.TmdbID))
		if tmdb == "" {
			return []*Item{it}
		}
		rows, err = dc.s.store.queryItems(dc.ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE item_type = 'movie' AND tmdb_id = $1 AND deleted_at IS NULL`, tmdb)
	}
	if err != nil {
		return []*Item{it}
	}
	for _, r := range rows {
		group[r.ID] = r
	}
	if len(group) > 0 {
		keys := make([]int64, 0, len(group))
		for id := range group {
			keys = append(keys, id)
		}
		mergedRows, err := dc.s.store.queryItems(dc.ctx,
			`SELECT `+itemCols+` FROM emby_items
			 WHERE merged_into_id = ANY($1) AND deleted_at IS NULL`, keys)
		if err == nil {
			for _, r := range mergedRows {
				if _, ok := group[r.ID]; !ok {
					group[r.ID] = r
				}
			}
		}
	}
	group[anchor.ID] = anchor
	group[it.ID] = it
	out := make([]*Item, 0, len(group))
	for _, r := range group {
		out = append(out, r)
	}
	return out
}

// personItemDTO 对齐 _person_item_dto。
func (dc *dtoCtx) personItemDTO(p *Person) M {
	pid := strconv.FormatInt(p.ID, 10)
	hasImg := p.Image != nil && *p.Image != ""
	if !hasImg {
		n, err := dc.s.store.count(dc.ctx,
			"SELECT COUNT(*) FROM emby_people WHERE name = $1 AND image IS NOT NULL AND image <> ''", strVal(p.Name))
		hasImg = err == nil && n > 0
	}
	imageTags := M{}
	if hasImg {
		imageTags["Primary"] = pid
	}
	providerIDs := M{}
	if p.PersonTmdbID != nil && *p.PersonTmdbID != "" && isAllDigits(*p.PersonTmdbID) {
		providerIDs["Tmdb"] = *p.PersonTmdbID
	}
	return M{
		"Name":              strVal(p.Name),
		"Id":                pid,
		"ServerId":          dc.s.serverID,
		"Type":              "Person",
		"IsFolder":          false,
		"MediaType":         "Unknown",
		"ImageTags":         imageTags,
		"BackdropImageTags": []any{},
		"ImageBlurHashes":   M{},
		"Genres":            []any{},
		"Tags":              []any{},
		"People":            []any{},
		"Studios":           []any{},
		"ProviderIds":       providerIDs,
		"UserData": M{
			"PlaybackPositionTicks": int64(0),
			"PlayCount":             int64(0),
			"Played":                false,
			"IsFavorite":            false,
			"PlayedPercentage":      float64(0),
			"ItemId":                pid,
			"Key":                   pid,
		},
	}
}

// personByID 按行 id 取演员。
func (dc *dtoCtx) personByID(id int64) *Person {
	var p Person
	// sort_order 可空（审计 R5）：*int64 中转扫，NULL 落 0。
	var sortOrder *int64
	err := dc.s.store.pool.QueryRow(dc.ctx,
		`SELECT id, item_id, name, role, image, sort_order, person_tmdb_id
		 FROM emby_people WHERE id = $1`, id).Scan(
		&p.ID, &p.ItemID, &p.Name, &p.Role, &p.Image, &sortOrder, &p.PersonTmdbID)
	if err != nil {
		return nil
	}
	if sortOrder != nil {
		p.SortOrder = *sortOrder
	}
	return &p
}
