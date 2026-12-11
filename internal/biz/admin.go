package biz

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"

	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
)

// 本文件是 D3 插件管理端（移植 cedar backend/api/admin_plugins.py
// 的 10 条路由）。全部先过 get_current_admin；写端点审计口径逐条
// 对齐 Python（action/details/ip 均同）。

// ---- 视图 ----

func manifestList(m map[string]any, key string) any {
	if v, ok := m[key]; ok && v != nil {
		return v
	}
	return []any{}
}

func manifestStr(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func (s *Server) rowView(ctx context.Context, row *plugins.Row, detail bool) (map[string]any, error) {
	manifest := plugins.ManifestOf(row)
	view := map[string]any{
		"id":               row.ID,
		"name":             row.Name,
		"version":          row.Version,
		"status":           row.Status,
		"runtime":          row.Runtime,
		"signature_status": row.SignatureStatus,
		"source":           row.Source,
		"description":      manifestStr(manifest, "description"),
		"author":           manifestStr(manifest, "author"),
		"capabilities":     manifestList(manifest, "capabilities"),
		"permissions":      manifestList(manifest, "permissions"),
		"error_count":      row.ErrorCount,
		"data_scope":       manifestList(manifest, "data_scope"),
		"installed_at":     plugins.ISOFormat(row.InstalledAt),
		"updated_at":       plugins.ISOFormat(row.UpdatedAt),
	}
	if row.LastError != nil {
		view["last_error"] = *row.LastError
	} else {
		view["last_error"] = nil
	}
	if detail {
		view["config_spec"] = manifestList(manifest, "config_spec")
		cfg, err := s.registry.GetConfig(ctx, s.pool, row.ID)
		if err != nil {
			return nil, err
		}
		view["config"] = maskConfig(manifest, cfg)
		if row.InstallPath != nil {
			view["install_path"] = *row.InstallPath
		} else {
			view["install_path"] = nil
		}
		view["pending_counts"] = s.registry.PendingCounts(ctx, s.pool, row.ID)
	}
	return view, nil
}

// maskConfig 对齐 _config_view：config_spec 里 type=secret 且有值 → "******"。
func maskConfig(manifest map[string]any, cfg map[string]any) map[string]any {
	secretKeys := map[string]bool{}
	if spec, ok := manifest["config_spec"].([]any); ok {
		for _, f := range spec {
			if fm, ok := f.(map[string]any); ok {
				if t, _ := fm["type"].(string); t == "secret" {
					if k, _ := fm["key"].(string); k != "" {
						secretKeys[k] = true
					}
				}
			}
		}
	}
	out := map[string]any{}
	for k, v := range cfg {
		if secretKeys[k] && plugins.PyTruthy(v) {
			out[k] = "******"
		} else {
			out[k] = v
		}
	}
	return out
}

// detailView 重新读行并出详情视图（对齐端点提交后 row 过期刷新）。
func (s *Server) detailView(ctx context.Context, pluginID string) (map[string]any, error) {
	row, err := s.registry.GetRow(ctx, s.pool, pluginID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, errPluginNotFound
	}
	return s.rowView(ctx, row, true)
}

var errPluginNotFound = errors.New("插件不存在")

// ---- 422 校验错误（FastAPI Body 口径） ----

func validationError(w http.ResponseWriter, typ string, loc []any, msg string, input any, ctxErr string) {
	inner := newPyObj()
	inner.Set("type", typ)
	inner.Set("loc", loc)
	inner.Set("msg", msg)
	inner.Set("input", input)
	if ctxErr != "" {
		c := newPyObj()
		c.Set("error", ctxErr)
		inner.Set("ctx", c)
	}
	outer := newPyObj()
	outer.Set("detail", []any{inner})
	writeJSON(w, 422, outer)
}

// parseDictBody 解析 dict 型 Body 端点请求体（config / purge-data）：
// 空体 missing、坏 JSON json_invalid、非 dict dict_type，均回 422
// 并返回 ok=false（响应已写）。成功回保序键值对（值转 plugins 域
// 形态：PyNum→json.Number、PyObj→map）。
func (s *Server) parseDictBody(w http.ResponseWriter, r *http.Request) ([]plugins.KVPair, []string, bool) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if len(raw) == 0 {
		validationError(w, "missing", []any{"body"}, "Field required", nil, "")
		return nil, nil, false
	}
	v, jerr := ParsePyJSON(raw)
	if jerr != nil {
		validationError(w, "json_invalid", []any{"body", jerr.Pos},
			"JSON decode error", newPyObj(), jerr.Msg)
		return nil, nil, false
	}
	obj, ok := v.(*PyObj)
	if !ok {
		validationError(w, "dict_type", []any{"body"},
			"Input should be a valid dictionary", v, "")
		return nil, nil, false
	}
	pairs := make([]plugins.KVPair, 0, len(obj.Keys))
	for _, k := range obj.Keys {
		pairs = append(pairs, plugins.KVPair{Key: k, Value: toPluginValue(obj.Vals[k])})
	}
	return pairs, obj.Keys, true
}

func toPluginValue(v any) any {
	switch t := v.(type) {
	case *PyObj:
		m := make(map[string]any, len(t.Keys))
		for _, k := range t.Keys {
			m[k] = toPluginValue(t.Vals[k])
		}
		return m
	case []any:
		for i := range t {
			t[i] = toPluginValue(t[i])
		}
		return t
	case PyNum:
		return json.Number(t.Raw)
	default:
		return v
	}
}

// ---- 端点 ----

func (s *Server) adminList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if _, herr := s.currentAdmin(ctx, r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	rows, err := s.registry.ListRows(ctx, s.pool)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_list_list_rows_failed", "内部错误")
		return
	}
	views := make([]any, 0, len(rows))
	for _, row := range rows {
		v, err := s.rowView(ctx, row, false)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_list_row_view_failed", "内部错误")
			return
		}
		views = append(views, v)
	}
	writeJSON(w, 200, map[string]any{"plugins": views})
}

func (s *Server) adminGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	if _, herr := s.currentAdmin(ctx, r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	view, err := s.detailView(ctx, params["plugin_id"])
	if err == errPluginNotFound {
		writeDetail(w, 404, "插件不存在")
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_get_detail_view_failed", "内部错误")
		return
	}
	writeJSON(w, 200, view)
}

// adminSetEnabled 是 enable/disable 共用体。
func (s *Server) adminSetEnabled(w http.ResponseWriter, r *http.Request, params map[string]string, enabled bool, action string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	pluginID := params["plugin_id"]
	row, err := s.registry.GetRow(ctx, s.pool, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_set_enabled_get_row_failed", "内部错误")
		return
	}
	if row == nil {
		writeDetail(w, 404, "插件不存在")
		return
	}
	if _, err := s.registry.SetEnabled(ctx, pluginID, enabled); err != nil {
		var se *plugins.PluginStateError
		if errors.As(err, &se) {
			writeDetail(w, 400, se.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_set_enabled_set_enabled_failed", "内部错误")
		return
	}
	s.host.ApplyState(ctx, pluginID)
	s.auditSync(ctx, admin.ID, action, "plugin", nil,
		map[string]any{"plugin_id": pluginID}, clientIP(r))
	view, err := s.detailView(ctx, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_set_enabled_detail_view_failed", "内部错误")
		return
	}
	writeJSON(w, 200, view)
}

func (s *Server) adminEnable(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.adminSetEnabled(w, r, params, true, "plugin_enable")
}

func (s *Server) adminDisable(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.adminSetEnabled(w, r, params, false, "plugin_disable")
}

func (s *Server) adminSaveConfig(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	pluginID := params["plugin_id"]
	row, err := s.registry.GetRow(ctx, s.pool, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_save_config_get_row_failed", "内部错误")
		return
	}
	if row == nil {
		writeDetail(w, 404, "插件不存在")
		return
	}
	pairs, keys, ok := s.parseDictBody(w, r)
	if !ok {
		return
	}
	if _, err := s.registry.SaveConfig(ctx, pluginID, pairs); err != nil {
		var se *plugins.PluginStateError
		if errors.As(err, &se) {
			writeDetail(w, 400, se.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_save_config_save_config_failed", "内部错误")
		return
	}
	sortedKeys := append([]string(nil), keys...)
	sort.Strings(sortedKeys)
	keyVals := make([]any, len(sortedKeys))
	for i, k := range sortedKeys {
		keyVals[i] = k
	}
	s.auditSync(ctx, admin.ID, "plugin_config", "plugin", nil,
		map[string]any{"plugin_id": pluginID, "keys": keyVals}, clientIP(r))
	view, err := s.detailView(ctx, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_save_config_detail_view_failed", "内部错误")
		return
	}
	writeJSON(w, 200, view)
}

func (s *Server) adminInstall(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		validationError(w, "missing", []any{"body", "file"}, "Field required", nil, "")
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		validationError(w, "missing", []any{"body", "file"}, "Field required", nil, "")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 64<<20))
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_install_read_body_failed", "内部错误")
		return
	}
	row, err := s.registry.InstallPackage(ctx, data, plugins.SourceUpload, nil)
	if err != nil {
		var pe *plugins.PackageError
		var me *plugins.ManifestError
		var se *plugins.PluginStateError
		switch {
		case errors.As(err, &pe):
			writeDetail(w, 400, pe.Msg)
		case errors.As(err, &me):
			writeDetail(w, 400, me.Msg)
		case errors.As(err, &se):
			writeDetail(w, 400, se.Msg)
		default:
			writeCodedError(w, http.StatusInternalServerError, "admin_install_install_package_failed", "内部错误")
		}
		return
	}
	if row.Status == plugins.StatusEnabled {
		s.host.ApplyState(ctx, row.ID)
	}
	s.auditSync(ctx, admin.ID, "plugin_install", "plugin", nil,
		map[string]any{"plugin_id": row.ID, "version": row.Version,
			"signature_status": row.SignatureStatus}, clientIP(r))
	view, err := s.detailView(ctx, row.ID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_install_detail_view_failed", "内部错误")
		return
	}
	writeJSON(w, 200, view)
}

func (s *Server) adminUninstall(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	pluginID := params["plugin_id"]
	row, err := s.registry.GetRow(ctx, s.pool, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_uninstall_get_row_failed", "内部错误")
		return
	}
	if row == nil {
		writeDetail(w, 404, "插件不存在")
		return
	}
	if row.Source == plugins.SourceBuiltin {
		if _, err := s.registry.MarkUninstalled(ctx, pluginID); err != nil {
			var se *plugins.PluginStateError
			if errors.As(err, &se) {
				writeDetail(w, 400, se.Msg)
				return
			}
			writeCodedError(w, http.StatusInternalServerError, "admin_uninstall_mark_uninstalled_failed", "内部错误")
			return
		}
		s.host.ApplyState(ctx, pluginID)
		s.auditSync(ctx, admin.ID, "plugin_uninstall", "plugin", nil,
			map[string]any{"plugin_id": pluginID, "source": "builtin", "tombstone": true},
			clientIP(r))
		writeJSON(w, 200, map[string]any{"ok": true, "id": pluginID, "status": plugins.StatusUninstalled})
		return
	}
	installPath := row.InstallPath
	if _, err := s.registry.SetEnabled(ctx, pluginID, false); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_uninstall_set_enabled_failed", "内部错误")
		return
	}
	s.host.ApplyState(ctx, pluginID)
	if _, err := s.registry.KVPurge(ctx, nil, pluginID); err != nil {
		s.log.Warn("plugin kv purge failed", "plugin_id", pluginID, "error", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_uninstall_tx_begin_failed", "内部错误")
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM plugin_registry WHERE id = $1`, pluginID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_uninstall_delete_plugin_registry_failed", "内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_uninstall_tx_commit_failed", "内部错误")
		return
	}
	s.registry.InvalidateStatusCache()
	if installPath != nil && *installPath != "" {
		_ = os.RemoveAll(filepath.Clean(*installPath))
	}
	s.auditSync(ctx, admin.ID, "plugin_uninstall", "plugin", nil,
		map[string]any{"plugin_id": pluginID}, clientIP(r))
	writeJSON(w, 200, map[string]any{"ok": true, "id": pluginID, "status": plugins.StatusUninstalled})
}

func (s *Server) adminReinstall(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	pluginID := params["plugin_id"]
	row, err := s.registry.GetRow(ctx, s.pool, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_reinstall_get_row_failed", "内部错误")
		return
	}
	if row == nil {
		writeDetail(w, 404, "插件不存在")
		return
	}
	newRow, err := s.registry.Reinstall(ctx, pluginID)
	if err != nil {
		var se *plugins.PluginStateError
		if errors.As(err, &se) {
			writeDetail(w, 400, se.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_reinstall_reinstall_failed", "内部错误")
		return
	}
	s.host.ApplyState(ctx, pluginID)
	s.auditSync(ctx, admin.ID, "plugin_reinstall", "plugin", nil,
		map[string]any{"plugin_id": pluginID, "version": newRow.Version}, clientIP(r))
	view, err := s.detailView(ctx, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_reinstall_detail_view_failed", "内部错误")
		return
	}
	writeJSON(w, 200, view)
}

func (s *Server) adminPurgePreview(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	if _, herr := s.currentAdmin(ctx, r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	pluginID := params["plugin_id"]
	row, err := s.registry.GetRow(ctx, s.pool, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_purge_preview_get_row_failed", "内部错误")
		return
	}
	if row == nil {
		writeDetail(w, 404, "插件不存在")
		return
	}
	tables, err := s.registry.PurgePreview(ctx, s.pool, pluginID)
	if err != nil {
		var se *plugins.PluginStateError
		if errors.As(err, &se) {
			writeDetail(w, 400, se.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_purge_preview_purge_preview_failed", "内部错误")
		return
	}
	var total int64
	tableVals := map[string]any{}
	for k, v := range tables {
		tableVals[k] = v
		total += v
	}
	scope := plugins.DataScopeOf(row)
	scopeVals := make([]any, len(scope))
	for i, t := range scope {
		scopeVals[i] = t
	}
	writeJSON(w, 200, map[string]any{
		"plugin_id": pluginID, "data_scope": scopeVals,
		"tables": tableVals, "total": total,
	})
}

func (s *Server) adminPurgeData(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	pluginID := params["plugin_id"]
	row, err := s.registry.GetRow(ctx, s.pool, pluginID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_purge_data_get_row_failed", "内部错误")
		return
	}
	if row == nil {
		writeDetail(w, 404, "插件不存在")
		return
	}
	pairs, _, ok := s.parseDictBody(w, r)
	if !ok {
		return
	}
	confirmID := ""
	for _, p := range pairs {
		if p.Key == "confirm_id" {
			confirmID = plugins.PyStr(p.Value)
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_purge_data_tx_begin_failed", "内部错误")
		return
	}
	defer tx.Rollback(ctx)
	deleted, err := s.registry.PurgeData(ctx, tx, pluginID, confirmID)
	if err != nil {
		var se *plugins.PluginStateError
		if errors.As(err, &se) {
			writeDetail(w, 400, se.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_purge_data_purge_data_failed", "内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_purge_data_tx_commit_failed", "内部错误")
		return
	}
	tableVals := map[string]any{}
	for k, v := range deleted {
		tableVals[k] = v
	}
	s.auditSync(ctx, admin.ID, "plugin_purge_data", "plugin", nil,
		map[string]any{"plugin_id": pluginID, "tables": tableVals}, clientIP(r))
	writeJSON(w, 200, map[string]any{"ok": true, "plugin_id": pluginID, "tables": tableVals})
}
