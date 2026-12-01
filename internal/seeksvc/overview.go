package seeksvc

// GET /api/admin/servers/overview 的移植（load → live 探测 →
// build 三段，与 api/servers.py 的 _overview 同构）。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

var entryLabels = map[string]string{
	"managed_ea": "后端服（EA）出流",
	"external":   "已有 Emby 服出流",
	"panel":      "面板自己出流",
}

// libraryCounts 对齐 _library_counts。
func (s *Service) libraryCounts(ctx context.Context, realmID int64) (*Obj, map[int64]int64, int64, error) {
	rows, err := s.deps.Pool.Query(ctx,
		`SELECT node_id FROM emby_libraries WHERE realm_id IS NULL OR realm_id = $1`, realmID)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	byNode := map[int64]int64{}
	var total, unassigned int64
	for rows.Next() {
		var nodeID *int64
		if err := rows.Scan(&nodeID); err != nil {
			return nil, nil, 0, err
		}
		total++
		if nodeID == nil {
			unassigned++
		} else {
			byNode[*nodeID]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	byNodeObj := NewObj()
	for id, n := range byNode {
		byNodeObj.Set(fmt.Sprintf("%d", id), n)
	}
	return NewObj().
		Set("total", total).
		Set("unassigned", unassigned).
		Set("by_node", byNodeObj), byNode, unassigned, nil
}

// mountSummary 对齐 _mount_summary。
func (s *Service) mountSummary(ctx context.Context, realmID int64) *Obj {
	health := s.readEAHealth(ctx, s.deps.Pool, &realmID)
	okVal, _ := health.Get("ok")
	checkedAt, _ := health.Get("checked_at")
	errVal, _ := health.Get("error")
	mountsVal, _ := health.Get("mounts")
	mounts, _ := mountsVal.([]any)
	var total, failed int64
	unreachable := []any{}
	for _, m := range mounts {
		md, ok := m.(map[string]any)
		if !ok {
			continue
		}
		total++
		if mok, has := md["ok"]; has && mok == false {
			failed++
			name := strOf(md["name"])
			if name == "" {
				if idv, has := md["id"]; has && idv != nil {
					name = fmt.Sprintf("#%v", idv)
				} else {
					name = "#"
				}
			}
			unreachable = append(unreachable, name)
		}
	}
	errText := strOf(errVal)
	return NewObj().
		Set("ok", pyTruthy(okVal)).
		Set("checked_at", checkedAt).
		Set("error", errText).
		Set("total", total).
		Set("failed_count", failed).
		Set("unreachable", unreachable).
		Set("never_checked", total == 0 && checkedAt == nil && errText == "")
}

// ServersOverview 对齐 GET /api/admin/servers/overview。
func (s *Service) ServersOverview(ctx context.Context, live bool, realmParam *int64) (*Obj, *Error) {
	q := s.deps.Pool
	// ---------- load ----------
	var scopeID *int64
	if realmParam != nil && *realmParam == 0 {
		scopeID = nil
	} else if realmParam != nil {
		scopeID = realmParam
	} else {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		scopeID = &active
	}
	var realmRows []*RealmRow
	if scopeID != nil {
		realm, err := s.getRealm(ctx, q, scopeID)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		if realm != nil {
			realmRows = []*RealmRow{realm}
		}
	} else {
		realms, err := s.listRealms(ctx, q, true)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		realmRows = realms
	}
	allServers, err := s.realmScopeServers(ctx, q, scopeID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	var entries []*ServerRow
	for _, srv := range allServers {
		if _, isLegacy := legacyPrefix[srv.Kind]; isLegacy {
			entries = append(entries, srv)
		}
	}
	type idURL struct {
		id  int64
		url string
	}
	var identityTargets []idURL
	for _, srv := range entries {
		if srv.Kind == "ea" && srv.IsEnabled {
			identityTargets = append(identityTargets, idURL{srv.ID, srv.URL})
		}
	}
	type realmURL struct {
		realmID int64
		url     string
	}
	var mountTargets []realmURL
	for _, realm := range realmRows {
		rows, err := s.realmScopeServers(ctx, q, &realm.ID)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		for _, srv := range rows {
			if srv.Kind == "ea" && srv.IsActive && srv.IsEnabled {
				mountTargets = append(mountTargets, realmURL{realm.ID, srv.URL})
				break
			}
		}
	}
	// ---------- live ----------
	identityResults := map[int64]map[string]any{}
	if live && len(identityTargets) > 0 {
		total := 8*len(identityTargets) + 5
		if total > 60 {
			total = 60
		}
		probeCtx, cancel := context.WithTimeout(ctx, time.Duration(total)*time.Second)
		results := make([]map[string]any, len(identityTargets))
		var wg sync.WaitGroup
		for i, target := range identityTargets {
			wg.Add(1)
			go func(i int, target idURL) {
				defer wg.Done()
				defer func() { _ = recover() }()
				results[i] = s.FetchNodeIdentityTimeout(probeCtx, target.url, 8*time.Second)
			}(i, target)
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		timedOut := false
		select {
		case <-done:
		case <-probeCtx.Done():
			timedOut = true
		}
		cancel()
		if timedOut {
			for _, target := range identityTargets {
				identityResults[target.id] = map[string]any{
					"ok": false, "error": fmt.Sprintf("探测总超时（>%d s）", total)}
			}
		} else {
			for i, target := range identityTargets {
				if results[i] == nil {
					identityResults[target.id] = map[string]any{"ok": false, "error": "节点身份探测失败"}
				} else {
					identityResults[target.id] = results[i]
				}
			}
		}
	}
	if live {
		for _, target := range mountTargets {
			_, _ = s.RefreshMountHealth(ctx, q, target.url, &target.realmID)
		}
	}
	// ---------- build ----------
	legacyID, err := s.legacyRealmID(ctx, q)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	activeRealm, err := s.activeRealmID(ctx, q)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	rowList := []any{}
	var totalWarnings int64
	var totalOnline int64
	var totalLibraries, totalUnassigned int64
	realmPayloads := []any{}
	for _, realm := range realmRows {
		realmServers, err := s.realmScopeServers(ctx, q, &realm.ID)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		var realmEntries []*ServerRow
		for _, srv := range realmServers {
			if _, isLegacy := legacyPrefix[srv.Kind]; isLegacy {
				realmEntries = append(realmEntries, srv)
			}
		}
		libCounts, byNode, unassigned, err := s.libraryCounts(ctx, realm.ID)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		totalLibraries += mustTotal(libCounts)
		totalUnassigned += unassigned
		var eaCount int64
		for _, srv := range realmServers {
			if srv.Kind == "ea" {
				eaCount++
			}
		}
		mounts := s.mountSummary(ctx, realm.ID)
		for _, srv := range realmEntries {
			data, err := s.Serialize(ctx, q, srv)
			if err != nil {
				return nil, Errf(500, "%s", err.Error())
			}
			warnings := []any{}
			registeredKey := strings.TrimSpace(srv.NodeKey)
			identity := NewObj()
			probe := identityResults[srv.ID]
			if live && probe != nil {
				if pyTruthy(probe["ok"]) {
					payload, _ := probe["data"].(map[string]any)
					if payload == nil {
						payload = map[string]any{}
					}
					nodeInfo, _ := payload["node"].(map[string]any)
					if nodeInfo == nil {
						nodeInfo = map[string]any{}
					}
					// 字段出处逐字对 Python：node_key/node_name/
					// realm_name/filtering 取 payload.node；
					// realm_slug/claimed/libraries 取 payload 顶层。
					reportedKey := strings.TrimSpace(strOf(nodeInfo["node_key"]))
					reportedSlug := strOf(payload["realm_slug"])
					nodeRealmName := strOf(nodeInfo["realm_name"])
					claimed := pyTruthy(payload["claimed"])
					libsVal, _ := payload["libraries"].([]any)
					identity = NewObj().
						Set("ok", true).
						Set("claimed", claimed).
						Set("node_key", strOf(nodeInfo["node_key"])).
						Set("node_name", strOf(nodeInfo["node_name"])).
						Set("realm_slug", reportedSlug).
						Set("realm_name", nodeRealmName).
						Set("libraries", int64(len(libsVal))).
						Set("filtering", pyTruthy(nodeInfo["filtering"]))
					if strings.TrimSpace(reportedSlug) != "" && realm.Slug != "" && strings.TrimSpace(reportedSlug) != realm.Slug {
						warnings = append(warnings, fmt.Sprintf(
							"这台 EA 自称属于「%s」（%s），但面板把它登记在「%s」——两边不一致，请核对 EA 的 REALM 或面板的归属服",
							firstNonEmpty(nodeRealmName, strings.TrimSpace(reportedSlug)), strings.TrimSpace(reportedSlug), realm.Name))
					}
					switch {
					case reportedKey != "" && !claimed:
						warnings = append(warnings, fmt.Sprintf(
							"EA 上报的 NODE_KEY「%s」在面板的服务器清单里认领不到对应记录", reportedKey))
					case reportedKey != "" && registeredKey != "" && reportedKey != registeredKey:
						warnings = append(warnings, fmt.Sprintf(
							"EA 上报的 NODE_KEY「%s」与面板登记的「%s」不一致", reportedKey, registeredKey))
					case reportedKey == "" && registeredKey != "":
						warnings = append(warnings,
							"面板给这台入口登记了 NODE_KEY，但它自己没配——请核对 EA 的 NODE_KEY")
					}
				} else {
					errText := strOf(probe["error"])
					if errText == "" {
						errText = "节点身份探测失败"
					}
					identity = NewObj().Set("ok", false).Set("error", errText)
					warnings = append(warnings, fmt.Sprintf("节点身份探测失败：%s", errText))
				}
			}
			assigned := byNode[srv.ID]
			var librariesUnassigned int64
			if srv.Kind == "ea" {
				if registeredKey == "" && eaCount > 1 {
					warnings = append(warnings,
						"这个服有多台 EA，但这台没配 NODE_KEY：面板无法把媒体库分配给它")
				}
				librariesUnassigned = unassigned
				neverChecked := false
				if v, has := mounts.Get("never_checked"); has {
					neverChecked = pyTruthy(v)
				}
				failedCount := int64(0)
				if v, has := mounts.Get("failed_count"); has {
					failedCount, _ = intOf(v)
				}
				totalCount := int64(0)
				if v, has := mounts.Get("total"); has {
					totalCount, _ = intOf(v)
				}
				mountErr := ""
				if v, has := mounts.Get("error"); has {
					mountErr = strOf(v)
				}
				switch {
				case neverChecked:
					warnings = append(warnings,
						"还没做过这台 EA 视角的挂载体检，无法说明它能不能碰到面板里配的存储")
				case failedCount > 0:
					unreachVal, _ := mounts.Get("unreachable")
					unreach, _ := unreachVal.([]any)
					names := []string{}
					for i, u := range unreach {
						if i >= 5 {
							break
						}
						names = append(names, strOf(u))
					}
					warnings = append(warnings, fmt.Sprintf(
						"有 %d / %d 条挂载从这台 EA 不可达：%s",
						failedCount, totalCount, strings.Join(names, "、")))
				case mountErr != "":
					warnings = append(warnings, fmt.Sprintf("挂载体检失败：%s", mountErr))
				}
			}
			if srv.LastCheckOK != nil && !*srv.LastCheckOK {
				msg := srv.LastCheckMessage
				if msg == "" {
					msg = "未知原因"
				}
				warnings = append(warnings, fmt.Sprintf("最近一次连接失败：%s", msg))
			} else if srv.LastCheckOK == nil {
				warnings = append(warnings, "还没有体检过这台入口（点「测试」或「体检」）")
			}
			if srv.LastCheckOK != nil && *srv.LastCheckOK {
				totalOnline++
			}
			totalWarnings += int64(len(warnings))
			row := data
			row.Set("realm_slug", realm.Slug)
			row.Set("realm_is_default", legacyID != nil && realm.ID == *legacyID)
			row.Set("is_entry", true)
			row.Set("is_current_entry", srv.IsActive && srv.IsEnabled)
			row.Set("identity", identity)
			if srv.Kind == "ea" {
				row.Set("mounts", mounts)
			} else {
				row.Set("mounts", nil)
			}
			row.Set("libraries_assigned", assigned)
			row.Set("libraries_unassigned", librariesUnassigned)
			row.Set("warnings", warnings)
			rowList = append(rowList, row)
		}
		// realm payload
		realmObj, err := s.SerializeRealm(ctx, q, realm)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		mode, err := s.realmConfig(ctx, q, "emby_active_mode", &realm.ID, "managed_ea")
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		if mode == "" {
			mode = "managed_ea"
		}
		var entryURL string
		if mode == "external" {
			entryURL, err = s.realmConfig(ctx, q, "emby_external_url", &realm.ID, "")
		} else {
			entryURL, err = s.realmConfig(ctx, q, "emby_managed_url", &realm.ID, "")
		}
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		label := entryLabels[mode]
		if label == "" {
			label = mode
		}
		var activeEntry *ServerRow
		for _, srv := range realmEntries {
			if srv.IsActive && srv.IsEnabled {
				activeEntry = srv
				break
			}
		}
		entry := NewObj().
			Set("mode", mode).
			Set("label", label).
			Set("url", entryURL)
		if activeEntry != nil {
			entry.Set("server_id", activeEntry.ID).Set("server_name", activeEntry.Name)
		} else {
			entry.Set("server_id", nil).Set("server_name", "")
		}
		realmObj.Set("entry", entry)
		realmObj.Set("libraries", libCounts)
		realmObj.Set("mounts", mounts)
		realmWarnings := []any{}
		if len(realmEntries) > 0 && activeEntry == nil {
			realmWarnings = append(realmWarnings,
				"这个服还没有「当前使用」的入口：去下面那一行点「设为当前」")
		}
		if len(realmEntries) == 0 {
			w := "这个服还没有添加任何 Emby 入口（EA 或已有 Emby 服）"
			if mode == "panel" {
				w += "；当前由面板自己出流，单机单服部署可以保持这样"
			} else {
				w += "；请添加一台后端服（EA）或已有的 Emby 服"
			}
			realmWarnings = append(realmWarnings, w)
		}
		// 注意：totals.warnings 只累计行级 warnings，服级不计
		// （Python totals 同口径）。
		realmObj.Set("warnings", realmWarnings)
		realmPayloads = append(realmPayloads, realmObj)
	}
	summary, err := s.Summary(ctx, q, scopeID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	var scopeVal any
	if scopeID != nil {
		scopeVal = *scopeID
	}
	return NewObj().
		Set("realm_id", scopeVal).
		Set("active_realm_id", activeRealm).
		Set("live", live).
		Set("realms", realmPayloads).
		Set("rows", rowList).
		Set("totals", NewObj().
			Set("entry", int64(len(rowList))).
			Set("online", totalOnline).
			Set("warnings", totalWarnings).
			Set("libraries", totalLibraries).
			Set("libraries_unassigned", totalUnassigned)).
		Set("summary", summary).
		Set("kinds", ServerKindsJSON()), nil
}

func mustTotal(counts *Obj) int64 {
	v, _ := counts.Get("total")
	n, _ := intOf(v)
	return n
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
