package readapi

import (
	"strings"
)

// 本文件是 _item_dto 本体（api.py 963–1238）与 _image_blur_hashes。

// blurHashes 对齐 _image_blur_hashes。
func (dc *dtoCtx) blurHashes(it *Item) M {
	posterHash := strVal(it.PosterBlurHash)
	backdropHash := strVal(it.BackdropBlurHash)
	if it.ItemType == "episode" || it.ItemType == "season" {
		needPoster := posterHash == "" && strVal(it.PosterPath) == "" && strVal(it.PrimaryImageURL) == ""
		needBackdrop := backdropHash == "" && strVal(it.BackdropPath) == "" && strVal(it.BackdropImageURL) == ""
		if needPoster || needBackdrop {
			var parents []*Item
			if it.ParentID != nil {
				if p := dc.relation(it.ParentID); p != nil && dc.visibleInSession(p) {
					parents = append(parents, p)
				}
			}
			if series := dc.relation(it.SeriesID); series != nil {
				dup := false
				for _, p := range parents {
					if p.ID == series.ID {
						dup = true
					}
				}
				if !dup {
					parents = append(parents, series)
				}
			}
			for _, parent := range parents {
				if needPoster && posterHash == "" {
					posterHash = strVal(parent.PosterBlurHash)
				}
				if needBackdrop && backdropHash == "" {
					backdropHash = strVal(parent.BackdropBlurHash)
				}
				if posterHash != "" && backdropHash != "" {
					break
				}
			}
		}
	}
	out := M{}
	if posterHash != "" {
		out["Primary"] = M{"1": posterHash}
	}
	if backdropHash != "" {
		out["Backdrop"] = M{"1": backdropHash}
	}
	return out
}

// visibleInSession 对齐 soft_delete._visible_in_session：软删关闭时恒
// 可见；开启时 deleted_at 为空才可见。
func (dc *dtoCtx) visibleInSession(it *Item) bool {
	if !dc.s.softDelete {
		return true
	}
	return it.DeletedAt == nil
}

// itemDTO 对齐 _item_dto。base 为客户端 base URL；full 为详情面；
// apiKey/authQs 仅 full 时用（MediaSource 地址组装）。
func (dc *dtoCtx) itemDTO(it *Item, base string, full bool, apiKey, authQs string) M {
	s := dc.s
	downloadOK := s.downloadOK(dc.ctx)
	dto := M{
		"Name":                       dc.displayName(it),
		"SortName":                   firstNonEmpty(strVal(it.SortName), strVal(it.Name)),
		"Id":                         it.GUID,
		"ServerId":                   s.serverID,
		"Etag":                       itemEtag(it),
		"Type":                       embyType(it.ItemType),
		"IsFolder":                   it.ItemType == "series" || it.ItemType == "season",
		"MediaType":                  "Video",
		"LocationType":               "FileSystem",
		"IsHidden":                   false,
		"CanDelete":                  false,
		"CanDownload":                downloadOK,
		"SupportsSync":               false,
		"SupportsContentDownloading": downloadOK,
		"LockData":                   false,
		"LockedFields":               []any{},
		"Genres":                     dc.genresOf(it),
		"GenreItems":                 []any{},
		"Tags":                       strListAny(splitCommaRaw(it.Tags)),
		"Taglines":                   []any{},
		"Studios":                    studiosDTO(it),
		"Countries":                  strListAny(splitCommaRaw(it.Countries)),
		"Languages":                  strListAny(splitCommaRaw(it.Languages)),
		"People":                     dc.peopleDTO(it),
		"RemoteTrailers":             []any{},
		"ExternalUrls":               externalURLs(it),
		"Subviews":                   []any{},
		"BackdropImageTags":          dc.backdropImageTags(it),
		"ImageTags":                  dc.primaryImageTags(it),
		"ImageBlurHashes":            dc.blurHashes(it),
		"ProviderIds":                dc.providerIDs(it),
		"UserData":                   dc.userDataDTO(it),
		"MediaSources":               []any{},
		"PrimaryImageAspectRatio":    0.6666667,
		"SyncStatus":                 "Synced",
	}
	if it.ItemType == "series" {
		dto["Status"] = "Continuing"
	}
	if it.ProductionYear != nil && *it.ProductionYear != 0 {
		dto["ProductionYear"] = *it.ProductionYear
	}
	if it.CommunityRating != nil && *it.CommunityRating != 0 {
		dto["CommunityRating"] = *it.CommunityRating
	}
	if it.OfficialRating != nil && *it.OfficialRating != "" {
		dto["OfficialRating"] = *it.OfficialRating
	}
	ov := strVal(it.Overview)
	if !full && ov != "" {
		ov = truncateRunes(ov, 300)
	}
	if ov != "" {
		dto["Overview"] = ov
	}
	if it.PremiereDate != nil {
		dto["PremiereDate"] = isoZ(it.PremiereDate)
	}
	if it.DateAdded != nil {
		dto["DateCreated"] = isoZ(it.DateAdded)
	}
	dto["RunTimeTicks"] = dc.runTimeTicks(it)
	dto["Container"] = strVal(it.Container)
	if it.Bitrate != nil && *it.Bitrate != 0 {
		dto["Bitrate"] = *it.Bitrate
	}
	if it.Width != nil && *it.Width != 0 {
		dto["Width"] = *it.Width
	}
	if it.Height != nil && *it.Height != 0 {
		dto["Height"] = *it.Height
	}
	if it.VideoCodec != nil && *it.VideoCodec != "" {
		dto["VideoCodec"] = *it.VideoCodec
	}
	if it.AudioCodec != nil && *it.AudioCodec != "" {
		dto["AudioCodec"] = *it.AudioCodec
	}
	dto["IsHD"] = intVal(it.Height) >= 720
	if it.OriginalTitle != nil && *it.OriginalTitle != "" {
		dto["OriginalTitle"] = *it.OriginalTitle
	}
	if cc := dc.childCount(it); cc != nil {
		dto["ChildCount"] = *cc
	}
	if rc := dc.recursiveItemCount(it); rc != nil {
		dto["RecursiveItemCount"] = *rc
	}
	if it.ItemType == "series" {
		dto["UserData"].(M)["UnplayedItemCount"] = dc.unplayedFor(it)
	}
	if it.ItemType == "episode" {
		var seriesID, seriesName, seasonID, seasonName any
		if series := dc.relation(it.SeriesID); series != nil {
			seriesID = series.GUID
			seriesName = strVal(series.Name)
		}
		if parent := dc.relation(it.ParentID); parent != nil {
			seasonID = parent.GUID
			seasonName = strVal(parent.Name)
		}
		dto["SeriesId"] = seriesID
		dto["SeriesName"] = seriesName
		dto["SeasonId"] = seasonID
		dto["SeasonName"] = seasonName
		dto["ParentIndexNumber"] = it.SeasonNumber
		dto["IndexNumber"] = it.EpisodeNumber
	}
	if it.ItemType == "season" {
		var seriesID, seriesName any
		if series := dc.relation(it.SeriesID); series != nil {
			seriesID = series.GUID
			seriesName = strVal(series.Name)
		}
		dto["SeriesId"] = seriesID
		dto["SeriesName"] = seriesName
		dto["IndexNumber"] = dc.effectiveSeasonNumberResolved(it)
	}
	if full {
		dc.fillFullDTO(dto, it, base, apiKey, authQs)
	}
	return dto
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// truncateRunes 按码点截断（Python str[:300] 口径）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// studiosDTO 对齐 Studios 的 [{"Name": s, "Id": s}]。
func studiosDTO(it *Item) []any {
	out := []any{}
	for _, name := range splitCommaRaw(it.Studios) {
		out = append(out, M{"Name": name, "Id": name})
	}
	return out
}

// primaryImageTags 对齐 ImageTags 条件（自身有图或 episode/season
// 回退链有图）。
func (dc *dtoCtx) primaryImageTags(it *Item) M {
	if strVal(it.PosterPath) != "" || strVal(it.PrimaryImageURL) != "" {
		return M{"Primary": "1"}
	}
	if (it.ItemType == "episode" || it.ItemType == "season") &&
		dc.s.firstImage(dc, it, "Primary") != "" {
		return M{"Primary": "1"}
	}
	return M{}
}

// backdropImageTags 对齐 BackdropImageTags 条件。
func (dc *dtoCtx) backdropImageTags(it *Item) []any {
	if strVal(it.BackdropPath) != "" || strVal(it.BackdropImageURL) != "" {
		return []any{"1"}
	}
	if (it.ItemType == "episode" || it.ItemType == "season") &&
		dc.s.firstImage(dc, it, "Backdrop") != "" {
		return []any{"1"}
	}
	return []any{}
}

// effectiveSeasonNumberResolved 对齐 _effective_season_number_resolved。
func (dc *dtoCtx) effectiveSeasonNumberResolved(row *Item) *int64 {
	if dc.prefetched {
		if v, ok := dc.seasonEff[row.ID]; ok {
			return v
		}
	}
	if v := effectiveSeasonNumber(row, nil); v != nil {
		return v
	}
	epMap, err := dc.epSeasonNumbersByParent([]int64{row.ID})
	if err != nil {
		return nil
	}
	return effectiveSeasonNumber(row, epMap)
}

var _ = strings.TrimSpace
