package biz

// S3 管理面接线：管理端求片 / 外部服务管理 / 缺集管理 / 想看管理面。
// 校验与响应拼装在此，领域逻辑在 internal/seeksvc。

import (
	"net/http"

	"github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
)

func (s *Server) seekAdmin(w http.ResponseWriter, r *http.Request) (*webUser, bool) {
	user, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return nil, false
	}
	return user, true
}

// ---------------- 管理端求片 ----------------

func (s *Server) hAdminSeekList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	realm, ok := optQueryInt(w, r, "realm_id")
	if !ok {
		return
	}
	limit, ok := optQueryInt(w, r, "limit")
	if !ok {
		return
	}
	offset, ok := optQueryInt(w, r, "offset")
	if !ok {
		return
	}
	var limitVal, offsetVal int64
	if limit != nil {
		limitVal = *limit
	}
	if offset != nil {
		offsetVal = *offset
	}
	out, herr := s.seekHandlers().AdminList(r.Context(), realm,
		optQueryStr(r, "order"), optQueryStr(r, "status_filter"), limitVal, offsetVal)
	writeSeek(w, out, herr)
}

func (s *Server) hAdminSeekUserQuota(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	uid, ok := parseIntParam(w, params["user_id"], []any{"path", "user_id"})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().AdminUserQuota(r.Context(), uid)
	writeSeek(w, out, herr)
}

func (s *Server) hAdminSeekPush(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["request_id"], []any{"path", "request_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		defStrField("target", "auto", -1, -1),
		optStrField("link", 2000),
	})
	if !ok {
		return
	}
	target, _ := vals["target"].(string)
	link := ""
	if v := strPtrOf(vals["link"]); v != nil {
		link = *v
	}
	out, herr := s.seekHandlers().AdminPush(r.Context(), seekAdminRef(admin), id, target, link)
	writeSeek(w, out, herr)
}

func (s *Server) hAdminSeekReview(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["request_id"], []any{"path", "request_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("status"),
		optStrField("admin_note", -1),
	})
	if !ok {
		return
	}
	status, _ := vals["status"].(string)
	out, herr := s.seekHandlers().AdminReview(r.Context(), seekAdminRef(admin), id, status, strPtrOf(vals["admin_note"]))
	writeSeek(w, out, herr)
}

// rawIDsOf 取 batch-approve 的 ids 数组并逐元素按 pydantic
// list[int] 口径校验（非数组 → list_type；元素不可解析 →
// int_parsing/int_type/int_from_float，loc 带下标；任一失败
// 整请求 422，与 Python 模型校验一致）。
func rawIDsOf(w http.ResponseWriter, body *PyObj) ([]any, bool) {
	raw, present := body.Vals["ids"]
	if !present || raw == nil {
		return []any{}, true
	}
	arr, ok := raw.([]any)
	if !ok {
		writeFieldErrors(w, []fieldError{{
			typ: "list_type", loc: []any{"body", "ids"},
			msg: "Input should be a valid list", input: raw,
		}})
		return nil, false
	}
	var errs []fieldError
	for i, el := range arr {
		loc := []any{"body", "ids", i}
		switch {
		case isFractionalNumber(el):
			errs = append(errs, fieldError{
				typ: "int_from_float", loc: loc,
				msg:   "Input should be a valid integer, got a number with a fractional part",
				input: el,
			})
		default:
			if _, ok := laxInt(el); ok {
				continue
			}
			if _, isStr := el.(string); isStr {
				errs = append(errs, fieldError{
					typ: "int_parsing", loc: loc,
					msg:   "Input should be a valid integer, unable to parse string as an integer",
					input: el,
				})
			} else {
				errs = append(errs, fieldError{
					typ: "int_type", loc: loc,
					msg:   "Input should be a valid integer",
					input: el,
				})
			}
		}
	}
	if errs != nil {
		writeFieldErrors(w, errs)
		return nil, false
	}
	return arr, true
}

func (s *Server) hAdminSeekBatchApprove(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	ids, ok := rawIDsOf(w, body)
	if !ok {
		return
	}
	out, herr := s.seekHandlers().AdminBatchApprove(r.Context(), seekAdminRef(admin), ids)
	writeSeek(w, out, herr)
}

func (s *Server) hAdminSeekApproveAll(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{optIntSpec("realm_id")})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().AdminApproveAll(r.Context(), seekAdminRef(admin), intPtrOf(vals["realm_id"]))
	writeSeek(w, out, herr)
}

func (s *Server) hAdminSeekMark(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["request_id"], []any{"path", "request_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{boolField("force", false)})
	if !ok {
		return
	}
	force, _ := vals["force"].(bool)
	out, herr := s.seekHandlers().AdminMark(r.Context(), seekAdminRef(admin), id, force)
	writeSeek(w, out, herr)
}

// ---------------- 想看管理面 ----------------

func (s *Server) hStoreAdminList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if !s.storeFaceOK(ctx) {
		writeDetail(w, 404, "想看商店未开启")
		return
	}
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	out, herr := s.seekHandlers().StoreAdminList(ctx)
	writeSeek(w, out, herr)
}

// ---------------- 外部服务管理 ----------------

func serverInputOf(vals map[string]any) *seeksvc.ServerInput {
	in := &seeksvc.ServerInput{}
	in.Name, _ = vals["name"].(string)
	in.Kind, _ = vals["kind"].(string)
	in.URL, _ = vals["url"].(string)
	if cfg, ok := vals["config"].(map[string]any); ok && cfg != nil {
		in.Config = cfg
	} else if cfgObj, ok := vals["config"].(*PyObj); ok && cfgObj != nil {
		in.Config = cfgObj.Vals
	}
	if in.Config == nil {
		in.Config = map[string]any{}
	}
	in.IsEnabled, _ = vals["is_enabled"].(bool)
	in.Remark, _ = vals["remark"].(string)
	in.RealmID = intPtrOf(vals["realm_id"])
	in.Shared, _ = vals["shared"].(bool)
	return in
}

func serverPayloadSpecs() []fieldSpec {
	return []fieldSpec{
		strField("name", 1, 80),
		strField("kind", 1, 20),
		strField("url", 8, 500),
		dictField("config", true),
		boolField("is_enabled", true),
		defStrField("remark", "", -1, 300),
		optIntSpec("realm_id"),
		boolField("shared", false),
	}
}

func (s *Server) hServersList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	realm, ok := optQueryInt(w, r, "realm_id")
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServersList(r.Context(), realm)
	writeSeek(w, out, herr)
}

func (s *Server) hServersSummary(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	out, herr := s.seekHandlers().ServersSummary(r.Context())
	writeSeek(w, out, herr)
}

func (s *Server) hServersOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	realm, ok := optQueryInt(w, r, "realm_id")
	if !ok {
		return
	}
	live, ok := queryBool(w, r, "live", false)
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServersOverview(r.Context(), live, realm)
	writeSeek(w, out, herr)
}

func (s *Server) hServerCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, serverPayloadSpecs())
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServerCreate(r.Context(), seekAdminRef(admin), serverInputOf(vals))
	writeSeek(w, out, herr)
}

func (s *Server) hServerUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, serverPayloadSpecs())
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServerUpdate(r.Context(), seekAdminRef(admin), id, serverInputOf(vals))
	writeSeek(w, out, herr)
}

func (s *Server) hServerTestPayload(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		strField("kind", 1, 20),
		strField("url", 8, 500),
		dictField("config", true),
		optIntSpec("server_id"),
	})
	if !ok {
		return
	}
	kind, _ := vals["kind"].(string)
	url, _ := vals["url"].(string)
	cfg := map[string]any{}
	if c, ok := vals["config"].(map[string]any); ok && c != nil {
		cfg = c
	} else if cObj, ok := vals["config"].(*PyObj); ok && cObj != nil {
		cfg = cObj.Vals
	}
	out, herr := s.seekHandlers().ServerTestPayload(r.Context(), kind, url, cfg, intPtrOf(vals["server_id"]))
	writeSeek(w, out, herr)
}

func (s *Server) hServerTestStored(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServerTestStored(r.Context(), id)
	writeSeek(w, out, herr)
}

func (s *Server) hServerActivate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServerActivate(r.Context(), seekAdminRef(admin), id)
	writeSeek(w, out, herr)
}

func (s *Server) hServerToggle(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServerToggle(r.Context(), seekAdminRef(admin), id)
	writeSeek(w, out, herr)
}

func (s *Server) hServerDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServerDelete(r.Context(), seekAdminRef(admin), id)
	writeSeek(w, out, herr)
}

func (s *Server) hServerRcloneGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServerRcloneGet(r.Context(), id)
	writeSeek(w, out, herr)
}

func (s *Server) hServerRcloneSave(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		defStrField("conf", "", -1, 200000),
	})
	if !ok {
		return
	}
	conf, _ := vals["conf"].(string)
	out, herr := s.seekHandlers().ServerRcloneSave(r.Context(), seekAdminRef(admin), id, conf)
	writeSeek(w, out, herr)
}

func (s *Server) hServersMountsHealth(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	out, herr := s.seekHandlers().ServersMountsHealth(r.Context(), seekAdminRef(admin))
	writeSeek(w, out, herr)
}

func (s *Server) hServerOps(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	include, ok := queryBool(w, r, "include_unassigned", false)
	if !ok {
		return
	}
	runsLimit := int64(40)
	if raw, present := r.URL.Query()["runs_limit"]; present && len(raw) > 0 {
		n, ok := parseIntParam(w, raw[0], []any{"query", "runs_limit"})
		if !ok {
			return
		}
		runsLimit = n
	}
	out, herr := s.seekHandlers().ServerOps(r.Context(), id, include, runsLimit)
	writeSeek(w, out, herr)
}

func (s *Server) hServerOpsScan(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["server_id"], []any{"path", "server_id"})
	if !ok {
		return
	}
	include := false
	if r.ContentLength != 0 {
		body, ok := parseModelBody(w, r)
		if !ok {
			return
		}
		vals, ok := validateFields(w, body, []fieldSpec{boolField("include_unassigned", false)})
		if !ok {
			return
		}
		include, _ = vals["include_unassigned"].(bool)
	}
	out, herr := s.seekHandlers().ServerOpsScan(r.Context(), seekAdminRef(admin), id, include)
	writeSeek(w, out, herr)
}

// ---------------- 缺集管理面 ----------------

func (s *Server) hMissingList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	var limitRaw, offsetRaw *int64
	if raw, present := r.URL.Query()["limit"]; present && len(raw) > 0 {
		n, ok := parseIntParam(w, raw[0], []any{"query", "limit"})
		if !ok {
			return
		}
		limitRaw = &n
	}
	if raw, present := r.URL.Query()["offset"]; present && len(raw) > 0 {
		n, ok := parseIntParam(w, raw[0], []any{"query", "offset"})
		if !ok {
			return
		}
		offsetRaw = &n
	}
	libraryID, ok := optQueryInt(w, r, "library_id")
	if !ok {
		return
	}
	q := ""
	if v := optQueryStr(r, "q"); v != nil {
		q = *v
	}
	sortParam := "missing_count"
	if v := optQueryStr(r, "sort"); v != nil {
		sortParam = *v
	}
	out, herr := s.seekHandlers().MissingList(r.Context(), q, libraryID, &sortParam, limitRaw, offsetRaw)
	writeSeek(w, out, herr)
}

func (s *Server) hMissingSummary(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	out, herr := s.seekHandlers().MissingSummary(r.Context())
	writeSeek(w, out, herr)
}

func (s *Server) hFillConfigGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekAdmin(w, r); !ok {
		return
	}
	out, herr := s.seekHandlers().FillConfigGet(r.Context())
	writeSeek(w, out, herr)
}

// fillConfigSpecs MpFillConfigRequest 的字段表（声明序即 values 序）。
func fillConfigSpecs() []fieldSpec {
	return []fieldSpec{
		{Name: "mp_download_base", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "mp_download_token", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "mp_episode_fill_enabled", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "mp_episode_fill_daily_cap", Kind: KindInt, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "mp_episode_fill_cooldown_hours", Kind: KindInt, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
	}
}

func (s *Server) hFillConfigPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.seekAdmin(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	specs := fillConfigSpecs()
	vals, ok := validateFields(w, body, specs)
	if !ok {
		return
	}
	values := seeksvc.NewObj()
	for _, spec := range specs {
		if _, present := body.Vals[spec.Name]; present {
			values.Set(spec.Name, vals[spec.Name])
		}
	}
	out, herr := s.seekHandlers().FillConfigPut(r.Context(), seekAdminRef(admin), values, clientIP(r))
	writeSeek(w, out, herr)
}
