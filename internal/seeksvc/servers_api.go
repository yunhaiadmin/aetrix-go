package seeksvc

// api/servers.py 端点层的移植（校验/事务切分/响应拼装在此，
// 领域逻辑在 servers.go / realms.go / ops.go / nodeclient.go）。

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// ServerInput 是 ServerPayload 过 pydantic 校验后的形态。
type ServerInput struct {
	Name      string
	Kind      string
	URL       string
	Config    map[string]any
	IsEnabled bool
	Remark    string
	RealmID   *int64
	Shared    bool
}

// checkKind 对齐 _check_kind。
func checkKind(kind string) (string, *Error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if metaOf(k) == nil {
		return "", Errf(400, "服务器类型必须是：ea、emby、moviepilot、qbittorrent")
	}
	return k, nil
}

// checkURL 对齐 _check_url。
func checkURL(raw string) (string, *Error) {
	u, err := validateURL(raw)
	if err != nil {
		return "", Errf(400, "%s", err.Error())
	}
	return u, nil
}

// missingRequired 对齐 _missing_required。
func missingRequired(kind string, config *Obj) string {
	switch kind {
	case "qbittorrent":
		if strings.TrimSpace(objString(config, "username")) == "" {
			return "qBittorrent 需要用户名（Web UI 的登录名）"
		}
	case "moviepilot":
		if strings.TrimSpace(objString(config, "api_token")) == "" {
			return "MoviePilot 需要填写 API 密钥（API_TOKEN）"
		}
	}
	return ""
}

// nameConflict 对齐 _name_conflict（name.strip() 相等）。
func (s *Service) nameConflict(ctx context.Context, q Querier, name string, excludeID *int64) (bool, error) {
	target := strings.TrimSpace(name)
	rows, err := q.Query(ctx, `SELECT id, name FROM remote_servers`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var n string
		if err := rows.Scan(&id, &n); err != nil {
			return false, err
		}
		if excludeID != nil && id == *excludeID {
			continue
		}
		if strings.TrimSpace(n) == target {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ServersList 对齐 GET /api/admin/servers。
func (s *Service) ServersList(ctx context.Context, realmParam *int64) (*Obj, *Error) {
	q := s.deps.Pool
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
	servers, err := s.realmScopeServers(ctx, q, scopeID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	items := make([]any, 0, len(servers))
	for _, srv := range servers {
		ser, err := s.Serialize(ctx, q, srv)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		items = append(items, ser)
	}
	summary, err := s.Summary(ctx, q, scopeID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	active, err := s.activeRealmID(ctx, q)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	realms, err := s.listRealms(ctx, q, true)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	realmList := make([]any, 0, len(realms))
	for _, r := range realms {
		realmList = append(realmList, NewObj().
			Set("id", r.ID).Set("name", r.Name).Set("slug", r.Slug))
	}
	var scopeVal any
	if scopeID != nil {
		scopeVal = *scopeID
	}
	return NewObj().
		Set("servers", items).
		Set("kinds", ServerKindsJSON()).
		Set("summary", summary).
		Set("realm_id", scopeVal).
		Set("active_realm_id", active).
		Set("realms", realmList), nil
}

// ServersSummaryAll 对齐 GET /api/admin/servers/summary（跨服）。
func (s *Service) ServersSummaryAll(ctx context.Context) (*Obj, *Error) {
	summary, err := s.Summary(ctx, s.deps.Pool, nil)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	return summary, nil
}

// CreateServer 对齐 POST /api/admin/servers。
func (s *Service) CreateServer(ctx context.Context, admin *UserRef, in *ServerInput) (*Obj, *Error) {
	q := s.deps.Pool
	kind, herr := checkKind(in.Kind)
	if herr != nil {
		return nil, herr
	}
	url, herr := checkURL(in.URL)
	if herr != nil {
		return nil, herr
	}
	name := in.Name
	conflict, err := s.nameConflict(ctx, q, name, nil)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if conflict {
		return nil, Errf(409, "已经有同名服务器了，换个名字吧")
	}
	config := onlyKnown(kind, objFromPlainMap(in.Config))
	if msg := missingRequired(kind, config); msg != "" {
		return nil, Errf(400, "%s", msg)
	}
	shared := in.Shared && pushTargets[kind]
	var realmID *int64
	if !shared {
		if in.RealmID != nil {
			realmID = in.RealmID
		} else {
			active, err := s.activeRealmID(ctx, q)
			if err != nil {
				return nil, Errf(500, "%s", err.Error())
			}
			realmID = &active
		}
	}
	remark := in.Remark
	configText := pyJSONDumps(config)
	tx, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	var newID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO remote_servers (name, kind, url, config, is_enabled, is_active, remark, realm_id)
		 VALUES ($1, $2, $3, $4, $5, false, $6, $7) RETURNING id`,
		name, kind, url, configText, in.IsEnabled, remark, realmID).Scan(&newID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	server, err := s.getServer(ctx, tx, newID)
	if err != nil || server == nil {
		return nil, Errf(500, "%s", errStr(err))
	}
	probe, err := s.ProbeAndStore(ctx, tx, server)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if s.deps.Audit != nil {
		targetType := "server"
		okVal, _ := probe.Get("ok")
		details := map[string]any{"kind": kind, "ok": pyTruthy(okVal), "url": url}
		_ = s.deps.Audit(ctx, tx, admin.ID, "create_server", targetType, &newID, details, "")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	fresh, err := s.getServer(ctx, q, newID)
	if err != nil || fresh == nil {
		return nil, Errf(500, "%s", errStr(err))
	}
	ser, err := s.Serialize(ctx, q, fresh)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	return NewObj().
		Set("success", true).
		Set("server", ser).
		Set("probe", probe), nil
}

// UpdateServer 对齐 PUT /api/admin/servers/{id}。
func (s *Service) UpdateServer(ctx context.Context, admin *UserRef, serverID int64, in *ServerInput) (*Obj, *Error) {
	q := s.deps.Pool
	server, err := s.getServer(ctx, q, serverID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if server == nil {
		return nil, Errf(404, "服务器不存在")
	}
	kind, herr := checkKind(in.Kind)
	if herr != nil {
		return nil, herr
	}
	url, herr := checkURL(in.URL)
	if herr != nil {
		return nil, herr
	}
	conflict, err := s.nameConflict(ctx, q, in.Name, &serverID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if conflict {
		return nil, Errf(409, "已经有同名服务器了，换个名字吧")
	}
	oldKind := server.Kind
	kindChanged := kind != oldKind
	var config *Obj
	if kindChanged {
		config = onlyKnown(kind, objFromPlainMap(in.Config))
	} else {
		config = mergeConfig(kind, parseConfig(server.ConfigRaw), objFromPlainMap(in.Config))
	}
	if msg := missingRequired(kind, config); msg != "" {
		return nil, Errf(400, "%s", msg)
	}
	shared := in.Shared && pushTargets[kind]
	realmID := server.RealmID
	if shared {
		realmID = nil
	} else if in.RealmID != nil {
		realm, err := s.getRealm(ctx, q, in.RealmID)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		if realm == nil {
			return nil, Errf(400, "服不存在: #%d", *in.RealmID)
		}
		realmID = in.RealmID
	}
	isActive := server.IsActive
	tx, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if _, isLegacy := legacyPrefix[oldKind]; kindChanged && isLegacy {
		legacyRealm := realmID
		if err := s.deactivateLegacy(ctx, tx, oldKind, legacyRealm); err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		isActive = false
	}
	remark := in.Remark
	if _, err := tx.Exec(ctx,
		`UPDATE remote_servers SET name = $1, kind = $2, url = $3, config = $4,
		 is_enabled = $5, is_active = $6, remark = $7, realm_id = $8,
		 updated_at = $9 WHERE id = $10`,
		in.Name, kind, url, pyJSONDumps(config), in.IsEnabled, isActive, remark, realmID, wallNow(), serverID); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	// probe_and_store + sync_entry（各自的提交点合并为一笔事务）
	fresh, err := s.getServer(ctx, q, serverID)
	if err != nil || fresh == nil {
		return nil, Errf(500, "%s", errStr(err))
	}
	tx2, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed2 := false
	defer func() {
		if !committed2 {
			_ = tx2.Rollback(ctx)
		}
	}()
	probe, err := s.ProbeAndStore(ctx, tx2, fresh)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	probeOK := false
	if v, has := probe.Get("ok"); has {
		probeOK = pyTruthy(v)
	}
	cur, err := s.getServer(ctx, tx2, serverID)
	if err != nil || cur == nil {
		return nil, Errf(500, "%s", errStr(err))
	}
	if _, isLegacy := legacyPrefix[cur.Kind]; !cur.IsEnabled && cur.IsActive && isLegacy {
		if _, err := tx2.Exec(ctx,
			`UPDATE remote_servers SET is_active = false, updated_at = $2 WHERE id = $1`,
			serverID, wallNow()); err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		if err := s.deactivateLegacy(ctx, tx2, cur.Kind, cur.RealmID); err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
	} else if _, isLegacy := legacyPrefix[cur.Kind]; cur.IsActive && isLegacy {
		if err := s.syncLegacy(ctx, tx2, cur, &probeOK, false); err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
	}
	if s.deps.Audit != nil {
		targetType := "server"
		details := map[string]any{"kind": kind, "ok": probeOK}
		_ = s.deps.Audit(ctx, tx2, admin.ID, "update_server", targetType, &serverID, details, "")
	}
	if err := tx2.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed2 = true
	final, err := s.getServer(ctx, q, serverID)
	if err != nil || final == nil {
		return nil, Errf(500, "%s", errStr(err))
	}
	ser, err := s.Serialize(ctx, q, final)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	return NewObj().
		Set("success", true).
		Set("server", ser).
		Set("probe", probe), nil
}

// TestServerPayload 对齐 POST /api/admin/servers/test。
func (s *Service) TestServerPayload(ctx context.Context, kindRaw, urlRaw string, configIn map[string]any, serverID *int64) (*Obj, *Error) {
	kind, herr := checkKind(kindRaw)
	if herr != nil {
		return nil, herr
	}
	url, herr := checkURL(urlRaw)
	if herr != nil {
		return nil, herr
	}
	config := objFromPlainMap(configIn)
	if serverID != nil {
		existing, err := s.getServer(ctx, s.deps.Pool, *serverID)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		if existing != nil && existing.Kind == kind {
			config = mergeConfig(kind, parseConfig(existing.ConfigRaw), config)
		}
	}
	if msg := missingRequired(kind, config); msg != "" {
		return NewObj().Set("ok", false).Set("message", msg), nil
	}
	return s.ProbeServer(ctx, kind, url, config), nil
}

// TestServerStored 对齐 POST /api/admin/servers/{id}/test。
func (s *Service) TestServerStored(ctx context.Context, serverID int64) (*Obj, *Error) {
	q := s.deps.Pool
	server, err := s.getServer(ctx, q, serverID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if server == nil {
		return nil, Errf(404, "服务器不存在")
	}
	tx, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	result, err := s.ProbeAndStore(ctx, tx, server)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	return result, nil
}

// ActivateServerFlow 对齐 POST /api/admin/servers/{id}/activate。
func (s *Service) ActivateServerFlow(ctx context.Context, admin *UserRef, serverID int64) (*Obj, *Error) {
	q := s.deps.Pool
	server, err := s.getServer(ctx, q, serverID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if server == nil {
		return nil, Errf(404, "服务器不存在")
	}
	// 先 probe_and_store
	tx0, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	probe, err := s.ProbeAndStore(ctx, tx0, server)
	if err != nil {
		_ = tx0.Rollback(ctx)
		return nil, Errf(500, "%s", err.Error())
	}
	if err := tx0.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	probeOK := false
	var probeMsg any
	if v, has := probe.Get("ok"); has {
		probeOK = pyTruthy(v)
	}
	probeMsg, _ = probe.Get("message")
	if !probeOK {
		if s.deps.Audit != nil {
			tx, err := q.Begin(ctx)
			if err == nil {
				targetType := "server"
				msg := strOf(probeMsg)
				if runes := []rune(msg); len(runes) > 200 {
					msg = string(runes[:200])
				}
				details := map[string]any{"kind": server.Kind, "message": msg}
				_ = s.deps.Audit(ctx, tx, admin.ID, "activate_server_failed", targetType, &serverID, details, "")
				_ = tx.Commit(ctx)
			}
		}
		message := strOf(probeMsg)
		if message == "" {
			message = "连接测试未通过"
		}
		return NewObj().
			Set("success", false).
			Set("activated", false).
			Set("probe", probe).
			Set("message", message), nil
	}
	tx, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	fresh, err := s.getServer(ctx, tx, serverID)
	if err != nil || fresh == nil {
		return nil, Errf(500, "%s", errStr(err))
	}
	reachable := true
	result, err := s.Activate(ctx, tx, fresh, &reachable)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	resultOK := false
	if v, has := result.Get("ok"); has {
		resultOK = pyTruthy(v)
	}
	if !resultOK {
		_ = tx.Rollback(ctx)
		msgVal, _ := result.Get("message")
		message := strOf(msgVal)
		if message == "" {
			message = "无法设为当前使用"
		}
		return NewObj().
			Set("success", false).
			Set("activated", false).
			Set("probe", probe).
			Set("message", message), nil
	}
	var mountsHealth *Obj
	var mountHealthOK any
	if fresh.Kind == "ea" {
		health, err := s.RefreshMountHealth(ctx, tx, fresh.URL, fresh.RealmID)
		if err == nil {
			mountsHealth = health
			if v, has := health.Get("ok"); has {
				mountHealthOK = pyTruthy(v)
			}
		}
	}
	if s.deps.Audit != nil {
		targetType := "server"
		modeVal, _ := result.Get("mode")
		details := map[string]any{"kind": fresh.Kind, "mode": modeVal, "mount_health_ok": mountHealthOK}
		_ = s.deps.Audit(ctx, tx, admin.ID, "activate_server", targetType, &serverID, details, "")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	final, err := s.getServer(ctx, q, serverID)
	if err != nil || final == nil {
		return nil, Errf(500, "%s", errStr(err))
	}
	ser, err := s.Serialize(ctx, q, final)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	activatable := false
	if v, has := result.Get("activatable"); has {
		activatable = pyTruthy(v)
	}
	modeVal, _ := result.Get("mode")
	msgVal, _ := result.Get("message")
	out := NewObj().
		Set("success", true).
		Set("activated", activatable).
		Set("configurable", activatable).
		Set("mode", modeVal).
		Set("message", msgVal).
		Set("probe", probe)
	if mountsHealth != nil {
		out.Set("mounts_health", mountsHealth)
	} else {
		out.Set("mounts_health", nil)
	}
	out.Set("server", ser)
	return out, nil
}

// ToggleServer 对齐 POST /api/admin/servers/{id}/toggle。
func (s *Service) ToggleServer(ctx context.Context, admin *UserRef, serverID int64) (*Obj, *Error) {
	q := s.deps.Pool
	server, err := s.getServer(ctx, q, serverID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if server == nil {
		return nil, Errf(404, "服务器不存在")
	}
	tx, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	newEnabled := !server.IsEnabled
	wasActive := server.IsActive
	if _, err := tx.Exec(ctx,
		`UPDATE remote_servers SET is_enabled = $1, updated_at = $3 WHERE id = $2`,
		newEnabled, serverID, wallNow()); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if !newEnabled && wasActive {
		if _, err := tx.Exec(ctx,
			`UPDATE remote_servers SET is_active = false, updated_at = $2 WHERE id = $1`,
			serverID, wallNow()); err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		if _, isLegacy := legacyPrefix[server.Kind]; isLegacy {
			active, err := s.activeRealmID(ctx, tx)
			if err != nil {
				return nil, Errf(500, "%s", err.Error())
			}
			if err := s.deactivateLegacy(ctx, tx, server.Kind, &active); err != nil {
				return nil, Errf(500, "%s", err.Error())
			}
		}
	}
	if s.deps.Audit != nil {
		targetType := "server"
		details := map[string]any{"kind": server.Kind, "enabled": newEnabled}
		_ = s.deps.Audit(ctx, tx, admin.ID, "toggle_server", targetType, &serverID, details, "")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	fresh, err := s.getServer(ctx, q, serverID)
	if err != nil || fresh == nil {
		return nil, Errf(500, "%s", errStr(err))
	}
	ser, err := s.Serialize(ctx, q, fresh)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	summary, err := s.Summary(ctx, q, nil)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	return NewObj().
		Set("success", true).
		Set("server", ser).
		Set("summary", summary), nil
}

// DeleteServerFlow 对齐 DELETE /api/admin/servers/{id}。
func (s *Service) DeleteServerFlow(ctx context.Context, admin *UserRef, serverID int64) (*Obj, *Error) {
	q := s.deps.Pool
	server, err := s.getServer(ctx, q, serverID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if server == nil {
		return nil, Errf(404, "服务器不存在")
	}
	wasActive := server.IsActive
	kind := server.Kind
	name := server.Name
	tx, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if _, err := tx.Exec(ctx, `DELETE FROM remote_servers WHERE id = $1`, serverID); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if _, isLegacy := legacyPrefix[kind]; wasActive && isLegacy {
		active, err := s.activeRealmID(ctx, tx)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		if err := s.deactivateLegacy(ctx, tx, kind, &active); err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
	}
	if s.deps.Audit != nil {
		targetType := "server"
		details := map[string]any{"kind": kind, "name": name}
		_ = s.deps.Audit(ctx, tx, admin.ID, "delete_server", targetType, &serverID, details, "")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	summary, err := s.Summary(ctx, q, nil)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	return NewObj().Set("success", true).Set("summary", summary), nil
}

// eaServerOr404 对齐 _ea_server_or_404。
func (s *Service) eaServerOr404(ctx context.Context, serverID int64) (*ServerRow, *Error) {
	server, err := s.getServer(ctx, s.deps.Pool, serverID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if server == nil {
		return nil, Errf(404, "服务器不存在")
	}
	if server.Kind != "ea" {
		return nil, Errf(400, "「%s」不是 EA（%s），rclone.conf 只对 EA 有意义", server.Name, server.Kind)
	}
	return server, nil
}

// RcloneConfGet 对齐 GET /api/admin/servers/{id}/rclone-conf。
func (s *Service) RcloneConfGet(ctx context.Context, serverID int64) (*Obj, *Error) {
	server, herr := s.eaServerOr404(ctx, serverID)
	if herr != nil {
		return nil, herr
	}
	path := s.ConfPathForServer(serverID)
	text := ReadRcloneConf(path)
	remotes, merr := ConfRemoteNames(text)
	if merr != nil {
		return nil, Errf(400, "%s", merr.Error())
	}
	remoteList := make([]any, len(remotes))
	for i, r := range remotes {
		remoteList[i] = r
	}
	return NewObj().
		Set("path", path).
		Set("server_id", serverID).
		Set("server_name", server.Name).
		Set("configured", len(remotes) > 0).
		Set("remotes", remoteList).
		Set("total", int64(len(remotes))), nil
}

// RcloneConfSave 对齐 POST /api/admin/servers/{id}/rclone-conf。
func (s *Service) RcloneConfSave(ctx context.Context, admin *UserRef, serverID int64, conf string) (*Obj, *Error) {
	server, herr := s.eaServerOr404(ctx, serverID)
	if herr != nil {
		return nil, herr
	}
	_ = server
	target := s.ConfPathForServer(serverID)
	written, merr := WriteRcloneConf(conf, target)
	if merr != nil {
		return nil, Errf(400, "%s", merr.Error())
	}
	remotes, merr := ConfRemoteNames(conf)
	if merr != nil {
		return nil, Errf(400, "%s", merr.Error())
	}
	remoteList := make([]any, len(remotes))
	for i, r := range remotes {
		remoteList[i] = r
	}
	if s.deps.Audit != nil {
		tx, err := s.deps.Pool.Begin(ctx)
		if err == nil {
			targetType := "remote_server"
			details := map[string]any{"remotes": int64(len(remotes))}
			_ = s.deps.Audit(ctx, tx, admin.ID, "save_server_rclone_conf", targetType, &serverID, details, "")
			_ = tx.Commit(ctx)
		}
	}
	return NewObj().
		Set("success", true).
		Set("path", written).
		Set("remotes", remoteList).
		Set("total", int64(len(remotes))), nil
}

// MountsHealthRefresh 对齐 POST /api/admin/servers/mounts/health。
func (s *Service) MountsHealthRefresh(ctx context.Context, admin *UserRef) (*Obj, *Error) {
	q := s.deps.Pool
	active, err := s.activeRealmID(ctx, q)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	ea, err := s.ActiveConfig(ctx, q, "ea", &active)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if ea == nil {
		return nil, Errf(400, "当前服还没有可用的后端服（EA）：请先添加并测试连接")
	}
	eaIDVal, _ := ea.Get("id")
	eaID, _ := intOf(eaIDVal)
	eaURLVal, _ := ea.Get("url")
	eaNameVal, _ := ea.Get("name")
	tx, err := q.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	health, err := s.RefreshMountHealth(ctx, tx, strOf(eaURLVal), &active)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	okVal, _ := health.Get("ok")
	ok := pyTruthy(okVal)
	if s.deps.Audit != nil {
		targetType := "server"
		details := map[string]any{"ok": ok}
		_ = s.deps.Audit(ctx, tx, admin.ID, "refresh_ea_mounts_health", targetType, &eaID, details, "")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	return NewObj().
		Set("success", ok).
		Set("health", health).
		Set("server", strOf(eaNameVal)), nil
}

// opsServerOr404 对齐 _ops_server_or_404。
func (s *Service) opsServerOr404(ctx context.Context, serverID int64) (*ServerRow, *Error) {
	server, err := s.getServer(ctx, s.deps.Pool, serverID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if server == nil {
		return nil, Errf(404, "服务器不存在")
	}
	if server.Kind != "ea" {
		return nil, Errf(400, "媒体运维只对后端服（EA）开放：它才是扫描与出流内容的机器")
	}
	return server, nil
}

// OpsGet 对齐 GET /api/admin/servers/{id}/ops。
func (s *Service) OpsGet(ctx context.Context, serverID int64, includeUnassigned bool, runsLimit int64) (*Obj, *Error) {
	server, herr := s.opsServerOr404(ctx, serverID)
	if herr != nil {
		return nil, herr
	}
	snapshot, err := s.OpsSnapshot(ctx, server, includeUnassigned, runsLimit)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	ser, err := s.Serialize(ctx, s.deps.Pool, server)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	snapshot.Set("server", ser)
	return snapshot, nil
}

// OpsScan 对齐 POST /api/admin/servers/{id}/ops/scan。
func (s *Service) OpsScan(ctx context.Context, admin *UserRef, serverID int64, includeUnassigned bool) (*Obj, *Error) {
	server, herr := s.opsServerOr404(ctx, serverID)
	if herr != nil {
		return nil, herr
	}
	queued, already, forwardedCand, _, skipped, err := s.ScanPlan(ctx, server, includeUnassigned)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	forwarded := []*Obj{}
	failed := []*Obj{}
	for _, entry := range forwardedCand {
		libraryIDVal, _ := entry.Get("id")
		libraryID, _ := intOf(libraryIDVal)
		nameVal, _ := entry.Get("name")
		urlVal, _ := entry.Get("url")
		nodeIDVal, _ := entry.Get("node_id")
		nodeNameVal, _ := entry.Get("node_name")
		result := s.PushScan(ctx, strOf(urlVal), libraryID, false)
		row := NewObj().
			Set("id", libraryID).
			Set("name", nameVal).
			Set("node_id", nodeIDVal).
			Set("node_name", nodeNameVal)
		if result.OK {
			forwarded = append(forwarded, row)
		} else {
			errText := result.Error
			if errText == "" {
				errText = "转发失败"
			}
			if runes := []rune(errText); len(runes) > 200 {
				errText = string(runes[:200])
			}
			row.Set("error", errText)
			failed = append(failed, row)
		}
	}
	if s.deps.Audit != nil {
		tx, err := s.deps.Pool.Begin(ctx)
		if err == nil {
			targetType := "server"
			details := map[string]any{
				"name":               server.Name,
				"include_unassigned": includeUnassigned,
				"queued":             int64(len(queued)),
				"already":            int64(len(already)),
				"forwarded":          int64(len(forwarded)),
				"failed":             int64(len(failed)),
				"skipped":            int64(len(skipped)),
			}
			_ = s.deps.Audit(ctx, tx, admin.ID, "server_ops_scan", targetType, &serverID, details, "")
			_ = tx.Commit(ctx)
		}
	}
	queuedAny := objsToAny(queued)
	alreadyAny := objsToAny(already)
	forwardedAny := objsToAny(forwarded)
	failedAny := objsToAny(failed)
	skippedAny := objsToAny(skipped)
	message := OpsScanMessage(queued, already, forwarded, failed, skipped)
	return NewObj().
		Set("success", len(failed) == 0).
		Set("server_id", serverID).
		Set("server_name", server.Name).
		Set("queued", queuedAny).
		Set("already", alreadyAny).
		Set("forwarded", forwardedAny).
		Set("failed", failedAny).
		Set("skipped", skippedAny).
		Set("message", message), nil
}

func errStr(err error) string {
	if err == nil {
		return "记录不存在"
	}
	return err.Error()
}

// objFromPlainMap 把解码后的 JSON 对象转成保序 Obj（键序按排序近似；
// config 合并场景键序不进响应面）。
func objFromPlainMap(m map[string]any) *Obj {
	out := NewObj()
	if m == nil {
		return out
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out.Set(k, m[k])
	}
	return out
}

var _ = pgx.ErrNoRows
var _ = fmt.Sprintf
var _ = time.Now
var _ = sync.Once{}
